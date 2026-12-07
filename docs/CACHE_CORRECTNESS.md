# Cache correctness

tidepool skips a job when it already has the result. This page says when that
is safe, how the code makes sure of it, what it deliberately does not cache,
and what can still go wrong. Each claim names the test that checks it.

## The rule

A stored result may be returned for a job only if running the job now would
give the same result.

A cache can break this rule in two directions. A **false hit** returns a
result for a job that would behave differently now: a real failure is
reported as a pass and nobody looks. A **false miss** runs a job whose result
was already known: time is wasted and nothing else. Every choice below takes
the false miss when the alternative is any risk of a false hit.

## What is in the key

The cache key is a SHA-256 over everything that can change a job's result.
Two jobs share a key only if all of this is equal.

| Input | Why it can change the result | Where the value comes from |
|---|---|---|
| Test name | It selects the stimulus generator and the checks. | The coordinator's record of the job. |
| Seed | It determines the random stimulus. | The coordinator's record of the job. |
| Fault injection config | With injection on, the config decides which jobs get a fault and which one. It is hashed in full: salt, both percentages, the failure probability and both lists of kinds, in order. "No fault injection" is its own value, different from every config, including an empty one. | The coordinator's record of the regression. |
| Cycle budget | It sets how long the simulation runs, and so what is tested. | The worker: the regression's override, or else the test's budget in the worker's manifest. |
| Contents of every RTL file, testbench source and included header of the test's testbench | They are the design and the checker. | The worker hashes each file; the hashes go into the model fingerprint. |
| Simulator version | Another Verilator may generate another model. | The worker runs `verilator --version`; part of the model fingerprint and also listed separately. |
| Compile flags | Verilator flags, C++ flags, include directories and the top module change the model. | The worker's manifest; part of the model fingerprint. |
| Wall-clock timeout | A run that exceeds it fails. | The worker's manifest. |
| Fault kinds the testbench implements | With injection on, they decide which fault a selected job gets. | The worker's manifest. |
| Worker image digest | The image holds the C++ compiler, its libraries and the tidepool binary, which contains the harness and the fault selection. | Read from Docker by `make up` and passed to the worker. |
| Platform | The same image digest can cover builds for different CPU architectures. | The worker (`linux/arm64`, for example). |
| Key format version | If the way keys are built changes, old entries must become unreachable rather than be read under a new meaning. | A constant in `internal/cachekey`. |

The model fingerprint (`internal/harness/fingerprint.go`) is itself a SHA-256
over the simulator version, the top module, the flags, the include
directories and, for each input file, its repository-relative path and the
hash of its content. Paths are relative, so moving the checkout does not
change the key.

Tests:

* Every input, one at a time, changes the key, and no two of those changes
  collide: `TestEveryInputChangesTheKey` in `internal/cachekey`.
* A simulator version change, a flag change and a source file change reach
  the key when it is built from real files:
  `TestSimulatorVersionChangeChangesTheKey`,
  `TestCompileFlagChangeChangesTheKey`, `TestSourceFileChangeChangesTheKey`.
* Fault injection on never shares a key with fault injection off:
  `TestFaultsOnNeverSharesAKeyWithFaultsOff` (the key),
  `TestFaultInjectionIsPartOfTheKey` (the database, both directions, and each
  run gets its own log back), `TestRealCacheSeparatesRunsThatDiffer` (real
  simulations, with a fault config that selects no job at all).
* The cycle budget is part of the key: `TestCycleBudgetIsPartOfTheKey`,
  `TestRealCacheSeparatesRunsThatDiffer`.
* Each thing the worker reports is part of the key:
  `TestEveryPartOfTheEnvironmentIsPartOfTheKey`.
* A file the testbench does not use leaves the key alone:
  `TestUnrelatedFileChangeKeepsTheKey`. With real simulations, editing
  `uart.v` invalidates the SoC tests and not the SHA-256 tests, and editing a
  header both testbenches include invalidates everything:
  `TestRealCacheInvalidatesOnlyWhatDependsOnAnEditedFile`.

## How the key is built

Each input is written to the hash as `name length:value` on its own line. The
length is what keeps values from sliding into each other: `("ab", "c")` and
`("a", "bc")` give different bytes. Lists are written with their element
count first (`TestFieldBoundariesAreUnambiguous`).

