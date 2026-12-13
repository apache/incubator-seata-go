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

package sql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"flag"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/undo"
	"seata.apache.org/seata-go/v2/pkg/protocol/branch"
	"seata.apache.org/seata-go/v2/pkg/rm"
)

func addCleanupTestResource(t *testing.T, manager *ATSourceManager, resourceID string, matcher sqlmock.QueryMatcher) sqlmock.Sqlmock {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(matcher))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	undoMgr, err := undo.GetUndoLogManager(types.DBTypeMySQL)
	require.NoError(t, err)
	manager.resourceCache.Store(resourceID, &DBResource{dbType: types.DBTypeMySQL, db: db, undoLogMgr: undoMgr})
	return mock
}

type cleanupArgumentFunc func(driver.Value) bool

func (f cleanupArgumentFunc) Match(value driver.Value) bool { return f(value) }

func TestAsyncWorker_Lifecycle(t *testing.T) {
	cfg := AsyncWorkerConfig{
		BufferLimit:            10,
		BufferCleanInterval:    time.Second,
		ReceiveChanSize:        10,
		CommitWorkerCount:      1,
		CommitWorkerBufferSize: 10,
	}

	ctx, cancel := context.WithCancel(context.Background())

	worker := NewAsyncWorker(ctx, prometheus.NewRegistry(), cfg, nil)
	cancel()
	select {
	case <-worker.done:
	case <-time.After(time.Second):
		t.Fatal("worker did not stop")
	}
}

func TestAsyncWorker_ReceiveQueueLength(t *testing.T) {
	registry := prometheus.NewRegistry()
	worker := newAsyncWorker(context.Background(), registry, AsyncWorkerConfig{
		BufferLimit:            2,
		BufferCleanInterval:    time.Hour,
		ReceiveChanSize:        1,
		CommitWorkerCount:      1,
		CommitWorkerBufferSize: 1,
	}, nil)
	defer worker.commitWorker.Close()
	defer worker.shutdown()

	const metricName = "async_worker_receive_channel_length"
	checkQueueLength := func(want int) {
		t.Helper()
		expected := fmt.Sprintf("# HELP %s the current length of the receive channel size\n# TYPE %s gauge\n%s %d\n",
			metricName, metricName, metricName, want)
		require.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(expected), metricName))
	}

	_, err := worker.BranchCommit(context.Background(), rm.BranchResource{Xid: "xid", BranchId: 1, ResourceId: "resource"})
	require.NoError(t, err)
	checkQueueLength(1)
	<-worker.commitQueue
	<-worker.queueSlots
	checkQueueLength(0)
}

func TestAsyncWorker_AdmissionMetricsOmitCredentials(t *testing.T) {
	const user = "example_metric_user"
	const password = "YOUR_PASSWORD_HERE"
	registry := prometheus.NewRegistry()
	worker := newAsyncWorker(context.Background(), registry, AsyncWorkerConfig{
		BufferLimit:     2,
		ReceiveChanSize: 3,
	}, nil)
	defer worker.commitWorker.Close()
	defer worker.shutdown()

	mysqlID := parseResourceID(user+":"+password+"@tcp(example.invalid:3306)/orders", types.DBTypeMySQL)
	postgresID := parseResourceID("postgres://"+user+":"+password+"@example.invalid:5432/orders", types.DBTypePostgreSQL)
	rawOptions := "host=example.invalid user=" + user + " password=" + password
	for id, resourceID := range []string{mysqlID, postgresID, rawOptions} {
		_, err := worker.BranchCommit(context.Background(), rm.BranchResource{Xid: "xid", BranchId: int64(id + 1), ResourceId: resourceID})
		require.NoError(t, err)
	}

	metrics, err := registry.Gather()
	require.NoError(t, err)
	for _, metric := range metrics {
		for _, sample := range metric.Metric {
			for _, label := range sample.Label {
				require.NotContains(t, label.GetValue(), user)
				require.NotContains(t, label.GetValue(), password)
			}
		}
	}
	const maxPending = "async_worker_max_pending_branches_per_resource"
	require.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(
		"# HELP "+maxPending+" the largest pending branch count across data sources\n"+
			"# TYPE "+maxPending+" gauge\n"+maxPending+" 1\n"), maxPending))
	require.Equal(t, float64(3), testutil.ToFloat64(worker.pendingBranchesGauge))
}

