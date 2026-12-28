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

package tm

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/metrics"
	"seata.apache.org/seata-go/v2/pkg/metrics/registry/compact"
	"seata.apache.org/seata-go/v2/pkg/protocol/message"
)

type metricsManagerStub struct {
	begin    func(context.Context, time.Duration) error
	commit   func(context.Context, *GlobalTransaction) error
	rollback func(context.Context, *GlobalTransaction) error
	report   func(context.Context, *GlobalTransaction) (interface{}, error)
}

func (stub *metricsManagerStub) Begin(ctx context.Context, timeout time.Duration) error {
	if stub.begin != nil {
		return stub.begin(ctx, timeout)
	}
	return nil
}

func (stub *metricsManagerStub) Commit(ctx context.Context, gtr *GlobalTransaction) error {
	if stub.commit != nil {
		return stub.commit(ctx, gtr)
	}
	return nil
}

func (stub *metricsManagerStub) Rollback(ctx context.Context, gtr *GlobalTransaction) error {
	if stub.rollback != nil {
		return stub.rollback(ctx, gtr)
	}
	return nil
}

func (stub *metricsManagerStub) GlobalReport(ctx context.Context, gtr *GlobalTransaction) (interface{}, error) {
	if stub.report != nil {
		return stub.report(ctx, gtr)
	}
	return nil, nil
}

func TestMetricsGlobalTransactionManagerBeginCommitAndRollback(t *testing.T) {
	registry := compact.NewRegistry()
	beginCount := 0
	delegate := &metricsManagerStub{
		begin: func(ctx context.Context, _ time.Duration) error {
			beginCount++
			SetXID(ctx, fmt.Sprintf("xid-%d", beginCount))
			return nil
		},
		commit: func(_ context.Context, gtr *GlobalTransaction) error {
			gtr.TxStatus = message.GlobalStatusCommitted
			return nil
		},
		rollback: func(_ context.Context, gtr *GlobalTransaction) error {
			gtr.TxStatus = message.GlobalStatusRollbacked
			return nil
		},
	}
	manager := newMetricsGlobalTransactionManager(delegate, registry, "order-service", "default_tx_group")
	ctx := launcherContext("createOrder")

	require.NoError(t, manager.Begin(ctx, time.Second))
	require.Equal(t, float64(1), measurementValue(t, registry, "gauge", "active", ""))
	require.Equal(t, float64(1), measurementValue(t, registry, "timer", "active", metrics.OperationValueBegin, metrics.StatisticValueCount))

	gtr := GetTx(ctx)
	gtr.TxRole = Launcher
	require.NoError(t, manager.Commit(ctx, gtr))
	require.Equal(t, float64(0), measurementValue(t, registry, "gauge", "active", ""))
	require.Equal(t, float64(1), measurementValue(t, registry, "counter", "committed", metrics.OperationValueCommit))
	require.Equal(t, float64(1), measurementValue(t, registry, "timer", "committed", metrics.OperationValueCommit, metrics.StatisticValueCount))

	rollbackCtx := launcherContext("createOrder")
	require.NoError(t, manager.Begin(rollbackCtx, time.Second))
	rollbackGTR := GetTx(rollbackCtx)
	rollbackGTR.TxRole = Launcher
	require.NoError(t, manager.Rollback(rollbackCtx, rollbackGTR))
	require.Equal(t, float64(1), measurementValue(t, registry, "counter", "rollbacked", metrics.OperationValueRollback))
	require.Equal(t, float64(1), measurementValue(t, registry, "timer", "rollbacked", metrics.OperationValueRollback, metrics.StatisticValueCount))
	require.Equal(t, float64(0), measurementValue(t, registry, "gauge", "active", ""))

	for _, measurement := range registry.Measure() {
		require.Equal(t, metrics.MeterNameTransaction, measurement.Id.Name)
		require.Equal(t, "order-service", tagValueForTest(measurement.Id, metrics.TagKeyApplicationID))
		require.Equal(t, "default_tx_group", tagValueForTest(measurement.Id, metrics.TagKeyGroup))
		require.Equal(t, metrics.RoleValueTM, tagValueForTest(measurement.Id, metrics.TagKeyRole))
		require.Equal(t, "createOrder", tagValueForTest(measurement.Id, metrics.TagKeyName))
		for _, tag := range measurement.Id.Tags {
			require.NotEqual(t, "xid", tag.Key)
		}
	}
}

