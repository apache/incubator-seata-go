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
	"flag"
	"sync"
	"time"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/datasource"
	"seata.apache.org/seata-go/v2/pkg/internal/txmetrics"
	"seata.apache.org/seata-go/v2/pkg/metrics"
	"seata.apache.org/seata-go/v2/pkg/protocol/branch"
	"seata.apache.org/seata-go/v2/pkg/rm"
	"seata.apache.org/seata-go/v2/pkg/util/fanout"
	"seata.apache.org/seata-go/v2/pkg/util/log"
)

type phaseTwoContext struct {
	Xid        string
	BranchID   int64
	ResourceID string
}

type AsyncWorkerConfig struct {
	BufferLimit            int           `yaml:"buffer_limit" json:"buffer_limit"`
	BufferCleanInterval    time.Duration `yaml:"buffer_clean_interval" json:"buffer_clean_interval"`
	ReceiveChanSize        int           `yaml:"receive_chan_size" json:"receive_chan_size"`
	CommitWorkerCount      int           `yaml:"commit_worker_count" json:"commit_worker_count"`
	CommitWorkerBufferSize int           `yaml:"commit_worker_buffer_size" json:"commit_worker_buffer_size"`
}

func (cfg *AsyncWorkerConfig) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.IntVar(&cfg.BufferLimit, prefix+".buffer_size", 10000, "async worker commit buffer limit.")
	f.DurationVar(&cfg.BufferCleanInterval, prefix+".buffer.clean_interval", time.Second, "async worker commit buffer interval")
	f.IntVar(&cfg.ReceiveChanSize, prefix+".channel_size", 10000, "async worker commit channel size")
	f.IntVar(&cfg.CommitWorkerCount, prefix+".worker_count", 10, "async worker commit worker count")
	f.IntVar(&cfg.CommitWorkerBufferSize, prefix+".worker_buffer_size", 1000, "async worker commit worker buffer size")
}

// AsyncWorker executor for branch transaction commit and undo log
type AsyncWorker struct {
	conf AsyncWorkerConfig

	commitQueue  chan phaseTwoContext
	resourceMgr  datasource.DataSourceManager
	commitWorker *fanout.Fanout

	branchCommitTotal          metrics.Counter
	doBranchCommitFailureTotal metrics.Counter
	receiveChanLength          metrics.Gauge
	queueGaugeMu               sync.Mutex
	rePutBackToQueue           metrics.Counter
}

func NewAsyncWorker(ctx context.Context, registry metrics.Registry, conf AsyncWorkerConfig, sourceManager datasource.DataSourceManager) *AsyncWorker {
	var asyncWorker AsyncWorker
	asyncWorker.conf = conf
	asyncWorker.commitQueue = make(chan phaseTwoContext, asyncWorker.conf.ReceiveChanSize)
	asyncWorker.resourceMgr = sourceManager
	asyncWorker.commitWorker = fanout.New("asyncWorker",
		fanout.WithWorker(asyncWorker.conf.CommitWorkerCount),
		fanout.WithBuffer(asyncWorker.conf.CommitWorkerBufferSize),
	)

	asyncWorker.initMetrics(registry)
	go asyncWorker.run(ctx)

	return &asyncWorker
}

func (aw *AsyncWorker) initMetrics(registry metrics.Registry) {
	if registry == nil {
		registry = metrics.NoopRegistry
	}
	txmetrics.Observe(func() {
		aw.branchCommitTotal = registry.Counter(metrics.Id{Name: "async_worker_branch_commit_total"})
		aw.doBranchCommitFailureTotal = registry.Counter(metrics.Id{Name: "async_worker_branch_commit_failure_total"})
		aw.receiveChanLength = registry.Gauge(metrics.Id{Name: "async_worker_receive_channel_length"})
		aw.rePutBackToQueue = registry.Counter(metrics.Id{Name: "async_worker_commit_failure_retry_counter"})
	})
}

