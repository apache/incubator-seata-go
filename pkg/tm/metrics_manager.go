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
	"reflect"
	"sync/atomic"
	"time"

	"seata.apache.org/seata-go/v2/pkg/internal/txmetrics"
	"seata.apache.org/seata-go/v2/pkg/metrics"
	"seata.apache.org/seata-go/v2/pkg/protocol/message"
	remoteconfig "seata.apache.org/seata-go/v2/pkg/remoting/config"
)

type metricsGlobalTransactionManager struct {
	GlobalTransactionManager
	meters *txmetrics.Cache
}

// NewMetricsGlobalTransactionManager records manager calls. Use stable transaction
// names because each distinct name creates its own time series.
func NewMetricsGlobalTransactionManager(delegate GlobalTransactionManager, registry metrics.Registry) GlobalTransactionManager {
	var app, group string
	if cfg := remoteconfig.GetSeataConfig(); cfg != nil {
		app, group = cfg.ApplicationID, cfg.TxServiceGroup
	}
	return newMetricsGlobalTransactionManager(delegate, registry, app, group)
}

func newMetricsGlobalTransactionManager(delegate GlobalTransactionManager, registry metrics.Registry, app, group string) GlobalTransactionManager {
	if registry == nil || registry == metrics.NoopRegistry || isNilInterface(delegate) {
		return delegate
	}
	if _, ok := delegate.(*metricsGlobalTransactionManager); ok {
		return delegate
	}
	return &metricsGlobalTransactionManager{delegate, txmetrics.New(registry, app, group, metrics.RoleValueTM)}
}

func (m *metricsGlobalTransactionManager) Begin(ctx context.Context, timeout time.Duration) error {
	tx := GetTx(ctx)
	if tx != nil && tx.TxRole == Participant {
		return m.GlobalTransactionManager.Begin(ctx, timeout)
	}
	labels := txmetrics.Labels{Name: GetTxName(ctx), Operation: metrics.OperationValueBegin, Status: metrics.StatusValueFailed}
	started := time.Now()
	defer func() {
		elapsed := time.Since(started)
		txmetrics.Observe(func() {
			m.meters.Timer(labels).Record(elapsed)
			if labels.Status == metrics.StatusValueFailed {
				m.meters.Counter(labels).Add(1)
			} else if tx != nil && tx.TxRole == Launcher {
				v := ctx.Value(seataContextVariable).(*ContextVariable)
				gauge := m.meters.Active(labels.Name)
				if v.activeGauge.CompareAndSwap(nil, gauge) {
					gauge.Add(1)
				}
			}
		})
	}()
	err := m.GlobalTransactionManager.Begin(ctx, timeout)
	if err == nil {
		labels.Status = metrics.StatusValueActive
	}
	return err
}

// Getty and gRPC can call the installed manager's Rollback inside Commit.
// Time both calls, but leave the outcome counter to the inner call.
type commitScopeKey struct{}
type commitScope struct {
	tx         *GlobalTransaction
	rolledBack atomic.Bool
}

func (m *metricsGlobalTransactionManager) Commit(ctx context.Context, tx *GlobalTransaction) error {
	if tx != nil && tx.TxRole == Participant {
		return m.GlobalTransactionManager.Commit(ctx, tx)
	}
	scope := &commitScope{tx: tx}
	ctx = context.WithValue(ctx, commitScopeKey{}, scope)
	success := false
	started := time.Now()
	defer func() {
		m.recordEnd(ctx, tx, metrics.OperationValueCommit, time.Since(started), success, scope.rolledBack.Load())
	}()
	err := m.GlobalTransactionManager.Commit(ctx, tx)
	success = err == nil
	return err
}

func (m *metricsGlobalTransactionManager) Rollback(ctx context.Context, tx *GlobalTransaction) error {
	if tx != nil && tx.TxRole == Participant {
		return m.GlobalTransactionManager.Rollback(ctx, tx)
	}
	if scope, ok := ctx.Value(commitScopeKey{}).(*commitScope); ok && scope.tx == tx {
		scope.rolledBack.Store(true)
	}
	success := false
	started := time.Now()
	defer func() { m.recordEnd(ctx, tx, metrics.OperationValueRollback, time.Since(started), success, false) }()
	err := m.GlobalTransactionManager.Rollback(ctx, tx)
	success = err == nil
	return err
}

