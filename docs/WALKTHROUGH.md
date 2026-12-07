# A walk through the code

This is a tour of the repository in the order that makes it easiest to
understand: the workload first, then the harness that runs one job, then the
database that everything else is built on, then the two services, then the
parts around them. Each section says what the files do and why the hard parts
are the way they are. The last two sections list where each claim is tested
and collect the hard parts in one place.

Read [DESIGN.md](DESIGN.md) first; it is one page.

## The system in six sentences

A regression is a list of tests and a range of seeds; every test with every
seed is one job. The coordinator stores the jobs in Postgres and hands them to
workers under leases. A worker asks the result cache whether the job's result
is already known, and if not, runs the job in the harness while sending
heartbeats. The harness compiles the testbench into a simulation model if
needed, runs it, and reads the outcome from the exit code and the log. The
coordinator records the result if the worker's lease is still valid, runs a
failing job again to see whether it is flaky, and groups the failures by a
signature. A worker that dies simply stops sending heartbeats, and its job
goes back in the queue.

Two words are used precisely throughout. A **run** is one execution of a job
that produced a result; a job that fails is run up to three times. An
**attempt** is one lease on a job; a run takes more than one attempt only if a
lease expires.

## 1. The workload: `dut/` and `tb/`

**`dut/`** is a snapshot of a small RISC-V SoC with a SHA-256 accelerator.
`PROVENANCE.md` says where it came from and under which licences;
`SHA256SUMS` and `snapshot_test.go` make sure nobody edits it by accident. The
CPU core, PicoRV32, is third-party code. tidepool never changes these files.

**`tb/manifest.yaml`** is the list the whole cache depends on. For each of the
two testbenches it names every RTL file, every testbench source and every
included header, the compile flags, the tests, each test's cycle budget, and
the fault kinds the testbench implements. A test depends on its testbench's
files and on nothing else. That is why there are two testbenches: an edit to
`uart.v` affects the four `soc` tests and none of the `sha256` tests.

**`tb/common/prng.h`** is a seeded random number generator written out by
hand (splitmix64). The C++ standard fixes what its random engines produce but
not what its distribution classes do with them, so `<random>` can give
different stimulus on different standard libraries. A job named (test, seed)
must be the same program everywhere, otherwise a cached result could describe
a different test than the one being skipped.

**`tb/soc/`** is the SoC testbench.

* `program.h` and `generator.cpp` build a random RV32I program from the test
  name and the seed. Three registers are reserved (a code base, a data base
  and a loop counter) and the random body never writes them, which is what
  makes every random instruction safe: a load or store always lands in a 4 KB
  scratch window, a jump always lands in the body. The four tests differ in
  their mix of instructions.
* `rv32.h` has the instruction encoders the generator uses and the field
  extractors the reference model uses. They are written separately on purpose:
  a mistake in one is caught by the other, or by the design disagreeing.
* `refmodel.cpp` executes the program in software, one `switch` over the
  opcodes, and returns the expected final registers and memory.
* `dut_access.h` and `soc.vlt` give the testbench a back door into the
  simulated design: it writes the program straight into the ROM and reads the
  registers at the end. The generated signal names are kept in that one file.
* `main.cpp` does four things: generate the program, run it on the reference
  model, run it on the design until the program stores to the HALT register,
  and compare every register and the scratch window. The cycle budget is
  turned into a loop count, so the budget sets how long a job simulates. The
  last line of the log is machine-readable:
  `TB_RESULT status=pass cycles=196860 ...`.

**`tb/sha256/`** drives the accelerator alone, without a CPU, with random
messages, and compares each digest with `sha256_ref.cpp`.

**Fault injection** lives in both `main.cpp` files. The design passes all its
tests, so failures for triage and flaky detection have to be made. A fault
does not print a fake error. It disturbs the simulation (flips a memory bit,
plants an illegal instruction, makes the CPU spin, or kills the simulator
process) and the ordinary checking code then reports it, as it would report a
real bug.

## 2. Running one job: `internal/harness`

**`manifest.go`** parses and validates `tb/manifest.yaml`. Unknown keys are
errors, and a path that could point outside the repository is rejected,
because the fingerprint only covers files inside it.

**`fingerprint.go`** computes the model fingerprint: a SHA-256 over the
simulator version, the top module, the flags, and the path and content hash of
every input file. Two details matter. Every value is written with its length
in front, so the flags `["-O3", "-x"]` and `["-O3 -x"]` cannot hash the same.
And paths are relative to the repository, so moving the checkout changes
nothing.