func TestMetricsGlobalTransactionManagerFailuresAndPanics(t *testing.T) {
	t.Run("begin error", func(t *testing.T) {
		registry := compact.NewRegistry()
		manager := newMetricsGlobalTransactionManager(&metricsManagerStub{
			begin: func(context.Context, time.Duration) error { return errors.New("begin failed") },
		}, registry, "app", "group")
		ctx := launcherContext("failedBegin")

		err := manager.Begin(ctx, time.Second)
		require.EqualError(t, err, "begin failed")
		require.Equal(t, float64(1), measurementValueForName(t, registry, "failedBegin", "counter", "failed", metrics.OperationValueBegin))
		require.Equal(t, float64(1), measurementValueForName(t, registry, "failedBegin", "timer", "failed", metrics.OperationValueBegin, metrics.StatisticValueCount))
	})

	t.Run("begin panic is rethrown", func(t *testing.T) {
		registry := compact.NewRegistry()
		manager := newMetricsGlobalTransactionManager(&metricsManagerStub{
			begin: func(context.Context, time.Duration) error { panic("begin panic") },
		}, registry, "app", "group")
		ctx := launcherContext("panicBegin")

		require.PanicsWithValue(t, "begin panic", func() {
			_ = manager.Begin(ctx, time.Second)
		})
		require.Equal(t, float64(1), measurementValueForName(t, registry, "panicBegin", "counter", "failed", metrics.OperationValueBegin))
		require.Equal(t, float64(1), measurementValueForName(t, registry, "panicBegin", "timer", "failed", metrics.OperationValueBegin, metrics.StatisticValueCount))
	})

	t.Run("commit error", func(t *testing.T) {
		registry := compact.NewRegistry()
		manager := newMetricsGlobalTransactionManager(&metricsManagerStub{
			commit: func(_ context.Context, gtr *GlobalTransaction) error {
				gtr.TxStatus = message.GlobalStatusCommitFailed
				return errors.New("commit failed")
			},
		}, registry, "app", "group")
		gtr := &GlobalTransaction{Xid: "commit-error", TxName: "failedCommit", TxRole: Launcher, TxStatus: message.GlobalStatusBegin}

		err := manager.Commit(context.Background(), gtr)
		require.EqualError(t, err, "commit failed")
		require.Equal(t, float64(1), measurementValueForName(t, registry, "failedCommit", "counter", "failed", metrics.OperationValueCommit))
		require.Equal(t, float64(1), measurementValueForName(t, registry, "failedCommit", "timer", "failed", metrics.OperationValueCommit, metrics.StatisticValueCount))
	})

	t.Run("commit panic is rethrown", func(t *testing.T) {
		registry := compact.NewRegistry()
		manager := newMetricsGlobalTransactionManager(&metricsManagerStub{
			commit: func(_ context.Context, _ *GlobalTransaction) error { panic("commit panic") },
		}, registry, "app", "group")
		gtr := &GlobalTransaction{Xid: "commit-panic", TxName: "panicCommit", TxRole: Launcher, TxStatus: message.GlobalStatusBegin}

		require.PanicsWithValue(t, "commit panic", func() {
			_ = manager.Commit(context.Background(), gtr)
		})
		require.Equal(t, float64(1), measurementValueForName(t, registry, "panicCommit", "counter", "failed", metrics.OperationValueCommit))
		require.Equal(t, float64(1), measurementValueForName(t, registry, "panicCommit", "timer", "failed", metrics.OperationValueCommit, metrics.StatisticValueCount))
	})

	t.Run("rollback panic is rethrown", func(t *testing.T) {
		registry := compact.NewRegistry()
		manager := newMetricsGlobalTransactionManager(&metricsManagerStub{
			rollback: func(_ context.Context, gtr *GlobalTransaction) error {
				gtr.TxStatus = message.GlobalStatusRollbackFailed
				panic("rollback panic")
			},
		}, registry, "app", "group")
		gtr := &GlobalTransaction{Xid: "rollback-panic", TxName: "panicRollback", TxRole: Launcher, TxStatus: message.GlobalStatusBegin}

		require.PanicsWithValue(t, "rollback panic", func() {
			_ = manager.Rollback(context.Background(), gtr)
		})
		require.Equal(t, float64(1), measurementValueForName(t, registry, "panicRollback", "counter", "failed", metrics.OperationValueRollback))
		require.Equal(t, float64(1), measurementValueForName(t, registry, "panicRollback", "timer", "failed", metrics.OperationValueRollback, metrics.StatisticValueCount))
	})
}