func (m *metricsGlobalTransactionManager) GlobalReport(ctx context.Context, tx *GlobalTransaction) (interface{}, error) {
	started := time.Now()
	success := false
	defer func() {
		m.recordEnd(ctx, tx, metrics.OperationValueReport, time.Since(started), success, false)
	}()
	value, err := m.GlobalTransactionManager.GlobalReport(ctx, tx)
	success = err == nil
	return value, err
}

func (m *metricsGlobalTransactionManager) recordEnd(ctx context.Context, tx *GlobalTransaction, operation string, elapsed time.Duration, success, nestedRollback bool) {
	txmetrics.Observe(func() {
		name := GetTxName(ctx)
		status := message.GlobalStatusUnKnown
		if tx != nil {
			status = tx.TxStatus
			if tx.TxName != "" {
				name = tx.TxName
			}
		}
		ReleaseActiveGauge(ctx, tx)
		outcome := endOutcome(status)
		timerStatus := outcome
		if !success {
			timerStatus = metrics.StatusValueFailed
		}
		if operation == metrics.OperationValueReport {
			// Saga decides the outcome before contacting the TC. A report
			// error affects the RPC timer, not an established outcome.
			operation = reportOperation(tx)
			if outcome == metrics.StatusValueActive {
				outcome = timerStatus
			}
		} else {
			outcome = timerStatus
		}
		labels := txmetrics.Labels{Name: name, Operation: operation, Status: timerStatus}
		m.meters.Timer(labels).Record(elapsed)
		labels.Status = outcome
		if nestedRollback || outcome == metrics.StatusValueActive {
			return
		}
		if outcome == metrics.StatusValueRollbacked || status == message.GlobalStatusTimeoutRollbackFailed || status == message.GlobalStatusRollbackFailed {
			labels.Operation = metrics.OperationValueRollback
		}
		m.meters.Counter(labels).Add(1)
	})
}

// ReleaseActiveGauge ends local tracking even when a launcher exits without
// reporting to the TC. Nested and repeated exits release the gauge only once.
func ReleaseActiveGauge(ctx context.Context, tx *GlobalTransaction) {
	if tx == nil || tx != GetTx(ctx) {
		return
	}
	v := ctx.Value(seataContextVariable).(*ContextVariable)
	if gauge := v.activeGauge.Swap(nil); gauge != nil {
		txmetrics.Observe(func() { gauge.Sub(1) })
	}
}

func reportOperation(tx *GlobalTransaction) string {
	if tx == nil {
		return metrics.OperationValueCommit
	}
	switch tx.TxStatus {
	case message.GlobalStatusRollbacking,
		message.GlobalStatusRollbackRetrying,
		message.GlobalStatusTimeoutRollbacking,
		message.GlobalStatusTimeoutRollbackRetrying,
		message.GlobalStatusRollbacked,
		message.GlobalStatusRollbackFailed,
		message.GlobalStatusTimeoutRollbacked,
		message.GlobalStatusTimeoutRollbackFailed:
		return metrics.OperationValueRollback
	default:
		return metrics.OperationValueCommit
	}
}

// endOutcome maps terminal TC statuses to metric outcomes. Active retrying
// statuses keep the status "active" while the operation itself still exits.
func endOutcome(status message.GlobalStatus) string {
	switch status {
	case message.GlobalStatusCommitted, message.GlobalStatusAsyncCommitting:
		return metrics.StatusValueCommitted
	case message.GlobalStatusRollbacked, message.GlobalStatusTimeoutRollbacked:
		return metrics.StatusValueRollbacked
	case message.GlobalStatusCommitFailed, message.GlobalStatusRollbackFailed, message.GlobalStatusTimeoutRollbackFailed:
		return metrics.StatusValueFailed
	case message.GlobalStatusFinished:
		return metrics.StatusValueActive
	default:
		return metrics.StatusValueActive
	}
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