func TestAsyncWorker_TakeBatchReleasesDrainedQueue(t *testing.T) {
	worker := &AsyncWorker{batchLimit: 2}
	queue := make([]phaseTwoContext, 3, 1000)
	queue[0].Xid = "first"
	queue[2].Xid = "tail"
	batch, tail := worker.takeBatch(queue)
	require.Equal(t, "first", batch[0].Xid)
	require.Zero(t, queue[0])
	require.Len(t, tail, 1)
	batch, tail = worker.takeBatch(tail)
	require.Equal(t, "tail", batch[0].Xid)
	require.Nil(t, tail)
}

func TestAsyncWorker_DefaultAdmissionLimits(t *testing.T) {
	var cfg AsyncWorkerConfig
	cfg.RegisterFlagsWithPrefix("test", flag.NewFlagSet("test", flag.ContinueOnError))
	worker := newAsyncWorker(context.Background(), prometheus.NewRegistry(), cfg, nil)
	defer worker.commitWorker.Close()
	defer worker.shutdown()

	require.Equal(t, 100, worker.batchLimit)
	require.Equal(t, 10_000, worker.perResourceLimit)
	require.Equal(t, 40_000, worker.pendingLimit)
}

func TestAsyncWorker_RetryLeavesRoomForFreshCleanup(t *testing.T) {
	manager := &ATSourceManager{}
	retryStarted := make(chan string, 2)
	releaseRetries := make(chan struct{})
	defer close(releaseRetries)
	for _, resourceID := range []string{"slow-a", "slow-b"} {
		resourceID := resourceID
		mock := addCleanupTestResource(t, manager, resourceID, sqlmock.QueryMatcherRegexp)
		mock.ExpectPrepare("DELETE FROM undo_log").ExpectExec().WithArgs("xid", int64(1)).
			WillReturnError(errors.New("cleanup unavailable"))
		waitForRelease := cleanupArgumentFunc(func(value driver.Value) bool {
			retryStarted <- resourceID
			<-releaseRetries
			return value == "xid"
		})
		mock.ExpectPrepare("DELETE FROM undo_log").ExpectExec().WithArgs(waitForRelease, int64(1)).
			WillReturnError(errors.New("cleanup unavailable"))
	}
	healthy := addCleanupTestResource(t, manager, "healthy", sqlmock.QueryMatcherRegexp)
	healthy.ExpectPrepare("DELETE FROM undo_log").ExpectExec().WithArgs("xid", int64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	worker := NewAsyncWorker(ctx, prometheus.NewRegistry(), AsyncWorkerConfig{
		BufferLimit:            2,
		BufferCleanInterval:    50 * time.Millisecond,
		ReceiveChanSize:        2,
		CommitWorkerCount:      2,
		CommitWorkerBufferSize: 20,
	}, manager)
	commit := func(resourceID string) {
		t.Helper()
		_, err := worker.BranchCommit(ctx, rm.BranchResource{Xid: "xid", BranchId: 1, ResourceId: resourceID})
		require.NoError(t, err)
	}
	commit("slow-a")
	commit("slow-b")
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(worker.rePutBackToQueue) == 2
	}, time.Second, time.Millisecond)
	select {
	case <-retryStarted:
	case <-time.After(time.Second):
		t.Fatal("neither retry started")
	}
	commit("healthy")
	require.Eventually(t, func() bool {
		return healthy.ExpectationsWereMet() == nil
	}, time.Second, time.Millisecond, "fresh cleanup must run while retry is blocked")
	require.Empty(t, retryStarted)
}

