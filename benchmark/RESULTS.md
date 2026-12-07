# Benchmark results

Every number in this file was measured by the scripts in this directory, on the
machine named with each measurement, or is computed from such numbers where the
text says so. Nothing is estimated. The file is generated: `go run ./benchmark report`
writes it from the raw measurements in `benchmark/results/`.

The numbers describe these workloads on this machine: short Verilator simulations
of a small SoC, run by a few workers in containers on one laptop. They say nothing
about other designs, other simulators or a real compute farm.

## One regression, four ways

Measured on 2026-12-07. Machine: Apple M5, 10 cores (4 super and 6 efficiency), 16 GB of memory, macOS 26.5.1, on mains power. Docker 29.7.2 with 10 CPUs and 7.7 GB of memory. go1.27.2. The commit that was measured was not recorded.

The machine was not reserved for the benchmark. What else it was doing, sampled over
5 seconds just before each measurement started:

* (a): 81% of the processors idle, busiest process `BTLEServer` at 98% of one core, 42% of memory free
* (b) to (d), repetition 1: 76% of the processors idle, busiest process `BTLEServer` at 98% of one core, 33% of memory free
* (b) to (d), repetition 2: 81% of the processors idle, busiest process `BTLEServer` at 97% of one core, 35% of memory free
* (b) to (d), repetition 3: 87% of the processors idle, busiest process `BTLEServer` at 98% of one core, 34% of memory free

The regression is all 8 tests with 250 seeds each: 2,000 jobs, each about one second of
simulation. Half the tests run on the SoC model and half on the SHA-256 model.

* **(a) Sequential baseline.** `tidepool harness sweep` in the worker image: one job
  after another, no coordinator, no cache. This stands for a script that runs the
  tests in a loop.
* **(b) tidepool, cold cache.** A fresh stack with 4 workers and an empty cache.
* **(c) tidepool, warm cache after an edit.** The same regression again after a
  comment line was added to `dut/rv-secure-boot-soc/rtl/uart.v`, a file that only the SoC model contains.
* **(d) tidepool, warm cache, nothing changed.** The same regression once more.

Wall-clock for (a) is from the first job to the last, including compiling the two
models. For (b) to (d) it is from the submission to the last result, by the
coordinator's clock; (b) includes compiling the models, (c) recompiling the SoC model.
Starting the containers is not included in any of them.

| | Configuration | Wall-clock | Individual runs | Jobs simulated | Jobs from the cache | Against (a) |
|---|---|---|---|---|---|---|
| (a) | Sequential, one job at a time, no cache | 2012.4 s (33.5 min) | 2012.4 s | 2,000 | no cache | 1.0x |
| (b) | tidepool, 4 workers, cold cache | 585.8 s (9.8 min) | 585.8, 595.1, 575.9 s | 2,000 | 0 (0.0%) | 3.4x faster |
| (c) | tidepool, 4 workers, warm cache after editing `uart.v` | 301.0 s (5.0 min) | 301.0, 312.2, 286.6 s | 1,000 | 1,000 (50.0%) | 6.7x faster |
| (d) | tidepool, 4 workers, warm cache, nothing changed | 3.6 s | 4.1, 3.6, 3.5 s | 0 | 2,000 (100.0%) | about 560x faster |

Where a configuration was run more than once, the wall-clock is the median. (b), (c) and
(d) were each run 3 times, every time on a freshly started stack. (a) was run once.
One sequential run took 2012.4 s (33.5 min). Three times that is 101 minutes, and the runs of (b) to (d) took
44 minutes together: 145 minutes, past the two hours set for the whole benchmark. (a) is a
single measurement and should be read as one: there is no second run to show how much
it varies.

### Where the time went

Queue wait is from a job being queued to a worker taking it. Cache lookup is from
there to the coordinator's answer: the worker hashing the test's source files, and one
request. Simulation is the simulator's own run time.