func TestMetricsGlobalTransactionManagerCommitTimeoutNestedRollback(t *testing.T) {
	registry := compact.NewRegistry()
	var manager GlobalTransactionManager
	delegate := &metricsManagerStub{}
	delegate.begin = func(ctx context.Context, _ time.Duration) error {
		SetXID(ctx, "timeout-xid")
		return nil
	}
	delegate.commit = func(ctx context.Context, gtr *GlobalTransaction) error {
		return manager.Rollback(ctx, gtr)
	}
	delegate.rollback = func(_ context.Context, gtr *GlobalTransaction) error {
		gtr.TxStatus = message.GlobalStatusTimeoutRollbacked
		return nil
	}
	manager = newMetricsGlobalTransactionManager(delegate, registry, "app", "group")
	ctx := launcherContext("timeoutCommit")
	require.NoError(t, manager.Begin(ctx, time.Second))
	gtr := GetTx(ctx)
	gtr.TxRole = Launcher

	require.NoError(t, manager.Commit(ctx, gtr))
	for _, sample := range registry.Measure() {
		require.NotEqual(t, metrics.StatusValueCommitted, tagValueForTest(sample.Id, metrics.TagKeyStatus))
	}
	require.Equal(t, float64(1), measurementValueForName(t, registry, "timeoutCommit", "counter", "rollbacked", metrics.OperationValueRollback))
	require.Equal(t, float64(1), measurementValueForName(t, registry, "timeoutCommit", "timer", "rollbacked", metrics.OperationValueRollback, metrics.StatisticValueCount))
	require.Equal(t, float64(1), measurementValueForName(t, registry, "timeoutCommit", "timer", "rollbacked", metrics.OperationValueCommit, metrics.StatisticValueCount))
	require.Equal(t, float64(0), measurementValueForName(t, registry, "timeoutCommit", "gauge", "active", ""))
}

func TestMetricsGlobalTransactionManagerCommitTimeoutWithoutNestedWrapper(t *testing.T) {
	registry := compact.NewRegistry()
	manager := newMetricsGlobalTransactionManager(&metricsManagerStub{
		commit: func(_ context.Context, gtr *GlobalTransaction) error {
			gtr.TxStatus = message.GlobalStatusTimeoutRollbacked
			return nil
		},
	}, registry, "app", "group")
	gtr := &GlobalTransaction{Xid: "timeout-xid", TxName: "timeoutCommit", TxRole: Launcher, TxStatus: message.GlobalStatusBegin}

	require.NoError(t, manager.Commit(context.Background(), gtr))
	require.Equal(t, float64(1), measurementValueForName(t, registry, "timeoutCommit", "counter", "rollbacked", metrics.OperationValueRollback))
}

func TestMetricsGlobalTransactionManagerDuplicateTerminalDoesNotDecrementTwice(t *testing.T) {
	registry := compact.NewRegistry()
	delegate := &metricsManagerStub{
		begin: func(ctx context.Context, _ time.Duration) error {
			SetXID(ctx, "duplicate-xid")
			return nil
		},
		commit: func(_ context.Context, gtr *GlobalTransaction) error {
			gtr.TxStatus = message.GlobalStatusCommitted
			return nil
		},
	}
	manager := newMetricsGlobalTransactionManager(delegate, registry, "app", "group")
	ctx := launcherContext("duplicateTerminal")
	require.NoError(t, manager.Begin(ctx, time.Second))
	gtr := GetTx(ctx)
	gtr.TxRole = Launcher
	require.NoError(t, manager.Commit(ctx, gtr))
	require.NoError(t, manager.Commit(ctx, gtr))

	require.Equal(t, float64(0), measurementValueForName(t, registry, "duplicateTerminal", "gauge", "active", ""))
	require.Equal(t, float64(2), measurementValueForName(t, registry, "duplicateTerminal", "counter", "committed", metrics.OperationValueCommit))
}

