#!/bin/sh
#
# Measures how long a premerge regression takes when it arrives in the middle
# of a nightly regression, with queue priorities on and with them off, and
# writes the result to benchmark/RESULTS.md.
#
#   sh benchmark/priority.sh
#
# It starts its own stack under the compose project "tidepool-bench", on a
# free port, and removes it again. A stack started with "make up" is not
# touched. One run takes about twenty minutes: three repetitions per mode,
# each a 500-job nightly regression of one-second jobs on four workers.
#
# Extra arguments for the measurement can be passed in PRIORITY_ARGS, for a
# quick trial for example:
#
#   PRIORITY_ARGS="--repetitions 1 --nightly-seeds 8 --premerge-seeds 2 --submit-after 10" \
#       sh benchmark/priority.sh
#
# Needs Docker with Compose, and Go.

set -eu
cd "$(dirname "$0")/.."

project=tidepool-bench
results=benchmark/results
mkdir -p "$results"

compose() {
    docker compose -p "$project" "$@"
}

# measure LABEL NIGHTLY_DELAY: start a fresh stack with that nightly delay,
# run the experiment against it, and take the stack down again.
measure() {
    label=$1
    delay=$2

    compose down --volumes --remove-orphans > /dev/null 2>&1 || true
    compose build worker coordinator
    digest=$(docker image inspect --format '{{.Id}}' tidepool-worker:dev)
    TIDEPOOL_PORT=0 TIDEPOOL_NIGHTLY_DELAY="$delay" TIDEPOOL_WORKER_IMAGE_DIGEST="$digest" \
        compose up --detach --wait
    address=$(compose port coordinator 8080)

    # PRIORITY_ARGS is split into words on purpose.
    # shellcheck disable=SC2086
    go run ./benchmark/priority measure \
        --coordinator "http://$address" \
        --out "$results/priority-$label.json" \
        ${PRIORITY_ARGS:-}

    compose down --volumes --remove-orphans
}

measure on 15m
measure off 0s

go run ./benchmark/priority report "$results/priority-on.json" "$results/priority-off.json" > benchmark/RESULTS.md

echo "wrote benchmark/RESULTS.md"
