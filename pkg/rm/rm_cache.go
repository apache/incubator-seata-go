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
	"errors"
	"fmt"
	"reflect"
	"sync"

	"seata.apache.org/seata-go/v2/pkg/metrics"
	"seata.apache.org/seata-go/v2/pkg/protocol/branch"
	"seata.apache.org/seata-go/v2/pkg/protocol/connection"
)

var (
	// singletone ResourceManagerCache
	rmCacheInstance *ResourceManagerCache
	onceRMFacade    = &sync.Once{}
)

func GetRmCacheInstance() *ResourceManagerCache {
	onceRMFacade.Do(func() {
		rmCacheInstance = &ResourceManagerCache{}
	})
	return rmCacheInstance
}

type ResourceManagerCache struct {
	// BranchType -> ResourceManagerCache
	resourceManagerMap sync.Map
	metricsMu          sync.RWMutex
	metricsRegistry    metrics.Registry
	metricsApplication string
	metricsGroup       string
}

func (d *ResourceManagerCache) RegisterResourceManager(resourceManager ResourceManager) {
	d.metricsMu.RLock()
	registry := d.metricsRegistry
	applicationID := d.metricsApplication
	group := d.metricsGroup
	d.metricsMu.RUnlock()
	if registry != nil {
		resourceManager = NewMetricsResourceManager(resourceManager, registry, applicationID, group)
	}
	d.resourceManagerMap.Store(resourceManager.GetBranchType(), resourceManager)
}

// ConfigureMetrics decorates resource managers as they are registered.
// It must be called before the resource managers are initialized.
func (d *ResourceManagerCache) ConfigureMetrics(registry metrics.Registry, applicationID, group string) {
	if registry == nil {
		registry = metrics.NoopRegistry
	}
	d.metricsMu.Lock()
	d.metricsRegistry = registry
	d.metricsApplication = applicationID
	d.metricsGroup = group
	d.metricsMu.Unlock()
}

func (d *ResourceManagerCache) UnregisterResourceManager(branchType branch.BranchType) {
	d.resourceManagerMap.Delete(branchType)
}

func (d *ResourceManagerCache) GetResourceManager(branchType branch.BranchType) ResourceManager {
	rm, ok := d.resourceManagerMap.Load(branchType)
	if !ok {
		panic(fmt.Sprintf("No ResourceManagerCache for BranchType: %v", branchType))
	}
	return rm.(ResourceManager)
}

type resourceManagerReplay interface {
	PrepareResourceReplay(func(Resource) error) func()
	ReregisterResource(Resource) error
}

// RegisterCachedResources re-registers all resources with their resource managers.
// It is used after a remoting session is recreated because TC loses the old
// resource-to-session association when the connection closes.
//
// When the active RMRemoting supports connection-aware registration, resources
// are registered through conn. Otherwise it falls back to each resource
// manager's default RegisterResource path.
func (d *ResourceManagerCache) RegisterCachedResources(conn connection.Connection) error {
	var registrationErrs []error

	rmRemoting, connectionAware := GetRMRemotingInstance().(ConnectionAwareRMRemoting)
	connectionAware = connectionAware && !isNilInterface(rmRemoting)

	d.resourceManagerMap.Range(func(_, value interface{}) bool {
		resourceManager, ok := value.(ResourceManager)
		if !ok || isNilInterface(resourceManager) {
			registrationErrs = append(registrationErrs, fmt.Errorf("invalid resource manager cache entry: %T", value))
			return true
		}

		replayer, replayAware := resourceManager.(resourceManagerReplay)
		register := resourceManager.RegisterResource
		if replayAware {
			register = replayer.ReregisterResource
		}
		if connectionAware {
			register = func(resource Resource) error {
				return rmRemoting.RegisterResourceOnConnection(resource, conn)
			}
		}
		if replayAware {
			defer replayer.PrepareResourceReplay(register)()
		}

		resources := resourceManager.GetCachedResources()
		if resources == nil {
			return true
		}
		resources.Range(func(_, resourceValue interface{}) bool {
			resource, ok := resourceValue.(Resource)
			if !ok || isNilInterface(resource) {
				registrationErrs = append(registrationErrs, fmt.Errorf("invalid cached resource: %T", resourceValue))
				return true
			}
			// TODO: Merge resource IDs into one RegisterRMRequest to avoid one RPC round-trip per resource.
			if err := register(resource); err != nil {
				registrationErrs = append(registrationErrs, err)
			}
			return true
		})
		return true
	})

	return errors.Join(registrationErrs...)
}

func isNilInterface(value interface{}) bool {
	if value == nil {
		return true
	}

	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Ptr, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}