func TestMetricsGlobalTransactionManagerParticipantAndNoopRegistry(t *testing.T) {
	registry := compact.NewRegistry()
	delegate := &metricsManagerStub{}
	manager := newMetricsGlobalTransactionManager(delegate, registry, "app", "group")
	ctx := launcherContext("participant")
	SetTxRole(ctx, Participant)
	gtr := &GlobalTransaction{TxName: "participant", TxRole: Participant}

	require.NoError(t, manager.Begin(ctx, time.Second))
	require.NoError(t, manager.Commit(ctx, gtr))
	require.NoError(t, manager.Rollback(ctx, gtr))
	require.Empty(t, registry.Measure())
	require.Empty(t, metrics.NoopRegistry.Measure())

	noOpManager := newMetricsGlobalTransactionManager(delegate, nil, "app", "group")
	launcherCtx := launcherContext("noMetrics")
	require.NoError(t, noOpManager.Begin(launcherCtx, time.Second))
	noOpTx := GetTx(launcherCtx)
	noOpTx.TxRole = Launcher
	noOpTx.TxStatus = message.GlobalStatusCommitted
	require.NoError(t, noOpManager.Commit(launcherCtx, noOpTx))
	require.Empty(t, metrics.NoopRegistry.Measure())
}

func TestMetricsGlobalTransactionManagerWrappingIsIdempotent(t *testing.T) {
	registry := compact.NewRegistry()
	delegate := &metricsManagerStub{}
	wrapped := NewMetricsGlobalTransactionManager(delegate, registry)
	require.Same(t, wrapped, NewMetricsGlobalTransactionManager(wrapped, registry))

	var typedNil *metricsManagerStub
	require.Nil(t, NewMetricsGlobalTransactionManager(typedNil, registry))
	require.Nil(t, NewMetricsGlobalTransactionManager(nil, registry))
}

func TestMetricsGlobalTransactionManagerConcurrentDuplicateTerminalCalls(t *testing.T) {
	registry := compact.NewRegistry()
	manager := newMetricsGlobalTransactionManager(&metricsManagerStub{}, registry, "app", "group")
	ctx := launcherContext("concurrentTerminal")
	SetXID(ctx, "concurrent-xid")
	require.NoError(t, manager.Begin(ctx, time.Second))
	gtr := GetTx(ctx)
	gtr.TxStatus = message.GlobalStatusCommitted

	const calls = 32
	done := make(chan struct{}, calls)
	for i := 0; i < calls; i++ {
		go func() {
			_ = manager.Commit(ctx, gtr)
			done <- struct{}{}
		}()
	}
	for i := 0; i < calls; i++ {
		<-done
	}

	require.Equal(t, float64(0), measurementValueForName(t, registry, "concurrentTerminal", "gauge", "active", ""))
	require.Equal(t, float64(calls), measurementValueForName(t, registry, "concurrentTerminal", "counter", "committed", metrics.OperationValueCommit))
}