**`build.go`** turns a testbench into a compiled model, at most once per
fingerprint. `EnsureBuilt` looks for `build/models/<name>-<fingerprint>/`; if
the binary is there, it is reused. Otherwise:

* It takes a lock file for that model (`lock.go`, an advisory `flock`). Several
  workers share one build directory and all start with the same job; the lock
  makes one of them compile and the others wait. The kernel drops the lock if
  the holder dies, so a killed worker cannot leave a model locked.
* It compiles into a temporary directory and moves the result into place with
  one rename, so a model directory is either absent or complete.
* A compile run that fails is run once more, and the retry is counted in the
  result (`build_retries`) instead of being hidden. This exists because the
  compile step really did fail about once in 300 builds during development.
* A compile run has ten minutes. Without a limit, a compiler that hangs would
  hold the lock forever while the worker's heartbeats keep its lease alive.
  The compile step runs in a process group of its own, so that killing it also
  kills the `make` and compiler processes that Verilator started.
* After a successful compile, `finishBuild` runs two checks before the model
  is kept. `depcheck.go` reads the dependency files the compilers wrote and
  fails the build if a file was read that the manifest does not list, or the
  other way round. And the fingerprint is computed a second time: if a source
  file changed while the compiler ran, the model is thrown away.

**`depcheck.go`** is what makes per-testbench file lists safe. The fingerprint
is computed from the listed files. If the build read a file that is not
listed, a later edit to that file would not change the fingerprint and a stale
model, and stale cached results, would be reused. The check turns a wrong list
into a failed build.

**`run.go`** runs one test. `Run` writes a few header lines to the log, makes
sure the model exists, and calls `simulate`. The points worth knowing:

* A pass needs two things that agree: exit code 0 and a `TB_RESULT` line that
  says pass. A testbench that exits early without checking anything is not a
  pass.
* The run has a wall-clock limit (the testbench's own watchdog counts cycles
  and cannot catch a simulator stuck inside one cycle) and an output limit of
  16 MiB (a testbench that prints in a loop would otherwise fill the disk).
  Each ends the run with a failure kind of its own.
* The failure message is the first line of the log that starts with `%Error`,
  the prefix Verilator itself uses. The testbenches and the harness use the
  same prefix, so one rule finds the message whoever wrote it.
* `Result.Status` is `pass`, `fail` or `error`. An error means the run says
  nothing about the design, for example because the model did not compile.
  That distinction decides later what is cached and what is rerun.

**`logparse.go`** reads the `TB_RESULT` line and computes `OutputHash`: a hash
of the lines the testbench printed, leaving out the harness's own lines, which
carry dates and timings. Two runs of the same job must give the same hash. The
cache audit uses it to tell "reproduced exactly" from "also passed".

**`faults.go`** decides whether a job gets a fault. It hashes the config's
salt, the test name and the seed; the hash picks a bucket, and the buckets are
split into "fails every run", "fails some runs" and "left alone" according to
the configured percentages. So which jobs are affected depends only on the
job, on any worker, on any rerun. The one thing that varies is whether a
"fails some runs" fault fires this time. The decision is stored with the
result as ground truth, and the log never mentions it: triage and flaky
detection only ever see what a real failure would show.

**`live.go`** is the harness as a worker uses it. It reads the manifest again
and hashes the source files again for every job, and remembers nothing in
between. That is what lets the coordinator trust the facts a worker reports:
they describe the files as they are now, not as they were when the worker
started.

## 3. What goes over the wire: `internal/api`

`spec.go` is the regression file: name, priority, tests, seed range, and
optionally a cycle budget, fault settings, `no_cache` and
`cache_audit_percent`. `Validate` checks it against the manifest and enforces
the limits (100,000 jobs, seeds that fit the database). `types.go` has the
messages between worker and coordinator (`Lease`, `CacheEnvironment`,
`ResultReport`) and everything the API returns. The three errors
`ErrNotFound`, `ErrLeaseLost` and `ErrInvalidRequest` travel as codes in the
JSON error body and come out of the client as the same Go errors.

## 4. The database: `internal/store`

Everything that must not go wrong goes through here. Start with the schema.

**`migrations/`** defines five tables: `regressions`, `jobs`, `attempts`,
`cache_entries` and `failure_signatures`. The schema refuses states that the
code should never produce:

