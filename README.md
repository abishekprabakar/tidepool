# tidepool

A regression runner for hardware simulation. It is meant to run a large set of
Verilator tests across several workers, skip the tests whose inputs have not
changed, tell flaky failures from real ones, and group failures by cause.

This is a personal project and it is not finished. The design is in
[docs/DESIGN.md](docs/DESIGN.md).

## Status

| Part | State |
|---|---|
| Design under test, two seeded testbenches, test harness, fault injection, worker image | built |
| Coordinator, workers, leases, requeue after a worker dies, REST API, CLI | built |
| Result cache keyed by content hash, `--no-cache`, cache audit | built |
| Flaky detection, per-test flakiness rate, failure triage, premerge/nightly priorities with aging | built |
| Per-job metrics, Prometheus endpoint, web dashboard | built |
| Benchmark: a 2,000-job regression run sequentially and through tidepool, queue priorities, flaky detection | built, measured |

<!-- benchmark-summary:begin -->
| One regression of 2,000 jobs, about one second of simulation each | Wall-clock | Against (a) |
|---|---|---|
| (a) One job after another, no cache | 2012.4 s (33.5 min) | 1.0x |
| (b) tidepool, 4 workers, empty cache | 585.8 s (9.8 min) | 3.4x faster |
| (c) tidepool, 4 workers, after an edit to one RTL file that 1,000 of the jobs depend on | 301.0 s (5.0 min) | 6.7x faster |
| (d) tidepool, 4 workers, nothing changed | 3.6 s | about 560x faster |

Measured on 2026-12-07 on one machine (Apple M5, 10 cores). (b), (c) and (d) are medians of 3 runs;
(a) was run once. What the machine was doing at the time, where the time went, and
why (b) is not four times faster are in [benchmark/RESULTS.md](benchmark/RESULTS.md).
<!-- benchmark-summary:end -->

## The workload

