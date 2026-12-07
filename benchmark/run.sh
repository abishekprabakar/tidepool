#!/bin/sh
#
# The main benchmark: one regression of 2,000 one-second jobs, run four ways.
#
#   (a) sequential baseline: one job after another, no coordinator, no cache
#   (b) tidepool with four workers and a cold cache
#   (c) the same regression again after one RTL file was edited
#   (d) the same regression once more, nothing changed
#
#   sh benchmark/run.sh
#
# (b), (c) and (d) are run three times, each time on a freshly started stack.
# (a) is run once: it takes more than half an hour, and three runs would take
# the benchmark past two hours. The whole script takes about an hour and
# twenty minutes. The machine should be idle while it runs.
#
# Settings, for trying the script out with something smaller:
#
#   BENCH_SEEDS          seeds per test; 8 tests           (default 250)
#   BENCH_REPETITIONS    repetitions of (b), (c) and (d)   (default 3)
#   BENCH_BASELINE_RUNS  runs of (a)                       (default 1)
#   BENCH_RESULTS        where the results and, if this is set, the report go
#                                              (default benchmark/results)
#   BENCH_ALLOW_BATTERY  1 to measure on a laptop that is not plugged in
#
# For example, a five-minute trial that leaves benchmark/RESULTS.md alone:
#
#   BENCH_SEEDS=10 BENCH_RESULTS=/tmp/tidepool-trial BENCH_ALLOW_BATTERY=1 sh benchmark/run.sh
#
# Needs Docker with Compose, and Go. On a laptop, plug it in and keep it awake
# (on macOS: caffeinate -i sh benchmark/run.sh).

set -eu
cd "$(dirname "$0")/.."
. benchmark/lib.sh

seeds=${BENCH_SEEDS:-250}
repetitions=${BENCH_REPETITIONS:-3}
baseline_runs=${BENCH_BASELINE_RUNS:-1}

require_mains "about an hour and twenty minutes"
fresh_sources
build_images

# (a) The sequential baseline, in the worker image, with nothing compiled yet.
run=1
while [ "$run" -le "$baseline_runs" ]; do
    stop_stack
    fresh_sources
    log="$results/baseline-$run.log"
    # What else the machine is doing, sampled before the sweep starts.
    load=$(go run ./benchmark load)
    echo "sequential baseline, run $run of $baseline_runs"
    if ! compose run --rm harness sweep --seeds "$seeds" --quiet > "$log" 2>&1; then
        tail -20 "$log"
        echo "the sequential baseline failed; see $log"
        exit 1
    fi
    if [ "$run" -eq 1 ]; then
        go run ./benchmark baseline --log "$log" --out "$results/baseline.json" --load-before "$load"
    else
        go run ./benchmark baseline --log "$log" --out "$results/baseline.json" --load-before "$load" --append
    fi
    run=$((run + 1))
done

# (b), (c), (d): every repetition starts from an empty stack and unedited
# sources.
rm -f "$results"/tidepool-*.json
repetition=1
while [ "$repetition" -le "$repetitions" ]; do
    echo "tidepool, repetition $repetition of $repetitions"
    fresh_sources
    start_stack 15m
    go run ./benchmark tidepool \
        --coordinator "http://$(coordinator_address)" \
        --sources "$sources" \
        --repetition "$repetition" \
        --seeds "$seeds" \
        --out "$results/tidepool-$repetition.json"
    stop_stack
    repetition=$((repetition + 1))
done

write_report
