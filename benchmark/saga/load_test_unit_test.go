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
	"encoding/json"
	"errors"
	"flag"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHistogramBucketBounds(t *testing.T) {
	for _, ns := range []uint64{0, 1, 63, 64, 65, 127, 128, 129, 1024, 1_000_000, 30_000_000_000} {
		index := bucketIndex(ns)
		upper := bucketUpper(index)
		if upper < ns {
			t.Fatalf("bucket upper bound %d is below value %d", upper, ns)
		}
		if ns >= 64 && float64(upper-ns)/float64(ns) > 1.0/64.0 {
			t.Fatalf("bucket error exceeds 1/64 for %d ns: upper=%d", ns, upper)
		}
	}
}

func TestHistogramQuantiles(t *testing.T) {
	var histogram latencyHistogram
	for i := 1; i <= 100; i++ {
		histogram.add(time.Duration(i) * time.Millisecond)
	}
	if got := histogram.quantile(.50); got < 50 || got > 51 {
		t.Fatalf("P50 = %.3f ms, want approximately 50ms", got)
	}
	if got := histogram.quantile(.95); got < 95 || got > 96 {
		t.Fatalf("P95 = %.3f ms, want approximately 95ms", got)
	}
	if got := histogram.quantile(.99); got < 99 || got > 100 {
		t.Fatalf("P99 = %.3f ms, want approximately 99ms", got)
	}
}

func TestHistogramClampsNegativeDuration(t *testing.T) {
	var histogram latencyHistogram
	histogram.add(-time.Second)
	histogram.add(2 * time.Millisecond)
	summary := histogram.summary()
	if summary.Count != 2 || histogram.buckets[0] != 1 || summary.MaxMS != 2 ||
		summary.MeanMS != 1 || summary.P99MS < 2 || summary.P99MS > 2.04 {
		t.Fatalf("expected samples of 0 and 2 ms, got %+v", summary)
	}
}

func TestHistogramMerge(t *testing.T) {
	var a, b latencyHistogram
	if a.quantile(.99) != 0 {
		t.Fatal("expected an empty histogram to report zero")
	}
	a.add(3 * time.Millisecond)
	b.add(time.Millisecond)
	a.merge(&b)
	got := a.summary()
	if got.Count != 2 || got.MinMS != 1 || got.MaxMS != 3 || got.MeanMS != 2 || len(got.Histogram) != 2 {
		t.Fatalf("unexpected summary: %+v", got)
	}
}

func TestMeasureIncludesDrain(t *testing.T) {
	// One worker advances the clock as its in-flight operation finishes.
	now := time.Unix(100, 0)
	result := measurePhase(1, 30*time.Second, func() time.Time { return now }, func(int) (calls, error) {
		now = now.Add(32 * time.Second)
		return calls{steps: 5}, nil
	})
	if err := validateSuccessfulPhase(result, calls{steps: 5}); err != nil {
		t.Fatal(err)
	}
	if result.Attempts != 1 || result.LaunchSeconds != 30 || result.DrainSeconds != 2 ||
		result.ElapsedSeconds != 32 || result.SuccessfulTPS != 1.0/32 {
		t.Fatalf("unexpected phase: %+v", result)
	}
}

func TestMeasureCountsFailures(t *testing.T) {
	now := time.Unix(100, 0)
	result := measurePhase(1, 20*time.Second, func() time.Time { return now }, func(int) (calls, error) {
		now = now.Add(time.Second)
		if now.Unix()%2 == 0 {
			return calls{}, errors.New("unexpected failure")
		}
		return calls{steps: 1}, nil
	})
	if result.Successes != 10 || result.Failures != 10 || result.FailureRate != .5 ||
		result.AllLatency.Count != 20 || result.SuccessLatency.Count != 10 || len(result.ErrorSamples) != 8 {
		t.Fatalf("unexpected phase: %+v", result)
	}
	if err := validateSuccessfulPhase(result, calls{steps: 1}); err == nil {
		t.Fatal("expected phase with failed operations to be rejected")
	}
}

func TestValidateSuccessfulPhase(t *testing.T) {
	want := calls{steps: 1, rejects: 1, releases: 1}
	valid := phaseResult{
		Attempts: 1, Successes: 1, StepCallbacks: 1, RejectCallbacks: 1, ReleaseCallbacks: 1,
		AllLatency: latencySummary{Count: 1}, SuccessLatency: latencySummary{Count: 1},
	}
	if err := validateSuccessfulPhase(valid, want); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		edit func(*phaseResult)
	}{
		{"empty", func(r *phaseResult) { *r = phaseResult{} }},
		{"missing sample", func(r *phaseResult) { r.AllLatency.Count-- }},
		{"missing success latency", func(r *phaseResult) { r.SuccessLatency.Count-- }},
		{"missing step", func(r *phaseResult) { r.StepCallbacks-- }},
		{"missing rejection", func(r *phaseResult) { r.RejectCallbacks-- }},
		{"missing release", func(r *phaseResult) { r.ReleaseCallbacks-- }},
		{"duplicate release", func(r *phaseResult) { r.ReleaseCallbacks++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := valid
			tc.edit(&result)
			if err := validateSuccessfulPhase(result, want); err == nil {
				t.Fatal("invalid phase accepted")
			}
		})
	}
}