func TestAsyncWorker_RetryDelayGrowsPerResource(t *testing.T) {
	first, second := &resourceCleanup{}, &resourceCleanup{}
	failed := []phaseTwoContext{{Xid: "xid", BranchID: 1}}
	first.deferRetry(failed, time.Second)
	second.deferRetry(failed, time.Second)
	first.deferRetry(failed, time.Second)
	require.Equal(t, 2*time.Second, first.retryDelay)
	require.Equal(t, time.Second, second.retryDelay)
}

func TestAsyncWorker_RetryDoesNotBlockNextTask(t *testing.T) {
	manager := &ATSourceManager{}
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstAttempt sync.Once
	failing := addCleanupTestResource(t, manager, "failing", sqlmock.QueryMatcherFunc(func(expected, actual string) error {
		firstAttempt.Do(func() {
			close(firstStarted)
			<-releaseFirst
		})
		return sqlmock.QueryMatcherRegexp.Match(expected, actual)
	}))
	healthy := addCleanupTestResource(t, manager, "healthy", sqlmock.QueryMatcherRegexp)
	for _, result := range []error{errors.New("lock wait timeout"), nil} {
		exec := failing.ExpectPrepare("DELETE FROM undo_log").ExpectExec().
			WithArgs("xid-fail", int64(1), "xid-fail", int64(2))
		if result != nil {
			exec.WillReturnError(result)
		} else {
			exec.WillReturnResult(sqlmock.NewResult(0, 2))
		}
	}
	healthy.ExpectPrepare("DELETE FROM undo_log").ExpectExec().
		WithArgs("xid-ok", int64(1), "xid-ok", int64(2)).
		WillReturnResult(sqlmock.NewResult(0, 2))
	healthy.ExpectPrepare("DELETE FROM undo_log").ExpectExec().
		WithArgs("xid-ok", int64(3)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer func() {
		select {
		case <-releaseFirst:
		default:
			close(releaseFirst)
		}
	}()
	worker := NewAsyncWorker(ctx, prometheus.NewRegistry(), AsyncWorkerConfig{
		BufferLimit:            3,
		BufferCleanInterval:    250 * time.Millisecond,
		ReceiveChanSize:        1,
		CommitWorkerCount:      1,
		CommitWorkerBufferSize: 1,
	}, manager)
	queue := func(resourceID, xid string, count int64) {
		t.Helper()
		for branchID := int64(1); branchID <= count; branchID++ {
			status, err := worker.BranchCommit(ctx, rm.BranchResource{Xid: xid, BranchId: branchID, ResourceId: resourceID})
			require.NoError(t, err)
			require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoCommitted), status)
		}
	}
	queue("failing", "xid-fail", 2)
	select {
	case <-firstStarted:
	case <-ctx.Done():
		t.Fatal("first cleanup never started")
	}
	// A batch and a partial batch must wait while the only worker is busy.
	queue("healthy", "xid-ok", 3)
	close(releaseFirst)

	require.Eventually(t, func() bool {
		return healthy.ExpectationsWereMet() == nil && failing.ExpectationsWereMet() == nil
	}, 3*time.Second, 10*time.Millisecond, "queued cleanup and failed batch retry must both complete")
	require.Equal(t, float64(2), testutil.ToFloat64(worker.rePutBackToQueue))
}