* `CHECK ((state = 'leased') = (lease_token <> ''))` and its siblings: a job
  is leased exactly when it has a token and an expiry time, and done exactly
  when it has a status and a finish time.
* `UNIQUE (regression_id, test, seed)`: a regression cannot contain a job
  twice.
* A unique index on `attempts (job_id, run) WHERE outcome = 'completed'`: one
  result per run of a job. This is the backstop behind "none counted twice".
  If the code that checks the lease were wrong, the second insert would fail.
* A unique index on `attempts (job_id) WHERE outcome = 'running'`: one live
  lease per job.
* An index on `jobs (rank_at, id) WHERE state = 'queued'`: the queue.

**`store.go`** opens the pool and has `inTransaction`. Every operation that
changes a job is one transaction, and every one of them takes the current time
as a parameter instead of asking the database. The coordinator's clock is then
the only clock that decides when a lease has expired, and tests move time
without sleeping.

**`regressions.go`**, `CreateRegression`: one transaction inserts the
regression and one queued job per (test, seed), each with its rank. The jobs
are numbered seed by seed, not test by test, so the queue holds a mix of tests
from the start and both models are built at once.

**`priority.go`**, `RankAt`: the whole priority policy is one line. A premerge
job is ranked at the time it was queued, a nightly job 15 minutes later.
Workers take the earliest rank. A premerge job therefore overtakes nightly
jobs queued in the last 15 minutes, and a nightly job that has waited longer
than that is ahead of any premerge job that arrives now, so it cannot starve.
The rank is never updated; waiting improves a job's place only relative to
jobs that arrive later, which is all aging needs.

**`leases.go`** is the centre of the system.

* `ClaimJob` is one statement:
  `UPDATE jobs SET state = 'leased' ... WHERE id = (SELECT id FROM jobs WHERE
  state = 'queued' ORDER BY rank_at, id LIMIT 1 FOR UPDATE SKIP LOCKED)`.
  `SKIP LOCKED` is what lets four workers claim at the same instant: each
  locks a different row instead of waiting for, or taking, the same one. The
  lease gets a random 128-bit token, and an `attempts` row is written.
* `Heartbeat` moves the expiry time forward, but only where the token is the
  job's current lease. A worker whose lease is gone learns it here.
* `CompleteJob` records a result. It first locks the job's row with
  `WHERE id = $1 AND state = 'leased' AND lease_token = $2`. Of all the
  workers that ever held a lease on this run, at most one can match. If
  nothing matches, `explainRejectedResult` looks at why: if this exact lease
  already has a stored result, the worker is repeating a report whose reply it
  never saw, and gets a success; otherwise the lease is lost.
* `ExpireLeases` finds leased jobs whose time has run out, with the same row
  locks, and puts them back in the queue. Because both it and `CompleteJob`
  lock the row, a result that arrives while a lease is being expired is either
  stored first, and the lease is left alone, or refused. A job whose leases
  have expired three times is finished with status `error` instead.

**`runs.go`**, `recordRun`, is what happens after the lease check: apply the
cache rules to the result (`settleCache`), compute the failure signature,
store the result on the attempt, and then ask `flaky.Decide` what the job's
runs so far add up to. Either the job goes back in the queue for another run,
keeping its rank and so its place, or it gets its verdict in `finishJob`. A
flaky verdict quarantines every cache key the job ever had.

**`cache.go`** is the result cache. `CheckCache` is called for a leased job
with the worker's facts. Inside one transaction it:

1. locks the job's row by its lease token, as `CompleteJob` does;
2. computes the key from the job's test, seed and fault settings *as the
   database has them*, plus the worker's facts, so a worker can never get a
   hit for a job other than the one it holds;
3. answers `bypass` for a regression submitted with `--no-cache` and for a
   rerun of a job that already failed (the key is still recorded, because it
   is the key to quarantine if the job turns out flaky);
4. answers `miss` if nothing valid is stored;
5. answers `audit` for a random share of the hits, which the worker then runs;
6. otherwise finishes the job right there with the stored result: `hit`.

When a job that ran reports its result, `settleCache` looks at what the lookup
said. After a miss, `storeResult` stores the result only if it passed and only
if the run used the model and cycle budget the key was computed from (a file
edited between the lookup and the run would otherwise put a result under the
wrong key). The insert is `ON CONFLICT DO NOTHING`, so a quarantine marker is
never replaced by a new result. After an audit, `auditVerdict` compares status,
cycle count and output hash with the stored entry; a difference quarantines
the entry. [CACHE_CORRECTNESS.md](CACHE_CORRECTNESS.md) goes through each rule
and the test that guards it.

