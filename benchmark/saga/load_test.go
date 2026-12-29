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
	"flag"
	"fmt"
	"math"
	"math/bits"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	loadFlag        = flag.Bool("saga.load", false, "Enable timed local Saga load")
	concurrencyFlag = flag.Int("saga.concurrency", 1, "Number of state machine workers")
	gomaxprocsFlag  = registerGOMAXPROCS(flag.CommandLine)
	warmupFlag      = flag.Duration("saga.warmup", 10*time.Second, "Warm-up launch window")
	durationFlag    = flag.Duration("saga.duration", 30*time.Second, "Measured launch window")
	outputFlag      = flag.String("saga.output", "", "JSON result path")
	scenarioFlag    = flag.String("saga.scenario", "linear", "Workload: linear or "+rejectionScenario)
	stepsFlag       = flag.Int("saga.steps", 5, "ServiceTask count for linear workloads")
)

// Zero means the flag was omitted. Go sets GOMAXPROCS separately for each
// -cpu run, after package initialization.
func registerGOMAXPROCS(fs *flag.FlagSet) *int {
	var override int
	fs.Func("saga.gomaxprocs", "Override the current -cpu setting for timed load", func(value string) error {
		// The runtime stores GOMAXPROCS as an int32 even on 64-bit systems.
		n, err := strconv.ParseInt(value, 0, 32)
		if err != nil || n < 1 {
			return fmt.Errorf("must be between 1 and %d", math.MaxInt32)
		}
		override = int(n)
		return nil
	})
	return &override
}

func loadGOMAXPROCS(t *testing.T, override int) int {
	if override > 0 {
		previous := runtime.GOMAXPROCS(override)
		t.Cleanup(func() { runtime.GOMAXPROCS(previous) })
	}
	return runtime.GOMAXPROCS(0)
}

func validateLoadFlags() error {
	if *concurrencyFlag < 1 || *concurrencyFlag > 256 {
		return fmt.Errorf("saga.concurrency must be between 1 and 256")
	}
	if *scenarioFlag != "linear" && *scenarioFlag != rejectionScenario && *scenarioFlag != "compensation" {
		return fmt.Errorf("saga.scenario must be linear or %s", rejectionScenario)
	}
	if *stepsFlag < 1 || *stepsFlag > 100 {
		return fmt.Errorf("saga.steps must be between 1 and 100")
	}
	if *warmupFlag < 0 || *durationFlag <= 0 {
		return fmt.Errorf("warmup must be nonnegative and duration must be positive")
	}
	if *outputFlag != "" {
		if info, err := os.Stat(filepath.Dir(*outputFlag)); err != nil || !info.IsDir() {
			return fmt.Errorf("result directory does not exist: %s", filepath.Dir(*outputFlag))
		}
		if _, err := os.Lstat(*outputFlag); err == nil {
			return fmt.Errorf("result path already exists: %s", *outputFlag)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("check result path: %w", err)
		}
	}
	return nil
}

// Fixed memory, with 64 subdivisions per power of two. Quantiles return the
// bucket upper bound, at most 1/64 above an observation (exact below 64 ns).
// Memory use does not grow with the number of completed executions.
type latencyHistogram struct {
	buckets [4096]uint64
	count   uint64
	sumNS   uint64
	minNS   uint64
	maxNS   uint64
}

func bucketIndex(ns uint64) int {
	if ns < 64 {
		return int(ns)
	}
	exponent := bits.Len64(ns) - 1
	return 64 + (exponent-6)*64 + int((ns-(uint64(1)<<exponent))>>(exponent-6))
}

func bucketUpper(index int) uint64 {
	if index < 64 {
		return uint64(index)
	}
	exponent := 6 + (index-64)/64
	subdivision := uint64((index - 64) % 64)
	return (uint64(1) << exponent) + ((subdivision + 1) << (exponent - 6)) - 1
}

func (h *latencyHistogram) add(d time.Duration) {
	if d < 0 {
		d = 0
	}
	ns := uint64(d)
	h.buckets[bucketIndex(ns)]++
	if h.count == 0 || ns < h.minNS {
		h.minNS = ns
	}
	if ns > h.maxNS {
		h.maxNS = ns
	}
	h.count++
	h.sumNS += ns
}

func (h *latencyHistogram) merge(other *latencyHistogram) {
	if other.count == 0 {
		return
	}
	if h.count == 0 || other.minNS < h.minNS {
		h.minNS = other.minNS
	}
	if other.maxNS > h.maxNS {
		h.maxNS = other.maxNS
	}
	h.count += other.count
	h.sumNS += other.sumNS
	for i, count := range other.buckets {
		h.buckets[i] += count
	}
}

func (h *latencyHistogram) quantile(q float64) float64 {
	if h.count == 0 {
		return 0
	}
	target := uint64(math.Ceil(float64(h.count) * q))
	var total uint64
	for i, count := range h.buckets {
		total += count
		if count != 0 && total >= target {
			return float64(bucketUpper(i)) / 1e6
		}
	}
	return float64(h.maxNS) / 1e6
}

type histogramBin struct {
	UpperNS uint64 `json:"upper_ns"`
	Count   uint64 `json:"count"`
}

