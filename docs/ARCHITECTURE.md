# tidepool architecture

How each part works, what happens when something goes wrong, and what each
design decision costs. [DESIGN.md](DESIGN.md) is the one-page version;
[CACHE_CORRECTNESS.md](CACHE_CORRECTNESS.md) covers the result cache in
detail; [WALKTHROUGH.md](WALKTHROUGH.md) goes through the code file by file.

## The life of one job

```mermaid
sequenceDiagram
    participant W as Worker
    participant C as Coordinator
    participant P as Postgres
    W->>C: POST /api/v1/leases
    C->>P: lease the queued job with the earliest rank
    C-->>W: job, lease token, heartbeat interval
    W->>C: POST cache-lookup (model fingerprint, image digest, ...)
    C->>P: compute the key, look it up
    alt the result is stored
        C-->>W: hit: the job is finished, nothing to run
    else it is not
        C-->>W: miss
        loop every third of the lease period
            W->>C: POST heartbeat (token)
        end
        W->>C: POST result (token, result, log)
        C->>P: store it if the token is still the job's lease
        Note over C,P: a failure goes back in the queue to run again,<br/>anything else gives the job its verdict
    end
```

## How each part works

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

## When something goes wrong

| What happens | What tidepool does |
|---|---|
| A worker dies or stalls in the middle of a job | Its heartbeats stop. When the lease runs out (15 seconds), the coordinator puts the job back in the queue and another worker runs it. If the first worker wakes up and reports, its token is no longer the job's lease and the result is refused. The regression's page counts the expired lease. |
| A job takes down every worker that runs it | After three expired leases the job ends with status `error` and kind `worker_lost` instead of going round again. |
| The coordinator dies | Nothing is lost: its state is in Postgres and the log directory. Workers keep their jobs and keep trying; a worker with a result tries for a minute. When the coordinator is back it waits one lease period before it expires anything, so every worker that is still alive gets a heartbeat through first. |
| The reply to a result is lost | The worker sends the result again. The same result under the same lease is accepted a second time without changing anything. |
| Postgres cannot be reached | The request fails and the worker tries again. `/healthz` reports it. Nothing is acknowledged that was not committed. |
| A model does not compile | The compile run is repeated once. If it fails again, every job that needs the model ends with status `error` and kind `build_failed`, with the end of the compiler's output in its log. Errors are not cached and not rerun. |
| The compiler hangs | A compile run is killed after ten minutes, together with the processes it started, and counts as a failed compile run. |
| A simulation never ends | The testbench's own watchdog ends it after its cycle budget (`watchdog_timeout`). If the simulator is stuck inside one cycle, the wall-clock limit of the testbench (120 seconds by default) kills it (`wall_timeout`). |
| A simulation prints without end | Its output is cut at 16 MiB and the run is ended (`output_limit`). The coordinator keeps at most 256 KiB of any log: the beginning, the end, and a line that says how much was cut. |
| A source file is edited while a job is running | The result is recorded but not stored in the cache: the run did not use the model the key was computed from. A file edited while its model compiles makes the build fail, and the model is thrown away. |
| A stored result is wrong | Nothing notices until an audit runs it again. An audit that does not reproduce the stored status, cycle count and output withdraws the entry, marks the job and makes `submit --wait` fail. |
| A regression file is wrong or huge | It is refused with a message: unknown tests, unknown keys, more than 100,000 jobs, a body over 1 MiB. |

## Limits and defaults

| | Value | Set by |
|---|---|---|
| Lease period | 15 s | `TIDEPOOL_LEASE` |
| Heartbeat | every third of the lease period | fixed |
| Expired leases before a job is given up | 3 | `--max-attempts` |
| Reruns of a failing job | 2 | `TIDEPOOL_RERUNS` |
| Head start of premerge over nightly work | 15 min | `TIDEPOOL_NIGHTLY_DELAY` |
| Wall-clock limit of one run | 120 s | `timeout_seconds` in `tb/manifest.yaml` |
| Limit on one compile run | 10 min | fixed |
| Compile runs per model before giving up | 2 | fixed |
| Output of one run | 16 MiB | fixed |
| Log kept per run | 256 KiB | fixed |
| Jobs in one regression | 100,000 | fixed |
| Body of a submission | 1 MiB | fixed |
| How long a worker keeps trying to hand in a result | 1 min | fixed |

## Decisions and what they cost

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
`make benchmark-flaky` measures this against the fault injector's own record.

**A flaky job does not fail the regression.** `submit --wait` exits with an
error for failures and errors, not for flaky jobs: telling the two apart is
only useful if the flaky ones stop blocking people. They are still counted
and listed, and the flakiness rate shows which tests to fix.

**Aging is a fixed head start, not a growing priority.** A rank is computed
once and never updated, so the queue is one indexed ORDER BY and no job row
changes while it waits. The cost is that the policy has one knob: the delay.
A scheme with several priority levels or weights per team would need more.

**Limits end a job; they do not try to save it.** A run that prints too much
or takes too long, and a compile that hangs, are ended and reported under a
kind of their own. Nothing tries to guess what such a job would have done.
The limits are generous for this workload, a few hundred bytes of log and a
second of simulation per job, and exist so that one broken test cannot fill a
disk or hold every worker.

## What tidepool does not do

* **No authentication.** Anything that can reach the coordinator can submit
  work, act as a worker and read every log. The compose file publishes the
  coordinator on the local machine only, and the stack's Postgres not at all.
* **One coordinator, one Postgres.** If either is down, nothing is scheduled
  until it is back. Nothing is lost, but nothing runs.
* **Nothing is ever deleted.** Regressions, logs and cache entries accumulate.
  There is no retention policy and no eviction.
* **One build step per testbench.** There is no dependency graph between
  models and no incremental rebuild beyond what the compiler cache in the
  worker image does on its own.
* **One simulator.** Verilator, as pinned in `docker/images.lock.yaml`.
* **Measured on one laptop.** Four workers in containers on one machine say
  little about a compute farm; see the first lines of
  [benchmark/RESULTS.md](../benchmark/RESULTS.md).
