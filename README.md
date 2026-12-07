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
| Result cache | not built |
| Flaky detection, failure triage, priorities | not built |
| Dashboard, metrics, benchmark | not built |

There are no performance numbers yet. When there are, they will be in
`benchmark/RESULTS.md`.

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
behind them is served on http://localhost:8080 under `/api/v1/`.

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
make e2e              # starts a separate stack, kills a worker container mid-regression,
                      # and checks that every job finished exactly once (about a minute)
```

`make test-db` and `make e2e` need Go on this machine as well as Docker.

## Layout

```
cmd/tidepool/          command-line entry point: coordinator, worker, submit, status, log, verify, harness
internal/api/          the data exchanged over REST; the regression file format
internal/store/        Postgres: schema migrations, the job queue, leases, results
internal/coordinator/  the REST server and the loop that expires leases
internal/worker/       the worker loop: lease, run, heartbeat, report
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
test/e2e/              end-to-end test against the real containers
docs/DESIGN.md         design document
```

## Licence

MIT, see [LICENSE](LICENSE). The design in `dut/` has its own licences, listed
in [dut/PROVENANCE.md](dut/PROVENANCE.md).