**`stats.go`** has the two grouping queries: failures by signature, and per
test the counts and the flakiness rate. **`metrics.go`** computes the timings
from the stored timestamps: queue wait is `leased_at - queued_at` of the first
run, cache lookup is `cache_checked_at - leased_at`, and the median and 95th
percentile come from `percentile_cont`. There are no counters in memory, so
the numbers survive a restart and cannot disagree with the results.

## 5. Four small packages of pure logic

These have no database and no network, and are the easiest to read and test.

**`internal/flaky`**, `Decide`: given a job's runs so far, say whether to run
it again or what its verdict is. An error ends the job at once. A pass on the
first run is a pass. After a failure the job runs again until it has failed
three times the same way (`fail`) or the runs disagree (`flaky`). A pass after
a failure is a disagreement, and so are two failures of different kinds.

**`internal/triage`**, `Normalize` and `Signature`: walk the message once and,
wherever a word starts, replace a timestamp, a path, a hex value or a number
with a placeholder. Only at a word start: the digits in `sha256_tb` or `x12`
are part of a name and stay. The signature is the first 16 hex digits of a
SHA-256 over a version string, the failure kind and the normalized message.
The kind is included so two different kinds never share a signature.

**`internal/cachekey`**, `Compute`: the cache key, a SHA-256 over a format
version, the test, the seed, the cycle budget, the model fingerprint, the
simulator version, the timeout, the image digest, the platform, the fault
kinds and the fault settings. "No fault injection" is hashed as its own value,
different from any settings, so a run with faults on can never share a key
with a run with faults off. `Validate` refuses to compute a key from a missing
input, because such a key would be shared by jobs that differ in it.

**`internal/verify`**, `ExactlyOnce` and `MatchesSpec`: the "no job lost, none
counted twice" check as a function over what the API returns. The end-to-end
tests and `tidepool verify` both use it.

## 6. The coordinator: `internal/coordinator`

**`server.go`** has the settings, the routes and `RunLeaseReaper`, the loop
that calls `ExpireLeases` every second. The reaper waits one full lease period
before its first pass. After a restart, leases may have run out while nobody
was there to take heartbeats, and the wait gives every worker that is still
alive time to send one. `noSniff` adds a header to every reply so a browser
does not treat a job's log as a web page.

**`handlers.go`** is one function per route, each a thin layer over the store.
Request bodies have size limits and unknown JSON fields are errors.
`handleResult` stores the log before the result: if the result is then
refused, a file is left unreferenced, which costs disk space but can never
make a stored result point at a missing log.

**`prometheus.go`** writes the totals in the Prometheus text format by hand;
the format is a few lines and does not need a library.

## 7. The worker and the client: `internal/worker`, `internal/client`

**`worker.go`** is a loop: claim, look up, run, report.

* `Run` does not cancel a claim when the worker is asked to stop. If it did,
  the coordinator could grant a lease whose reply is thrown away, and the job
  would sit idle until the lease expired. A shutdown lets the current job
  finish.
* `runJob` starts heartbeats before anything else and stops them only after
  the result is handed in, so the lease cannot run out while a report is being
  retried. If a heartbeat is answered with "lease lost", the simulation is
  cancelled and its result thrown away.
* `finishedByCache` asks the coordinator about the job. Anything that keeps it
  from asking or from getting an answer makes the worker run the job without
  the cache, which is always safe: a job that ran without a lookup is never
  stored. A worker that was not told its image digest does not use the cache
  at all.
* `buildReport` turns "the harness could not run the test" into an error
  result, so the job ends with an error instead of being retried until its
  leases run out.
* `report` retries for a minute while the coordinator cannot be reached and
  gives up at once if the coordinator refuses the result. Giving up is safe:
  the lease runs out and the job runs again.

**`client.go`** is the REST client that the worker, the CLI, the tests and the
benchmark share. `StatusError.Temporary` separates "the coordinator had a
problem" (try again) from "the coordinator said no" (do not).

**`internal/logstore`** keeps logs as files named by the SHA-256 of their
content, written to a temporary file and renamed. A hash that arrives in a URL
is checked to be 64 hex digits before it is used as a file name.

## 8. The dashboard: `internal/dashboard`

