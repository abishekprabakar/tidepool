# tidepool

A regression runner for hardware simulation. tidepool runs a large set of
Verilator tests on several workers, skips the tests whose inputs have not
changed, tells flaky failures from real ones, and groups failures by cause.

It is a personal project. The design under test is a small RISC-V SoC from
another project of mine, and everything runs on one machine with Docker.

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
The commit that was measured was not recorded.
<!-- benchmark-summary:end -->

## How it works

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

A regression is a list of tests and a range of seeds; every test with every
seed is one job. The coordinator keeps the jobs in Postgres and hands them to
workers under leases. A worker first asks whether the job's result is already
in the cache. If it is not, the worker compiles the testbench if needed, runs
the simulation while sending heartbeats, and reports the result. A worker that
dies stops sending heartbeats, its lease runs out, and another worker gets the
job. A job that fails is run again to see whether it is flaky, and failures
are grouped by a signature of their first error line.

| Document | What is in it |
|---|---|
| [docs/DESIGN.md](docs/DESIGN.md) | The design on one page: problem, goals, non-goals, architecture, tradeoffs |
| [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) | How each part works, what happens when something breaks, what each decision costs |
| [docs/CACHE_CORRECTNESS.md](docs/CACHE_CORRECTNESS.md) | What is in the cache key, what is never cached, and the test behind each rule |
| [docs/WALKTHROUGH.md](docs/WALKTHROUGH.md) | The code, file by file, in the order to read it |
| [benchmark/RESULTS.md](benchmark/RESULTS.md) | Every measured result, with the machine and the conditions |

## Quickstart

You need Docker with Compose, and `make`. Go is only needed for the tests and
the benchmark. The first `make up` downloads the pinned base images and
compiles tidepool; after that every step below takes about a minute or less.

**1. Start the stack.**

```sh
make up
```

This builds two images and starts six containers: Postgres, the coordinator
and four workers. Use `make up`, not `docker compose up`: the cache key needs
the digest of the worker image, which `make up` reads from Docker and passes
to the workers. Without it the workers run every job.

**2. Run a regression.**

```sh
make submit SPEC=examples/hundred.yaml
```

100 jobs of about one second each: five tests with twenty seeds. The command
prints a progress line until the last job is done, then a summary that ends
with where the time went. The first jobs wait for the two simulation models
to be compiled.

**3. Look at it.** Open http://localhost:8080. The list shows the regression;
its page has the progress, the timings and every job; a job's page has its
log.

**4. Run it again.**

```sh
make submit SPEC=examples/hundred.yaml
```

This time the summary says `100 hits`: nothing was compiled or simulated,
because no input of any job has changed.

**5. Change a file.**

```sh
echo "// touched" >> dut/rv-secure-boot-soc/rtl/uart.v
make submit SPEC=examples/hundred.yaml   # the 80 SoC jobs run again; the 20 SHA-256 jobs are hits
git checkout dut/                        # undo the edit
make submit SPEC=examples/hundred.yaml   # 100 hits again: the old contents have their old key
```

`uart.v` is part of the SoC model and not of the SHA-256 model, so only the
jobs that depend on it lose their cached results.

**6. See failures.** The design passes all its tests, so failures are
injected. This example makes about 6% of the jobs fail on every run and about
2% fail on half of their runs.

```sh
make submit SPEC=examples/faults.yaml   # 200 short jobs; some end as failed, a few as flaky
make triage ID=5                        # the failures grouped by cause; use the id that submit printed
```

`make` reports an error here, because `submit` exits with status 1 when a job
has failed. The regression's page in the dashboard shows the same groups, and
each links to an example job and its log.

**7. Kill a worker.**

```sh
make submit SPEC=examples/hundred.yaml ARGS=--no-cache     # in one terminal
docker kill $(docker compose ps -q worker | head -1)       # in another, a few seconds later
make verify ID=6                                           # when the regression has finished
```