| | (a) sequential | (b) | (c) | (d) |
|---|---|---|---|---|
| Wall-clock | 2012.4 s (33.5 min) | 585.8 s (9.8 min) | 301.0 s (5.0 min) | 3.6 s |
| Jobs simulated | 2,000 | 2,000 | 1,000 | 0 |
| Simulation, summed over the jobs | 1997.3 s (33.3 min) | 2293.8 s (38.2 min) | 1169.0 s (19.5 min) | 0.0 s |
| Simulation per simulated job, mean | 1.00 s | 1.15 s | 1.17 s | none ran |
| Compiling the models | 3.7 s | 5.4 s | 2.8 s | 0.0 s |
| Workers waiting for another worker's compile | no workers | 16.4 s | 7.8 s | 0.0 s |
| Cache lookup, summed over the jobs | no cache | 8.6 s | 8.9 s | 9.5 s |
| Cache lookup per job, median | no cache | 4.0 ms | 3.9 ms | 5.0 ms |
| Queue wait per job, median | no queue | 299.1 s (5.0 min) | 150.6 s (2.5 min) | 1.9 s |
| Queue wait per job, 95th percentile | no queue | 556.2 s (9.3 min) | 285.7 s (4.8 min) | 3.4 s |

Each tidepool column shows the run whose wall-clock is the median of its configuration.

Compiling the models, in every run: (b) 5.4, 5.1, 5.0 s; (c) 2.8, 2.9, 0.2 s.
The compile step goes through `ccache`, which the Verilator image contains and which
keeps compiled objects inside each container. A comment line changes none of the C++
that Verilator generates. So the recompile in (c) takes a fraction of a second if the
first SoC job goes to the worker that compiled the SoC model in (b), and longer if it
goes to another worker.
The benchmark does not control or record which worker that is.

### What the numbers say

**Running in parallel: 3.4x with 4 workers.** 4 workers cannot be more than 4 times faster
than one. Where the rest went can be read from the table.
A simulation takes longer when 4 run at once: 1.15 s per job in (b) against 1.00 s
in (a), 15% more. The benchmark does not show why; on a laptop the usual suspects are
cores that are not all equally fast and simulators competing for memory and cache.
The 2293.8 s (38.2 min) of simulation in (b), spread evenly over
4 workers, would take 573.4 s (9.6 min); the run took 585.8 s (9.8 min). The other 12.4 s are compiling the
models at the start, while the other workers wait, and the steps around each job:
lease, cache lookup, starting the simulator, uploading the log.

**The cache after an edit: 50.0% of the jobs skipped, 49% of the time saved.** Editing `uart.v`
changed the SoC model, so the 1,000 SoC jobs ran again; the 1,000 SHA-256 jobs were answered
from the cache. (c) took 301.0 s (5.0 min) against 585.8 s (9.8 min) for (b). The saving follows the hit
rate, and the hit rate follows how much of the design an edit touches. This edit
was chosen to touch half of the tests. An edit to a file every test uses would leave
nothing to reuse, and the whole regression would run again.

**Nothing changed: 3.6 s for 2,000 jobs.** No simulation runs and no model is compiled. What is left
is one lease and one cache lookup per job; the lookup takes 5.0 ms at the median. This is
the floor for a regression of this size on this stack.

**What the cache costs when it does not help.** In (b) every job asks the cache and
none gets an answer. The lookups add up to 8.6 s, which is 0.4% of the time the 4 workers
had between them during the run.

**Queue wait is the backlog, not overhead.** All 2,000 jobs are queued at the same moment
and 4 workers take them in turn, so how long a job waits depends on its place in the
queue. The median wait in (b) is 299.1 s (5.0 min), 51% of the 585.8 s (9.8 min) the run took.

## Priority scheduling

Measured on 2026-12-07. Machine: Apple M5, 10 cores, 16 GB of memory, macOS 26.5.1, power source not recorded. Docker 29.7.2 with 10 CPUs and 7.7 GB of memory. go1.27.2. The commit that was measured was not recorded.

A nightly regression of 500 jobs is submitted to 4 workers. When 100 of its jobs are
done, a premerge regression of 50 jobs is submitted. Every job simulates for about one
second and none comes from the cache. The experiment is run with priorities on and
with priorities off (nightly delay 0, which makes the queue first come, first served).
The premerge time is from the submission of the premerge regression to its last
result, by the coordinator's clock.

