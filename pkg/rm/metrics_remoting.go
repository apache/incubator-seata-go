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
	"strings"
	"time"

	"seata.apache.org/seata-go/v2/pkg/internal/txmetrics"
	"seata.apache.org/seata-go/v2/pkg/metrics"
	"seata.apache.org/seata-go/v2/pkg/protocol/branch"
	"seata.apache.org/seata-go/v2/pkg/protocol/connection"
)

// NewMetricsRMRemoting instruments branch registration and reporting while
// preserving optional connection-specific resource registration.
func NewMetricsRMRemoting(delegate RMRemoting, registry metrics.Registry) RMRemoting {
	if registry == nil || registry == metrics.NoopRegistry || isNilInterface(delegate) {
		return delegate
	}
	switch delegate.(type) {
	case *metricsRMRemoting, *metricsConnectionAwareRMRemoting:
		return delegate
	}
	app, group := GetRmAppAndGroup()
	decorator := &metricsRMRemoting{delegate, txmetrics.New(registry, app, group, metrics.RoleValueRM)}
	if aware, ok := delegate.(ConnectionAwareRMRemoting); ok {
		return &metricsConnectionAwareRMRemoting{decorator, aware}
	}
	return decorator
}

type metricsRMRemoting struct {
	RMRemoting
	meters *txmetrics.Cache
}

func (r *metricsRMRemoting) BranchRegister(param BranchRegisterParam) (int64, error) {
	status := metrics.StatusValueFailed
	defer recordBranch(r.meters, param.BranchType, param.ResourceId, metrics.OperationValueRegister, &status, time.Now())
	id, err := r.RMRemoting.BranchRegister(param)
	if err == nil {
		status = metrics.StatusValueActive
	}
	return id, err
}

func (r *metricsRMRemoting) BranchReport(param BranchReportParam) error {
	status := metrics.StatusValueFailed
	defer recordBranch(r.meters, param.BranchType, "", metrics.OperationValueReport, &status, time.Now())
	err := r.RMRemoting.BranchReport(param)
	if err == nil && isSuccessfulBranchReport(param.Status) {
		status = metrics.StatusValueActive
	}
	return err
}

func isSuccessfulBranchReport(status branch.BranchStatus) bool {
	switch status {
	case branch.BranchStatusRegistered,
		branch.BranchStatusPhaseoneDone,
		branch.BranchStatusPhasetwoCommitted,
		branch.BranchStatusPhasetwoRollbacked:
		return true
	default:
		return false
	}
}

func recordBranch(meters *txmetrics.Cache, kind branch.BranchType, resource, operation string, status *string, start time.Time) {
	elapsed := time.Since(start)
	txmetrics.Observe(func() {
		labels := txmetrics.Labels{BranchType: stableBranchTypeName(kind), Name: resourceName(kind, resource), Operation: operation, Status: *status}
		meters.Counter(labels).Add(1)
		meters.Timer(labels).Record(elapsed)
	})
}

// SQL resource IDs may contain a full DSN. Keep only a logical database name
// to avoid exposing credentials or connection options in labels.
func resourceName(kind branch.BranchType, resource string) string {
	if kind != branch.BranchTypeAT && kind != branch.BranchTypeXA {
		return resource
	}
	resource, _, _ = strings.Cut(resource, "?")
	// A keyword DSN can contain slashes in passwords, even in its last field.
	if strings.ContainsAny(resource, "=; \t\n\r#") {
		return ""
	}
	if at := strings.LastIndexByte(resource, '@'); at >= 0 {
		resource = resource[at+1:]
	}
	resource = resource[strings.LastIndexByte(resource, '/')+1:]
	if strings.ContainsAny(resource, ":()") {
		return ""
	}
	return resource
}

func stableBranchTypeName(branchType branch.BranchType) string {
	switch branchType {
	case branch.BranchTypeAT:
		return "AT"
	case branch.BranchTypeTCC:
		return "TCC"
	case branch.BranchTypeSAGA:
		return "SAGA"
	case branch.BranchTypeXA:
		return "XA"
	default:
		return "UNKNOWN"
	}
}

type metricsConnectionAwareRMRemoting struct {
	*metricsRMRemoting
	connectionAware ConnectionAwareRMRemoting
}

func (r *metricsConnectionAwareRMRemoting) RegisterResourceOnConnection(resource Resource, conn connection.Connection) error {
	return r.connectionAware.RegisterResourceOnConnection(resource, conn)
}
