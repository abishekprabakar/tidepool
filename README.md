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
| Coordinator, workers, leases | not built |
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

## Running the harness

You need Docker with Compose, and `make`.

```sh
make image                         # build the images; downloads the pinned base images the first time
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
```

A failing test makes the command exit with status 1, which `make` reports as
an error.

Without Docker, install Go 1.27 and Verilator 5.052 and use the binary directly:

```sh
make build
bin/tidepool harness run --test sha_multi --seed 7 --print-log
```

## Tests

```sh
make test             # Go tests; the ones that need Verilator are skipped if it is missing
make test-container   # everything, inside the same image the workers use
```

## Layout

```
cmd/tidepool/        command-line entry point
internal/harness/    model build, single-test run, fault injection
tb/manifest.yaml     testbenches, their input files and their tests
tb/soc/              SoC testbench: program generator, reference model, scoreboard
tb/sha256/           SHA-256 accelerator testbench
tb/common/           seeded random number generator, argument parsing
dut/                 design under test (snapshot) and its provenance
configs/             example fault injection settings
docker/              worker image and the pinned base image digests
docs/DESIGN.md       design document
```

## Licence

MIT, see [LICENSE](LICENSE). The design in `dut/` has its own licences, listed
in [dut/PROVENANCE.md](dut/PROVENANCE.md).