func TestAsyncWorker_UnavailableResourceDoesNotBlockHealthyResource(t *testing.T) {
	manager := &ATSourceManager{}
	healthy := addCleanupTestResource(t, manager, "healthy", sqlmock.QueryMatcherRegexp)
	healthy.ExpectPrepare("DELETE FROM undo_log").ExpectExec().
		WithArgs("xid-healthy", int64(1)).WillReturnResult(sqlmock.NewResult(0, 1))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	worker := NewAsyncWorker(ctx, prometheus.NewRegistry(), AsyncWorkerConfig{
		BufferLimit:            3,
		BufferCleanInterval:    50 * time.Millisecond,
		ReceiveChanSize:        1,
		CommitWorkerCount:      1,
		CommitWorkerBufferSize: 1,
	}, manager)
	manager.worker = worker
	unavailable := rm.BranchResource{Xid: "xid-unavailable", ResourceId: "unavailable"}
	unavailableBranches := worker.perResourceLimit
	for id := 1; id <= unavailableBranches; id++ {
		unavailable.BranchId = int64(id)
		status, err := manager.BranchCommit(ctx, unavailable)
		require.NoError(t, err)
		require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoCommitted), status)
	}
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(worker.rePutBackToQueue) >= float64(unavailableBranches)
	}, time.Second, 5*time.Millisecond)
	require.Equal(t, float64(worker.perResourceLimit), worker.maxPendingByResource())
	require.Equal(t, float64(unavailableBranches), testutil.ToFloat64(worker.pendingBranchesGauge))
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(worker.retryBacklog) > 0
	}, time.Second, 5*time.Millisecond, "failed cleanups must show up in the retry backlog")

	unavailable.BranchId++
	status, err := manager.BranchCommit(ctx, unavailable)
	require.ErrorContains(t, err, "async undo log cleanup capacity exhausted")
	require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoCommitFailedRetryable), status)
	require.Equal(t, float64(1), testutil.ToFloat64(worker.capacityRejectedTotal.WithLabelValues("resource")))
	require.Equal(t, float64(0), testutil.ToFloat64(worker.capacityRejectedTotal.WithLabelValues("global")))
	require.Equal(t, float64(0), testutil.ToFloat64(worker.doBranchCommitFailureTotal),
		"capacity rejections must not be counted as cleanup failures")

	for id := 1; id <= unavailableBranches; id++ {
		_, err := manager.BranchCommit(ctx, rm.BranchResource{
			Xid: "xid-second", BranchId: int64(id), ResourceId: "second-unavailable",
		})
		require.NoError(t, err)
	}
	status, err = manager.BranchCommit(ctx, rm.BranchResource{Xid: "xid-healthy", BranchId: 1, ResourceId: "healthy"})
	require.NoError(t, err)
	require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoCommitted), status)
	require.Eventually(t, func() bool {
		return healthy.ExpectationsWereMet() == nil
	}, time.Second, 5*time.Millisecond, "healthy cleanup did not start")
	require.Eventually(t, func() bool {
		worker.pendingMu.Lock()
		defer worker.pendingMu.Unlock()
		return worker.pendingBranches == 2*unavailableBranches &&
			len(worker.pendingByResource) == 2 && worker.pendingByResource["unavailable"] == unavailableBranches
	}, time.Second, 5*time.Millisecond, "successful cleanup must release its slot and preserve failed branches")
	require.Equal(t, float64(2*unavailableBranches), testutil.ToFloat64(worker.pendingBranchesGauge))
	// Fill the remaining capacity with distinct data sources and exercise the global rejection.
	for id := 1; id <= worker.pendingLimit-2*unavailableBranches; id++ {
		other := rm.BranchResource{Xid: "xid-other", BranchId: int64(id), ResourceId: fmt.Sprintf("unavailable-%d", id)}
		status, err := manager.BranchCommit(ctx, other)
		require.NoError(t, err)
		require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoCommitted), status)
	}
	status, err = manager.BranchCommit(ctx, rm.BranchResource{Xid: "xid-healthy", BranchId: 2, ResourceId: "healthy"})
	require.ErrorContains(t, err, "async undo log cleanup capacity exhausted")
	require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoCommitFailedRetryable), status)
	require.Equal(t, float64(1), testutil.ToFloat64(worker.capacityRejectedTotal.WithLabelValues("global")))
	require.Equal(t, float64(worker.pendingLimit), testutil.ToFloat64(worker.pendingBranchesGauge))
}

