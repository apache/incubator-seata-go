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
	"container/list"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"flag"
	"math"
	"sync"
	"time"

	"seata.apache.org/seata-go/v2/pkg/rm"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/datasource"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/undo"
	"seata.apache.org/seata-go/v2/pkg/protocol/branch"
	"seata.apache.org/seata-go/v2/pkg/util/fanout"
	"seata.apache.org/seata-go/v2/pkg/util/log"
)

type phaseTwoContext struct {
	Xid        string
	BranchID   int64
	ResourceID string
}

const undoLogDeleteBatchSize = 100

type resourceCleanup struct {
	id             string
	ready          []phaseTwoContext
	retries        []phaseTwoContext
	flushRemaining int
	retryAt        time.Time
	retryDelay     time.Duration
	running        bool
}

type cleanupResult struct {
	resource *resourceCleanup
	count    int
	retry    bool
	failed   []phaseTwoContext
}

type AsyncWorkerConfig struct {
	BufferLimit            int           `yaml:"buffer_limit" json:"buffer_limit"`
	BufferCleanInterval    time.Duration `yaml:"buffer_clean_interval" json:"buffer_clean_interval"`
	ReceiveChanSize        int           `yaml:"receive_chan_size" json:"receive_chan_size"`
	CommitWorkerCount      int           `yaml:"commit_worker_count" json:"commit_worker_count"`
	CommitWorkerBufferSize int           `yaml:"commit_worker_buffer_size" json:"commit_worker_buffer_size"`
}

func (cfg *AsyncWorkerConfig) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.IntVar(&cfg.BufferLimit, prefix+".buffer_size", 10000, "async worker pending branch limit per data source.")
	f.DurationVar(&cfg.BufferCleanInterval, prefix+".buffer.clean_interval", time.Second, "async worker commit buffer interval")
	f.IntVar(&cfg.ReceiveChanSize, prefix+".channel_size", 10000, "async worker commit channel size")
	f.IntVar(&cfg.CommitWorkerCount, prefix+".worker_count", 10, "async worker commit worker count")
	f.IntVar(&cfg.CommitWorkerBufferSize, prefix+".worker_buffer_size", 1000, "async worker commit worker buffer size")
}

// AsyncWorker executor for branch transaction commit and undo log
type AsyncWorker struct {
	conf       AsyncWorkerConfig
	batchLimit int

	ctx          context.Context
	stop         context.CancelFunc
	done         chan struct{}
	commitQueue  chan phaseTwoContext
	queueSlots   chan struct{}
	resourceMgr  datasource.DataSourceManager
	commitWorker *fanout.Fanout

	pendingMu         sync.Mutex
	pendingByResource map[string]int
	stopped           bool
	// A branch holds a slot from admission through cleanup, including time in commitQueue.
	// Successful cleanup or cancellation before enqueue releases the slot.
	pendingBranches  int
	pendingLimit     int
	perResourceLimit int

	branchCommitTotal          prometheus.Counter
	doBranchCommitFailureTotal prometheus.Counter
	rePutBackToQueue           prometheus.Counter
	droppedNoResourceID        prometheus.Counter
	capacityRejectedTotal      *prometheus.CounterVec
	pendingBranchesGauge       prometheus.Gauge
	retryBacklog               prometheus.Gauge
}

func NewAsyncWorker(ctx context.Context, prom prometheus.Registerer, conf AsyncWorkerConfig, sourceManager datasource.DataSourceManager) *AsyncWorker {
	worker := newAsyncWorker(ctx, prom, conf, sourceManager)
	go worker.run()
	return worker
}

