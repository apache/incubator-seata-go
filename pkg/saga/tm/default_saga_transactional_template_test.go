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
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/metrics"
	"seata.apache.org/seata-go/v2/pkg/metrics/registry/compact"
	"seata.apache.org/seata-go/v2/pkg/protocol/message"
	coreseata "seata.apache.org/seata-go/v2/pkg/tm"
	"seata.apache.org/seata-go/v2/pkg/tm/transaction/getty"
	"seata.apache.org/seata-go/v2/pkg/tm/transaction/grpc"
)

type sagaMetricsGlobalTransactionManager struct{}

var (
	sagaMetricsTestRegistry = compact.NewRegistry()
	sagaMetricsTestInstall  sync.Once
	sagaMetricsTestSequence atomic.Uint64
)

func (sagaMetricsGlobalTransactionManager) Begin(ctx context.Context, _ time.Duration) error {
	coreseata.SetXID(ctx, "saga-xid")
	return nil
}

func (sagaMetricsGlobalTransactionManager) Commit(context.Context, *coreseata.GlobalTransaction) error {
	return nil
}

func (sagaMetricsGlobalTransactionManager) Rollback(context.Context, *coreseata.GlobalTransaction) error {
	return nil
}

func (sagaMetricsGlobalTransactionManager) GlobalReport(context.Context, *coreseata.GlobalTransaction) (interface{}, error) {
	return nil, nil
}

func TestDefaultSagaTransactionalTemplateMetricsLifecycle(t *testing.T) {
	sagaMetricsTestInstall.Do(func() {
		coreseata.InitTmWithMetrics(
			coreseata.GetTmConfig(),
			sagaMetricsGlobalTransactionManager{},
			sagaMetricsTestRegistry,
			"app",
			"group",
		)
	})
	template := &DefaultSagaTransactionalTemplate{}
	ctx := coreseata.InitSeataContext(context.Background())
	txName := fmt.Sprintf("sagaOrder-%d", sagaMetricsTestSequence.Add(1))

	tx, err := template.BeginTransaction(ctx, time.Second, txName)
	require.NoError(t, err)
	require.Equal(t, "saga-xid", tx.Xid)
	require.Equal(t, coreseata.Launcher, tx.TxRole)
	require.Equal(t, message.GlobalStatusBegin, tx.TxStatus)
	require.Equal(t, float64(1), transactionMeasurementValue(t, sagaMetricsTestRegistry, txName, "gauge", "active", ""))

	tx.TxStatus = message.GlobalStatusCommitted
	require.NoError(t, template.ReportTransaction(ctx, tx))
	require.Equal(t, float64(0), transactionMeasurementValue(t, sagaMetricsTestRegistry, txName, "gauge", "active", ""))
	require.Equal(t, float64(1), transactionMeasurementValue(t, sagaMetricsTestRegistry, txName, "counter", "committed", metrics.OperationValueCommit))
	require.Equal(t, float64(1), transactionMeasurementValue(t, sagaMetricsTestRegistry, txName, "timer", "committed", metrics.OperationValueCommit, metrics.StatisticValueCount))
}

func TestSagaReportErrorPreservesOutcome(t *testing.T) {
	for transport, delegate := range map[string]coreseata.GlobalTransactionManager{
		"getty": &getty.GettyGlobalTransactionManager{},
		"grpc":  &grpc.GrpcGlobalTransactionManager{},
	} {
		t.Run(transport, func(t *testing.T) {
			registry := compact.NewRegistry()
			manager := coreseata.NewMetricsGlobalTransactionManager(delegate, registry)
			ctx := coreseata.InitSeataContext(context.Background())
			tx := coreseata.GetTx(ctx)
			tx.TxName = "order"
			for _, tc := range []struct {
				status             message.GlobalStatus
				operation, outcome string
			}{
				{message.GlobalStatusCommitted, "commit", "committed"},
				{message.GlobalStatusRollbacked, "rollback", "rollbacked"},
			} {
				tx.TxStatus = tc.status
				_, err := manager.GlobalReport(ctx, tx)
				require.EqualError(t, err, "GlobalReport not implemented for "+transport)
				require.Equal(t, 1.0, transactionMeasurementValue(t, registry, tx.TxName, "counter", tc.outcome, tc.operation))
				require.Equal(t, 1.0, transactionMeasurementValue(t, registry, tx.TxName, "timer", "failed", tc.operation, metrics.StatisticValueCount))
			}
		})
	}
}

func transactionMeasurementValue(t *testing.T, registry *compact.Registry, name, meter, status, operation string, statistics ...string) float64 {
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
		if measurement.Id.Name != metrics.MeterNameTransaction || !hasTransactionTags(measurement.Id, wanted) {
			continue
		}
		return measurement.Value
	}
	require.FailNow(t, "transaction measurement not found")
	return 0
}

func hasTransactionTags(id metrics.Id, wanted map[string]string) bool {
	for key, value := range wanted {
		found := false
		for _, tag := range id.Tags {
			if tag.Key == key && tag.Value == value {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