The design under test is a small RISC-V SoC with a SHA-256 accelerator, copied
from a separate project of mine (see [dut/PROVENANCE.md](dut/PROVENANCE.md)).
Its CPU core is [PicoRV32](https://github.com/YosysHQ/picorv32), which is
third-party code.

Two testbenches run on it. A job is one test name and one seed.

| Testbench | Tests | What a job does |
|---|---|---|
| `soc` | `rand_alu`, `rand_mem`, `rand_branch`, `rand_mix` | Generates a random RV32I program from the seed, runs it on the whole SoC, and compares every register and a 4 KB memory window with a reference model. |
| `sha256` | `sha_single`, `sha_multi`, `sha_boundary`, `sha_bswap` | Drives the accelerator alone with random messages from the seed and compares each digest with a software SHA-256. |

A job simulates for about one second by default. The length is set per test by
`cycle_budget` in [tb/manifest.yaml](tb/manifest.yaml).

## Running a regression

You need Docker with Compose, and `make`.

```sh
make up                                  # build the images; start Postgres, the coordinator and 4 workers
make submit SPEC=examples/hundred.yaml   # 100 one-second jobs; prints progress until they are done
make status ID=1 ARGS=--failures         # the summary again, plus any jobs that did not pass
make verify ID=1                         # check that every job has exactly one result
make down                                # stop; "make reset" also deletes the data
```

A regression file lists tests, a range of seeds and a priority; every test is
run with every seed. See [examples/](examples/).

To watch the recovery from a dead worker, kill one while a regression runs:

```sh
make submit SPEC=examples/hundred.yaml   # in one terminal
docker kill $(docker compose ps -q worker | head -1)    # in another, a few seconds later
```

The job the worker was running is leased again once its lease has expired (15
seconds by default). `make status` then shows one expired lease and
`make verify` still reports one result per job. `make up` starts a replacement
for the killed worker.

The same commands are available without the container, if Go 1.27 is
installed: `make build`, then `bin/tidepool submit examples/hundred.yaml
--wait`, `bin/tidepool status 1`, `bin/tidepool log <job id>`. The REST API
behind them is served on http://localhost:8080 under `/api/v1/`, and the
dashboard on http://localhost:8080 itself.

## The dashboard

http://localhost:8080 lists the regressions, newest first. The list and a
regression's page refresh themselves while a regression runs.

![The list of regressions: state, progress, failed and flaky counts, cache hit rate and time](docs/images/dashboard-index.png)

![A regression's page: progress, verdict counts, cache hit rate, retries, timings and failures grouped by cause](docs/images/dashboard-regression.png)

The page of a regression has its progress, the pass, fail, flaky and error
counts, the cache hit rate, where the jobs spent their time, the failures
grouped by signature with one example job each, the flakiness rate per test,
and the job list, which can be narrowed to one verdict or one signature. The
things tidepool retries or checks on its own are always on the page, zeros
included: reruns, expired leases, model build retries, and what the cache
audit found.

A job's page shows every run of the job, what the result cache did and what
its key was computed from, and the log of each run with the failing line
marked:

![A job's page: a flaky job with one failing and one passing run, its quarantined cache entry and the log of the failing run](docs/images/dashboard-job.png)

The last two pictures are of `examples/faults.yaml`, which turns fault
injection on. A count of failed jobs above zero is red, a count of flaky jobs
amber, and every zero is dimmed.
`/tests` shows each test's results and flakiness rate over all regressions.

The pages are rendered by the coordinator with Go's `html/template`. There is
no JavaScript framework and no build step; one small script fetches the page
again every two seconds while a regression is running, and the pages work
without it. The dashboard only reads: nothing can be submitted or changed
through it.

## Metrics

Each job records how long it waited in the queue, how long the cache lookup
took, how long it simulated, and whether it was a cache hit or a miss.

```sh
make status ID=1                 # includes the median, 95th percentile and longest of each, per job
make job ID=17                   # the timings and cache outcome of one job
curl -s localhost:8080/api/v1/regressions/1/metrics   # the same numbers as JSON
curl -s localhost:8080/metrics                        # totals in the Prometheus text format
```

The timings are computed from timestamps the coordinator stores with every
lease, lookup and result, so they are still there after a coordinator restart.
`/metrics` has jobs by state and by verdict, cache outcomes and audit
outcomes, expired leases, reruns, build retries and total simulation time.

## The result cache

A job whose inputs have not changed is not run again. Submit the same
regression twice and the second one finishes from the cache:

```sh
make submit SPEC=examples/hundred.yaml   # first time: 100 misses, everything runs
make submit SPEC=examples/hundred.yaml   # second time: 100 hits, nothing runs
```

The key of a cached result is a hash over everything the result depends on:
the contents of the RTL and testbench files the test uses, the test name, the
seed, the cycle budget, the fault injection settings, the simulator version,
the compile flags and the worker image. Editing a file invalidates the tests
that use it and no others:

```sh
echo "// touched" >> dut/rv-secure-boot-soc/rtl/uart.v
make submit SPEC=examples/hundred.yaml   # the 80 SoC jobs run again; the 20 SHA-256 jobs are hits
git checkout dut/                        # undo the edit
make submit SPEC=examples/hundred.yaml   # 100 hits again: the old contents have their old key
```

Two options control it, as flags or in the regression file:

```sh
make submit SPEC=examples/hundred.yaml ARGS=--no-cache             # run everything; do not read or write the cache
make submit SPEC=examples/hundred.yaml ARGS="--audit-percent 20"   # run 20% of the hits again and compare with the stored results
make job ID=412                                                    # one job: its cache key and what the key was computed from
```

An audit re-run that does not reproduce the stored result is reported by
`status`, makes `submit --wait` exit with an error, and withdraws the stored
result. To see it happen, run `examples/faults.yaml` twice, the second time
with `ARGS="--audit-percent 100"`. The example makes a few jobs fail on about
half of their runs, so a pass stored by the first run may fail when it is run
again. Which jobs do is random; if no mismatch shows up, run the audited
regression once more.

Only passing results are cached. [docs/CACHE_CORRECTNESS.md](docs/CACHE_CORRECTNESS.md)
explains what is in the key, what is never cached, how the audit works and
what the cache cannot protect against.

Start the stack with `make up`, not `docker compose up`: the cache key needs
the digest of the worker image, which `make up` reads from Docker and passes
to the workers. Without it the workers run every job.

## Failures: flaky or real, and grouped by cause

A job that fails is run again, up to two more times. If the runs disagree
(it passes when run again, or fails in a different way) the job is `flaky`;
if it fails the same way three times it is `fail`. A job that passes the
first time is not run again.

```sh
make submit SPEC=examples/faults.yaml   # 200 short jobs with injected faults; some fail every time, some only sometimes
make status ID=1                        # counts passed, failed and flaky, and lists the tests that had flaky jobs
make triage ID=1                        # the failures grouped by cause, each with a count and an example job
make tests                              # per test: runs, passed, failed, flaky, flakiness rate
```

`triage` groups failures by signature. The signature is a hash of the
failure's kind and its first error line with the variable parts removed
(numbers, hex values, timestamps, paths), so the same illegal instruction at
two different cycles is one group. Each group names an example job;
`make job ID=<n>` and `bin/tidepool log <n>` show it.

The flakiness rate of a test is its flaky runs divided by its total runs,
where a run is a job that was actually run and gave a verdict; jobs answered
from the cache do not count. A flaky job's cache entry is withdrawn, so the
job runs for real in every later regression.

`submit --wait` exits with an error if a job failed or ended in an error. A
flaky job is reported but does not make the exit status non-zero.

## Premerge before nightly

A regression file says `priority: premerge` or `priority: nightly`. A premerge
job goes ahead of nightly jobs that are waiting in the queue; a job that is
already running is not interrupted. So that nightly work cannot starve, a
nightly job that has waited 15 minutes (`TIDEPOOL_NIGHTLY_DELAY`) is no longer
overtaken by new premerge jobs.

```sh
make submit SPEC=examples/hundred.yaml ARGS=--no-cache    # nightly, in one terminal
make submit SPEC=examples/premerge.yaml ARGS=--no-cache   # premerge, in another, a few seconds later
```

`make benchmark-priority` measures the effect: a 50-job premerge regression
submitted during a 500-job nightly one, with priorities on and off. The
numbers are in [benchmark/RESULTS.md](benchmark/RESULTS.md).

## Benchmark

```sh
make benchmark            # the main benchmark; about an hour and twenty minutes
make benchmark-priority   # premerge during nightly, priorities on and off; about twenty minutes
make benchmark-flaky      # flaky detection against the fault injector's record; a few minutes
make benchmark-report     # rewrite benchmark/RESULTS.md from the raw results
```

The main benchmark runs one regression of 2,000 one-second jobs four ways:
one job after another with no coordinator and no cache; through tidepool with
four workers and an empty cache; again after a comment is added to one RTL
file that only the SoC tests depend on; and once more with nothing changed.
The three tidepool runs are repeated three times on freshly started stacks
and the medians are reported; the sequential run is done once, because it is
the longest part.

Each script starts a stack of its own, so a stack started with `make up` is
left alone, and writes its raw numbers to `benchmark/results/`.
[benchmark/RESULTS.md](benchmark/RESULTS.md) is generated from those files and
from nothing else. The scripts need Go as well as Docker, and a machine that
is doing nothing else. On a laptop, plug it in and keep it awake. On macOS the
timing scripts refuse to start on battery power, and `caffeinate -i make
benchmark` stops the machine from going to sleep during the run.

## Running the harness on its own

The harness runs tests directly, one after another, without a coordinator.

```sh
make harness-list                  # show the tests
make harness-run TEST=rand_mix SEED=42
make harness-sweep SEEDS=5         # all 8 tests x 5 seeds, one after another
```

The first run compiles the two simulation models, which takes a few seconds
each. They are kept in a Docker volume and reused until one of their input
files changes.

The design passes all its tests, so to see failures you turn on fault
injection. The example settings make 6% of jobs fail on every run and another
2% fail on about half of their runs:

```sh
make harness-sweep SEEDS=25 FAULTS=configs/faults.example.yaml CYCLE_BUDGET=200000
make harness-run TEST=rand_mem SEED=32 FAULTS=configs/faults.example.yaml   # fails every time
make harness-run TEST=rand_mem SEED=45 FAULTS=configs/faults.example.yaml   # fails on some runs
make submit SPEC=examples/faults.yaml                                       # the same, through the coordinator
```

A failing test makes the command exit with status 1, which `make` reports as
an error.

## Tests

```sh
make test             # Go tests on this machine; tests that need Verilator or Postgres are skipped if those are missing
make test-db          # the same, with a throwaway Postgres container, so the queue and lease tests run
make test-container   # everything, inside the image the workers use
make e2e              # starts a separate stack twice: kills a worker container mid-regression and
                      # checks that every job finished exactly once and that the dashboard and
                      # /metrics show the expired lease; then runs a regression cold, warm, with
                      # --no-cache and with a full cache audit (about a minute and a half)
```

`make test-db` and `make e2e` need Go on this machine as well as Docker.

## Layout

```
cmd/tidepool/          command-line entry point: coordinator, worker, submit, status, triage, tests, job, log, verify, harness
internal/api/          the data exchanged over REST; the regression file format
internal/cachekey/     the result cache key: what goes into it and how it is hashed
internal/store/        Postgres: schema migrations, the job queue and its order, leases, results, reruns, the result cache, timings
internal/flaky/        the rule that decides between rerun, pass, fail and flaky
internal/triage/       failure message normalization and signatures
internal/coordinator/  the REST server, the Prometheus endpoint and the loop that expires leases
internal/dashboard/    the web pages: templates, one stylesheet, one small script
internal/worker/       the worker loop: lease, ask the cache, run, heartbeat, report
internal/client/       Go client for the REST API
internal/logstore/     job logs as files named by their SHA-256
internal/verify/       the "no job lost, none counted twice" check
internal/harness/      model build, single-test run, fault injection
tb/manifest.yaml       testbenches, their input files and their tests
tb/soc/                SoC testbench: program generator, reference model, scoreboard
tb/sha256/             SHA-256 accelerator testbench
tb/common/             seeded random number generator, argument parsing
dut/                   design under test (snapshot) and its provenance
examples/              example regression files
configs/               example fault injection settings
docker/                Dockerfile and the pinned image digests
test/e2e/              end-to-end tests against the real containers
benchmark/             measurement scripts and the program behind them, raw results, RESULTS.md
docs/DESIGN.md         design document
docs/CACHE_CORRECTNESS.md   when a cached result may be used, and how that is enforced and checked
docs/images/           screenshots of the dashboard
```

## Licence

MIT, see [LICENSE](LICENSE). The design in `dut/` has its own licences, listed
in [dut/PROVENANCE.md](dut/PROVENANCE.md).