The job the worker was running is leased again when its lease has run out,
after 15 seconds. The summary shows one expired lease, and `verify` reports
that every job has exactly one result. `make up` starts a replacement for the
killed worker.

**8. Stop.** `make down` stops the stack and keeps its data; `make reset`
also deletes the data and the compiled models.

The commands behind `make` are those of one binary. With Go 1.27 installed,
`make build` puts it in `bin/`: `bin/tidepool submit examples/hundred.yaml
--wait`, `bin/tidepool status 1 --failures`, `bin/tidepool log <job id>`. The
REST API is served under http://localhost:8080/api/v1/.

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
`cycle_budget` in [tb/manifest.yaml](tb/manifest.yaml). A regression file
lists tests, a range of seeds and a priority; see [examples/](examples/).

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

The last two pictures are of `examples/faults.yaml`. A count of failed jobs
above zero is red, a count of flaky jobs amber, and every zero is dimmed.
`/tests` shows each test's results and flakiness rate over all regressions.

The pages are rendered by the coordinator with Go's `html/template`. There is
no JavaScript framework and no build step; one small script fetches the page
again every two seconds while a regression is running, and the pages work
without it. The dashboard only reads: nothing can be submitted or changed
through it.

## The result cache

The key of a cached result is a hash over everything the result depends on:
the contents of the RTL and testbench files the test uses, the test name, the
seed, the cycle budget, the fault injection settings, the simulator version,
the compile flags and the worker image. Only passing results are stored.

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

[docs/CACHE_CORRECTNESS.md](docs/CACHE_CORRECTNESS.md) explains what is in the
key, what is never cached, how the audit works and what the cache cannot
protect against.

## Failures: flaky or real, and grouped by cause

A job that fails is run again, up to two more times. If the runs disagree
(it passes when run again, or fails in a different way) the job is `flaky`;
if it fails the same way three times it is `fail`. A job that passes the
first time is not run again.

