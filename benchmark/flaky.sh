#!/bin/sh
#
# Compares the verdicts of flaky detection with what the fault injector
# actually did: three regressions of 2,000 short jobs with injected faults.
#
#   sh benchmark/flaky.sh
#
# A few minutes. Extra arguments for the measurement can be passed in
# FLAKY_ARGS, for example FLAKY_ARGS="--repetitions 1 --seeds 25".
#
# Needs Docker with Compose, and Go.

set -eu
cd "$(dirname "$0")/.."
. benchmark/lib.sh

fresh_sources
build_images
start_stack 15m

# FLAKY_ARGS is split into words on purpose.
# shellcheck disable=SC2086
go run ./benchmark flaky \
    --coordinator "http://$(coordinator_address)" \
    --out "$results/flaky.json" \
    ${FLAKY_ARGS:-}

stop_stack
write_report
