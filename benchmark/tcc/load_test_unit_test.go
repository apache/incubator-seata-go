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

package tccbench

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

func TestMeasureExactOperationCountWithIndependentWorkers(t *testing.T) {
	var calls atomic.Uint64
	result := measure(8, 0, 1000, func() error {
		calls.Add(1)
		return nil
	})
	if got := calls.Load(); got != 1000 {
		t.Fatalf("operation called %d times, want 1000", got)
	}
	if result.Successes != 1000 || result.Failures != 0 || result.AllLatency.Count != 1000 {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestMeasureCountsFailuresAndSamples(t *testing.T) {
	var calls atomic.Uint64
	wantErr := errors.New("expected failure")
	result := measure(4, 0, 20, func() error {
		if calls.Add(1)%2 == 0 {
			return fmt.Errorf("%w", wantErr)
		}
		return nil
	})
	if result.Successes != 10 || result.Failures != 10 || result.FailureRate != 0.5 {
		t.Fatalf("unexpected counts: %+v", result)
	}
	if len(result.ErrorSamples) != 8 {
		t.Fatalf("captured %d error samples, want bounded 8", len(result.ErrorSamples))
	}
}

func TestMeasureTimedPhaseIncludesDrain(t *testing.T) {
	const duration = 30 * time.Second
	const drain = 2 * time.Second
	start := time.Unix(100, 0)
	var offset atomic.Int64
	var calls atomic.Uint64
	inFlight := make(chan struct{})
	release := make(chan struct{})
	done := make(chan phaseResult, 1)

	go func() {
		done <- measurePhase(1, duration, 0, func() error {
			if calls.Add(1) == 1 {
				close(inFlight)
				<-release
			}
			return nil
		}, phaseTiming{now: func() time.Time {
			return start.Add(time.Duration(offset.Load()))
		}})
	}()
	<-inFlight
	offset.Store(int64(duration + drain))
	close(release)
	result := <-done

	if calls.Load() != 1 || result.Attempts != 1 || result.Successes != 1 {
		t.Fatalf("expected only the in-flight transaction to finish: %+v", result)
	}
	if result.LaunchSeconds != duration.Seconds() || result.DrainSeconds != drain.Seconds() ||
		result.ElapsedSeconds != (duration+drain).Seconds() ||
		result.SuccessfulTPS != 1/(duration+drain).Seconds() {
		t.Fatalf("unexpected elapsed time or throughput: %+v", result)
	}
}

func TestValidateSuccessfulPhase(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*phaseResult)
		want string
	}{
		{name: "valid"},
		{name: "zero successes", edit: func(r *phaseResult) { r.Successes = 0 }, want: "phase had"},
		{name: "failed transaction", edit: func(r *phaseResult) { r.Failures++ }, want: "phase had"},
		{name: "missing latency sample", edit: func(r *phaseResult) { r.AllLatency.Count-- }, want: "latency sample counts"},
		{name: "missing success latency", edit: func(r *phaseResult) { r.SuccessLatency.Count-- }, want: "latency sample counts"},
		{name: "missing Try", edit: func(r *phaseResult) { r.TryCallbacks-- }, want: "callback counts"},
		{name: "missing Confirm", edit: func(r *phaseResult) { r.CommitCallbacks-- }, want: "callback counts"},
		{name: "unexpected Cancel", edit: func(r *phaseResult) { r.CancelCallbacks++ }, want: "callback counts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := phaseResult{
				Attempts: 1, Successes: 1, TryCallbacks: 1, CommitCallbacks: 1,
				AllLatency: latencySummary{Count: 1}, SuccessLatency: latencySummary{Count: 1},
			}
			if tc.edit != nil {
				tc.edit(&result)
			}
			assertValidationError(t, validateSuccessfulPhase(result), tc.want)
		})
	}
}

