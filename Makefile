# tidepool developer commands.
#
# The stack (Postgres, coordinator, workers), in containers:
#   make up              build the images and start the stack
#   make submit          submit a regression and wait for it
#                        (SPEC=examples/hundred.yaml)
#   make status          show a regression (ID=1; add ARGS=--failures)
#   make verify          check that no job was lost or counted twice (ID=1)
#   make logs            follow the coordinator and worker logs
#   make down            stop the stack; data is kept
#   make reset           stop the stack and delete its data and model cache
#
# Tests:
#   make test            Go tests on this machine; tests that need Verilator
#                        or Postgres are skipped if those are missing
#   make test-db         the same, with a throwaway Postgres container, so
#                        the queue and lease tests run too
#   make test-container  the whole suite inside the dev image, with Postgres
#   make e2e             start a separate stack, kill a worker mid-regression,
#                        check every job finished exactly once
#
# The harness alone, without a coordinator:
#   make harness-list    list the tests
#   make harness-run     run one test (TEST=rand_mix SEED=42 FAULTS=... CYCLE_BUDGET=...)
#   make harness-sweep   run every test over a few seeds (SEEDS=5 FAULTS=... CYCLE_BUDGET=...)
#
# Other:
#   make build           compile the tidepool binary into bin/
#   make image           build the images without starting anything
#   make check-dut       verify the design snapshot against its checksums
#   make clean           remove bin/, build/ and out/

SPEC         ?= examples/hundred.yaml
ID           ?= 1
ARGS         ?=
TEST         ?= rand_mix
SEED         ?= 42
SEEDS        ?= 5
FAULTS       ?=
CYCLE_BUDGET ?=

# Where the test-postgres service of compose.yaml listens on this machine.
TEST_DATABASE_URL = postgres://tidepool:tidepool@localhost:55432/tidepool_test

COMPOSE = docker compose
CLI     = $(COMPOSE) run --rm cli
HARNESS = $(COMPOSE) run --rm harness

# Optional flags, added only when the variable is set.
FAULT_FLAG  = $(if $(FAULTS),--faults $(FAULTS),)
BUDGET_FLAG = $(if $(CYCLE_BUDGET),--cycle-budget $(CYCLE_BUDGET),)

.PHONY: up submit status verify logs down reset \
        test test-db test-container e2e \
        harness-list harness-run harness-sweep \
        build image check-dut clean

up:
	$(COMPOSE) up --detach --build --wait

submit:
	$(CLI) submit $(SPEC) --wait

status:
	$(CLI) status $(ID) $(ARGS)

verify:
	$(CLI) verify $(ID)

logs:
	$(COMPOSE) logs --follow coordinator worker

down:
	$(COMPOSE) down

reset:
	$(COMPOSE) down --volumes

test:
	go vet ./...
	go test ./...
	@test -n "$$TIDEPOOL_TEST_DATABASE_URL" || \
		echo "note: the tests that need Postgres were skipped; \"make test-db\" runs them"

# The test database is removed afterwards whether or not the tests passed.
test-db:
	$(COMPOSE) up --detach --wait test-postgres
	TIDEPOOL_TEST_DATABASE_URL=$(TEST_DATABASE_URL) go test -count=1 ./...; status=$$?; \
	$(COMPOSE) rm --stop --force test-postgres; \
	exit $$status

test-container:
	$(COMPOSE) run --rm dev; status=$$?; \
	$(COMPOSE) rm --stop --force test-postgres; \
	exit $$status

e2e:
	TIDEPOOL_E2E=1 go test -count=1 -v -timeout 30m ./test/e2e/

harness-list:
	$(HARNESS) list

harness-run:
	$(HARNESS) run --test $(TEST) --seed $(SEED) $(FAULT_FLAG) $(BUDGET_FLAG) --print-log

harness-sweep:
	$(HARNESS) sweep --seeds $(SEEDS) $(FAULT_FLAG) $(BUDGET_FLAG)

build:
	go build -o bin/tidepool ./cmd/tidepool

image:
	$(COMPOSE) build worker coordinator dev

check-dut:
	go test ./dut/

clean:
	rm -rf bin build out
