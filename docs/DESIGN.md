# tidepool design

tidepool runs a regression, a list of tests and seeds, on several workers. It
skips jobs whose inputs have not changed, tells flaky failures from repeatable
ones, and groups failures by cause. This is the design on one page.
[ARCHITECTURE.md](ARCHITECTURE.md) has the detail: how each part works, what
happens when something breaks, and what each decision costs.

## Problem

The scenario is hypothetical. A verification team runs about 18,000 simulation
jobs every night from a bash script started by cron. The run takes about 11
hours, about 30% of the jobs rerun a test whose inputs have not changed, and
each morning engineers separate flaky failures from real bugs by hand.

**Those figures are illustrative and were not measured anywhere.** Every
measured number in this repository is generated from `benchmark/results/`:
[benchmark/RESULTS.md](../benchmark/RESULTS.md), and the summary table in the
README.

## Goals

1. Run a regression on N workers. No job is lost and none is counted twice,
   even when a worker or the coordinator dies in the middle of it.
2. Never rerun a job whose inputs are unchanged, and never return a stored
   result for a job whose inputs did change.
3. Tell flaky failures from repeatable ones, and group failures by cause,
   without a person.
4. Run premerge work before nightly work without starving nightly work.
5. Record where each job's time went, so a slow regression can be explained.

**Non-goals:** a simulator or a build system; high availability, autoscaling
or user accounts; commercial simulators and licences; coverage and waveforms;
fixing flaky tests.

## Architecture

```mermaid
flowchart LR
    CLI[tidepool submit] -- REST --> C[Coordinator]
    C <--> PG[(Postgres<br/>jobs, leases, results, cache)]
    C --> LOGS[(Log store<br/>files named by hash)]
    C --> D[Dashboard and metrics]
    W[Workers 1..N] -- lease, cache lookup,<br/>heartbeat, result --> C
    W --> H[Harness]
    H --> M[Verilated model<br/>of the design]
```

| Part | What it does |
|---|---|
| Harness | Compiles a testbench into a model and runs one job (a test name and a seed) on it. |
| Coordinator | Owns all state, in Postgres. Leases jobs to workers, takes back the jobs of workers that stop sending heartbeats, records results, serves the API and the dashboard. |
| Workers | Hold no state. Each asks for a job, asks the cache about it, runs it while sending heartbeats, and reports the result with its lease token. |
| Result cache | Keyed by a hash over everything that can change a result. A hit finishes the job without compiling or simulating. Only passes are stored. See [CACHE_CORRECTNESS.md](CACHE_CORRECTNESS.md). |
| Flaky detection | A failing job is run again, up to twice. Runs that disagree make it `flaky`. |
| Triage | A failure's first error line, with its variable parts removed, is hashed into a signature. Failures are grouped by signature. |
| Priorities | A job's rank is the time it was queued, plus 15 minutes for nightly work. Workers take the earliest rank. |

## Key tradeoffs

* **Workers pull.** The expired lease is the one way a dead worker is
  noticed. Its job waits a full lease period, 15 seconds, before it runs again.
* **Exactly once means recorded once, not simulated once.** A result is
  stored only while its token is the job's current lease, and a unique index
  allows one result per run.
* **Postgres is the queue.** Leasing and recording are transactions next to
  the results, so "none lost, none twice" is a query. A broker would carry a
  higher job rate than this workload needs.
* **A test depends on its testbench's file list, and the list is checked.**
  One edited file invalidates only the tests that use it. Every build compares
  what the compilers read with the list and fails if they differ.
* **Only passes are cached; only failures are rerun.** Failing jobs cost their
  simulation time every time, and a flaky test whose first run passes goes
  unnoticed. The cache audit, which reruns a share of the hits, is the check.
* **Aging is a fixed head start.** A rank is computed once, so the queue is
  one indexed `ORDER BY`. The policy has one knob.