func TestAsyncWorker_CanceledEnqueueReleasesCapacity(t *testing.T) {
	// Keep the ingress queue full so only cancellation can complete the second commit.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	worker := newAsyncWorker(ctx, prometheus.NewRegistry(), AsyncWorkerConfig{}, nil)
	defer worker.commitWorker.Close()
	defer worker.shutdown()
	queued := rm.BranchResource{Xid: "queued-xid", BranchId: 1, ResourceId: "queued"}
	_, err := worker.BranchCommit(ctx, queued)
	require.NoError(t, err)

	request := rm.BranchResource{Xid: "canceled-xid", BranchId: 2, ResourceId: "canceled"}
	canceledCtx, cancelRequest := context.WithCancel(ctx)
	cancelRequest()
	status, err := worker.BranchCommit(canceledCtx, request)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoCommitFailedRetryable), status)
	require.Equal(t, float64(1), testutil.ToFloat64(worker.pendingBranchesGauge))
	require.Equal(t, map[string]int{"queued": 1}, worker.pendingByResource)
	require.Len(t, worker.commitQueue, 1)
	require.Equal(t, phaseTwoContext{Xid: queued.Xid, BranchID: queued.BranchId, ResourceID: queued.ResourceId}, <-worker.commitQueue)
	<-worker.queueSlots

	status, err = worker.BranchCommit(ctx, request)
	require.NoError(t, err, "cancellation must return the reserved slot for a later attempt")
	require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoCommitted), status)
}

func TestAsyncWorker_ReportsSchedulingFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	worker := NewAsyncWorker(ctx, prometheus.NewRegistry(), AsyncWorkerConfig{
		BufferLimit:            1,
		BufferCleanInterval:    time.Hour,
		ReceiveChanSize:        1,
		CommitWorkerCount:      1,
		CommitWorkerBufferSize: 1,
	}, &ATSourceManager{})
	require.Equal(t, 1, worker.batchLimit)
	require.NoError(t, worker.commitWorker.Close())

	status, err := worker.BranchCommit(ctx, rm.BranchResource{Xid: "xid", BranchId: 1, ResourceId: "resource"})
	require.NoError(t, err)
	require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoCommitted), status)
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(worker.doBranchCommitFailureTotal) == 1
	}, time.Second, 5*time.Millisecond, "one branch must reach scheduling and report the closed executor")
}

func TestAsyncWorker_ShutdownRejectsBlockedAndFutureCommits(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	worker := newAsyncWorker(ctx, prometheus.NewRegistry(), AsyncWorkerConfig{
		CommitWorkerCount:      -1,
		CommitWorkerBufferSize: -1,
		ReceiveChanSize:        -1,
		BufferCleanInterval:    -time.Second,
	}, &ATSourceManager{})
	require.Equal(t, 1, worker.conf.CommitWorkerCount)
	require.Zero(t, worker.conf.CommitWorkerBufferSize)
	require.Equal(t, time.Second, worker.conf.BufferCleanInterval)

	_, err := worker.BranchCommit(context.Background(), rm.BranchResource{Xid: "queued", BranchId: 1, ResourceId: "queued"})
	require.NoError(t, err)
	type commitResult struct {
		status branch.BranchStatus
		err    error
	}
	result := make(chan commitResult, 1)
	go func() {
		status, err := worker.BranchCommit(context.Background(), rm.BranchResource{Xid: "blocked", BranchId: 2, ResourceId: "blocked"})
		result <- commitResult{status: status, err: err}
	}()
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(worker.pendingBranchesGauge) == 2
	}, time.Second, time.Millisecond)

	cancel()
	go worker.run()
	select {
	case got := <-result:
		require.ErrorIs(t, got.err, context.Canceled)
		require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoCommitFailedRetryable), got.status)
	case <-time.After(time.Second):
		t.Fatal("admission still blocked after shutdown")
	}
	select {
	case <-worker.done:
	case <-time.After(time.Second):
		t.Fatal("worker did not stop")
	}

	status, err := worker.BranchCommit(context.Background(), rm.BranchResource{Xid: "later", BranchId: 3, ResourceId: "later"})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoCommitFailedRetryable), status)
	require.Zero(t, testutil.ToFloat64(worker.pendingBranchesGauge))
	require.Zero(t, testutil.ToFloat64(worker.doBranchCommitFailureTotal))
	require.Empty(t, worker.commitQueue)
}