func newAsyncWorker(ctx context.Context, prom prometheus.Registerer, conf AsyncWorkerConfig, sourceManager datasource.DataSourceManager) *AsyncWorker {
	if conf.BufferLimit <= 0 {
		conf.BufferLimit = 1
	}
	if conf.BufferLimit > math.MaxInt/4 {
		conf.BufferLimit = math.MaxInt / 4
	}
	if conf.BufferCleanInterval <= 0 {
		conf.BufferCleanInterval = time.Second
	}
	if conf.ReceiveChanSize <= 0 {
		conf.ReceiveChanSize = 1
	}
	if conf.CommitWorkerCount <= 0 {
		conf.CommitWorkerCount = 1
	}
	if conf.CommitWorkerBufferSize < 0 {
		conf.CommitWorkerBufferSize = 0
	}
	if conf.CommitWorkerBufferSize > conf.CommitWorkerCount {
		conf.CommitWorkerBufferSize = conf.CommitWorkerCount
	}

	ctx, stop := context.WithCancel(ctx)
	commitQueue := make(chan phaseTwoContext, conf.ReceiveChanSize)
	asyncWorker := &AsyncWorker{
		conf:              conf,
		batchLimit:        conf.BufferLimit * 2 / 3,
		ctx:               ctx,
		stop:              stop,
		done:              make(chan struct{}),
		commitQueue:       commitQueue,
		queueSlots:        make(chan struct{}, conf.ReceiveChanSize),
		resourceMgr:       sourceManager,
		pendingByResource: make(map[string]int),
		perResourceLimit:  conf.BufferLimit,
		// One saturated resource can use at most a quarter of total admission capacity.
		pendingLimit: 4 * conf.BufferLimit,
	}
	if asyncWorker.batchLimit < 1 {
		asyncWorker.batchLimit = 1
	}
	if asyncWorker.batchLimit > undoLogDeleteBatchSize {
		asyncWorker.batchLimit = undoLogDeleteBatchSize
	}
	asyncWorker.commitWorker = fanout.New("asyncWorker",
		fanout.WithWorker(conf.CommitWorkerCount),
		fanout.WithBuffer(conf.CommitWorkerBufferSize),
	)

	asyncWorker.branchCommitTotal = promauto.With(prom).NewCounter(prometheus.CounterOpts{
		Name: "async_worker_branch_commit_total",
		Help: "the total count of branch commit total count",
	})
	asyncWorker.doBranchCommitFailureTotal = promauto.With(prom).NewCounter(prometheus.CounterOpts{
		Name: "async_worker_branch_commit_failure_total",
		Help: "the total count of branch commit failure count",
	})
	promauto.With(prom).NewGaugeFunc(prometheus.GaugeOpts{
		Name: "async_worker_receive_channel_length",
		Help: "the current length of the receive channel size",
	}, func() float64 {
		return float64(len(commitQueue))
	})
	asyncWorker.rePutBackToQueue = promauto.With(prom).NewCounter(prometheus.CounterOpts{
		Name: "async_worker_commit_failure_retry_counter",
		Help: "the counter of commit failure retry counter",
	})
	asyncWorker.droppedNoResourceID = promauto.With(prom).NewCounter(prometheus.CounterOpts{
		Name: "async_worker_dropped_no_resource_id_total",
		Help: "the count of undo log cleanups dropped because the branch has no resource ID",
	})
	asyncWorker.capacityRejectedTotal = promauto.With(prom).NewCounterVec(prometheus.CounterOpts{
		Name: "async_worker_capacity_rejected_total",
		Help: "the count of branch commits rejected because undo log cleanup capacity is exhausted",
	}, []string{"scope"})
	asyncWorker.pendingBranchesGauge = promauto.With(prom).NewGauge(prometheus.GaugeOpts{
		Name: "async_worker_pending_branches",
		Help: "the number of admitted branches whose undo log cleanup has not succeeded yet",
	})
	// Resource IDs can contain credentials. Export the busiest count without any resource label.
	promauto.With(prom).NewGaugeFunc(prometheus.GaugeOpts{
		Name: "async_worker_max_pending_branches_per_resource",
		Help: "the largest pending branch count across data sources",
	}, asyncWorker.maxPendingByResource)
	asyncWorker.retryBacklog = promauto.With(prom).NewGauge(prometheus.GaugeOpts{
		Name: "async_worker_retry_backlog_branches",
		Help: "the number of branches waiting for an undo log cleanup retry",
	})
	promauto.With(prom).NewGauge(prometheus.GaugeOpts{
		Name: "async_worker_pending_branches_limit",
		Help: "the admission limit of async_worker_pending_branches",
	}).Set(float64(asyncWorker.pendingLimit))
	promauto.With(prom).NewGauge(prometheus.GaugeOpts{
		Name: "async_worker_pending_branches_per_resource_limit",
		Help: "the admission limit of async_worker_max_pending_branches_per_resource",
	}).Set(float64(asyncWorker.perResourceLimit))

	return asyncWorker
}

