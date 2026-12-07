# tidepool developer commands.
#
# The stack (Postgres, coordinator, workers), in containers:
#   make up              build the images and start the stack
#   make submit          submit a regression and wait for it
#                        (SPEC=examples/hundred.yaml; for the result cache add
#                        ARGS=--no-cache or ARGS="--audit-percent 5")
#   make status          show a regression (ID=1; add ARGS=--failures)
#   make triage          show a regression's failures grouped by cause (ID=1)
#   make tests           show each test's results and flakiness rate
#   make job             show one job: runs, cache key, audit (ID=17)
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
#   make test-race       like test-db, under Go's race detector
#   make test-container  the whole suite inside the dev image, with Postgres
#   make e2e             start a separate stack; kill a worker, then the
#                        coordinator, in the middle of a regression and
#                        check every job finished exactly once
#   make fuzz            thirty seconds of fuzzing for each of the three
#                        parsers of text that tidepool does not control
#
# Measurements. Each starts a stack of its own, wants an otherwise idle
# machine, and rewrites benchmark/RESULTS.md:
#   make benchmark           a 2,000-job regression run sequentially, on four
#                            workers with a cold cache, and with a warm cache
#                            after an RTL edit (about an hour and twenty minutes)
#   make benchmark-priority  a premerge regression arriving during a nightly
#                            one, with priorities on and off (twenty minutes)
#   make benchmark-flaky     flaky detection compared with what the fault
#                            injector did (a few minutes)
#   make benchmark-report    rewrite benchmark/RESULTS.md, and the summary
#                            table in README.md, from the raw results in
#                            benchmark/results/, without measuring anything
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

COMPOSE      = docker compose
CLI          = $(COMPOSE) run --rm cli
HARNESS      = $(COMPOSE) run --rm harness
WORKER_IMAGE = tidepool-worker:dev

# Optional flags, added only when the variable is set.
FAULT_FLAG  = $(if $(FAULTS),--faults $(FAULTS),)
BUDGET_FLAG = $(if $(CYCLE_BUDGET),--cycle-budget $(CYCLE_BUDGET),)

.PHONY: up submit status triage tests job verify logs down reset \
        test test-db test-race test-container e2e fuzz \
        benchmark benchmark-priority benchmark-flaky benchmark-report \
        harness-list harness-run harness-sweep \
        build image check-dut clean

# The worker image's digest is part of every cache key. A container cannot
# find out its own image digest, so it is read from Docker here, right after
# the build, and handed to the workers.
up:
	$(COMPOSE) build worker coordinator
	TIDEPOOL_WORKER_IMAGE_DIGEST=$$(docker image inspect --format '{{.Id}}' $(WORKER_IMAGE)) \
		$(COMPOSE) up --detach --wait

submit:
	$(CLI) submit $(SPEC) --wait $(ARGS)

status:
	$(CLI) status $(ID) $(ARGS)

triage:
	$(CLI) triage $(ID)

tests:
	$(CLI) tests $(ARGS)

job:
	$(CLI) job $(ID)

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

test-race:
	$(COMPOSE) up --detach --wait test-postgres
	TIDEPOOL_TEST_DATABASE_URL=$(TEST_DATABASE_URL) go test -race -count=1 ./...; status=$$?; \
	$(COMPOSE) rm --stop --force test-postgres; \
	exit $$status

test-container:
	$(COMPOSE) run --rm dev; status=$$?; \
	$(COMPOSE) rm --stop --force test-postgres; \
	exit $$status

e2e:
	TIDEPOOL_E2E=1 go test -count=1 -v -timeout 30m ./test/e2e/

# Failure messages, simulator logs and regression files are text that comes
# from outside. "go test" runs each fuzz test's own examples; this searches
# for inputs nobody thought of.
fuzz:
	go test ./internal/triage -run '^$$' -fuzz '^FuzzNormalize$$' -fuzztime 30s
	go test ./internal/harness -run '^$$' -fuzz '^FuzzReadLog$$' -fuzztime 30s
	go test ./internal/api -run '^$$' -fuzz '^FuzzParseSpecYAML$$' -fuzztime 30s

# The measurements behind benchmark/RESULTS.md. They need Go as well as
# Docker; the scripts say what each one does.
benchmark:
	sh benchmark/run.sh

benchmark-priority:
	sh benchmark/priority.sh

benchmark-flaky:
	sh benchmark/flaky.sh

benchmark-report:
	go run ./benchmark report --results benchmark/results --readme README.md > benchmark/RESULTS.md.new
	mv benchmark/RESULTS.md.new benchmark/RESULTS.md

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