`dashboard.go` and `job.go` build a plain struct for each page from the same
store queries the API uses, and `templates/` renders it with `html/template`,
which escapes everything, including the logs. Each page has a `live` template
for the part that changes while a regression runs; `static/app.js` fetches
that fragment every two seconds and stops when the regression is finished. The
pages work without the script. Every route is a GET: nothing can be changed
through the dashboard. The Content-Security-Policy allows nothing from other
origins and no inline script or style.

Three display rules are each decided in one place: a status is always an icon
plus a word (`templates/parts.html`), a figure that says "nothing" is dimmed
(`isQuiet` in `format.go`), and a time that does not exist yet is a dash, not
a zero (`jobFacts` in `job.go`, `headlineTiles` in `dashboard.go`).

## 9. The command line: `cmd/tidepool`

One binary holds every role. `main.go` dispatches; `services.go` starts the
coordinator (wait for Postgres, migrate, serve, shut down cleanly) and the
worker; `submit.go` has `submit`, `status`, `job`, `log` and `verify`;
`triage.go` has `triage` and `tests`; `harness.go` runs the harness without a
coordinator, which is also what the sequential baseline of the benchmark uses.
Exit codes: 0 for success, 1 if a test failed, 2 if the command could not be
carried out.

## 10. The benchmark: `benchmark/`

Three shell scripts start a stack of their own and drive one Go program.
`run.sh` is the main benchmark, `priority.sh` and `flaky.sh` the other two.
`throughput.go`, `priority.go` and `flaky.go` submit regressions and write
what they measured to `benchmark/results/*.json`, together with the machine,
its power source, what else it was doing (`load.go`) and the commit that was
measured (`environment.go`). `report.go` writes `RESULTS.md` from those files
and from nothing else, and `summary.go` writes the short table in the README
the same way. Every sentence in the report that states a number computes it,
and sentences that depend on how the numbers came out are chosen by the data.

## 11. Where each claim is tested

| Claim | Test |
|---|---|
| Changing the simulator version, a compile flag or a source file changes the cache key; an unrelated file does not | `internal/cachekey`: `TestEveryInputChangesTheKey`, `TestSimulatorVersionChangeChangesTheKey`, `TestCompileFlagChangeChangesTheKey`, `TestSourceFileChangeChangesTheKey`, `TestUnrelatedFileChangeKeepsTheKey` |
| Fault injection on never shares a key with fault injection off | `internal/cachekey`: `TestFaultsOnNeverSharesAKeyWithFaultsOff` |
| Premerge goes first, and nightly work cannot starve | `internal/store`: `TestPremergeGoesAheadOfARecentNightlyJob`, `TestNightlyJobCannotStarveUnderASteadyPremergeStream`, `TestConcurrentClaimsRespectPriority` |
| Two workers never get the same job | `internal/store`: `TestConcurrentClaimsNeverShareAJob` |
| An expired lease is requeued; a result from the old lease is refused; a repeated report is harmless | `internal/store`: `TestExpiredLeaseIsRequeued`, `TestStaleResultIsRejected`, `TestResultAfterRequeueIsRejected`, `TestRepeatedResultReportIsHarmless` |
| The database itself refuses a second result | `internal/store`: `TestDatabaseRefusesASecondResultForAJob` |
| A job that kills its workers is given up | `internal/store`: `TestJobIsGivenUpAfterMaxAttempts` |
| The flaky rule | `internal/flaky`: `TestDecide`, `TestAJobNeverRunsMoreThanOnePlusMaxReruns` |
| A flaky job is detected and its result kept out of the cache | `internal/coordinator`: `TestFlakyJobsAreDetectedAndKeptOutOfTheCache` |
| The same cause gives the same signature, different causes different ones | `internal/triage`: `TestSameCauseGivesTheSameSignature`, `TestDifferentCausesGiveDifferentSignatures`, `FuzzNormalize` |
| A file the manifest does not list fails the build | `internal/harness`: `TestCheckDeclaredInputsRejectsUndeclaredFile`, `TestIntegrationUndeclaredIncludeFailsBuild` |
| With real simulations, an edit invalidates only the tests that depend on the file, and an audit finds a bad entry | `internal/coordinator`: `TestRealCacheInvalidatesOnlyWhatDependsOnAnEditedFile`, `TestRealAuditMatchesGoodEntriesAndFindsABadOne` |
| A run that hangs or floods its log, and a compile that hangs, are ended | `internal/harness`: `TestIntegrationWallClockTimeout`, `TestSimulatorThatFloodsItsLogIsStopped`, `TestIntegrationHangingBuildIsKilledAtTheTimeout` |
| A worker drops a job whose lease is lost, retries a report, finishes its job on shutdown | `internal/worker`: `TestWorkerStopsWorkWhenLeaseIsLost`, `TestWorkerRetriesTheReportUntilTheCoordinatorAnswers`, `TestWorkerFinishesTheCurrentJobOnShutdown` |
| Killing a worker container, or the coordinator, mid-regression loses no job and runs none twice | `test/e2e`: `TestKilledWorkerLosesNoJobAndNoJobRunsTwice`, `TestKilledCoordinatorLosesNoJobAndNoJobRunsTwice` |
| The second run of a regression comes from the cache, with real containers | `test/e2e`: `TestSecondRunIsServedFromTheCache` |
| A log is shown as text, whatever it contains | `internal/dashboard`: `TestLogContentIsEscaped`; `internal/coordinator`: `TestLogIsServedAsPlainTextThatMayNotBeSniffed` |

