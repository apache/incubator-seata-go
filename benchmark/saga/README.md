<!--
 Licensed to the Apache Software Foundation (ASF) under one or more
 contributor license agreements.  See the NOTICE file distributed with
 this work for additional information regarding copyright ownership.
 The ASF licenses this file to You under the Apache License, Version 2.0
 (the "License"); you may not use this file except in compliance with
 the License.  You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

 Unless required by applicable law or agreed to in writing, software
 distributed under the License is distributed on an "AS IS" BASIS,
 WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 See the License for the specific language governing permissions and
 limitations under the License.
 -->

# Saga benchmark

Measure synchronous Saga state machine execution using in-process Go services
and the default no-op stores. One operation includes `Start`, instance creation,
routing, service invocation, and checks of the executed path and callback counts.

## Setup

Use Go 1.20 or later and run commands from the repository root. The benchmark
runs locally without a database, Seata Server, or client configuration. It clears
`SEATA_STATE_MACHINE_RESOURCES` during setup and restores it during cleanup.
Keep `benchmark/saga/` free of `config.yaml`. The engine automatically reads that
file after applying configuration options, so setup stops if it finds one.

Each worker owns an engine, a local service, and counters reset on every call.
Workers share a state machine definition. Setup registers it and runs each worker
once serially to populate method and exception caches before timing begins.
This preflight also runs with zero timed warm-up. SDK logging is disabled
during the run to keep expected rejection logs out of the measurements.

## Run

Run the smoke tests, unit tests, and race checks. The race detector requires
CGO and a supported C toolchain.

```bash
go test ./benchmark/saga/...
go test -race -count=10 ./benchmark/saga/...
go test -race -run '^$' -bench=Parallel -benchtime=100x ./benchmark/saga
```

Run all Go benchmarks with allocation metrics, then repeat at fixed scheduler
parallelism. Quoting dotted arguments also keeps them intact in PowerShell.

```bash
go test '-bench=.' -benchmem ./benchmark/saga
go test -run '^$' '-bench=.' -benchmem '-cpu=1,2,4,8' -count=3 ./benchmark/saga
```

- `BenchmarkSaga/Linear/{1,5,10}` executes the named number of local
  ServiceTasks and checks that the machine reaches `Done` with status `SU`.
- `BenchmarkSagaParallel/Linear/5` runs the same five tasks with
  `b.RunParallel` and one worker per GOMAXPROCS.
- `BenchmarkSaga/RejectionWithReleaseCallback` reserves once and verifies the
  expected error on `Reject`. The machine must enter `CompensationTrigger` via
  `Catch`, call `Release` exactly once and finish. The engine can clear the
  handled error before returning.

### Timed load

`TestSagaLoad` skips unless explicitly enabled. Run one scenario at a time.
These examples use four workers, a 500 ms warm-up and a two-second measurement.

```bash
go test -run '^TestSagaLoad$' -v -count=1 -timeout=1m ./benchmark/saga -args '-saga.load' '-saga.concurrency=4' '-saga.gomaxprocs=4' '-saga.scenario=linear' '-saga.warmup=500ms' '-saga.duration=2s'
go test -run '^TestSagaLoad$' -v -count=1 -timeout=1m ./benchmark/saga -args '-saga.load' '-saga.concurrency=4' '-saga.gomaxprocs=4' '-saga.scenario=rejection-with-release-callback' '-saga.warmup=500ms' '-saga.duration=2s'
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `-saga.load` | false | Enable timed load |
| `-saga.scenario` | linear | `linear` or `rejection-with-release-callback` (also accepts `compensation` as an alias) |
| `-saga.steps` | 5 | Linear chain length, 1–100. The rejection path is fixed. |
| `-saga.concurrency` | 1 | Number of closed-loop workers, 1–256 |
| `-saga.gomaxprocs` | Current Go test setting | Override scheduler parallelism for timed load (1–2147483647), independent of worker count |
| `-saga.warmup` | 10s | Warm-up launch window, 0 to disable |
| `-saga.duration` | 30s | Positive measurement launch window |
| `-saga.output` | empty | Optional JSON report path |

Omit `-saga.gomaxprocs` to follow Go's `-cpu` setting for each run. The following
command reports `GOMAXPROCS=1` and then `GOMAXPROCS=2` with four workers in both
runs. Adding `'-saga.gomaxprocs=3'` after `-args` sets both runs to 3.

```bash
go test -run '^TestSagaLoad$' -v -count=1 '-cpu=1,2' ./benchmark/saga -args '-saga.load' '-saga.concurrency=4' '-saga.warmup=0' '-saga.duration=1s'
```

For a JSON report, append e.g. `'-saga.output=/absolute/path/saga-c4-r1.json'`.
Use an existing directory on a filesystem supporting hard links and a fresh
filename for every run. Relative paths resolve from the package directory.
The report includes source and runtime metadata, settings, separate warm-up
and measurement results, callback counts, error samples, and histograms for
all attempts and successful executions. Failed phases are preserved.

## Result interpretation

- A success means the execution matched the selected scenario. For the rejection
  path, TPS counts completed executions with the expected release callback.
  Missing or duplicate callbacks, unexpected errors and unfinished machines fail
  the run. The linear path also requires a successful terminal state.
- Timed workers stop launching at the deadline and drain in-flight calls.
  `successful_tps` divides successful executions by elapsed seconds including
  drain time. Warm-up samples are excluded from the measurement.
- `saga/s` measures aggregate throughput. Parallel `ns/op` divides wall time
  by the operation count. Percentiles measure individual calls with the TCC
  histogram method, using bucket upper bounds with at most 1/64 relative
  bucket width and exact values below 64 ns.
- Compare repetitions with the same Go version, hardware, CPU limits, worker
  count and scenario. Run profiling and race checks separately.

## Known limitations

- The default engine parses Choice definitions but registers only a ServiceTask
  handler. The router reads the selected choice from the process context and
  the default execution path lacks a handler to evaluate and set it. A Choice
  can therefore end early. This suite defers Choice measurements.
- A single release callback cannot establish business state recovery or the
  order of multiple compensations. The current no-op store leaves state IDs
  empty, and the original error remains in the process context during release.
  The engine reports machine status `UN` and compensation status `FA`. Only the
  following opt-in test checks those exact values, so changes in error handling
  can be assessed independently of the benchmarks and smoke tests.

  ```bash
  go test -run '^TestNoopStoreRejectionStatus$' -count=1 ./benchmark/saga -args '-saga.check-noop-status'
  ```

- On systems with coarse clock resolution, multiple calls can finish within
  one clock tick. Zero percentiles reflect that resolution. Use aggregate
  throughput and allocation metrics on these systems.
