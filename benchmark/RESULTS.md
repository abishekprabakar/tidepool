# Benchmark results

Every number in this file was measured by the scripts in this directory, on the
machine named with each measurement. Nothing here is estimated. The raw
measurements are in benchmark/results/.

## Priority scheduling

Measured on 2026-12-07. Machine: Apple M5, 10 cores, 16 GB of memory, macOS 26.5.1. Docker 29.7.2 with 10 CPUs and 7.7 GB of memory. go1.27.2.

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

Reproduce with: sh benchmark/priority.sh