## 12. The hard parts, in one place

**Why can a job not be counted twice?** Because a result is only stored while
its token is the job's current lease. The check and the write are one
transaction that starts by locking the job's row with the token in the `WHERE`
clause. A worker that stalled past its lease finds no row. A unique index on
(job, run) would refuse a second result even if that code were wrong. Note
what is not claimed: a job may be *simulated* twice. Only the recording
happens once.

**Why can a job not be lost?** A job leaves the queue only by being leased,
and a lease ends in exactly one of two ways: a result, or an expiry that puts
the job back. There is no third exit. The schema's `CHECK` constraints make
the in-between states impossible to store.

**What if a result arrives at the moment the lease expires?** Both operations
lock the job's row. Whichever gets the lock first wins; the other sees the new
state. The result is stored and the lease left alone, or the lease is expired
and the result refused.

**What if the worker's report succeeds but the reply is lost?** The worker
reports again. The lease is no longer current, but the attempt with that token
already holds a result, so the coordinator answers success and changes
nothing.

**What happens when the coordinator restarts?** Workers retry. The reaper
waits one lease period before it expires anything, so no live worker loses its
job to the outage. An end-to-end test kills the coordinator with SIGKILL in
the middle of a regression and checks every job afterwards.

**How do several workers claim without colliding or queueing up?**
`FOR UPDATE SKIP LOCKED`: each claim locks the first queued row that nobody
else has locked.

**Why is the cache key computed by the coordinator?** The parts that identify
the job (test, seed, fault settings) come from the coordinator's own record of
the job the worker holds, inside the same transaction that checks the lease.
The worker contributes only facts about its checkout and itself. A worker
cannot ask about one job and be answered for another.

**What makes the key complete?** It covers the test, the seed, the cycle
budget, the fault settings, every file of the testbench (through the model
fingerprint), the simulator version, the flags, the worker image and the
platform. The risky part is "every file": that list is written by hand, so
every build checks it against what the compilers actually read.

**What is never cached?** Errors, because they describe the infrastructure.
Failures, because they are looked at or rerun anyway and may be flaky. Any
result of a job found flaky; its key is quarantined. A result from a run whose
sources changed after the lookup. And nothing replaces a quarantine marker.

**What does flaky detection miss?** Only failures are rerun, so a flaky test
whose first run passes is recorded as a pass. And a test that fails three
times in a row by chance is reported as a real failure. The benchmark measures
both against the fault injector's record; the cache audit is the tool for the
first.

**Why is aging a timestamp and not a priority that grows?** A growing priority
means rewriting queued rows or computing the order at claim time. A fixed
rank, the queue time plus a head start for premerge work, gives the same
guarantee (bounded waiting for nightly jobs) with one indexed `ORDER BY` and
no writes while a job waits.

**Why are the timings queries and not counters?** The timestamps are stored
anyway, in the same transactions as the results. Numbers computed from them
survive a restart and cannot drift from what they describe. Counters in memory
would be faster to read and would have neither property.

**Why does the stimulus have its own random number generator?** A cached
result is only right if (test, seed) means the same program on every machine.
The standard library's distributions do not promise that.

**How do four workers share one compiled model?** A lock file per model, a
build into a temporary directory, and one rename. Whoever gets the lock
builds; the others wait and then find the finished model.
