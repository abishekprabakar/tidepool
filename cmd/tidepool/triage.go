package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/client"
)

// ------------------------------------------------------------ triage

// runTriage prints the failures of a regression grouped by cause.
func runTriage(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet("tidepool triage", flag.ContinueOnError)
	flags.SetOutput(stderr)
	coordinatorURL := addCoordinatorFlag(flags)
	asJSON := flags.Bool("json", false, "print the groups as JSON")
	positional, err := parseInterleaved(flags, args)
	if err != nil {
		return exitError
	}
	regressionID, ok := parseID(positional)
	if !ok {
		fmt.Fprintln(stderr, "usage: tidepool triage REGRESSION-ID [--json] [--coordinator URL]")
		return exitError
	}

	groups, err := client.New(*coordinatorURL).FailureGroups(ctx, regressionID)
	if err != nil {
		printClientError(stderr, *coordinatorURL, err)
		return exitError
	}
	if *asJSON {
		encoded, err := json.MarshalIndent(api.FailureGroupList{Groups: groups}, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "tidepool: encode groups: %v\n", err)
			return exitError
		}
		fmt.Fprintln(stdout, string(encoded))
		return exitOK
	}
	printFailureGroups(stdout, regressionID, groups)
	return exitOK
}

func printFailureGroups(stdout io.Writer, regressionID int64, groups []api.FailureGroup) {
	if len(groups) == 0 {
		fmt.Fprintf(stdout, "regression %d: no failures so far\n", regressionID)
		return
	}
	jobs := 0
	for _, group := range groups {
		jobs += group.Jobs
	}
	fmt.Fprintf(stdout, "regression %d: %s did not pass cleanly, for %s\n",
		regressionID, countOf(jobs, "job", "jobs"), countOf(len(groups), "reason", "distinct reasons"))

	for _, group := range groups {
		fmt.Fprintln(stdout)
		fmt.Fprintf(stdout, "%s  %s  %s (%s)\n", group.Signature, group.FailureKind,
			countOf(group.Jobs, "job", "jobs"), describeVerdicts(group))
		fmt.Fprintf(stdout, "    %s\n", group.NormalizedMessage)
		fmt.Fprintf(stdout, "    tests:   %s\n", strings.Join(group.Tests, ", "))
		fmt.Fprintf(stdout, "    example: job %d, %s seed %d; see its log with: tidepool log %d\n",
			group.ExampleJobID, group.ExampleTest, group.ExampleSeed, group.ExampleJobID)
	}
}

// countOf formats a count with the singular or the plural of its noun.
func countOf(count int, singular string, plural string) string {
	if count == 1 {
		return fmt.Sprintf("1 %s", singular)
	}
	return fmt.Sprintf("%d %s", count, plural)
}

// describeVerdicts says how a group's jobs split into failed, flaky and
// errors, leaving out the kinds the group does not have.
func describeVerdicts(group api.FailureGroup) string {
	var parts []string
	if group.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", group.Failed))
	}
	if group.Flaky > 0 {
		parts = append(parts, fmt.Sprintf("%d flaky", group.Flaky))
	}
	if group.Errors > 0 {
		parts = append(parts, countOf(group.Errors, "error", "errors"))
	}
	return strings.Join(parts, ", ")
}

// ------------------------------------------------------------ tests

// runTests prints, for each test, how its jobs ended and its flakiness rate.
func runTests(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet("tidepool tests", flag.ContinueOnError)
	flags.SetOutput(stderr)
	coordinatorURL := addCoordinatorFlag(flags)
	regressionID := flags.Int64("regression", 0, "only count the jobs of this regression (default: every regression)")
	asJSON := flags.Bool("json", false, "print the statistics as JSON")
	positional, err := parseInterleaved(flags, args)
	if err != nil {
		return exitError
	}
	if len(positional) != 0 || *regressionID < 0 {
		fmt.Fprintln(stderr, "usage: tidepool tests [--regression ID] [--json] [--coordinator URL]")
		return exitError
	}

	stats, err := client.New(*coordinatorURL).TestStats(ctx, *regressionID)
	if err != nil {
		printClientError(stderr, *coordinatorURL, err)
		return exitError
	}
	if *asJSON {
		encoded, err := json.MarshalIndent(api.TestStatsList{Tests: stats}, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "tidepool: encode statistics: %v\n", err)
			return exitError
		}
		fmt.Fprintln(stdout, string(encoded))
		return exitOK
	}
	printTestStats(stdout, stats)
	return exitOK
}

func printTestStats(stdout io.Writer, stats []api.TestStats) {
	if len(stats) == 0 {
		fmt.Fprintln(stdout, "no finished jobs yet")
		return
	}
	fmt.Fprintf(stdout, "%-14s %6s %7s %7s %6s %11s %7s %11s\n",
		"test", "runs", "passed", "failed", "flaky", "flaky rate", "errors", "cache hits")
	for _, test := range stats {
		fmt.Fprintf(stdout, "%-14s %6d %7d %7d %6d %10.1f%% %7d %11d\n",
			test.Test, test.Runs, test.Passed, test.Failed, test.Flaky, 100*test.FlakyRate, test.Errors, test.CacheHits)
	}
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "runs are jobs that were actually run and gave a verdict (passed + failed + flaky);")
	fmt.Fprintln(stdout, "jobs answered from the cache and jobs that ended in an error are not runs.")
	fmt.Fprintln(stdout, "flaky rate = flaky / runs.")
}

// printFlakyTests lists the tests of a regression that had flaky jobs, with
// their flakiness rates, the flakiest first. It prints nothing if the
// regression has no flaky jobs.
func printFlakyTests(ctx context.Context, coordinator *client.Client, status api.RegressionStatus, stdout io.Writer) error {
	if status.Flaky == 0 {
		return nil
	}
	stats, err := coordinator.TestStats(ctx, status.ID)
	if err != nil {
		return err
	}
	var flakyTests []api.TestStats
	for _, test := range stats {
		if test.Flaky > 0 {
			flakyTests = append(flakyTests, test)
		}
	}
	sort.SliceStable(flakyTests, func(i, j int) bool { return flakyTests[i].FlakyRate > flakyTests[j].FlakyRate })

	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "flaky tests in this regression (flaky runs / total runs):")
	for _, test := range flakyTests {
		fmt.Fprintf(stdout, "  %-14s %d of %d runs, %.1f%%\n", test.Test, test.Flaky, test.Runs, 100*test.FlakyRate)
	}
	return nil
}