// BranchCommit commit branch transaction
func (aw *AsyncWorker) BranchCommit(ctx context.Context, req rm.BranchResource) (branch.BranchStatus, error) {
	phaseCtx := phaseTwoContext{
		Xid:        req.Xid,
		BranchID:   req.BranchId,
		ResourceID: req.ResourceId,
	}

	txmetrics.Observe(func() { aw.branchCommitTotal.Add(1) })

	select {
	case aw.commitQueue <- phaseCtx:
		aw.updateQueueLength()
	case <-ctx.Done():
	}

	return branch.BranchStatusPhasetwoCommitted, nil
}

func (aw *AsyncWorker) updateQueueLength() {
	txmetrics.Observe(func() {
		// Serialize sampling and publication so a stale sample cannot win a race.
		aw.queueGaugeMu.Lock()
		defer aw.queueGaugeMu.Unlock()
		aw.receiveChanLength.Set(float64(len(aw.commitQueue)))
	})
}

func (aw *AsyncWorker) requeue(phaseCtx phaseTwoContext) {
	aw.commitQueue <- phaseCtx
	aw.updateQueueLength()
}

func (aw *AsyncWorker) run(ctx context.Context) {
	ticker := time.NewTicker(aw.conf.BufferCleanInterval)
	defer ticker.Stop()
	phaseCtxs := make([]phaseTwoContext, 0, aw.conf.BufferLimit)
	for {
		select {
		case phaseCtx := <-aw.commitQueue:
			aw.updateQueueLength()
			phaseCtxs = append(phaseCtxs, phaseCtx)
			if len(phaseCtxs) >= aw.conf.BufferLimit*2/3 {
				aw.doBranchCommit(&phaseCtxs)
			}
		case <-ticker.C:
			aw.doBranchCommit(&phaseCtxs)
		case <-ctx.Done():
			ticker.Stop()
			return
		}
	}
}

func (aw *AsyncWorker) doBranchCommit(phaseCtxs *[]phaseTwoContext) {
	if len(*phaseCtxs) == 0 {
		return
	}

	copyPhaseCtxs := make([]phaseTwoContext, len(*phaseCtxs))
	copy(copyPhaseCtxs, *phaseCtxs)
	*phaseCtxs = (*phaseCtxs)[:0]

	doBranchCommit := func(ctx context.Context) {
		groupCtxs := make(map[string][]phaseTwoContext, 16)
		for i := range copyPhaseCtxs {
			if copyPhaseCtxs[i].ResourceID == "" {
				continue
			}

			if _, ok := groupCtxs[copyPhaseCtxs[i].ResourceID]; !ok {
				groupCtxs[copyPhaseCtxs[i].ResourceID] = make([]phaseTwoContext, 0, 4)
			}

			ctxs := groupCtxs[copyPhaseCtxs[i].ResourceID]
			ctxs = append(ctxs, copyPhaseCtxs[i])
			groupCtxs[copyPhaseCtxs[i].ResourceID] = ctxs
		}

		for k := range groupCtxs {
			aw.dealWithGroupedContexts(k, groupCtxs[k])
		}
	}

	if err := aw.commitWorker.Do(context.Background(), doBranchCommit); err != nil {
		txmetrics.Observe(func() { aw.doBranchCommitFailureTotal.Add(1) })
		log.Errorf("do branch commit err:%v,phaseCtxs=%v", err, phaseCtxs)
	}
}

func (aw *AsyncWorker) dealWithGroupedContexts(resID string, phaseCtxs []phaseTwoContext) {
	val, _ := aw.resourceMgr.GetCachedResources().Load(resID)
	res, ok := val.(*DBResource)
	if !ok || res == nil || res.undoLogMgr == nil {
		for i := range phaseCtxs {
			txmetrics.Observe(func() { aw.rePutBackToQueue.Add(1) })
			aw.requeue(phaseCtxs[i])
		}
		return
	}

	conn, err := res.db.Conn(context.Background())
	if err != nil {
		for i := range phaseCtxs {
			aw.requeue(phaseCtxs[i])
		}
		return
	}

	defer conn.Close()

	for i := range phaseCtxs {
		phaseCtx := phaseCtxs[i]
		if err := res.undoLogMgr.BatchDeleteUndoLog([]string{phaseCtx.Xid}, []int64{phaseCtx.BranchID}, conn); err != nil {
			txmetrics.Observe(func() { aw.rePutBackToQueue.Add(1) })
			aw.requeue(phaseCtx)
		}
	}
}
