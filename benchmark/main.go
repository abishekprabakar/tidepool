// Command benchmark takes the measurements that benchmark/RESULTS.md reports
// and writes that file from them.
//
// Each measuring subcommand talks to a running tidepool stack (or reads the
// log of a sequential sweep) and writes one JSON file under
// benchmark/results/. "report" turns every result file it finds into
// RESULTS.md. The shell scripts next to this file start the stacks and call
// the subcommands in order.
//
//	go run ./benchmark baseline --log sweep.log --out benchmark/results/baseline.json
//	go run ./benchmark tidepool --sources DIR --repetition 1 --out benchmark/results/tidepool-1.json
//	go run ./benchmark priority --out benchmark/results/priority-on.json
//	go run ./benchmark flaky --out benchmark/results/flaky.json
//	go run ./benchmark report --results benchmark/results > benchmark/RESULTS.md
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/client"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: benchmark baseline|tidepool|priority|flaky|load|report [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "baseline":
		err = runBaseline(os.Args[2:])
	case "tidepool":
		err = runTidepool(os.Args[2:])
	case "priority":
		err = runPriority(os.Args[2:])
	case "flaky":
		err = runFlaky(os.Args[2:])
	case "load":
		err = runLoad()
	case "report":
		err = runReport(os.Args[2:])
	default:
		err = fmt.Errorf("unknown subcommand %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "benchmark: %v\n", err)
		os.Exit(1)
	}
}

// The tests of the benchmark regressions. Each simulates for about one
// second per job at its default cycle budget. The first four run on the SoC
// model, the last four on the SHA-256 model.
var (
	socTests = []string{"rand_alu", "rand_mem", "rand_branch", "rand_mix"}
	shaTests = []string{"sha_single", "sha_multi", "sha_boundary", "sha_bswap"}
)

func allTests() []string {
	tests := append([]string{}, socTests...)
	return append(tests, shaTests...)
}

// writeJSON writes a result file.
func writeJSON(path string, value any) error {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode results: %w", err)
	}
	if err := os.WriteFile(path, append(encoded, '\n'), 0o644); err != nil {
		return fmt.Errorf("write results: %w", err)
	}
	fmt.Printf("wrote %s\n", path)
	return nil
}

// readJSON reads a result file. It reports whether the file exists.
func readJSON(path string, value any) (bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(data, value); err != nil {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	return true, nil
}

const pollInterval = 200 * time.Millisecond

// maxPollFailures is how many status requests in a row may fail before a
// measurement is given up. One lost request should not end a run that takes
// more than an hour; the timings come from the coordinator's clock, so a
// repeated request does not change them.
const maxPollFailures = 10

// waitUntil polls a regression until done returns true.
func waitUntil(ctx context.Context, coordinator *client.Client, regressionID int64, done func(api.RegressionStatus) bool) (api.RegressionStatus, error) {
	failures := 0
	for {
		status, err := coordinator.RegressionStatus(ctx, regressionID)
		if err != nil {
			failures++
			if failures > maxPollFailures {
				return api.RegressionStatus{}, fmt.Errorf("status of regression %d, after %d tries: %w", regressionID, failures, err)
			}
			time.Sleep(pollInterval)
			continue
		}
		failures = 0
		if done(status) {
			return status, nil
		}
		time.Sleep(pollInterval)
	}
}

func finished(status api.RegressionStatus) bool {
	return status.Finished
}

// submitAndWait submits a regression and waits for its last result.
func submitAndWait(ctx context.Context, coordinator *client.Client, spec *api.RegressionSpec) (api.RegressionStatus, error) {
	submitted, err := coordinator.Submit(ctx, spec)
	if err != nil {
		return api.RegressionStatus{}, fmt.Errorf("submit %q: %w", spec.Name, err)
	}
	return waitUntil(ctx, coordinator, submitted.RegressionID, finished)
}

// requireAllPassed makes sure a timing is not taken from a run in which
// something went wrong.
func requireAllPassed(status api.RegressionStatus) error {
	if status.Passed != status.Jobs {
		return fmt.Errorf("regression %q: %d of %d jobs passed (%d failed, %d flaky, %d errors); the measurement is not valid",
			status.Name, status.Passed, status.Jobs, status.Failed, status.Flaky, status.Errors)
	}
	return nil
}

// median returns the middle value of a list; for an even count, the mean of
// the two middle values. It returns 0 for an empty list.
func median(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64{}, values...)
	sort.Float64s(sorted)
	middle := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[middle]
	}
	return (sorted[middle-1] + sorted[middle]) / 2
}