An input that is missing is an error, not an empty string. A key built without
the image digest, say, would be shared by workers on different images
(`TestMissingInputsAreRejected`, `TestIncompleteEnvironmentIsRejected`).

The key of one fixed set of inputs is written down in `TestKeyFormatIsPinned`.
If someone changes how keys are built without changing the format version,
that test fails. The pinned value was also computed independently with a few
lines of Python.

**The coordinator computes the key, not the worker.** The worker reports the
facts about its checkout and itself. The coordinator takes the test name, the
seed and the fault config from its own database row for the job the worker
holds a lease on, and hashes both together inside the same transaction that
answers the lookup. A worker cannot get a hit for a job other than the one it
leased. If the regression sets a cycle budget and the worker reports another,
the lookup is refused (`TestBudgetThatContradictsTheRegressionIsRejected`).

## Keeping the inputs honest

A key is only as good as the list of files it covers and the moment at which
they are read.

**The file list is checked against what the compilers read.** After each
build the harness reads the dependency files the C++ compiler and Verilator
wrote, and fails the build if they read a repository file that
`tb/manifest.yaml` does not list for the testbench. A file that is used but
not listed could change without the key changing
(`TestIntegrationUndeclaredIncludeFailsBuild`).

**Nothing about the sources is remembered between jobs.** For every job the
worker reads the manifest again and hashes the files again
(`harness.LiveRunner`). An edit takes effect at the next job, with no restart
(`TestFactsSeeASourceEditImmediately`, `TestFactsSeeAManifestEditImmediately`).

**An edit during a build throws the model away.** The fingerprint is taken
before compiling and again after. If they differ, the model may be built from
a mixture of old and new files, and it is discarded
(`TestIntegrationInputChangedDuringBuildDiscardsModel`).

**An edit between the lookup and the run keeps the result out of the cache.**
The key describes the files at the moment of the lookup. The run reports the
fingerprint of the model it actually used and its cycle budget. If either
differs from what the key was computed from, the result is recorded for the
job but not stored in the cache (`TestResultFromOtherSourcesIsNotStoredUnderTheKey`,
`TestIntegrationFactsMatchTheModelThatRuns`).

## What is stored, and what never is

Only a **pass** is stored.

* An **error** is never stored. Status `error` means the job said nothing
  about the design: the model did not build, or the worker could not run the
  test. Storing it would replay an infrastructure problem after it was fixed.
* A **failure** is not stored either. A failing job will be looked at or run
  again anyway, and a failure seen once may be a flaky one. This is stricter
  than necessary for a failure that is known to repeat, and it costs a re-run
  of every failing job in every regression.
* A result from a run that **was told to bypass the cache** is not stored: a
  job of a regression submitted with `--no-cache`, a rerun of a job that
  failed, or any job on a worker without an image digest.
* A result under a **quarantined** key is not stored (next section).

The rule is in one function, `store.CacheableStatus`, and the database
enforces it a second time: the `cache_entries` table has a constraint that a
usable entry has status `pass`, so the table refuses anything else even if the
Go code were wrong (`TestErrorsAndFailuresAreNeverCached`,
`TestDatabaseRefusesACacheEntryThatIsNotAPass`).

If two jobs with the same key run at the same time, the first result is
stored and the second leaves it alone (`TestFirstResultUnderAKeyWins`).

A hit finishes the job with the stored result and the stored log, byte for
byte (`TestCacheHitReturnsTheStoredResultAndLog`). It goes through the same
lease check as a normal result, so a hit counts once like any other result
and a worker whose lease expired cannot finish a job through the cache
(`TestCacheHitIsRecordedOnce`, `TestCacheLookupNeedsTheCurrentLease`).

## Results that turn out not to be reproducible

A key can be **quarantined**. A quarantined key is never returned by a lookup,
and nothing is stored under it again, however often the job passes afterwards
(`TestQuarantinedKeyIsNeverServedOrRefilled`). A key can be quarantined before
anything was stored under it (`TestKeyCanBeQuarantinedBeforeAnythingIsStored`).
The quarantine is tied to the key, so it ends by itself when the job's inputs
change.