func TestMetricsGlobalTransactionManagerGlobalReport(t *testing.T) {
	t.Run("committed", func(t *testing.T) {
		registry := compact.NewRegistry()
		delegate := &metricsManagerStub{
			report: func(_ context.Context, _ *GlobalTransaction) (interface{}, error) {
				return "reported", nil
			},
		}
		manager := newMetricsGlobalTransactionManager(delegate, registry, "app", "group")
		ctx := launcherContext("sagaCommit")
		require.NoError(t, manager.Begin(ctx, time.Second))

		tx := GetTx(ctx)
		tx.TxStatus = message.GlobalStatusCommitted
		value, err := manager.GlobalReport(ctx, tx)
		require.NoError(t, err)
		require.Equal(t, "reported", value)
		require.Equal(t, float64(0), measurementValueForName(t, registry, "sagaCommit", "gauge", "active", ""))
		require.Equal(t, float64(1), measurementValueForName(t, registry, "sagaCommit", "counter", "committed", metrics.OperationValueCommit))
		require.Equal(t, float64(1), measurementValueForName(t, registry, "sagaCommit", "timer", "committed", metrics.OperationValueCommit, metrics.StatisticValueCount))
	})

	t.Run("rollbacked", func(t *testing.T) {
		registry := compact.NewRegistry()
		manager := newMetricsGlobalTransactionManager(&metricsManagerStub{}, registry, "app", "group")
		ctx := launcherContext("sagaRollback")
		require.NoError(t, manager.Begin(ctx, time.Second))

		tx := GetTx(ctx)
		tx.TxStatus = message.GlobalStatusRollbacked
		_, err := manager.GlobalReport(ctx, tx)
		require.NoError(t, err)
		require.Equal(t, float64(0), measurementValueForName(t, registry, "sagaRollback", "gauge", "active", ""))
		require.Equal(t, float64(1), measurementValueForName(t, registry, "sagaRollback", "counter", "rollbacked", metrics.OperationValueRollback))
		require.Equal(t, float64(1), measurementValueForName(t, registry, "sagaRollback", "timer", "rollbacked", metrics.OperationValueRollback, metrics.StatisticValueCount))
	})

	t.Run("failure", func(t *testing.T) {
		registry := compact.NewRegistry()
		want := errors.New("report error")
		delegate := &metricsManagerStub{
			report: func(_ context.Context, _ *GlobalTransaction) (interface{}, error) {
				return nil, want
			},
		}
		manager := newMetricsGlobalTransactionManager(delegate, registry, "app", "group")
		ctx := launcherContext("sagaFailure")
		require.NoError(t, manager.Begin(ctx, time.Second))

		tx := GetTx(ctx)
		tx.TxStatus = message.GlobalStatusRollbacked
		_, err := manager.GlobalReport(ctx, tx)
		require.Same(t, want, err)
		require.Equal(t, float64(0), measurementValueForName(t, registry, "sagaFailure", "gauge", "active", ""))
		require.Equal(t, float64(1), measurementValueForName(t, registry, "sagaFailure", "counter", "rollbacked", metrics.OperationValueRollback))
		require.Equal(t, float64(1), measurementValueForName(t, registry, "sagaFailure", "timer", "failed", metrics.OperationValueRollback, metrics.StatisticValueCount))
	})
}

func TestMetricsGlobalTransactionManagerRetryingStatusReleasesActiveGauge(t *testing.T) {
	for _, test := range []struct {
		name      string
		operation string
		status    message.GlobalStatus
		run       func(GlobalTransactionManager, context.Context, *GlobalTransaction) error
	}{
		{
			name:      "commit retrying",
			operation: metrics.OperationValueCommit,
			status:    message.GlobalStatusCommitRetrying,
			run: func(manager GlobalTransactionManager, ctx context.Context, tx *GlobalTransaction) error {
				return manager.Commit(ctx, tx)
			},
		},
		{
			name:      "rollback retrying",
			operation: metrics.OperationValueRollback,
			status:    message.GlobalStatusRollbackRetrying,
			run: func(manager GlobalTransactionManager, ctx context.Context, tx *GlobalTransaction) error {
				return manager.Rollback(ctx, tx)
			},
		},
		{
			name:      "global report retrying",
			operation: metrics.OperationValueRollback,
			status:    message.GlobalStatusRollbackRetrying,
			run: func(manager GlobalTransactionManager, ctx context.Context, tx *GlobalTransaction) error {
				_, err := manager.GlobalReport(ctx, tx)
				return err
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := compact.NewRegistry()
			delegate := &metricsManagerStub{
				commit: func(_ context.Context, tx *GlobalTransaction) error {
					tx.TxStatus = test.status
					return nil
				},
				rollback: func(_ context.Context, tx *GlobalTransaction) error {
					tx.TxStatus = test.status
					return nil
				},
			}
			manager := newMetricsGlobalTransactionManager(delegate, registry, "app", "group")
			ctx := launcherContext("retrying")
			require.NoError(t, manager.Begin(ctx, time.Second))
			tx := GetTx(ctx)
			tx.TxStatus = test.status

			require.NoError(t, test.run(manager, ctx, tx))
			require.Equal(t, float64(0), measurementValueForName(t, registry, "retrying", "gauge", "active", ""))
			require.Equal(t, float64(1), measurementValueForName(t, registry, "retrying", "timer", "active", test.operation, metrics.StatisticValueCount))
		})
	}
}