// BranchCommit commit branch transaction
func (aw *AsyncWorker) BranchCommit(ctx context.Context, req rm.BranchResource) (branch.BranchStatus, error) {
	aw.branchCommitTotal.Add(1)
	if err := aw.ctx.Err(); err != nil {
		return branch.BranchStatusPhasetwoCommitFailedRetryable, err
	}

	// Without a resource ID there is no data source to clean, and retrying cannot supply one.
	if req.ResourceId == "" {
		aw.droppedNoResourceID.Inc()
		log.Errorf("drop AT undo log cleanup without resource ID: xid=%s, branchID=%d", req.Xid, req.BranchId)
		return branch.BranchStatusPhasetwoCommitted, nil
	}

	if scope, err := aw.reserveCleanupSlot(req.ResourceId); err != nil {
		if scope != "" {
			aw.capacityRejectedTotal.WithLabelValues(scope).Inc()
		}
		return branch.BranchStatusPhasetwoCommitFailedRetryable, err
	}

	phaseCtx := phaseTwoContext{Xid: req.Xid, BranchID: req.BranchId, ResourceID: req.ResourceId}
	if err := aw.enqueue(ctx, phaseCtx); err != nil {
		aw.releaseCleanupSlots(req.ResourceId, 1)
		return branch.BranchStatusPhasetwoCommitFailedRetryable, err
	}
	return branch.BranchStatusPhasetwoCommitted, nil
}

func (aw *AsyncWorker) enqueue(ctx context.Context, phaseCtx phaseTwoContext) error {
	select {
	case aw.queueSlots <- struct{}{}:
	case <-aw.ctx.Done():
		return aw.ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}

	// The reserved queue slot lets us check cancellation and send without blocking
	// while holding the same lock that shutdown uses to drain the queue.
	aw.pendingMu.Lock()
	defer aw.pendingMu.Unlock()
	if err := aw.ctx.Err(); err != nil {
		<-aw.queueSlots
		return err
	}
	if err := ctx.Err(); err != nil {
		<-aw.queueSlots
		return err
	}
	aw.commitQueue <- phaseCtx
	return nil
}

var errCleanupCapacity = errors.New("async undo log cleanup capacity exhausted")

// reserveCleanupSlot returns a scope only for capacity rejections.
func (aw *AsyncWorker) reserveCleanupSlot(resourceID string) (string, error) {
	aw.pendingMu.Lock()
	defer aw.pendingMu.Unlock()
	if err := aw.ctx.Err(); err != nil {
		return "", err
	}
	if aw.pendingBranches >= aw.pendingLimit {
		return "global", errCleanupCapacity
	}
	if aw.pendingByResource[resourceID] >= aw.perResourceLimit {
		return "resource", errCleanupCapacity
	}
	aw.pendingBranches++
	aw.pendingByResource[resourceID]++
	aw.pendingBranchesGauge.Set(float64(aw.pendingBranches))
	return "", nil
}

func (aw *AsyncWorker) releaseCleanupSlots(resourceID string, count int) {
	aw.pendingMu.Lock()
	defer aw.pendingMu.Unlock()
	if aw.stopped {
		return
	}
	aw.pendingBranches -= count
	aw.pendingByResource[resourceID] -= count
	if aw.pendingByResource[resourceID] == 0 {
		delete(aw.pendingByResource, resourceID)
	}
	aw.pendingBranchesGauge.Set(float64(aw.pendingBranches))
}

func (aw *AsyncWorker) maxPendingByResource() float64 {
	aw.pendingMu.Lock()
	defer aw.pendingMu.Unlock()
	largest := 0
	for _, count := range aw.pendingByResource {
		if count > largest {
			largest = count
		}
	}
	return float64(largest)
}

func (aw *AsyncWorker) shutdown() {
	aw.stop()
	aw.pendingMu.Lock()
	defer aw.pendingMu.Unlock()
	aw.stopped = true
	// An exporter can still hold the queue through the receive-length gauge.
	for len(aw.commitQueue) > 0 {
		<-aw.commitQueue
		<-aw.queueSlots
	}
	aw.pendingByResource = nil
	aw.pendingBranches = 0
	aw.pendingBranchesGauge.Set(0)
	aw.retryBacklog.Set(0)
}