type latencySummary struct {
	Count     uint64         `json:"count"`
	MeanMS    float64        `json:"mean_ms"`
	MinMS     float64        `json:"min_ms"`
	P50MS     float64        `json:"p50_ms"`
	P95MS     float64        `json:"p95_ms"`
	P99MS     float64        `json:"p99_ms"`
	MaxMS     float64        `json:"max_ms"`
	Histogram []histogramBin `json:"histogram"`
}

func (h *latencyHistogram) summary() latencySummary {
	summary := latencySummary{Count: h.count, MinMS: float64(h.minNS) / 1e6,
		MaxMS: float64(h.maxNS) / 1e6, P50MS: h.quantile(.50), P95MS: h.quantile(.95), P99MS: h.quantile(.99)}
	if h.count > 0 {
		summary.MeanMS = float64(h.sumNS) / float64(h.count) / 1e6
	}
	for i, count := range h.buckets {
		if count != 0 {
			summary.Histogram = append(summary.Histogram, histogramBin{UpperNS: bucketUpper(i), Count: count})
		}
	}
	return summary
}

type workerStats struct {
	successes uint64
	failures  uint64
	all       latencyHistogram
	success   latencyHistogram
	calls     calls
	samples   []string
}

type phaseResult struct {
	StartedAt        time.Time      `json:"started_at"`
	FinishedAt       time.Time      `json:"finished_at"`
	LaunchSeconds    float64        `json:"launch_seconds"`
	ElapsedSeconds   float64        `json:"elapsed_seconds"`
	DrainSeconds     float64        `json:"drain_seconds"`
	Attempts         uint64         `json:"attempts"`
	Successes        uint64         `json:"successes"`
	Failures         uint64         `json:"failures"`
	FailureRate      float64        `json:"failure_rate"`
	SuccessfulTPS    float64        `json:"successful_tps"`
	AllLatency       latencySummary `json:"latency_all"`
	SuccessLatency   latencySummary `json:"latency_success"`
	ErrorSamples     []string       `json:"error_samples"`
	StepCallbacks    uint64         `json:"step_callbacks"`
	RejectCallbacks  uint64         `json:"reject_callbacks"`
	ReleaseCallbacks uint64         `json:"release_callbacks"`
}

// Gate the workers together. Once the launch window closes, include all
// in-flight operations and their drain time in the throughput denominator.
func measurePhase(concurrency int, duration time.Duration, now func() time.Time, operation func(int) (calls, error)) phaseResult {
	workers := make([]workerStats, concurrency)
	var ready, finished sync.WaitGroup
	ready.Add(concurrency)
	finished.Add(concurrency)
	gate := make(chan struct{})
	var deadline time.Time
	for i := range workers {
		go func(index int) {
			defer finished.Done()
			stats := &workers[index]
			ready.Done()
			<-gate
			for {
				start := now()
				if !start.Before(deadline) {
					return
				}
				got, err := operation(index)
				elapsed := now().Sub(start)
				stats.calls.steps += got.steps
				stats.calls.rejects += got.rejects
				stats.calls.releases += got.releases
				stats.all.add(elapsed)
				if err == nil {
					stats.successes++
					stats.success.add(elapsed)
				} else {
					stats.failures++
					if len(stats.samples) < 8 {
						stats.samples = append(stats.samples, err.Error())
					}
				}
			}
		}(i)
	}
	ready.Wait()
	start := now()
	deadline = start.Add(duration)
	close(gate)
	finished.Wait()
	end := now()
	result := phaseResult{
		StartedAt: start.UTC(), FinishedAt: end.UTC(),
		LaunchSeconds: duration.Seconds(), ElapsedSeconds: end.Sub(start).Seconds(),
	}
	var all, success latencyHistogram
	for i := range workers {
		stats := &workers[i]
		result.Successes += stats.successes
		result.Failures += stats.failures
		all.merge(&stats.all)
		success.merge(&stats.success)
		result.StepCallbacks += stats.calls.steps
		result.RejectCallbacks += stats.calls.rejects
		result.ReleaseCallbacks += stats.calls.releases
		for _, sample := range stats.samples {
			if len(result.ErrorSamples) < 8 {
				result.ErrorSamples = append(result.ErrorSamples, sample)
			}
		}
	}
	result.Attempts = result.Successes + result.Failures
	if result.Attempts > 0 {
		result.FailureRate = float64(result.Failures) / float64(result.Attempts)
	}
	if result.ElapsedSeconds > 0 {
		result.SuccessfulTPS = float64(result.Successes) / result.ElapsedSeconds
	}
	if end.After(deadline) {
		result.DrainSeconds = end.Sub(deadline).Seconds()
	}
	result.AllLatency, result.SuccessLatency = all.summary(), success.summary()
	return result
}

func writeJSON(path string, value interface{}) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".saga-result-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	encodeErr := encoder.Encode(value)
	closeErr := file.Close()
	if encodeErr != nil {
		return encodeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Link(file.Name(), path)
}