func TestValidateLoadFlags(t *testing.T) {
	workers, procs, payload := *concurrencyFlag, *gomaxprocsFlag, *payloadFlag
	warmup, duration, output := *warmupFlag, *durationFlag, *outputFlag
	t.Cleanup(func() {
		*concurrencyFlag, *gomaxprocsFlag, *payloadFlag = workers, procs, payload
		*warmupFlag, *durationFlag, *outputFlag = warmup, duration, output
	})
	dir := t.TempDir()
	existing := filepath.Join(dir, "existing.json")
	if err := os.WriteFile(existing, nil, 0600); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(dir, "dangling.json")
	if err := os.Symlink(filepath.Join(dir, "missing.json"), dangling); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		edit func()
		want string
	}{
		{name: "valid limits", edit: func() { *concurrencyFlag, *payloadFlag = 256, 1<<20 }},
		{name: "zero workers", edit: func() { *concurrencyFlag = 0 }, want: "tcc.concurrency"},
		{name: "too many workers", edit: func() { *concurrencyFlag = 257 }, want: "tcc.concurrency"},
		{name: "invalid GOMAXPROCS", edit: func() { *gomaxprocsFlag = 0 }, want: "tcc.gomaxprocs"},
		{name: "negative warmup", edit: func() { *warmupFlag = -time.Second }, want: "warmup"},
		{name: "zero duration", edit: func() { *durationFlag = 0 }, want: "duration"},
		{name: "negative payload", edit: func() { *payloadFlag = -1 }, want: "payload-bytes"},
		{name: "oversized payload", edit: func() { *payloadFlag = (1 << 20) + 1 }, want: "payload-bytes"},
		{name: "existing output", edit: func() { *outputFlag = existing }, want: "already exists"},
		{name: "dangling output symlink", edit: func() { *outputFlag = dangling }, want: "already exists"},
		{name: "missing output directory", edit: func() { *outputFlag = filepath.Join(dir, "missing", "out.json") }, want: "result directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			*concurrencyFlag, *gomaxprocsFlag, *payloadFlag = 1, 512, 0
			*warmupFlag, *durationFlag, *outputFlag = 0, time.Second, filepath.Join(dir, "out.json")
			tc.edit()
			assertValidationError(t, validateLoadFlags(), tc.want)
		})
	}
}

func assertValidationError(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" && err == nil {
		return
	}
	if want == "" || err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("validation error = %v, want %q", err, want)
	}
}

func TestResolveCgroupV2Dir(t *testing.T) {
	const mount = "29 23 0:26 / /sys/fs/cgroup ro - cgroup2 cgroup rw"
	const subtree = "30 23 0:26 /user.slice /some\\040mount ro - cgroup2 cgroup rw"
	for _, tc := range []struct{ name, cgroup, mountinfo, want string }{
		{"private namespace", "0::/\n", mount, "/sys/fs/cgroup"},
		{"host hierarchy", "0::/system.slice/client.scope\n", mount, "/sys/fs/cgroup/system.slice/client.scope"},
		{"subtree mount", "0::/user.slice/client.scope\n", mount + "\n" + subtree, "/some mount/client.scope"},
		{"different subtree", "0::/user.slice2/client.scope\n", subtree, ""},
		{"outside namespace", "0::/..\n", mount, ""},
		{"cgroup v1", "1:cpu:/container\n", mount, ""},
		{"missing mount", "0::/\n", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveCgroupV2Dir(tc.cgroup, tc.mountinfo); got != tc.want {
				t.Fatalf("cgroup directory = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResourceSummaryPreservesEndAndPeak(t *testing.T) {
	start := resourceSnapshot{cpuUsec: 0, cpuValid: true, memory: 10, rss: 20}
	end := resourceSnapshot{cpuUsec: 1100000, cpuValid: true, memory: 12, rss: 22, goroutines: 3}
	peak := resourceSnapshot{memory: 30, rss: 40, goroutines: 5}
	got := summarizeResources(start, end, peak)
	if got.CgroupMemoryEndBytes != 12 || got.CgroupMemoryPeakBytes != 30 || got.ProcessRSSEndBytes != 22 || got.ProcessRSSPeakBytes != 40 || got.ProcessGoroutinePeak != 5 {
		t.Fatalf("incorrect end or peak: %+v", got)
	}
	if got.CgroupCPUUsageCPUSeconds == nil || *got.CgroupCPUUsageCPUSeconds != 1.1 {
		t.Fatalf("incorrect CPU usage: %+v", got.CgroupCPUUsageCPUSeconds)
	}
	end.cpuValid = false
	if got := summarizeResources(start, end, peak); got.CgroupCPUUsageCPUSeconds != nil {
		t.Fatalf("unavailable CPU usage must be null: %+v", got)
	}
}

func TestWriteJSONDoesNotOverwrite(t *testing.T) {
	path := t.TempDir() + "/result.json"
	if err := writeJSON(path, "first"); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(path, "second"); err == nil {
		t.Fatal("expected existing result to be preserved")
	}
}