Two things quarantine a key:

1. **An audit mismatch** (next section).
2. **A flaky verdict.** A job that fails is run again, up to two more times.
   If the runs disagree, the job is flaky and every cache key computed for it
   is quarantined in the same transaction that records the verdict
   (`TestFlakyJobQuarantinesItsCacheKey`).

Three details make the second one hold together:

* **A rerun never reads the cache.** If another regression stored a pass under
  the same key between the failing run and the rerun, the rerun still runs:
  the point of a rerun is to see what the job does now
  (`TestRerunIsNeverAnsweredFromTheCache`).
* **The passing rerun is not stored.** Reruns do not write to the cache
  either, so the pass that revealed the flakiness cannot become a cached pass.
* **The key is known even when the cache is not used.** A worker asks the
  coordinator about every job, including the jobs of a `--no-cache` regression
  and reruns; the answer is then "bypass", but the key is recorded on the
  attempt. So when a `--no-cache` run finds a job flaky, a pass that an
  earlier regression stored for the same job is withdrawn
  (`TestFlakyVerdictWithdrawsAnEarlierStoredPass`). With fake and with real
  simulations: `TestFlakyJobsAreDetectedAndKeptOutOfTheCache`,
  `TestRealFailingAndFlakyJobs`.

A job that fails the same way on every run is not flaky and quarantines
nothing; there was never anything stored for it
(`TestConsistentFailureDoesNotQuarantine`).

What this does not cover: a flaky test whose first run happens to pass is
stored as a pass. Later regressions get a hit and do not run it, so its
flakiness stays hidden until an input changes or an audit re-runs it. That is
the reason for the audit.

## The audit

A regression can ask for a share of its cache hits to be run again:
`cache_audit_percent: 2` in the regression file, or `--audit-percent 2` on
`tidepool submit`. It is off by default.

For each hit the coordinator draws a random number; with the requested
probability the answer to the worker is "audit" instead of "hit". The worker
then runs the job as if it were a miss. When the result comes back the
coordinator compares it with the stored one:

| Compared | Why |
|---|---|
| Status | The obvious difference: stored pass, re-run fail. |
| Simulated cycle count | A run that takes another number of cycles did something different, even if it also passed. |
| Hash of the testbench's output | The lines the testbench prints (stimulus checksum, counts, final state) are a function of the model, the test, the seed and the budget. The harness's own lines carry dates and run times and are left out. |

Passing again is not enough to match. A key that misses an input shows up as a
different cycle count or different output long before it turns a pass into a
failure.

The outcome is one of:

* **match**: the re-run reproduced the stored result. The entry stays.
* **mismatch**: it did not. The entry is quarantined at once, the mismatch
  and its detail are recorded on the job, and the coordinator logs an error.
* **inconclusive**: the re-run ended in an error, or a source file changed
  between the lookup and the re-run. Nothing can be concluded and the entry
  stays.

The audited job gets the result of its re-run, since that is what was just
observed. If the re-run failed, the job is then treated like any failing job:
it is run again, and ends as flaky or as a failure
(`TestAuditedJobThatFlakesIsBothAMismatchAndFlaky`).

**Where the outcome is reported.** `tidepool status` shows the counts and
lists every mismatch:

```
  cache           81 hits, 0 misses, 19 hits re-run for audit, 0 bypassed
  cache audit     20% of hits re-run: 19 matched, 0 MISMATCHED, 0 inconclusive
```

```
CACHE AUDIT MISMATCH: these stored results were not reproduced by a fresh run.
  job 957    sha_single    seed=20     stored result is pass, the re-run is fail (sim_crash)
```

The same counts are in the JSON from `GET /api/v1/regressions/{id}`, and each
job in the job list carries its `audit_outcome` and `audit_detail`.
`tidepool submit --wait` exits with a non-zero status if there was a mismatch,
even if every job passed.

**How much to audit.** A wrong entry is caught the first time one of its hits
is chosen and the re-run differs. If each hit is audited with probability
*p*, the chance that an entry which always differs survives *n* hits is
(1 − *p*)^*n*. That is arithmetic, not a measurement:

