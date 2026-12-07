# tidepool developer commands.
#
#   make build           compile the tidepool binary into bin/
#   make test            run the Go tests on this machine (tests that need
#                        Verilator are skipped if it is not installed)
#   make image           build the worker and dev container images
#   make test-container  run the whole test suite inside the dev image
#   make harness-list    list the tests the harness can run
#   make harness-run     run one test in the worker image
#                        (TEST=rand_mix SEED=42 FAULTS=configs/faults.example.yaml)
#   make harness-sweep   run every test over a few seeds in the worker image
#                        (SEEDS=5 FAULTS=... CYCLE_BUDGET=...)
#   make check-dut       verify the design snapshot against its checksums
#   make clean           remove bin/, build/ and out/

TEST         ?= rand_mix
SEED         ?= 42
SEEDS        ?= 5
FAULTS       ?=
CYCLE_BUDGET ?=

COMPOSE = docker compose
HARNESS = $(COMPOSE) run --rm harness

# Optional flags, added only when the variable is set.
FAULT_FLAG  = $(if $(FAULTS),--faults $(FAULTS),)
BUDGET_FLAG = $(if $(CYCLE_BUDGET),--cycle-budget $(CYCLE_BUDGET),)

.PHONY: build test image test-container harness-list harness-run harness-sweep check-dut clean

build:
	go build -o bin/tidepool ./cmd/tidepool

test:
	go vet ./...
	go test ./...

image:
	$(COMPOSE) build harness dev

test-container:
	$(COMPOSE) run --rm dev

harness-list:
	$(HARNESS) list

harness-run:
	$(HARNESS) run --test $(TEST) --seed $(SEED) $(FAULT_FLAG) $(BUDGET_FLAG) --print-log

harness-sweep:
	$(HARNESS) sweep --seeds $(SEEDS) $(FAULT_FLAG) $(BUDGET_FLAG)

check-dut:
	go test ./dut/

clean:
	rm -rf bin build out
