# tidepool design

tidepool is a regression runner for hardware simulation: it schedules
simulation jobs across workers, skips jobs whose inputs have not changed, and
sorts the failures. This page is the design. Sections marked *(planned)*
describe parts that are not built yet; the list at the end says what exists.

## Problem

The scenario tidepool is designed for is hypothetical. A verification team runs
about 18,000 simulation jobs every night from a bash script started by cron.
The run takes about 11 hours. About 30% of the jobs rerun a test whose inputs
have not changed since the night before, and each morning engineers separate
flaky failures from real bugs by hand.

**Those figures are illustrative.** They set the scale and the shape of the
problem. They were not measured anywhere. Every number tidepool does measure
comes from its own benchmark, is produced on the workload in this repository,
and is reported in `benchmark/RESULTS.md` and nowhere else.

The scenario contains three separate kinds of waste: jobs run one at a time,
jobs run that did not need to, and people do sorting that a program can do.

## Goals

1. Run a regression (a list of tests and seeds) on N workers. No job is lost
   and none is counted twice, even when a worker dies in the middle of a job.
2. Do not rerun a job whose inputs are unchanged. Never return a stored result
   for a job whose inputs did change. The second half is the hard part.
3. Tell flaky failures from repeatable ones without a person.
4. Group failures that have the same cause.
5. Run premerge work before nightly work, without starving nightly work.
6. Record, per job, queue wait, run time and cache outcome, so a slow
   regression can be explained.

## Non-goals

* A simulator or a build system. tidepool runs Verilator; it has one build step
  per testbench and no general dependency graph.
* High availability, multiple sites, autoscaling, user accounts. There is one
  coordinator and one Postgres.
* Commercial simulators and licence scheduling.
* Coverage merging and waveform storage.
* Fixing flaky tests. tidepool reports them.

## Architecture

```mermaid
flowchart LR
    CLI[tidepool submit] -- REST --> C[Coordinator]
    C <--> PG[(Postgres<br/>jobs, leases, results)]
    C --> LOGS[(Log store<br/>files named by hash)]
    C --> D[Dashboard]
    W[Workers 1..N] -- lease, heartbeat, report --> C
    W --> H[Harness]
    H --> M[Verilated model<br/>of the DUT]
```

**Workload.** The design under test is a small RISC-V SoC (`dut/`). Two
testbenches drive it: `soc` runs a seeded random RV32I program on the whole SoC
and compares the final registers and memory with a reference model, and
`sha256` drives the SHA-256 accelerator alone with seeded random messages. A
job is a test name plus a seed.

**Harness.** Compiles a testbench into a model and runs one job on it. The
model is identified by a fingerprint: a SHA-256 over the simulator version, the
compile flags and the contents of every file listed for the testbench in
`tb/manifest.yaml`. A compile run that fails is run once more; the job that
triggered the build records the retry in its result (`build_retries`), and the
coordinator adds them up per regression, so an unreliable build step is
visible instead of hidden.

**Coordinator and workers.** The coordinator owns all state, in Postgres.
Workers hold none. A job is `queued`, `leased` or `done`. A worker asks for a
job and receives a lease with a random token. While it simulates it sends a
heartbeat every third of the lease period, and at the end it reports the
result together with the token. The coordinator expires leases whose time has
run out and puts their jobs back in the queue. A job whose lease expires three
times is given up with an error, so a job that takes down every worker that
runs it cannot circulate forever.

**No job lost, none counted twice.** A job can be *simulated* more than once:
a worker may die, or stall past its lease and then wake up. What happens
exactly once is *recording a result*. The statement that stores a result only
matches while the reported token is the job's current lease, so a worker whose
lease expired is refused, and a unique index allows one result per run of a
job even if that code were wrong. A job is never lost because it only leaves
the queue by being leased, and a lease always ends in a result or in an expiry.

**Result cache.** Before running a job, the worker reports the facts about its
checkout and itself: the model fingerprint, the cycle budget, the worker image
digest and a few more. The coordinator combines them with the job's test name,
seed and fault-injection settings from its own database, and hashes all of it
into the cache key. On a hit the job is finished with the stored result and
log, and nothing is simulated or even compiled. Only passing results are
stored; errors and failures always run again. A regression can bypass the
cache (`--no-cache`) or have a random share of its hits run again and compared
with the stored results (`--audit-percent`); a stored result that is not
reproduced is withdrawn and reported. Why this is safe, and where it is not,
is in [CACHE_CORRECTNESS.md](CACHE_CORRECTNESS.md).

**Flaky detection.** A job that fails goes back in the queue and is run again,
up to two more times. If a later run passes, or fails in a different way, the
runs disagree and the job's verdict is `flaky`. If all three runs fail the
same way, it is `fail`. A job that passes its first run is not run again, and
an error (a build that failed, a worker that could not run the test) ends the
job at once, because running it again would test the infrastructure. A flaky
job's cache key is quarantined, and a flakiness rate is kept per test: flaky
runs divided by total runs, counting only jobs that actually ran.