func TestConcurrentSaga(t *testing.T) {
	t.Setenv("SEATA_STATE_MACHINE_RESOURCES", "[invalid-glob")
	for _, scenario := range []string{"linear", rejectionScenario} {
		t.Run(scenario, func(t *testing.T) {
			workers := prepare(t, scenario, 5, 4)
			// Close the launch window only after every worker has entered
			// its final operation, independently of scheduler speed.
			const iterations = 20
			var clock atomic.Int64
			now := func() time.Time { return time.Unix(clock.Load(), 0) }
			var final sync.WaitGroup
			final.Add(len(workers))
			counts := make([]int, len(workers))
			result := measurePhase(len(workers), time.Second, now, func(i int) (calls, error) {
				counts[i]++
				w := workers[i]
				err := w.run()
				if counts[i] == iterations {
					final.Done()
					final.Wait()
					clock.Store(1)
				}
				return w.got, err
			})
			if err := validateSuccessfulPhase(result, workers[0].want); err != nil {
				t.Fatal(err)
			}
			if result.Attempts != uint64(len(workers)*iterations) {
				t.Fatalf("unexpected operation count: %d", result.Attempts)
			}
		})
	}
	if os.Getenv("SEATA_STATE_MACHINE_RESOURCES") != "[invalid-glob" {
		t.Fatal("resource environment was not restored")
	}
}

func TestLoadGOMAXPROCS(t *testing.T) {
	fs := flag.NewFlagSet("saga", flag.ContinueOnError)
	override := registerGOMAXPROCS(fs)
	previous := runtime.GOMAXPROCS(0)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })

	// Simulate -cpu=1,2 with a single flag registration for both runs.
	for _, cpu := range []int{1, 2} {
		runtime.GOMAXPROCS(cpu)
		if got := loadGOMAXPROCS(t, *override); got != cpu {
			t.Fatalf("GOMAXPROCS = %d, want current -cpu value %d", got, cpu)
		}
	}
	t.Run("explicit override", func(t *testing.T) {
		if err := fs.Parse([]string{"-saga.gomaxprocs=1"}); err != nil {
			t.Fatal(err)
		}
		if got := loadGOMAXPROCS(t, *override); got != 1 {
			t.Fatalf("GOMAXPROCS = %d, want 1", got)
		}
	})
	if got := runtime.GOMAXPROCS(0); got != 2 {
		t.Fatalf("GOMAXPROCS after cleanup = %d, want 2", got)
	}
}

func TestGOMAXPROCSFlagRange(t *testing.T) {
	fs := flag.NewFlagSet("saga", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	override := registerGOMAXPROCS(fs)
	for _, value := range []string{"-1", "0", "2147483648", "4294967297"} {
		if err := fs.Parse([]string{"-saga.gomaxprocs=" + value}); err == nil {
			t.Errorf("accepted -saga.gomaxprocs=%s", value)
		}
	}
	// Check the upper bound without allocating runtime resources for it.
	if err := fs.Parse([]string{"-saga.gomaxprocs=2147483647"}); err != nil || *override != math.MaxInt32 {
		t.Fatalf("MaxInt32 parsed as %d, err = %v", *override, err)
	}
}

func TestValidateLoadFlags(t *testing.T) {
	workers, steps := *concurrencyFlag, *stepsFlag
	warmup, duration, output, scenario := *warmupFlag, *durationFlag, *outputFlag, *scenarioFlag
	t.Cleanup(func() {
		*concurrencyFlag, *stepsFlag = workers, steps
		*warmupFlag, *durationFlag, *outputFlag, *scenarioFlag = warmup, duration, output, scenario
	})
	dir := t.TempDir()
	existing := filepath.Join(dir, "existing.json")
	if err := os.WriteFile(existing, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		edit func()
		want string
	}{
		{"valid limits", func() { *concurrencyFlag, *stepsFlag = 256, 100 }, ""},
		{"rejection with release", func() { *scenarioFlag = rejectionScenario }, ""},
		{"compensation alias", func() { *scenarioFlag = "compensation" }, ""},
		{"zero workers", func() { *concurrencyFlag = 0 }, "saga.concurrency"},
		{"too many workers", func() { *concurrencyFlag = 257 }, "saga.concurrency"},
		{"negative warmup", func() { *warmupFlag = -time.Second }, "warmup"},
		{"zero duration", func() { *durationFlag = 0 }, "duration"},
		{"zero steps", func() { *stepsFlag = 0 }, "saga.steps"},
		{"too many steps", func() { *stepsFlag = 101 }, "saga.steps"},
		{"unknown scenario", func() { *scenarioFlag = "choice" }, "saga.scenario"},
		{"existing output", func() { *outputFlag = existing }, "already exists"},
		{"missing directory", func() { *outputFlag = filepath.Join(dir, "missing", "out.json") }, "result directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			*concurrencyFlag, *stepsFlag = 1, 1
			*warmupFlag, *durationFlag, *outputFlag, *scenarioFlag = 0, time.Second, filepath.Join(dir, "out.json"), "linear"
			tc.edit()
			err := validateLoadFlags()
			if tc.want == "" && err == nil {
				return
			}
			if tc.want == "" || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validation error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestWriteJSONDoesNotOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "result.json")
	report := loadReport{SchemaVersion: 1, Status: "failed", Warmup: &phaseResult{Failures: 1}}
	if err := writeJSON(path, report); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(path, "second"); err == nil {
		t.Fatal("expected existing result to be preserved")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got loadReport
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != "failed" || got.Warmup == nil || got.Warmup.Failures != 1 || got.Measurement != nil {
		t.Fatalf("unexpected report: %+v", got)
	}
}