func TestAsyncWorker_SlowResourceDoesNotBlockOtherResourceCommit(t *testing.T) {
	manager := &ATSourceManager{}
	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	var slowOnce sync.Once
	slow := addCleanupTestResource(t, manager, "slow", sqlmock.QueryMatcherFunc(func(expected, actual string) error {
		slowOnce.Do(func() {
			close(slowStarted)
			<-releaseSlow
		})
		return errors.New("slow resource unavailable")
	}))
	slow.ExpectPrepare("DELETE FROM undo_log")
	healthy := addCleanupTestResource(t, manager, "healthy", sqlmock.QueryMatcherRegexp)
	healthy.ExpectPrepare("DELETE FROM undo_log").ExpectExec().
		WithArgs("xid-healthy", int64(1)).WillReturnResult(sqlmock.NewResult(0, 1))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSlow) }) }
	defer release()
	worker := NewAsyncWorker(ctx, prometheus.NewRegistry(), AsyncWorkerConfig{
		BufferLimit:            3,
		BufferCleanInterval:    50 * time.Millisecond,
		ReceiveChanSize:        1,
		CommitWorkerCount:      1,
		CommitWorkerBufferSize: 1,
	}, manager)

	// Fill the slow resource's admission share while its first cleanup is running.
	slowBranches := int64(worker.perResourceLimit)
	for branchID := int64(1); branchID <= slowBranches; branchID++ {
		status, err := worker.BranchCommit(ctx, rm.BranchResource{Xid: "xid-slow", BranchId: branchID, ResourceId: "slow"})
		require.NoError(t, err)
		require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoCommitted), status)
		if branchID == int64(worker.batchLimit) {
			select {
			case <-slowStarted:
			case <-ctx.Done():
				t.Fatal("slow cleanup never started")
			}
		}
	}

	commitCtx, commitCancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer commitCancel()
	status, err := worker.BranchCommit(commitCtx, rm.BranchResource{Xid: "xid-healthy", BranchId: 1, ResourceId: "healthy"})
	require.NoError(t, err, "a slow resource must not block admission of another resource")
	require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoCommitted), status)

	release()
	require.Eventually(t, func() bool {
		return healthy.ExpectationsWereMet() == nil
	}, 3*time.Second, 10*time.Millisecond, "healthy cleanup must run once workers free up")
}

func TestAsyncWorker_EmptyResourceIDIsDropped(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	worker := NewAsyncWorker(ctx, prometheus.NewRegistry(), AsyncWorkerConfig{
		BufferLimit:            3,
		BufferCleanInterval:    time.Hour,
		ReceiveChanSize:        1,
		CommitWorkerCount:      1,
		CommitWorkerBufferSize: 1,
	}, &ATSourceManager{})

	// More than the entry queue holds, so a leaked slot or queued entry would block or exhaust capacity.
	for branchID := int64(1); branchID <= 3; branchID++ {
		status, err := worker.BranchCommit(ctx, rm.BranchResource{Xid: "xid-without-resource", BranchId: branchID})
		require.NoError(t, err)
		require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoCommitted), status)
	}

	require.Equal(t, float64(3), testutil.ToFloat64(worker.droppedNoResourceID))
	require.Equal(t, float64(0), testutil.ToFloat64(worker.rePutBackToQueue))
	require.Empty(t, worker.commitQueue)
	worker.pendingMu.Lock()
	defer worker.pendingMu.Unlock()
	require.Zero(t, worker.pendingBranches)
	require.Empty(t, worker.pendingByResource)
}

