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
	"errors"
	"sync"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/metrics"
	"seata.apache.org/seata-go/v2/pkg/metrics/registry/compact"
	"seata.apache.org/seata-go/v2/pkg/protocol/branch"
	"seata.apache.org/seata-go/v2/pkg/protocol/connection"
)

type metricsTestRemoting struct {
	registerID  int64
	registerErr error
	reportErr   error
	lockQuery   bool
	lockErr     error
	resourceErr error
	resource    Resource
	register    BranchRegisterParam
	report      BranchReportParam
}

func (r *metricsTestRemoting) BranchRegister(param BranchRegisterParam) (int64, error) {
	r.register = param
	return r.registerID, r.registerErr
}

func (r *metricsTestRemoting) BranchReport(param BranchReportParam) error {
	r.report = param
	return r.reportErr
}

func (r *metricsTestRemoting) LockQuery(LockQueryParam) (bool, error) {
	return r.lockQuery, r.lockErr
}

func (r *metricsTestRemoting) RegisterResource(resource Resource) error {
	r.resource = resource
	return r.resourceErr
}

type metricsTestConnectionAwareRemoting struct {
	*metricsTestRemoting
	connection ResourceConnectionCall
}

type ResourceConnectionCall struct {
	resource Resource
	conn     connection.Connection
}

func (r *metricsTestConnectionAwareRemoting) RegisterResourceOnConnection(resource Resource, conn connection.Connection) error {
	r.connection = ResourceConnectionCall{resource: resource, conn: conn}
	return r.resourceErr
}

type metricsTestConnection struct{}

func (metricsTestConnection) RemoteAddr() string { return "127.0.0.1:9898" }
func (metricsTestConnection) IsClosed() bool     { return false }

type metricsTestResourceManager struct {
	branchType     branch.BranchType
	commitStatus   branch.BranchStatus
	commitErr      error
	rollbackStatus branch.BranchStatus
	rollbackErr    error
	registerID     int64
	registerErr    error
	reportErr      error
	lockResult     bool
	lockErr        error
	registerCalls  int
	reportCalls    int
	lockCalls      int
	resourceCalls  int
	resources      *sync.Map
	resourceErr    error
	unregisterErr  error
}

func (m *metricsTestResourceManager) BranchCommit(context.Context, BranchResource) (branch.BranchStatus, error) {
	return m.commitStatus, m.commitErr
}

func (m *metricsTestResourceManager) BranchRollback(context.Context, BranchResource) (branch.BranchStatus, error) {
	return m.rollbackStatus, m.rollbackErr
}

func (m *metricsTestResourceManager) BranchRegister(context.Context, BranchRegisterParam) (int64, error) {
	m.registerCalls++
	return m.registerID, m.registerErr
}

func (m *metricsTestResourceManager) BranchReport(context.Context, BranchReportParam) error {
	m.reportCalls++
	return m.reportErr
}

func (m *metricsTestResourceManager) LockQuery(context.Context, LockQueryParam) (bool, error) {
	m.lockCalls++
	return m.lockResult, m.lockErr
}

func (m *metricsTestResourceManager) RegisterResource(Resource) error {
	m.resourceCalls++
	return m.resourceErr
}

func (m *metricsTestResourceManager) UnregisterResource(Resource) error {
	return m.unregisterErr
}

func (m *metricsTestResourceManager) GetCachedResources() *sync.Map {
	return m.resources
}

func (m *metricsTestResourceManager) GetBranchType() branch.BranchType {
	return m.branchType
}

