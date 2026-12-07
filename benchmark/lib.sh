# Shared by the benchmark scripts. This file is sourced, not run.
#
# The scripts use a stack of their own, under the compose project
# "tidepool-bench" and on a free port, so a stack started with "make up" is
# not touched. The workers of that stack do not mount dut/ and tb/ from the
# checkout but a copy under benchmark/_work/, because the main benchmark edits
# an RTL file between two runs. The underscore keeps the copy, which contains
# a Go test, out of "go test ./...".

project=tidepool-bench
sources="$(pwd)/benchmark/_work/sources"

# Where the raw results go, and the report made from them. A trial run with
# BENCH_RESULTS set to some other directory writes its report there and
# leaves benchmark/RESULTS.md alone.
results=${BENCH_RESULTS:-benchmark/results}
report=benchmark/RESULTS.md
if [ "$results" != "benchmark/results" ]; then
    report="$results/RESULTS.md"
fi

# compose.yaml mounts dut/ and tb/ from this directory.
export TIDEPOOL_SOURCES="$sources"

mkdir -p "$results"

compose() {
    docker compose -p "$project" "$@"
}

# fresh_sources replaces the copy of dut/ and tb/ with the checkout's.
fresh_sources() {
    rm -rf benchmark/_work/sources
    mkdir -p benchmark/_work/sources
    cp -R dut tb benchmark/_work/sources/
}

# build_images builds the images and reads the worker image's id, which the
# workers need for the result cache key ("make up" does the same).
build_images() {
    compose build worker coordinator
    TIDEPOOL_WORKER_IMAGE_DIGEST=$(docker image inspect --format '{{.Id}}' tidepool-worker:dev)
    export TIDEPOOL_WORKER_IMAGE_DIGEST
}

# stop_stack removes the stack with its database, logs and compiled models.
stop_stack() {
    compose down --volumes --remove-orphans > /dev/null 2>&1 || true
}

# start_stack NIGHTLY_DELAY starts a fresh stack: empty database, empty
# result cache, no compiled models.
start_stack() {
    stop_stack
    TIDEPOOL_PORT=0 TIDEPOOL_NIGHTLY_DELAY="$1" compose up --detach --wait
}

# coordinator_address prints host:port of the stack's coordinator.
coordinator_address() {
    compose port coordinator 8080
}

# write_report regenerates the report from every result file there is, and
# the summary table in the README from the same files. The old report is
# replaced only if the new one could be written. A trial run that writes its
# results somewhere else leaves the README alone, like RESULTS.md.
write_report() {
    if [ "$results" = "benchmark/results" ]; then
        go run ./benchmark report --results "$results" --readme README.md > "$report.new"
    else
        go run ./benchmark report --results "$results" > "$report.new"
    fi
    mv "$report.new" "$report"
    echo "wrote $report"
}

# require_mains stops a timing measurement on a laptop that runs on battery:
# the battery may not last the run, and the machine may slow down as it
# empties. BENCH_ALLOW_BATTERY=1 runs anyway; the report then says "on
# battery power". Machines without pmset (anything but macOS) are not checked.
require_mains() {
    if [ "${BENCH_ALLOW_BATTERY:-0}" = "1" ]; then
        return 0
    fi
    if command -v pmset > /dev/null 2>&1 && pmset -g batt | grep -q "Battery Power"; then
        echo "this machine is on battery power, and this measurement loads it for $1." >&2
        echo "plug it in, or set BENCH_ALLOW_BATTERY=1 to measure anyway." >&2
        exit 1
    fi
}