func TestAsyncWorker_BatchUndoLogCleanup(t *testing.T) {
	manager := &ATSourceManager{}
	primary := addCleanupTestResource(t, manager, "primary", sqlmock.QueryMatcherRegexp)
	secondary := addCleanupTestResource(t, manager, "secondary", sqlmock.QueryMatcherRegexp)

	makeBranch := func(resourceID string, branchID int64) phaseTwoContext {
		return phaseTwoContext{
			Xid:        fmt.Sprintf("xid-%d", branchID),
			BranchID:   branchID,
			ResourceID: resourceID,
		}
	}
	const fullBatchSize = undoLogDeleteBatchSize
	const tailSize = 50
	primaryBranches := make([]phaseTwoContext, 0, 2*fullBatchSize+tailSize)
	for branchID := int64(1); branchID <= 2*fullBatchSize+tailSize; branchID++ {
		primaryBranches = append(primaryBranches, makeBranch("primary", branchID))
	}
	expectDelete := func(mock sqlmock.Sqlmock, batch []phaseTwoContext) *sqlmock.ExpectedExec {
		t.Helper()
		args := make([]driver.Value, 0, len(batch)*2)
		for _, branch := range batch {
			args = append(args, branch.Xid, branch.BranchID)
		}
		return mock.ExpectPrepare("DELETE FROM undo_log").ExpectExec().WithArgs(args...)
	}
	wantRetries := primaryBranches[fullBatchSize : 2*fullBatchSize]
	secondaryBranches := []phaseTwoContext{makeBranch("secondary", 1)}
	expectDelete(primary, primaryBranches[:fullBatchSize]).WillReturnResult(sqlmock.NewResult(0, fullBatchSize))
	expectDelete(primary, wantRetries).WillReturnError(errors.New("temporary delete failure"))
	expectDelete(primary, primaryBranches[2*fullBatchSize:]).WillReturnResult(sqlmock.NewResult(0, tailSize))
	expectDelete(secondary, secondaryBranches).WillReturnResult(sqlmock.NewResult(0, 1))

	worker := &AsyncWorker{resourceMgr: manager}
	failed := worker.cleanResourceUndoLogs(context.Background(), "primary", primaryBranches)
	require.Empty(t, worker.cleanResourceUndoLogs(context.Background(), "secondary", secondaryBranches))

	require.NoError(t, primary.ExpectationsWereMet())
	require.NoError(t, secondary.ExpectationsWereMet())
	require.Equal(t, wantRetries, failed)
}

func TestAsyncWorker_CleanupStopsAfterConnectionFailure(t *testing.T) {
	for _, connErr := range []error{driver.ErrBadConn, sql.ErrConnDone} {
		t.Run(connErr.Error(), func(t *testing.T) {
			manager := &ATSourceManager{}
			mock := addCleanupTestResource(t, manager, "resource", sqlmock.QueryMatcherRegexp)
			mock.ExpectPrepare("DELETE FROM undo_log").ExpectExec().WillReturnError(fmt.Errorf("connection lost: %w", connErr))
			// A successful second statement would incorrectly drop the remaining branch.
			mock.ExpectPrepare("DELETE FROM undo_log").ExpectExec().WillReturnResult(sqlmock.NewResult(0, 1))
			worker := &AsyncWorker{resourceMgr: manager}
			branches := make([]phaseTwoContext, undoLogDeleteBatchSize+1)
			for i := range branches {
				branches[i] = phaseTwoContext{Xid: "xid", BranchID: int64(i + 1), ResourceID: "resource"}
			}

			require.Equal(t, branches, worker.cleanResourceUndoLogs(context.Background(), "resource", branches))
			require.ErrorContains(t, mock.ExpectationsWereMet(), "ExpectedPrepare")
		})
	}
}

func TestAsyncWorker_ShutdownCancelsDatabaseCleanup(t *testing.T) {
	manager := &ATSourceManager{}
	mock := addCleanupTestResource(t, manager, "resource", sqlmock.QueryMatcherRegexp)
	started := make(chan struct{})
	signalStart := cleanupArgumentFunc(func(value driver.Value) bool {
		close(started)
		return value == "xid"
	})
	mock.ExpectPrepare("DELETE FROM undo_log").ExpectExec().WithArgs(signalStart, int64(1)).
		WillDelayFor(time.Hour).WillReturnResult(sqlmock.NewResult(0, 1))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	worker := NewAsyncWorker(ctx, prometheus.NewRegistry(), AsyncWorkerConfig{}, manager)
	_, err := worker.BranchCommit(ctx, rm.BranchResource{Xid: "xid", BranchId: 1, ResourceId: "resource"})
	require.NoError(t, err)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("database cleanup never started")
	}

	cancel()
	select {
	case <-worker.done:
	case <-time.After(time.Second):
		t.Fatal("in-progress delete did not stop on cancellation")
	}
	require.Zero(t, testutil.ToFloat64(worker.doBranchCommitFailureTotal))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestAsyncWorker_RetriesInvalidCachedResources(t *testing.T) {
	manager := &ATSourceManager{}
	worker := &AsyncWorker{resourceMgr: manager}
	branches := []phaseTwoContext{{Xid: "xid", BranchID: 1, ResourceID: "resource"}}
	for _, value := range []any{"wrong resource type", (*DBResource)(nil), &DBResource{}} {
		manager.resourceCache.Store("resource", value)
		require.Equal(t, branches, worker.cleanResourceUndoLogs(context.Background(), "resource", branches))
	}
}