func TestMetricsBranchAttempts(t *testing.T) {
	original := GetRmConfig()
	t.Cleanup(func() { InitRm(original) })
	InitRm(RmConfig{ApplicationID: "order-service", TxServiceGroup: "default-group"})
	for _, test := range []struct {
		kind                  branch.BranchType
		label, resource, name string
	}{
		{branch.BranchTypeAT, "AT", "user:password@tcp(localhost:3306)/orders?token=secret", ""},
		{branch.BranchTypeTCC, "TCC", "reserveOrder", "reserveOrder"},
		{branch.BranchTypeSAGA, "SAGA", "booking", "booking"},
		{branch.BranchTypeXA, "XA", "oracle://user:password@host/orders", ""},
	} {
		t.Run(test.label, func(t *testing.T) {
			registry := compact.NewRegistry()
			delegate := &metricsTestRemoting{registerID: 42}
			remote := NewMetricsRMRemoting(delegate, registry)
			register := BranchRegisterParam{BranchType: test.kind, ResourceId: test.resource, Xid: "private-xid", LockKeys: "private-key", ApplicationData: "private-data"}
			id, err := remote.BranchRegister(register)
			require.NoError(t, err)
			require.Equal(t, int64(42), id)
			require.Equal(t, register, delegate.register)
			failure := errors.New("RPC failed")
			delegate.registerErr = failure
			_, err = remote.BranchRegister(register)
			require.Same(t, failure, err)

			report := BranchReportParam{BranchType: test.kind, Status: branch.BranchStatusPhaseoneDone, BranchId: 42, ApplicationData: "private-data"}
			require.NoError(t, remote.BranchReport(report))
			delegate.reportErr = failure
			require.Same(t, failure, remote.BranchReport(report))
			delegate.reportErr = nil
			report.Status = branch.BranchStatusPhaseoneFailed
			require.NoError(t, remote.BranchReport(report))

			cache := &ResourceManagerCache{}
			cache.ConfigureMetrics(registry, "order-service", "default-group")
			rm := &metricsTestResourceManager{branchType: test.kind, commitStatus: branch.BranchStatusPhasetwoCommitted, rollbackStatus: branch.BranchStatusPhasetwoRollbacked}
			cache.RegisterResourceManager(rm)
			manager := cache.GetResourceManager(test.kind)
			cache.RegisterResourceManager(manager)
			require.Same(t, manager, cache.GetResourceManager(test.kind))
			resource := BranchResource{BranchType: test.kind, ResourceId: test.resource, Xid: "private-xid", BranchId: 42, ApplicationData: []byte("private-data")}
			ctx := context.Background()
			status, err := manager.BranchCommit(ctx, resource)
			require.NoError(t, err)
			require.Equal(t, rm.commitStatus, status)
			status, err = manager.BranchRollback(ctx, resource)
			require.NoError(t, err)
			require.Equal(t, rm.rollbackStatus, status)
			rm.commitStatus = branch.BranchStatusPhasetwoCommitFailedUnretryable
			rm.rollbackStatus = branch.BranchStatusPhasetwoRollbackFailedRetryable
			status, err = manager.BranchCommit(ctx, resource)
			require.NoError(t, err)
			require.Equal(t, rm.commitStatus, status)
			status, err = manager.BranchRollback(ctx, resource)
			require.NoError(t, err)
			require.Equal(t, rm.rollbackStatus, status)
			rm.rollbackStatus, rm.rollbackErr = branch.BranchStatusPhasetwoRollbacked, failure
			_, err = manager.BranchRollback(ctx, resource)
			require.Same(t, failure, err)

			measurements := registry.Measure()
			for _, want := range []struct {
				op, name, status string
				count            float64
			}{
				{"register", test.name, "active", 1}, {"register", test.name, "failed", 1},
				{"report", "", "active", 1}, {"report", "", "failed", 2},
				{"branch_commit", test.name, "committed", 1}, {"branch_commit", test.name, "failed", 1},
				{"branch_rollback", test.name, "rollbacked", 1}, {"branch_rollback", test.name, "failed", 2},
			} {
				for _, meter := range []string{metrics.MeterValueCounter, metrics.MeterValueTimer} {
					requireMeasurement(t, measurements, test.label, want.op, want.name, want.status, meter, want.count)
				}
			}
			for _, sample := range measurements {
				for _, tag := range sample.Id.Tags {
					require.NotContains(t, []string{"xid", "branchId", "lockKeys", "applicationData", "sql"}, tag.Key)
					require.NotContains(t, tag.Value, "private-")
					require.NotContains(t, tag.Value, "password")
					require.NotEqual(t, "42", tag.Value)
				}
			}
		})
	}
}

func TestMetricsBranchReportStatuses(t *testing.T) {
	original := GetRmConfig()
	t.Cleanup(func() { InitRm(original) })
	InitRm(RmConfig{ApplicationID: "order-service", TxServiceGroup: "default-group"})

	for _, test := range []struct {
		name       string
		status     branch.BranchStatus
		wantStatus string
	}{
		{"unknown", branch.BranchStatusUnknown, metrics.StatusValueFailed},
		{"registered", branch.BranchStatusRegistered, metrics.StatusValueActive},
		{"phase one done", branch.BranchStatusPhaseoneDone, metrics.StatusValueActive},
		{"phase one failed", branch.BranchStatusPhaseoneFailed, metrics.StatusValueFailed},
		{"phase one timeout", branch.BranchStatusPhaseoneTimeout, metrics.StatusValueFailed},
		{"phase two committed", branch.BranchStatusPhasetwoCommitted, metrics.StatusValueActive},
		{"phase two commit failed retryable", branch.BranchStatusPhasetwoCommitFailedRetryable, metrics.StatusValueFailed},
		{"phase two commit failed unretryable", branch.BranchStatusPhasetwoCommitFailedUnretryable, metrics.StatusValueFailed},
		{"phase two rollbacked", branch.BranchStatusPhasetwoRollbacked, metrics.StatusValueActive},
		{"phase two rollback failed retryable", branch.BranchStatusPhasetwoRollbackFailedRetryable, metrics.StatusValueFailed},
		{"phase two rollback failed unretryable", branch.BranchStatusPhasetwoRollbackFailedUnretryable, metrics.StatusValueFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := compact.NewRegistry()
			remote := NewMetricsRMRemoting(&metricsTestRemoting{}, registry)
			require.NoError(t, remote.BranchReport(BranchReportParam{
				BranchType: branch.BranchTypeAT,
				Status:     test.status,
			}))

			measurements := registry.Measure()
			requireMeasurement(t, measurements, "AT", metrics.OperationValueReport, "", test.wantStatus, metrics.MeterValueCounter, 1)
			requireMeasurement(t, measurements, "AT", metrics.OperationValueReport, "", test.wantStatus, metrics.MeterValueTimer, 1)
		})
	}
}