func TestMetricsWithGlobalTxPropagation(t *testing.T) {
	resetGlobalTransactionManagerForTest(t)
	original := GetTmConfig()
	t.Cleanup(func() { InitTm(original) })
	registry := compact.NewRegistry()
	delegate := &metricsManagerStub{
		begin: func(ctx context.Context, _ time.Duration) error { SetXID(ctx, "launcher-xid"); return nil },
		rollback: func(_ context.Context, tx *GlobalTransaction) error {
			tx.TxStatus = message.GlobalStatusRollbacked
			return nil
		},
	}
	InitTmWithMetrics(original, delegate, registry, "app", "group")
	for _, propagation := range []Propagation{NotSupported, Supports, Required, Mandatory} {
		for _, xid := range []string{"", "outer"} {
			if xid == "" && (propagation == Required || propagation == Mandatory) {
				continue
			}
			ctx := InitSeataContext(context.Background())
			SetXID(ctx, xid)
			cfg := &GtxConfig{Name: "inner", Propagation: propagation}
			require.NoError(t, WithGlobalTx(ctx, cfg, func(inner context.Context) error {
				if xid != "" && propagation != NotSupported {
					require.Equal(t, Participant, *GetTxRole(inner))
				} else {
					require.False(t, IsGlobalTx(inner))
				}
				return nil
			}))
			require.Empty(t, registry.Measure())
		}
	}
	businessErr := errors.New("business panic")
	err := WithGlobalTx(context.Background(), &GtxConfig{Name: "createOrder", Propagation: Required}, func(ctx context.Context) error {
		require.Equal(t, float64(1), measurementValue(t, registry, "gauge", "active", ""))
		panic(businessErr)
	})
	require.Same(t, businessErr, err)
	require.Equal(t, float64(0), measurementValue(t, registry, "gauge", "active", ""))
	require.Equal(t, float64(1), measurementValue(t, registry, "counter", "rollbacked", "rollback"))
	require.Equal(t, float64(1), measurementValue(t, registry, "timer", "rollbacked", "rollback", "count"))
}

func TestMetricsActiveGaugeRetainsBeginName(t *testing.T) {
	registry := compact.NewRegistry()
	manager := NewMetricsGlobalTransactionManager(&metricsManagerStub{
		commit: func(_ context.Context, tx *GlobalTransaction) error {
			tx.TxStatus = message.GlobalStatusCommitted
			return nil
		},
	}, registry)
	ctx := launcherContext("createOrder")
	require.NoError(t, manager.Begin(ctx, time.Second))
	SetTxName(ctx, "renamed")
	require.NoError(t, manager.Commit(ctx, GetTx(ctx)))
	require.Equal(t, float64(0), measurementValue(t, registry, "gauge", "active", ""))
	for _, sample := range registry.Measure() {
		require.GreaterOrEqual(t, sample.Value, float64(0))
	}
}

func TestMetricsNonTerminalFailureReleasesActiveGaugeOnce(t *testing.T) {
	registry := compact.NewRegistry()
	failure := errors.New("RPC failed")
	delegate := &metricsManagerStub{rollback: func(context.Context, *GlobalTransaction) error { return failure }}
	manager := NewMetricsGlobalTransactionManager(delegate, registry)
	ctx := launcherContext("createOrder")
	require.NoError(t, manager.Begin(ctx, time.Second))
	require.Same(t, failure, manager.Rollback(ctx, GetTx(ctx)))
	require.Equal(t, float64(0), measurementValue(t, registry, "gauge", "active", ""))
	require.Equal(t, float64(1), measurementValue(t, registry, "counter", "failed", "rollback"))
	require.Equal(t, float64(1), measurementValue(t, registry, "timer", "failed", "rollback", "count"))
	delegate.rollback = func(_ context.Context, tx *GlobalTransaction) error {
		tx.TxStatus = message.GlobalStatusRollbackFailed
		return failure
	}
	require.Same(t, failure, manager.Rollback(ctx, GetTx(ctx)))
	require.Equal(t, float64(0), measurementValue(t, registry, "gauge", "active", ""))
	require.Equal(t, float64(2), measurementValue(t, registry, "counter", "failed", "rollback"))
}

func TestMetricsGlobalTransactionManagerPanicReleasesActiveGauge(t *testing.T) {
	registry := compact.NewRegistry()
	manager := NewMetricsGlobalTransactionManager(&metricsManagerStub{
		commit: func(context.Context, *GlobalTransaction) error { panic("commit panic") },
	}, registry)
	ctx := launcherContext("panicCommit")
	require.NoError(t, manager.Begin(ctx, time.Second))

	require.PanicsWithValue(t, "commit panic", func() {
		_ = manager.Commit(ctx, GetTx(ctx))
	})
	require.Equal(t, float64(0), measurementValueForName(t, registry, "panicCommit", "gauge", "active", ""))
	require.Equal(t, float64(1), measurementValueForName(t, registry, "panicCommit", "counter", "failed", metrics.OperationValueCommit))
}

