/*
 * Licensed to the Apache Software Foundation (ASF) under one or more
 * contributor license agreements. See the NOTICE file distributed with
 * this work for additional information regarding copyright ownership.
 * The ASF licenses this file to You under the Apache License, Version 2.0
 * (the "License"); you may not use this file except in compliance with
 * the License. You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package sagabench

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/engine/config"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/engine/core"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/engine/invoker"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/statelang"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/statelang/parser"
	"seata.apache.org/seata-go/v2/pkg/util/log"
)

const rejectionScenario = "rejection-with-release-callback"

const rejectionDefinition = `{
  "Name": "SagaBenchRejectionWithReleaseCallback",
  "StartState": "Reserve",
  "States": {
    "Reserve": {
      "Type": "ServiceTask", "ServiceType": "local", "ServiceName": "bench",
      "ServiceMethod": "Step", "CompensateState": "Release", "Next": "Reject"
    },
    "Reject": {
      "Type": "ServiceTask", "ServiceType": "local", "ServiceName": "bench",
      "ServiceMethod": "Reject", "Next": "UnexpectedSuccess",
      "Catch": [{"Exceptions": ["saga_bench_rejected"], "Next": "CompensationTrigger"}]
    },
    "UnexpectedSuccess": {"Type": "Succeed"},
    "CompensationTrigger": {"Type": "CompensationTrigger", "Next": "Failed"},
    "Release": {
      "Type": "ServiceTask", "ServiceType": "local", "ServiceName": "bench",
      "ServiceMethod": "Release", "IsForCompensation": true
    },
    "Failed": {"Type": "Fail"}
  }
}`

var (
	errRejected     = errors.New("saga_bench_rejected")
	checkNoopStatus = flag.Bool("saga.check-noop-status", false, "Check the current no-op store rejection statuses")
)

func linearDefinition(steps int) string {
	var def strings.Builder
	fmt.Fprintf(&def, `{"Name":"SagaBenchLinear%d","StartState":"Step1","States":{`, steps)
	for i := 1; i <= steps; i++ {
		next := "Done"
		if i < steps {
			next = fmt.Sprintf("Step%d", i+1)
		}
		fmt.Fprintf(&def, `"Step%d":{"Type":"ServiceTask","ServiceType":"local",
			"ServiceName":"bench","ServiceMethod":"Step","Next":"%s"},`, i, next)
	}
	def.WriteString(`"Done":{"Type":"Succeed"}}}`)
	return def.String()
}

// Each synchronous worker owns one service, so every Start can check its own
// callback counts without contending on global counters.
type calls struct {
	steps, rejects, releases uint64
}

func (c *calls) Step() { c.steps++ }

func (c *calls) Reject() error {
	c.rejects++
	return errRejected
}

func (c *calls) Release() { c.releases++ }

type worker struct {
	engine *core.ProcessCtrlStateMachineEngine
	name   string
	want   calls
	got    calls
}

func (w *worker) run() error {
	w.got = calls{}
	inst, err := w.engine.Start(context.Background(), w.name, "", nil)
	if err != nil {
		return fmt.Errorf("start %s: %w", w.name, err)
	}
	return w.validate(inst)
}

func (w *worker) validate(inst statelang.StateMachineInstance) error {
	if inst == nil || inst.IsRunning() {
		return fmt.Errorf("%s did not finish", w.name)
	}
	if w.got != w.want {
		return fmt.Errorf("%s callbacks: got %+v, want %+v", w.name, w.got, w.want)
	}
	if w.want.releases == 0 {
		if inst.Status() != statelang.SU || inst.Exception() != nil || inst.State("Done") == nil {
			return fmt.Errorf("%s: status=%s exception=%v", w.name, inst.Status(), inst.Exception())
		}
		return nil
	}
	// Catch may clear the machine exception before Release. Check the
	// rejection at its source independently of the final compensation status.
	reject := inst.State("Reject")
	if reject == nil || !errors.Is(reject.Error(), errRejected) {
		return fmt.Errorf("%s: expected Reject to fail with %v", w.name, errRejected)
	}
	if inst.State("CompensationTrigger") == nil {
		return fmt.Errorf("%s: missing CompensationTrigger", w.name)
	}
	if err := inst.Exception(); err != nil && !errors.Is(err, errRejected) {
		return fmt.Errorf("%s: unexpected exception: %w", w.name, err)
	}
	return nil
}

// Config construction writes to the singleton repository, and the first
// exception initializes Catch type information on the shared definition.
// Finish both serially before starting any workers, even with zero warm-up.
func prepare(tb testing.TB, scenario string, steps, count int) []*worker {
	tb.Helper()
	tb.Setenv("SEATA_STATE_MACHINE_RESOURCES", "")
	// The constructor reads config.yaml after applying all options.
	if _, err := os.Stat("config.yaml"); !os.IsNotExist(err) {
		tb.Fatal("cannot guarantee local-only execution: expected no config.yaml in the package directory")
	}
	previous := log.GetLogger()
	log.SetLogger(zap.NewNop().Sugar())
	tb.Cleanup(func() { log.SetLogger(previous) })

	var def string
	var want calls
	switch scenario {
	case "linear":
		def = linearDefinition(steps)
		want = calls{steps: uint64(steps)}
	case rejectionScenario:
		def = rejectionDefinition
		want = calls{steps: 1, rejects: 1, releases: 1}
	default:
		tb.Fatalf("unsupported saga scenario %q", scenario)
	}
	machine, err := parser.NewJSONStateMachineParser().Parse(def)
	if err != nil {
		tb.Fatal(err)
	}
	workers := make([]*worker, count)
	for i := range workers {
		cfg, err := config.NewDefaultStateMachineConfig(config.WithEnableAsync(false))
		if err != nil {
			tb.Fatal(err)
		}
		if i == 0 {
			// Stable IDs bound both repository maps across benchmark calibration
			// and repeated tests in the same process.
			machine.SetID(machine.Name())
			machine.SetTenantId(cfg.GetDefaultTenantId())
			machine.SetContent(def)
			if err := cfg.StateMachineRepository().RegistryStateMachine(machine); err != nil {
				tb.Fatal(err)
			}
		}
		w := &worker{
			engine: &core.ProcessCtrlStateMachineEngine{StateMachineConfig: cfg},
			name:   machine.Name(), want: want,
		}
		serviceInvoker := cfg.ServiceInvokerManager().ServiceInvoker("local")
		local, ok := serviceInvoker.(*invoker.LocalServiceInvoker)
		if !ok {
			tb.Fatalf("local service invoker has type %T, want *invoker.LocalServiceInvoker", serviceInvoker)
		}
		local.RegisterService("bench", &w.got)
		if err := w.run(); err != nil {
			tb.Fatalf("preflight: %v", err)
		}
		workers[i] = w
	}
	return workers
}

func TestSagaSmoke(t *testing.T) {
	for _, scenario := range []string{"linear", rejectionScenario} {
		t.Run(scenario, func(t *testing.T) {
			w := prepare(t, scenario, 5, 1)[0]
			if err := w.run(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func runRejection(t *testing.T) (*worker, statelang.StateMachineInstance) {
	t.Helper()
	w := prepare(t, rejectionScenario, 0, 1)[0]
	w.got = calls{}
	inst, err := w.engine.Start(context.Background(), w.name, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.validate(inst); err != nil {
		t.Fatal(err)
	}
	return w, inst
}

func TestNoopStoreRejectionStatus(t *testing.T) {
	if !*checkNoopStatus {
		t.Skip("enable with -saga.check-noop-status")
	}
	_, inst := runRejection(t)
	if inst.Status() != statelang.UN || inst.CompensationStatus() != statelang.FA {
		t.Fatalf("no-op store status=%s compensation=%s, want UN/FA", inst.Status(), inst.CompensationStatus())
	}
}

func TestRejectionWithReleaseCallback(t *testing.T) {
	w, inst := runRejection(t)
	// Simulate an engine that clears the handled error and completes compensation.
	inst.SetException(nil)
	inst.SetStatus(statelang.FA)
	inst.SetCompensationStatus(statelang.SU)
	if err := w.validate(inst); err != nil {
		t.Fatal(err)
	}
	for _, releases := range []uint64{0, 2} {
		w.got.releases = releases
		if err := w.validate(inst); err == nil {
			t.Fatalf("accepted %d Release calls", releases)
		}
	}
	w.got.releases = 1
	inst.State("Reject").SetError(errors.New("unexpected rejection"))
	if err := w.validate(inst); err == nil {
		t.Fatal("accepted an unexpected rejection")
	}
}

func BenchmarkSaga(b *testing.B) {
	for _, steps := range []int{1, 5, 10} {
		b.Run(fmt.Sprintf("Linear/%d", steps), func(b *testing.B) {
			benchmarkSaga(b, "linear", steps, false)
		})
	}
	b.Run("RejectionWithReleaseCallback", func(b *testing.B) {
		benchmarkSaga(b, rejectionScenario, 0, false)
	})
}

func BenchmarkSagaParallel(b *testing.B) {
	b.Run("Linear/5", func(b *testing.B) {
		benchmarkSaga(b, "linear", 5, true)
	})
}

func benchmarkSaga(b *testing.B, scenario string, steps int, parallel bool) {
	count := 1
	if parallel {
		count = runtime.GOMAXPROCS(0)
	}
	workers := prepare(b, scenario, steps, count)
	histograms := make([]latencyHistogram, count)
	var firstError sync.Once
	run := func(i int) {
		start := time.Now()
		err := workers[i].run()
		histograms[i].add(time.Since(start))
		if err != nil {
			firstError.Do(func() { b.Error(err) })
		}
	}
	var next atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()
	if parallel {
		b.RunParallel(func(pb *testing.PB) {
			i := int(next.Add(1) - 1)
			for pb.Next() {
				run(i)
			}
		})
	} else {
		for i := 0; i < b.N; i++ {
			run(0)
		}
	}
	b.StopTimer()
	var all latencyHistogram
	for i := range histograms {
		all.merge(&histograms[i])
	}
	if all.count != uint64(b.N) {
		b.Fatalf("measured %d executions, want %d", all.count, b.N)
	}
	if elapsed := b.Elapsed().Seconds(); elapsed > 0 {
		b.ReportMetric(float64(b.N)/elapsed, "saga/s")
	}
	b.ReportMetric(all.quantile(.95), "p95-ms")
	b.ReportMetric(all.quantile(.99), "p99-ms")
}
