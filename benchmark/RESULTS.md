# Benchmark results

Every number in this file was measured by the scripts in this directory, on the
machine named with each measurement, or is computed from such numbers where the
text says so. Nothing is estimated. The file is generated: `go run ./benchmark report`
writes it from the raw measurements in `benchmark/results/`.

The numbers describe these workloads on this machine: short Verilator simulations
of a small SoC, run by a few workers in containers on one laptop. They say nothing
about other designs, other simulators or a real compute farm.

**The main benchmark has not been measured yet.** It runs one 2,000-job regression
sequentially, on four workers with a cold cache, and with a warm cache after an RTL
edit. `make benchmark` measures it and adds its section to this file. Until then
this file has no number for how much faster tidepool runs a regression.

## Priority scheduling

Measured on 2026-12-07. Machine: Apple M5, 10 cores, 16 GB of memory, macOS 26.5.1, power source not recorded. Docker 29.7.2 with 10 CPUs and 7.7 GB of memory. go1.27.2.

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

Measured on 2026-12-07. Machine: Apple M5, 10 cores (4 super and 6 efficiency), 16 GB of memory, macOS 26.5.1, on battery power. Docker 29.7.2 with 10 CPUs and 7.7 GB of memory. go1.27.2.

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