| Priorities | Run | Premerge: submission to last result | Premerge: median wait in queue | Nightly jobs done when premerge finished | Nightly: submission to last result |
|---|---|---|---|---|---|
| on (nightly delay 15 minutes) | 1 | 16.3 s | 8.0 s | 105 of 500 | 168.0 s |
| on (nightly delay 15 minutes) | 2 | 15.8 s | 7.7 s | 105 of 500 | 166.6 s |
| on (nightly delay 15 minutes) | 3 | 16.2 s | 8.0 s | 105 of 500 | 172.2 s |
| off | 1 | 131.5 s | 123.6 s | 500 of 500 | 146.9 s |
| off | 2 | 130.6 s | 122.6 s | 500 of 500 | 150.6 s |
| off | 3 | 134.8 s | 126.4 s | 500 of 500 | 149.4 s |

With priorities on (nightly delay 15 minutes), the median of 3 runs is 16.2 s for the premerge regression and 168.0 s for the nightly one.
With priorities off, the median of 3 runs is 131.5 s for the premerge regression and 149.4 s for the nightly one.

What the numbers say:

* With priorities off, the premerge regression waits behind every nightly job that was queued
  before it, and finishes when the nightly regression is done: 131.5 s after it was submitted.
* With priorities on, it waits only for the jobs that are already running, and finishes in
  16.2 s. That is 8.1 times sooner. It cannot get much shorter: 4 workers still have to
  run its 50 one-second jobs.
* The time is not free. The same workers do both regressions, so with priorities on the
  nightly regression finishes 18.6 s later (168.0 s against 149.4 s): the premerge jobs are run in
  the middle of it instead of after it. The total amount of work is the same in both modes.

## Flaky detection against the fault injector's record

Measured on 2026-12-07. Machine: Apple M5, 10 cores (4 super and 6 efficiency), 16 GB of memory, macOS 26.5.1, on battery power. Docker 29.7.2 with 10 CPUs and 7.7 GB of memory. go1.27.2. The commit that was measured was not recorded.

3 regressions of 2,000 short jobs each, 6,000 jobs in all, with fault injection: 6% of the
jobs are made to fail on every run, and 2% are made to fail on each run with
probability 0.5. Each regression picks other jobs. A failing job is run again up to 2
times. The injector records what it did to every job; detection does not see that
record, only whether each run passed. The table compares the two. No job came from the
cache.

| What the injector did to the job | Jobs | Verdict fail | Verdict flaky | Verdict pass | Verdict error |
|---|---|---|---|---|---|
| Made it fail on every run | 374 | 374 | 0 | 0 | 0 |
| Made each run fail with probability 0.5 | 123 | 18 | 44 | 61 | 0 |
| Nothing | 5,503 | 0 | 0 | 5,503 | 0 |

What the numbers say:

* **No false alarms.** Of the 5,877 jobs that were left alone or failed every time, 0 were
  marked flaky. Of the 374 jobs that failed on every run, 374 were reported as failures.
* **Detection finds 35.8% of the jobs that fail on some runs** (44 of 123). The rest are missed
  in two ways, and both follow from the rule that only failures are run again.
  61 (49.6%) passed their first run and were never run again; nothing was noticed.
  18 (14.6%) failed 3 times in a row and were reported as real failures.
* For comparison, the arithmetic for a job that fails each run with probability 0.5 and is
  run at most 3 times gives flaky 37.5%, pass 50.0%, fail 12.5%. By the same arithmetic a job
  that fails less often is found less often, because its first run is more likely to pass.

## Reproducing

```sh
make benchmark            # the 2,000-job regression, four ways
make benchmark-priority   # priority scheduling
make benchmark-flaky      # flaky detection against the injector's record
make benchmark-report     # rewrite this file from benchmark/results/ without measuring
```

Each of the first three starts a stack of its own under the compose project
`tidepool-bench`, removes it afterwards, and rewrites this file. They need Docker with
Compose, and Go. The machine should be doing nothing else while they run.