func TestMetricsSQLResourceNames(t *testing.T) {
	for _, kind := range []branch.BranchType{branch.BranchTypeAT, branch.BranchTypeXA} {
		require.Empty(t, resourceName(kind, "host=db dbname=orders password=example/suffix"))
		require.Empty(t, resourceName(kind, "password=example/suffix"))
		require.Empty(t, resourceName(kind, "postgres://user:pass@localhost:5432/orders?sslmode=disable"))
		require.Empty(t, resourceName(kind, "orders"))
		require.Empty(t, resourceName(kind, "user:pass/fragment?more@tcp(localhost:3306)/orders"))
		require.Empty(t, resourceName(kind, "user:pass/fragment"))
	}
}

func TestMetricsRMRemotingDelegatesUninstrumentedMethods(t *testing.T) {
	delegate := &metricsTestRemoting{lockQuery: true, resourceErr: errors.New("resource failed")}
	remoting := NewMetricsRMRemoting(delegate, compact.NewRegistry())

	locked, err := remoting.LockQuery(LockQueryParam{ResourceId: "db"})
	require.NoError(t, err)
	require.True(t, locked)

	resource := &metricsResource{branchType: branch.BranchTypeAT, id: "db"}
	require.ErrorIs(t, remoting.RegisterResource(resource), delegate.resourceErr)
	require.Same(t, resource, delegate.resource)
	require.Empty(t, metrics.NoopRegistry.Measure())
}

func TestMetricsRMRemotingPreservesConnectionAwareRegistration(t *testing.T) {
	delegate := &metricsTestConnectionAwareRemoting{metricsTestRemoting: &metricsTestRemoting{}}
	remoting := NewMetricsRMRemoting(delegate, compact.NewRegistry())
	connectionAware, ok := remoting.(ConnectionAwareRMRemoting)
	require.True(t, ok)

	resource := &metricsResource{branchType: branch.BranchTypeAT, id: "db"}
	conn := metricsTestConnection{}
	require.NoError(t, connectionAware.RegisterResourceOnConnection(resource, conn))
	require.Same(t, resource, delegate.connection.resource)
	require.Equal(t, conn, delegate.connection.conn)
}

func TestMetricsRMRemotingWrappingIsIdempotent(t *testing.T) {
	registry := compact.NewRegistry()
	delegate := &metricsTestRemoting{}
	wrapped := NewMetricsRMRemoting(delegate, registry)
	require.Same(t, wrapped, NewMetricsRMRemoting(wrapped, registry))

	connectionAware := &metricsTestConnectionAwareRemoting{metricsTestRemoting: &metricsTestRemoting{}}
	wrappedConnectionAware := NewMetricsRMRemoting(connectionAware, registry)
	require.Same(t, wrappedConnectionAware, NewMetricsRMRemoting(wrappedConnectionAware, registry))

	var typedNil *metricsTestRemoting
	require.Nil(t, NewMetricsRMRemoting(typedNil, registry))
	require.Nil(t, NewMetricsRMRemoting(nil, registry))
}