**Triage.** The first error line of a failing run is normalized: timestamps,
file paths, hex values and numbers are replaced by placeholders, so "CPU trap
at cycle 16878 pc=0x1098" and "CPU trap at cycle 34922 pc=0x1004" become the
same text. The failure kind and the normalized text are hashed into a
signature. `tidepool triage` lists a regression's failures by signature, with
counts and one example job whose log shows the failure.

**Priorities.** Each job gets a rank when it is queued: the time it was
queued, plus a delay (15 minutes by default) if it belongs to a nightly
regression. Workers take the job with the earliest rank. A premerge job
therefore goes ahead of nightly jobs queued less than 15 minutes before it,
and a nightly job that has waited longer than that goes ahead of new premerge
jobs, so nightly work cannot starve. Running jobs are never interrupted.

**Metrics and dashboard.** Every lease, cache lookup and result is stored with
the coordinator's time, so the timings are queries, not counters kept in
memory: per job, the wait in the queue, the cache lookup and the simulation
time; per regression, the median, 95th percentile and total of each. They
survive a coordinator restart and cannot disagree with the results they
describe. The same numbers are served three ways: as JSON under `/api/v1/`,
as Prometheus text on `/metrics`, and as web pages. The pages are rendered by
the coordinator with `html/template`: regressions, one regression (progress,
verdict counts, cache hit rate, retries and audit, failures by signature, the
job list), one job (its runs and the log of each), and the per-test flakiness
rates. A page of a running regression fetches itself again every two seconds;
that is the only JavaScript, and there is no build step and no framework.

## Key tradeoffs

**Workers pull; the coordinator does not push.** The coordinator never needs a
worker's address and has one way to notice a dead worker, the expired lease.
The cost is that a dead worker's job waits a full lease period (15 seconds by
default) before anyone else picks it up.

**Only the coordinator's clock decides when a lease has expired.** Workers are
told how often to send heartbeats, not when their lease ends, so a worker with
a wrong clock cannot keep a job or lose one.

**Postgres is the queue.** Claiming a job and recording its result are
transactions in the same store, which is what makes "exactly once" checkable
with a query. A dedicated message broker would handle a higher job rate, which
this workload does not need.

**A test depends on its testbench's file list, and the list is verified.**
Hashing the whole source tree would be simpler and always safe, but every edit
would then invalidate every result. Per-testbench lists let an edit to
`rtl/uart.v` leave the `sha256` results alone. The risk is a list that misses a
file, so after each build the harness reads the compilers' dependency output
and fails the build if a file was read that the manifest does not name.

**Sources are mounted into the worker image, not built into it.** The image
digest is part of the cache key because it fixes the simulator and compiler.
If the RTL were inside the image, every RTL edit would change the digest and
empty the cache. The tidepool binary is inside the image, so a change to the
Go code does empty the cache; that is wasteful when only the coordinator
changed, and correct when the harness did.

**Injected failures disturb the simulation.** The DUT passes all its tests, so
failures for triage and flaky detection have to be made. A fault flips a memory
bit, plants an illegal instruction, hangs the CPU or kills the simulator, and
the testbench's ordinary checker then reports it. That keeps the error paths
real, at the cost of failures that take real simulation time.

**Only passes are cached.** A failure will be looked at or run again anyway,
and a failure seen once may be flaky, so failures and errors run again in
every regression. The cost is the simulation time of every failing job, every
time.

**Only failures are rerun.** A flaky test that happens to pass is recorded as a
pass, and the cache then serves that pass until an input changes. Catching it
for certain would mean running every job more than once. The cache audit is
the cheaper answer: it runs a chosen share of the cache hits again. The rule
also misses in the other direction. Take a job that fails on half of its runs:
by arithmetic, half the time its first run passes and nothing is noticed, an
eighth of the time it fails three times in a row and is reported as a real
failure, and the remaining three eighths of the time it is marked flaky.

**A flaky job does not fail the regression.** `submit --wait` exits with an
error for failures and errors, not for flaky jobs: telling the two apart is
only useful if the flaky ones stop blocking people. They are still counted
and listed, and the flakiness rate shows which tests to fix.

**Aging is a fixed head start, not a growing priority.** A rank is computed
once and never updated, so the queue is one indexed ORDER BY and no job row
changes while it waits. The cost is that the policy has one knob: the delay.
A scheme with several priority levels or weights per team would need more.

## What exists

| Part | State |
|---|---|
| Design snapshot, two testbenches, harness, fault injection, worker image | built |
| Coordinator, workers, leases, heartbeats, requeue, REST API, CLI | built |
| Result cache, `--no-cache`, cache audit | built |
| Flaky detection, per-test flakiness rate, failure triage, priorities with aging | built |
| Per-job metrics, Prometheus endpoint, dashboard | built |
| Benchmark scripts; priority and flaky-detection measurements | built, measured |
| The 2,000-job benchmark | script built, not measured yet |