func TestAsyncWorker_RetriesResourceSetupFailures(t *testing.T) {
	for _, tt := range []struct {
		name     string
		dbType   types.DBType
		closedDB bool
	}{
		{name: "closed database", dbType: types.DBTypeMySQL, closedDB: true},
		{name: "no undo log manager", dbType: types.DBTypeUnknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			if tt.closedDB {
				mock.ExpectClose()
				require.NoError(t, db.Close())
			}
			manager := &ATSourceManager{}
			resource := &DBResource{dbType: tt.dbType, db: db}
			if tt.closedDB {
				resource.undoLogMgr, err = undo.GetUndoLogManager(tt.dbType)
				require.NoError(t, err)
			}
			manager.resourceCache.Store("resource", resource)
			worker := &AsyncWorker{resourceMgr: manager}
			branches := []phaseTwoContext{{Xid: "xid", BranchID: 1, ResourceID: "resource"}}

			require.Equal(t, branches, worker.cleanResourceUndoLogs(context.Background(), "resource", branches))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

type deleteUndoManager struct {
	undo.UndoLogManager
	query string
}

func (m *deleteUndoManager) BatchDeleteUndoLogContext(ctx context.Context, xids []string, branchIDs []int64, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, m.query, xids[0], branchIDs[0])
	return err
}

func TestAsyncWorkerUsesResourceUndoManagerAndRetriesDeletion(t *testing.T) {
	manager := &ATSourceManager{}
	worker := &AsyncWorker{resourceMgr: manager}
	addResource := func(id, query string) sqlmock.Sqlmock {
		t.Helper()
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		manager.resourceCache.Store(id, &DBResource{
			db: db, dbType: types.DBTypeMySQL, undoLogMgr: &deleteUndoManager{query: query},
		})
		return mock
	}
	mockA := addResource("a", "DELETE FROM undo_a")
	mockB := addResource("b", "DELETE FROM undo_b")
	a := phaseTwoContext{ResourceID: "a", Xid: "xid-a", BranchID: 1}
	b := phaseTwoContext{ResourceID: "b", Xid: "xid-b", BranchID: 2}
	mockA.ExpectExec("DELETE FROM undo_a").WithArgs(a.Xid, a.BranchID).WillReturnError(errors.New("delete failed"))
	mockB.ExpectExec("DELETE FROM undo_b").WithArgs(b.Xid, b.BranchID).WillReturnResult(sqlmock.NewResult(0, 1))
	mockA.ExpectExec("DELETE FROM undo_a").WithArgs(a.Xid, a.BranchID).WillReturnResult(sqlmock.NewResult(0, 1))

	require.Equal(t, []phaseTwoContext{a}, worker.cleanResourceUndoLogs(context.Background(), a.ResourceID, []phaseTwoContext{a}))
	require.Empty(t, worker.cleanResourceUndoLogs(context.Background(), b.ResourceID, []phaseTwoContext{b}))
	require.Empty(t, worker.cleanResourceUndoLogs(context.Background(), a.ResourceID, []phaseTwoContext{a}))
	require.NoError(t, mockA.ExpectationsWereMet())
	require.NoError(t, mockB.ExpectationsWereMet())
}
