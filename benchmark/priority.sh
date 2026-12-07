#!/bin/sh
#
# Measures how long a premerge regression takes when it arrives in the middle
# of a nightly regression, with queue priorities on and with them off.
#
#   sh benchmark/priority.sh
#
# About twenty minutes: three repetitions per mode, each a 500-job nightly
# regression of one-second jobs on four workers. The machine should be idle
# while it runs.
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
. benchmark/lib.sh

require_mains "about twenty minutes"
fresh_sources
build_images

# measure LABEL NIGHTLY_DELAY: run the experiment on a fresh stack with that
# nightly delay. A delay of 0 switches priorities off.
measure() {
    start_stack "$2"
    # PRIORITY_ARGS is split into words on purpose.
    # shellcheck disable=SC2086
    go run ./benchmark priority \
        --coordinator "http://$(coordinator_address)" \
        --out "$results/priority-$1.json" \
        ${PRIORITY_ARGS:-}
    stop_stack
}

measure on 15m
measure off 0s

write_report