func validateSuccessfulPhase(result phaseResult, want calls) error {
	if result.Failures != 0 || result.Successes == 0 {
		return fmt.Errorf("phase had %d successes and %d failures: %v", result.Successes, result.Failures, result.ErrorSamples)
	}
	if result.Attempts != result.Successes || result.AllLatency.Count != result.Attempts || result.SuccessLatency.Count != result.Successes {
		return fmt.Errorf("latency sample counts do not match execution counts")
	}
	if result.StepCallbacks != result.Successes*want.steps ||
		result.RejectCallbacks != result.Successes*want.rejects ||
		result.ReleaseCallbacks != result.Successes*want.releases {
		return fmt.Errorf("callback counts do not match %d executions: steps=%d rejects=%d releases=%d",
			result.Successes, result.StepCallbacks, result.RejectCallbacks, result.ReleaseCallbacks)
	}
	return nil
}

type runMetadata struct {
	TimestampUTC     time.Time `json:"timestamp_utc"`
	GitCommit        string    `json:"git_commit,omitempty"`
	WorkingTreeDirty *bool     `json:"working_tree_dirty"`
	GoVersion        string    `json:"go_version"`
	GOOS             string    `json:"goos"`
	GOARCH           string    `json:"goarch"`
	NumCPU           int       `json:"num_cpu"`
}

func collectMetadata() runMetadata {
	meta := runMetadata{TimestampUTC: time.Now().UTC(), GoVersion: runtime.Version(),
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, NumCPU: runtime.NumCPU()}
	if commit, err := exec.Command("git", "rev-parse", "HEAD").Output(); err == nil {
		meta.GitCommit = strings.TrimSpace(string(commit))
	}
	if status, err := exec.Command("git", "--no-optional-locks", "status", "--porcelain").Output(); err == nil {
		dirty := len(status) != 0
		meta.WorkingTreeDirty = &dirty
	}
	return meta
}

type loadReport struct {
	SchemaVersion    int          `json:"schema_version"`
	Scenario         string       `json:"scenario"`
	Steps            int          `json:"steps,omitempty"`
	Concurrency      int          `json:"concurrency"`
	WorkerCount      int          `json:"worker_count"`
	GOMAXPROCS       int          `json:"gomaxprocs"`
	PercentileMethod string       `json:"percentile_method"`
	Metadata         runMetadata  `json:"metadata"`
	Warmup           *phaseResult `json:"warmup"`
	Measurement      *phaseResult `json:"measurement"`
	Status           string       `json:"status"`
}

func TestSagaLoad(t *testing.T) {
	if !*loadFlag {
		t.Skip("enable with -saga.load")
	}
	if err := validateLoadFlags(); err != nil {
		t.Fatal(err)
	}
	procs := loadGOMAXPROCS(t, *gomaxprocsFlag)
	scenario := *scenarioFlag
	if scenario == "compensation" {
		scenario = rejectionScenario
	}
	workers := prepare(t, scenario, *stepsFlag, *concurrencyFlag)
	operation := func(index int) (calls, error) {
		w := workers[index]
		err := w.run()
		return w.got, err
	}
	result := loadReport{
		SchemaVersion: 1, Scenario: scenario, Concurrency: *concurrencyFlag,
		WorkerCount: len(workers), GOMAXPROCS: procs,
		PercentileMethod: "histogram upper bound; <=1.5625% relative bucket width; exact below 64ns",
		Metadata:         collectMetadata(), Status: "failed",
	}
	if result.Scenario == "linear" {
		result.Steps = *stepsFlag
	}
	// Preserve failed phases as well as successful measurements.
	defer func() {
		if *outputFlag != "" {
			if err := writeJSON(*outputFlag, result); err != nil {
				t.Errorf("write result: %v", err)
			}
		}
	}()
	if *warmupFlag > 0 {
		fmt.Println("SAGA_PHASE=warmup")
		warmup := measurePhase(len(workers), *warmupFlag, time.Now, operation)
		result.Warmup = &warmup
		if err := validateSuccessfulPhase(warmup, workers[0].want); err != nil {
			t.Fatalf("warm-up validation failed: %v", err)
		}
	}
	fmt.Println("SAGA_PHASE=measurement")
	measurement := measurePhase(len(workers), *durationFlag, time.Now, operation)
	result.Measurement = &measurement
	t.Logf("scenario=%s workers=%d GOMAXPROCS=%d success=%d failure=%d TPS=%.2f mean=%.3fms P50=%.3fms P95=%.3fms P99=%.3fms drain=%.3fs",
		result.Scenario, result.WorkerCount, result.GOMAXPROCS, measurement.Successes, measurement.Failures,
		measurement.SuccessfulTPS, measurement.SuccessLatency.MeanMS, measurement.SuccessLatency.P50MS,
		measurement.SuccessLatency.P95MS, measurement.SuccessLatency.P99MS, measurement.DrainSeconds)
	t.Logf("steps=%d rejects=%d releases=%d", measurement.StepCallbacks, measurement.RejectCallbacks, measurement.ReleaseCallbacks)
	if err := validateSuccessfulPhase(measurement, workers[0].want); err != nil {
		t.Fatalf("measured phase validation failed: %v", err)
	}
	result.Status = "passed"
}