func TestMetricsResourceManagerReplay(t *testing.T) {
	ctrl := gomock.NewController(t)
	resource := NewMockResource(ctrl)
	resources := &sync.Map{}
	resources.Store("db", resource)
	var prepared, registered, finished bool
	manager := &replayResourceManager{
		MockResourceManager: NewMockResourceManager(ctrl),
		prepare:             func(func(Resource) error) { prepared = true },
		reregister: func(actual Resource) error {
			require.True(t, prepared)
			require.Same(t, resource, actual)
			registered = true
			return nil
		},
		finish: func() { finished = true },
	}
	manager.EXPECT().GetCachedResources().Return(resources)
	manager.EXPECT().GetBranchType().Return(branch.BranchTypeAT)
	registry := compact.NewRegistry()
	useRMRemotingForTest(t, NewMetricsRMRemoting(&fakeRMRemoting{}, registry))
	cache := &ResourceManagerCache{}
	cache.ConfigureMetrics(registry, "app", "group")
	cache.RegisterResourceManager(manager)
	require.NoError(t, cache.RegisterCachedResources(testConnection{}))
	require.True(t, registered)
	require.True(t, finished)
	require.Empty(t, registry.Measure())
}

func TestMetricsRMDisabled(t *testing.T) {
	remote := &metricsTestRemoting{}
	manager := &metricsTestResourceManager{}
	for _, registry := range []metrics.Registry{nil, metrics.NoopRegistry} {
		require.Same(t, remote, NewMetricsRMRemoting(remote, registry))
		require.Same(t, manager, NewMetricsResourceManager(manager, registry, "app", "group"))
	}
}

func BenchmarkMetricsBranchRegister(b *testing.B) {
	remote := NewMetricsRMRemoting(&metricsTestRemoting{}, compact.NewRegistry())
	param := BranchRegisterParam{BranchType: branch.BranchTypeAT, ResourceId: "orders"}
	_, _ = remote.BranchRegister(param)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = remote.BranchRegister(param)
	}
}

func TestMetricsResourceManagerDelegatesOtherMethods(t *testing.T) {
	registry := compact.NewRegistry()
	resource := &metricsResource{branchType: branch.BranchTypeSAGA, id: "saga-resource"}
	resources := &sync.Map{}
	delegate := &metricsTestResourceManager{
		branchType: branch.BranchTypeSAGA,
		registerID: 42,
		lockResult: true,
		resources:  resources,
	}
	manager := NewMetricsResourceManager(delegate, registry, "app", "group")

	branchID, err := manager.BranchRegister(context.Background(), BranchRegisterParam{})
	require.NoError(t, err)
	require.Equal(t, int64(42), branchID)
	require.NoError(t, manager.BranchReport(context.Background(), BranchReportParam{}))
	locked, err := manager.LockQuery(context.Background(), LockQueryParam{})
	require.NoError(t, err)
	require.True(t, locked)
	require.NoError(t, manager.RegisterResource(resource))
	require.Same(t, resources, manager.GetCachedResources())
	require.Equal(t, branch.BranchTypeSAGA, manager.GetBranchType())
	require.NoError(t, manager.UnregisterResource(resource))

	require.Equal(t, 1, delegate.registerCalls)
	require.Equal(t, 1, delegate.reportCalls)
	require.Equal(t, 1, delegate.lockCalls)
	require.Equal(t, 1, delegate.resourceCalls)
	require.Empty(t, registry.Measure())
}

type metricsResource struct {
	branchType branch.BranchType
	id         string
}

func (r *metricsResource) GetResourceGroupId() string { return "group" }
func (r *metricsResource) GetResourceId() string      { return r.id }
func (r *metricsResource) GetBranchType() branch.BranchType {
	return r.branchType
}

func requireMeasurement(
	t *testing.T,
	measurements []metrics.Measurement,
	branchType, operation, name, status, meter string,
	want float64,
) {
	t.Helper()
	for _, measurement := range measurements {
		if measurement.Id.Name != metrics.MeterNameTransaction || measurement.Value != want {
			continue
		}
		tags := make(map[string]string, len(measurement.Id.Tags))
		for _, tag := range measurement.Id.Tags {
			tags[tag.Key] = tag.Value
		}
		if meter == metrics.MeterValueTimer && tags[metrics.TagKeyStatistic] != metrics.StatisticValueCount {
			continue
		}
		if tags[metrics.TagKeyBranchType] != branchType ||
			tags[metrics.TagKeyOperation] != operation ||
			tags[metrics.TagKeyName] != name ||
			tags[metrics.TagKeyStatus] != status ||
			tags[metrics.TagKeyMeter] != meter {
			continue
		}
		if name == "" {
			require.NotContains(t, tags, metrics.TagKeyName)
		}
		require.Equal(t, "order-service", tags[metrics.TagKeyApplicationID])
		require.Equal(t, "default-group", tags[metrics.TagKeyGroup])
		require.Equal(t, metrics.RoleValueRM, tags[metrics.TagKeyRole])
		return
	}
	require.Failf(t, "measurement not found", "branchType=%s operation=%s name=%s status=%s meter=%s value=%v", branchType, operation, name, status, meter, want)
}