func (aw *AsyncWorker) run() {
	ctx := aw.ctx
	ticker := time.NewTicker(aw.conf.BufferCleanInterval)
	defer ticker.Stop()
	defer close(aw.done)
	defer aw.commitWorker.Close()
	defer aw.shutdown()

	// Reserve a result slot per job so workers can always finish without a queue consumer.
	results := make(chan cleanupResult, aw.conf.CommitWorkerCount)
	resources := list.New()
	byID := make(map[string]*list.Element)
	outstanding, retryJobs, retryBranches := 0, 0, 0
	// Keep one slot for fresh work when there is more than one worker.
	retryLimit := aw.conf.CommitWorkerCount - 1
	if retryLimit == 0 {
		retryLimit = 1
	}
	preferRetry := false
	schedule := false
	for ctx.Err() == nil {
		// Cap submissions at the worker count so slow jobs cannot build a FIFO
		// backlog inside fanout ahead of a healthy resource.
		if schedule && outstanding < aw.conf.CommitWorkerCount {
			entry, retry := aw.nextCleanup(resources, time.Now(), retryJobs < retryLimit, preferRetry)
			if entry != nil {
				resource := entry.Value.(*resourceCleanup)
				batch := aw.takeResourceBatch(resource, retry)
				resource.running = true
				resources.MoveToBack(entry)
				if retry {
					retryJobs++
					retryBranches -= len(batch)
					aw.retryBacklog.Set(float64(retryBranches))
				}
				preferRetry = !retry
				if err := aw.commitWorker.Do(ctx, func(ctx context.Context) {
					result := cleanupResult{resource: resource, count: len(batch), retry: retry, failed: batch}
					defer func() { results <- result }()
					result.failed = aw.cleanResourceUndoLogs(ctx, resource.id, batch)
				}); err != nil {
					if ctx.Err() == nil {
						aw.doBranchCommitFailureTotal.Inc()
						log.Errorf("schedule undo log cleanup: %v", err)
					}
					return
				}
				outstanding++
				continue
			}
		}

		// Admission already bounds all queues, so intake can keep draining.
		select {
		case phaseCtx := <-aw.commitQueue:
			<-aw.queueSlots
			entry := byID[phaseCtx.ResourceID]
			if entry == nil {
				entry = resources.PushBack(&resourceCleanup{id: phaseCtx.ResourceID})
				byID[phaseCtx.ResourceID] = entry
			}
			resource := entry.Value.(*resourceCleanup)
			resource.ready = append(resource.ready, phaseCtx)
			schedule = !resource.running && len(resource.retries) == 0 && len(resource.ready) >= aw.batchLimit
		case result := <-results:
			outstanding--
			if result.retry {
				retryJobs--
			}
			resource := result.resource
			resource.running = false
			if cleaned := result.count - len(result.failed); cleaned > 0 {
				aw.releaseCleanupSlots(resource.id, cleaned)
			}
			if len(result.failed) == 0 {
				resource.retryDelay = 0
				resource.retryAt = time.Time{}
			} else {
				resource.deferRetry(result.failed, aw.conf.BufferCleanInterval)
				retryBranches += len(result.failed)
				aw.retryBacklog.Set(float64(retryBranches))
				aw.rePutBackToQueue.Add(float64(len(result.failed)))
			}
			if len(resource.ready) == 0 && len(resource.retries) == 0 {
				resources.Remove(byID[resource.id])
				delete(byID, resource.id)
			}
			schedule = true
		case <-ticker.C:
			for entry := resources.Front(); entry != nil; entry = entry.Next() {
				resource := entry.Value.(*resourceCleanup)
				resource.flushRemaining = len(resource.ready)
			}
			schedule = true
		case <-ctx.Done():
			return
		}
	}
}

func (aw *AsyncWorker) nextCleanup(resources *list.List, now time.Time, allowRetry, preferRetry bool) (*list.Element, bool) {
	var fresh, retry *list.Element
	for entry := resources.Front(); entry != nil; entry = entry.Next() {
		resource := entry.Value.(*resourceCleanup)
		if resource.running {
			continue
		}
		if len(resource.retries) > 0 {
			if allowRetry && retry == nil && !now.Before(resource.retryAt) {
				retry = entry
			}
		} else if fresh == nil && (len(resource.ready) >= aw.batchLimit || resource.flushRemaining > 0) {
			fresh = entry
		}
		if (preferRetry && retry != nil) || (!preferRetry && fresh != nil) || (!allowRetry && fresh != nil) {
			break
		}
	}
	if retry != nil && (preferRetry || fresh == nil) {
		return retry, true
	}
	return fresh, false
}

