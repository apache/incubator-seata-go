/*
 * Licensed to the Apache Software Foundation (ASF) under one or more
 * contributor license agreements.  See the NOTICE file distributed with
 * this work for additional information regarding copyright ownership.
 * The ASF licenses this file to You under the Apache License, Version 2.0
 * (the "License"); you may not use this file except in compliance with
 * the License.  You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package rm

import (
	"context"
	"time"

	"seata.apache.org/seata-go/v2/pkg/internal/txmetrics"
	"seata.apache.org/seata-go/v2/pkg/metrics"
	"seata.apache.org/seata-go/v2/pkg/protocol/branch"
)

type metricsResourceManager struct {
	ResourceManager
	meters *txmetrics.Cache
}

// NewMetricsResourceManager instruments the inbound phase-two attempts.
func NewMetricsResourceManager(delegate ResourceManager, registry metrics.Registry, applicationID, group string) ResourceManager {
	if registry == nil || registry == metrics.NoopRegistry || isNilInterface(delegate) {
		return delegate
	}
	switch delegate.(type) {
	case *metricsResourceManager, *metricsReplayResourceManager:
		return delegate
	}
	decorator := &metricsResourceManager{delegate, txmetrics.New(registry, applicationID, group, metrics.RoleValueRM)}
	if replay, ok := delegate.(resourceManagerReplay); ok {
		return &metricsReplayResourceManager{decorator, replay}
	}
	return decorator
}

type metricsReplayResourceManager struct {
	*metricsResourceManager
	resourceManagerReplay
}

// For AT this measures enqueue latency, since database work runs asynchronously.
func (r *metricsResourceManager) BranchCommit(ctx context.Context, resource BranchResource) (branch.BranchStatus, error) {
	status := metrics.StatusValueFailed
	defer recordBranch(r.meters, resource.BranchType, resource.ResourceId, metrics.OperationValueBranchCommit, &status, time.Now())
	result, err := r.ResourceManager.BranchCommit(ctx, resource)
	if err == nil && result == branch.BranchStatusPhasetwoCommitted {
		status = metrics.StatusValueCommitted
	}
	return result, err
}

func (r *metricsResourceManager) BranchRollback(ctx context.Context, resource BranchResource) (branch.BranchStatus, error) {
	status := metrics.StatusValueFailed
	defer recordBranch(r.meters, resource.BranchType, resource.ResourceId, metrics.OperationValueBranchRollback, &status, time.Now())
	result, err := r.ResourceManager.BranchRollback(ctx, resource)
	if err == nil && result == branch.BranchStatusPhasetwoRollbacked {
		status = metrics.StatusValueRollbacked
	}
	return result, err
}