```sh
make submit SPEC=examples/faults.yaml   # 200 short jobs with injected faults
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

## Design decisions

Each of these is argued, with what it costs, in
[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md#decisions-and-what-they-cost).

* **All state is in Postgres, and Postgres is the queue.** Leasing a job and
  recording its result are transactions next to the results themselves, so
  the coordinator can be killed at any time and "no job lost, none counted
  twice" can be checked with a query.
* **Workers pull work under leases.** A worker that stops sending heartbeats
  loses its lease, and that is the only failure detector there is.
* **Exactly once means recorded once.** A job may be simulated twice after a
  worker dies. Its result is stored only while the reporting worker's token is
  the job's current lease, and a unique index allows one result per run.
* **The cache key covers everything that can change a result, and the list of
  files is checked.** A test depends on the files its testbench lists in
  `tb/manifest.yaml`. Every build compares that list with what the compilers
  actually read and fails if they differ.
* **Only passes are cached, and only failures are rerun.** A failure is
  looked at or run again anyway. The cache audit, which runs a share of the
  hits again, is the check on results that should not have been stored.
* **Priority is one timestamp.** A job's rank is the time it was queued, plus
  a head start for premerge work. It is computed once, which makes the queue
  one indexed `ORDER BY` and still keeps nightly work from starving.
* **Timings are queries, not counters.** Every lease, lookup and result is
  stored with its time, so the metrics survive a restart and cannot disagree
  with the results.
* **The toolchain is in a pinned image and the sources are mounted.** The
  image digest is in the cache key. If the RTL were in the image, every edit
  would empty the cache.

## Known limitations

* **No authentication.** Anything that can reach the coordinator can submit
  work, act as a worker and read every log. The compose file publishes it on
  the local machine only.
* **One coordinator and one Postgres.** While either is down nothing is
  scheduled. Nothing is lost, and work continues when it is back.
* **Nothing is ever deleted.** Regressions, logs and cache entries accumulate;
  there is no retention policy.
* **A flaky test that passes its first run is not noticed**, because only
  failures are run again, and a job that happens to fail three times in a row
  is reported as a real failure. `make benchmark-flaky` measures both.
* **Failing jobs are never cached**, so they cost their simulation time in
  every regression.
* **The cache trusts what it cannot check**: the worker's report of its own
  files, the image digest it was started with, and the compiler cache inside
  the worker image. The list is in
  [docs/CACHE_CORRECTNESS.md](docs/CACHE_CORRECTNESS.md#what-the-cache-cannot-see).
* **One simulator and one small design.** Jobs here simulate for about a
  second and a model compiles in seconds. A real regression has longer jobs
  and builds that take minutes, and tidepool has one build step per
  testbench, with no dependency graph between models.
* **The benchmark was run on one laptop**, with four workers in containers,
  and the sequential baseline was run once. RESULTS.md says what else the
  machine was doing. The numbers say nothing about a compute farm.

## Benchmark

```sh
make benchmark            # the main benchmark; about an hour and twenty minutes
make benchmark-priority   # premerge during nightly, priorities on and off; about twenty minutes
make benchmark-flaky      # flaky detection against the fault injector's record; a few minutes
make benchmark-report     # rewrite benchmark/RESULTS.md and the table above from the raw results
```

The main benchmark runs one regression of 2,000 one-second jobs four ways:
one job after another with no coordinator and no cache; through tidepool with
four workers and an empty cache; again after a comment is added to one RTL
file that only the SoC tests depend on; and once more with nothing changed.
The three tidepool runs are repeated three times on freshly started stacks
and the medians are reported; the sequential run is done once, because it is
the longest part. The other two measure how long a premerge regression waits
behind a nightly one, and how often flaky detection is right.

Each script starts a stack of its own, so a stack started with `make up` is
left alone, and writes its raw numbers to `benchmark/results/` together with
the machine, its power source and the commit that was measured.
[benchmark/RESULTS.md](benchmark/RESULTS.md) and the table at the top of this
file are generated from those files and from nothing else. The scripts need
Go as well as Docker, and a machine that is doing nothing else. On a laptop,
plug it in and keep it awake. On macOS the timing scripts refuse to start on
battery power, and `caffeinate -i make benchmark` stops the machine from going
to sleep during the run.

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

To see failures, turn on fault injection. The example settings make 6% of
jobs fail on every run and another 2% fail on about half of their runs:

```sh
make harness-sweep SEEDS=25 FAULTS=configs/faults.example.yaml CYCLE_BUDGET=200000
make harness-run TEST=rand_mem SEED=32 FAULTS=configs/faults.example.yaml   # fails every time
make harness-run TEST=rand_mem SEED=45 FAULTS=configs/faults.example.yaml   # fails on some runs
```

A failing test makes the command exit with status 1, which `make` reports as
an error.

## Tests

```sh
make test             # Go tests on this machine; tests that need Verilator or Postgres are skipped if those are missing
make test-db          # the same, with a throwaway Postgres container, so the queue and lease tests run
make test-race        # the same again, under Go's race detector
make test-container   # everything, inside the image the workers use
make e2e              # three tests against real containers, each on a stack of its own (about two minutes)
make fuzz             # thirty seconds of fuzzing for each parser of text tidepool does not control
```

The end-to-end tests kill a worker container in the middle of a regression,
then kill the coordinator in the middle of another, and check each time that
every job finished exactly once; the third runs a regression cold, warm, with
`--no-cache` and with a full cache audit. `make test-db`, `make test-race`,
`make e2e` and `make fuzz` need Go on this machine as well as Docker.
[docs/WALKTHROUGH.md](docs/WALKTHROUGH.md#11-where-each-claim-is-tested) lists
which test stands behind which claim.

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
docs/                  design, architecture, cache correctness, code walkthrough, screenshots
```

## Licence

MIT, see [LICENSE](LICENSE). The design in `dut/` has its own licences, listed
in [dut/PROVENANCE.md](dut/PROVENANCE.md).