func (resource *resourceCleanup) deferRetry(failed []phaseTwoContext, interval time.Duration) {
	const maxBackoff = 30 * time.Second
	switch {
	case resource.retryDelay == 0:
		resource.retryDelay = interval
	case resource.retryDelay < maxBackoff/2:
		resource.retryDelay *= 2
	case resource.retryDelay < maxBackoff:
		resource.retryDelay = maxBackoff
	}
	resource.retryAt = time.Now().Add(resource.retryDelay)
	resource.retries = append(resource.retries, failed...)
}

func (aw *AsyncWorker) takeResourceBatch(resource *resourceCleanup, retry bool) []phaseTwoContext {
	if retry {
		batch, rest := aw.takeBatch(resource.retries)
		resource.retries = rest
		return batch
	}
	batch, rest := aw.takeBatch(resource.ready)
	resource.ready = rest
	resource.flushRemaining -= len(batch)
	if resource.flushRemaining < 0 {
		resource.flushRemaining = 0
	}
	return batch
}

// takeBatch removes up to batchLimit entries and releases the backing array when drained.
func (aw *AsyncWorker) takeBatch(queue []phaseTwoContext) (batch, rest []phaseTwoContext) {
	end := len(queue)
	if end > aw.batchLimit {
		end = aw.batchLimit
	}
	batch = append([]phaseTwoContext(nil), queue[:end]...)
	if end == len(queue) {
		return batch, nil
	}
	for i := 0; i < end; i++ {
		queue[i] = phaseTwoContext{}
	}
	return batch, queue[end:]
}

func (aw *AsyncWorker) cleanResourceUndoLogs(ctx context.Context, resID string, phaseCtxs []phaseTwoContext) []phaseTwoContext {
	if ctx.Err() != nil {
		return phaseCtxs
	}
	val, ok := aw.resourceMgr.GetCachedResources().Load(resID)
	if !ok {
		return phaseCtxs
	}

	res, ok := val.(*DBResource)
	if !ok || res == nil || res.db == nil {
		return phaseCtxs
	}
	conn, err := res.db.Conn(ctx)
	if err != nil {
		return phaseCtxs
	}
	defer conn.Close()

	undoMgr, err := undo.GetUndoLogManager(res.dbType)
	if err != nil {
		return phaseCtxs
	}

	var failed []phaseTwoContext
	for start := 0; start < len(phaseCtxs); start += undoLogDeleteBatchSize {
		if ctx.Err() != nil {
			return append(failed, phaseCtxs[start:]...)
		}
		end := start + undoLogDeleteBatchSize
		if end > len(phaseCtxs) {
			end = len(phaseCtxs)
		}
		batch := phaseCtxs[start:end]
		if err := deleteUndoLogBatch(ctx, undoMgr, conn, batch); err != nil {
			if errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone) ||
				errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				return append(failed, phaseCtxs[start:]...)
			}
			failed = append(failed, batch...)
		}
	}
	return failed
}

func deleteUndoLogBatch(ctx context.Context, mgr undo.UndoLogManager, conn *sql.Conn, batch []phaseTwoContext) error {
	if batchMgr, ok := mgr.(interface {
		BatchDeleteUndoLogContext(context.Context, []string, []int64, *sql.Conn) error
	}); ok {
		xids := make([]string, len(batch))
		branchIDs := make([]int64, len(batch))
		for i, phaseCtx := range batch {
			xids[i] = phaseCtx.Xid
			branchIDs[i] = phaseCtx.BranchID
		}
		return batchMgr.BatchDeleteUndoLogContext(ctx, xids, branchIDs, conn)
	}

	// Custom managers can still use the existing context-aware single-delete API.
	for _, phaseCtx := range batch {
		if err := mgr.DeleteUndoLog(ctx, phaseCtx.Xid, phaseCtx.BranchID, conn); err != nil {
			return err
		}
	}
	return nil
}