| Audit percentage | Hits until a wrong entry is caught with 50% probability | with 95% probability |
|---|---|---|
| 1% | 69 | 299 |
| 2% | 35 | 149 |
| 5% | 14 | 59 |
| 10% | 7 | 29 |

A flaky entry that fails only some of the time takes proportionally longer.
The cost of the audit is the share of hits that run again: at 5%, one in
twenty skipped jobs is not skipped.

Tests: `TestAuditRerunsAHitAndRecordsAMatch`,
`TestAuditMismatchIsReportedAndTheEntryWithdrawn` (three kinds of difference),
`TestAuditRerunThatErrorsIsInconclusive`,
`TestAuditRerunOnOtherSourcesIsInconclusive`,
`TestAuditPercentDecidesWhichHitsAreRerun`, `TestAuditRateOverManyHits`,
`TestAMissIsNotAudited`, `TestAuditMismatchIsReportedInStatus` (over HTTP),
`TestStatusOutputShowsCacheAndAudit` and
`TestAuditMismatchMakesTheExitStatusNonZero` (the command line).
`TestRealAuditMatchesGoodEntriesAndFindsABadOne` audits every hit with real
simulations: all match, then one stored cycle count is falsified in the
database and the audit finds exactly that one. The end-to-end test does a
100% audit in the real containers.

## `--no-cache`

`tidepool submit regress.yaml --no-cache` (or `no_cache: true` in the file)
runs every job. The cache is neither read nor written, so a `--no-cache` run
cannot be affected by the cache and cannot affect it
(`TestNoCacheRegressionNeitherReadsNorWrites`).

To check the cache rather than avoid it, use `--audit-percent 100`: every hit
is re-run and compared, and wrong entries are withdrawn.

## What the cache cannot see

* **Files outside the repository that are not in the image.** Workers are
  meant to run in the pinned image. A worker started by hand on a developer
  machine uses that machine's compiler and libraries, and the image digest it
  is given is whatever its operator typed. Do not share a cache between such
  a worker and containerised ones.
* **A wrong image digest.** A container cannot find out its own image digest.
  `make up` reads it from Docker right after the build and passes it in. A
  worker that is given no digest does not use the cache at all; a worker that
  is given a stale one by other means would compute wrong keys.
* **The compiler cache under the compile step.** The Verilator image
  contains `ccache`, and its Verilator is configured to compile through it.
  So every worker container keeps the object files it has compiled, in
  `~/.cache/ccache`, until the container is removed. tidepool
  does not manage this cache and it is not in the key. It does not have to
  be: which model a job runs is decided by the model fingerprint, and ccache
  only changes how long that model takes to compile. But a model is linked
  from those objects, so the result cache trusts ccache to hand back what the
  compiler would have produced. An audit would not catch a model linked from
  a wrong object, because it runs the same compiled model again. ccache tells
  compilers apart by size and modification time, which cannot change inside a
  container of a pinned image. `CCACHE_DISABLE=1` in the worker's environment
  switches it off. Its effect on compile times shows in
  [benchmark/RESULTS.md](../benchmark/RESULTS.md).
* **The host.** The kernel and the CPU model are not in the key. A test whose
  result depends on them is nondeterministic as far as the cache can tell.
* **Tests that are not deterministic.** See the section on quarantine. The
  cache assumes that the same inputs give the same result and can only detect
  violations by re-running, which is what the audit does.
* **The worker's word.** The coordinator computes the key, but from facts the
  worker reports. A worker with a bug in its hashing could report a wrong
  fingerprint. There is no authentication either: anything that can reach the
  coordinator can act as a worker.
* **Direct edits to the database or the log directory.** An entry changed by
  hand is trusted until an audit re-runs it.
* **Entries are never removed.** There is no eviction; the table and the log
  directory grow with every distinct key.

## Looking at what the cache did

```sh
tidepool status 5            # hit, miss, audit and bypass counts; audit outcomes
tidepool status 5 --jobs     # the cache outcome of each job
tidepool job 412             # one job: its cache key and what the key was computed from
tidepool job 412 --json      # the same, complete
curl localhost:8080/api/v1/cache/<key>    # the stored entry: state, inputs, the job it came from
```

To find out why a job missed, compare the `cache_inputs` of its attempt with
those of an earlier run of the same test and seed. The field that differs is
the reason.