type transientRegistry struct {
	metrics.Registry
	attempts int
}

func (r *transientRegistry) Timer(id metrics.Id) metrics.Timer {
	r.attempts++
	if r.attempts == 1 {
		panic("timer unavailable")
	}
	return r.Registry.Timer(id)
}

func TestMetricsRetriesRegistrationAfterPanic(t *testing.T) {
	registry := compact.NewRegistry()
	backend := &transientRegistry{Registry: registry}
	manager := NewMetricsGlobalTransactionManager(&metricsManagerStub{}, backend)
	for i := 0; i < 3; i++ {
		ctx := launcherContext("retry")
		require.NoError(t, manager.Begin(ctx, time.Second))
	}
	require.Equal(t, 2, backend.attempts)
	require.Equal(t, float64(2), measurementValueForName(t, registry, "retry", "timer", "active", metrics.OperationValueBegin, metrics.StatisticValueCount))
}

type failingMetricsRegistry struct{ metrics.Registry }

func (failingMetricsRegistry) Timer(metrics.Id) metrics.Timer { panic("timer unavailable") }

func TestMetricsBackendFailurePreservesDelegateResult(t *testing.T) {
	failure := errors.New("transaction failure")
	delegate := &metricsManagerStub{
		begin:  func(context.Context, time.Duration) error { return failure },
		commit: func(context.Context, *GlobalTransaction) error { panic(failure) },
	}
	manager := NewMetricsGlobalTransactionManager(delegate, failingMetricsRegistry{compact.NewRegistry()})
	ctx := launcherContext("orders")
	require.Same(t, failure, manager.Begin(ctx, time.Second))
	require.PanicsWithValue(t, failure, func() { _ = manager.Commit(ctx, GetTx(ctx)) })
	require.Same(t, delegate, NewMetricsGlobalTransactionManager(delegate, metrics.NoopRegistry))
	require.Same(t, delegate, NewMetricsGlobalTransactionManager(delegate, nil))
}

func BenchmarkMetricsBeginRollback(b *testing.B) {
	delegate := &metricsManagerStub{rollback: func(_ context.Context, tx *GlobalTransaction) error {
		tx.TxStatus = message.GlobalStatusRollbacked
		return nil
	}}
	manager := NewMetricsGlobalTransactionManager(delegate, compact.NewRegistry())
	ctx := launcherContext("orders")
	tx := GetTx(ctx)
	run := func() {
		tx.TxStatus = message.GlobalStatusBegin
		_ = manager.Begin(ctx, time.Second)
		_ = manager.Rollback(ctx, tx)
	}
	run()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		run()
	}
}

func launcherContext(name string) context.Context {
	ctx := InitSeataContext(context.Background())
	SetTxName(ctx, name)
	SetTxRole(ctx, Launcher)
	SetTxStatus(ctx, message.GlobalStatusBegin)
	return ctx
}

func measurementValue(t *testing.T, registry *compact.Registry, meter, status, operation string, statistics ...string) float64 {
	return measurementValueForName(t, registry, "createOrder", meter, status, operation, statistics...)
}

func measurementValueForName(t *testing.T, registry *compact.Registry, name, meter, status, operation string, statistics ...string) float64 {
	t.Helper()
	wanted := map[string]string{
		metrics.TagKeyName:   name,
		metrics.TagKeyMeter:  meter,
		metrics.TagKeyStatus: status,
	}
	if operation != "" {
		wanted[metrics.TagKeyOperation] = operation
	}
	if len(statistics) > 0 {
		wanted[metrics.TagKeyStatistic] = statistics[0]
	}
	for _, measurement := range registry.Measure() {
		if measurement.Id.Name != metrics.MeterNameTransaction || !hasTags(measurement.Id, wanted) {
			continue
		}
		return measurement.Value
	}
	require.FailNow(t, fmt.Sprintf("measurement not found for tags %v", wanted))
	return 0
}

func hasTags(id metrics.Id, wanted map[string]string) bool {
	for key, value := range wanted {
		if tagValueForTest(id, key) != value {
			return false
		}
	}
	return true
}

func tagValueForTest(id metrics.Id, key string) string {
	for _, tag := range id.Tags {
		if tag.Key == key {
			return tag.Value
		}
	}
	return ""
}
