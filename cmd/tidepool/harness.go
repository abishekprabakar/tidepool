package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/abishekprabakar/tidepool/internal/harness"
)

// locations holds the directories every harness subcommand needs.
type locations struct {
	root     string // repository root; contains tb/manifest.yaml
	buildDir string // compiled models
	outDir   string // logs
}

// addLocationFlags registers the directory flags. Each one falls back to an
// environment variable, which is how the container image sets them.
func addLocationFlags(flags *flag.FlagSet, loc *locations) {
	flags.StringVar(&loc.root, "root", envOrDefault("TIDEPOOL_ROOT", "."),
		"repository root, the directory that contains tb/manifest.yaml")
	flags.StringVar(&loc.buildDir, "build-dir", os.Getenv("TIDEPOOL_BUILD_DIR"),
		"directory for compiled models (default <root>/build)")
	flags.StringVar(&loc.outDir, "out-dir", os.Getenv("TIDEPOOL_OUT_DIR"),
		"directory for logs (default <root>/out)")
}

func envOrDefault(name string, fallback string) string {
	value := os.Getenv(name)
	if value == "" {
		return fallback
	}
	return value
}

func (loc *locations) applyDefaults() {
	if loc.buildDir == "" {
		loc.buildDir = filepath.Join(loc.root, "build")
	}
	if loc.outDir == "" {
		loc.outDir = filepath.Join(loc.root, "out")
	}
}

func (loc *locations) loadManifest() (*harness.Manifest, error) {
	return harness.LoadManifest(filepath.Join(loc.root, "tb", "manifest.yaml"))
}

func runHarness(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usageText)
		return exitError
	}
	switch args[0] {
	case "list":
		return harnessList(args[1:], stdout, stderr)
	case "build":
		return harnessBuild(ctx, args[1:], stdout, stderr)
	case "run":
		return harnessRun(ctx, args[1:], stdout, stderr)
	case "sweep":
		return harnessSweep(ctx, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "tidepool: unknown harness subcommand %q\n\n%s", args[0], usageText)
		return exitError
	}
}

// ------------------------------------------------------------------ list

func harnessList(args []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet("tidepool harness list", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var loc locations
	addLocationFlags(flags, &loc)
	if err := flags.Parse(args); err != nil {
		return exitError
	}
	loc.applyDefaults()

	manifest, err := loc.loadManifest()
	if err != nil {
		fmt.Fprintf(stderr, "tidepool: %v\n", err)
		return exitError
	}

	for _, tb := range manifest.Testbenches {
		fmt.Fprintf(stdout, "%s: %s\n", tb.Name, tb.Description)
		fmt.Fprintf(stdout, "  top module %s, %d RTL files, faults: %s\n",
			tb.TopModule, len(tb.RTLFiles), strings.Join(tb.FaultKinds, ", "))
		for _, test := range tb.Tests {
			fmt.Fprintf(stdout, "  %-14s %10d cycles  %s\n", test.Name, test.CycleBudget, test.Description)
		}
	}
	return exitOK
}

// ------------------------------------------------------------------ build

func harnessBuild(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet("tidepool harness build", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var loc locations
	addLocationFlags(flags, &loc)
	only := flags.String("tb", "", "build only this testbench (default: all)")
	if err := flags.Parse(args); err != nil {
		return exitError
	}
	loc.applyDefaults()

	manifest, err := loc.loadManifest()
	if err != nil {
		fmt.Fprintf(stderr, "tidepool: %v\n", err)
		return exitError
	}
	builder, err := harness.NewBuilder(ctx, loc.root, loc.buildDir)
	if err != nil {
		fmt.Fprintf(stderr, "tidepool: %v\n", err)
		return exitError
	}
	fmt.Fprintf(stdout, "simulator: %s\n", builder.SimulatorVersion())

	testbenches := manifest.Testbenches
	if *only != "" {
		tb, err := manifest.FindTestbench(*only)
		if err != nil {
			fmt.Fprintf(stderr, "tidepool: %v\n", err)
			return exitError
		}
		testbenches = []harness.Testbench{tb}
	}

	for _, tb := range testbenches {
		model, err := builder.EnsureBuilt(ctx, tb)
		if err != nil {
			fmt.Fprintf(stderr, "tidepool: %v\n", err)
			return exitError
		}
		if model.Reused {
			fmt.Fprintf(stdout, "%-8s up to date        %s\n", tb.Name, model.Binary)
		} else {
			fmt.Fprintf(stdout, "%-8s built in %5.1fs   %s\n", tb.Name, model.BuildSeconds, model.Binary)
		}
		for _, failedLog := range model.FailedBuildLogs {
			fmt.Fprintf(stdout, "         note: a compile run failed and was retried; its log is %s\n", failedLog)
		}
	}
	return exitOK
}

// ------------------------------------------------------------------ run

func harnessRun(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet("tidepool harness run", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var loc locations
	addLocationFlags(flags, &loc)
	testName := flags.String("test", "", "test to run (required; see \"tidepool harness list\")")
	seed := flags.Uint64("seed", 1, "seed for the random stimulus")
	cycleBudget := flags.Uint64("cycle-budget", 0, "override the test's cycle budget from the manifest")
	faultsPath := flags.String("faults", "", "fault injection config (default: no fault injection)")
	logPath := flags.String("log", "", "log file (default <out-dir>/logs/<test>_seed<seed>.log)")
	asJSON := flags.Bool("json", false, "print the result as JSON")
	printLog := flags.Bool("print-log", false, "print the log after the run")
	if err := flags.Parse(args); err != nil {
		return exitError
	}
	loc.applyDefaults()
	if *testName == "" {
		fmt.Fprintln(stderr, "tidepool: --test is required")
		return exitError
	}

	runner, faults, err := prepareRunner(ctx, &loc, *faultsPath)
	if err != nil {
		fmt.Fprintf(stderr, "tidepool: %v\n", err)
		return exitError
	}
	if *logPath == "" {
		*logPath = defaultLogPath(loc.outDir, *testName, *seed)
	}

	result, err := runner.Run(ctx, harness.RunRequest{
		Test:        *testName,
		Seed:        *seed,
		CycleBudget: *cycleBudget,
		Faults:      faults,
		LogPath:     *logPath,
	})
	if err != nil {
		fmt.Fprintf(stderr, "tidepool: %v\n", err)
		return exitError
	}

	if *printLog {
		logData, err := os.ReadFile(result.LogPath)
		if err != nil {
			fmt.Fprintf(stderr, "tidepool: read log: %v\n", err)
			return exitError
		}
		fmt.Fprint(stdout, string(logData))
		fmt.Fprintln(stdout)
	}

	if *asJSON {
		encoded, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "tidepool: encode result: %v\n", err)
			return exitError
		}
		fmt.Fprintln(stdout, string(encoded))
	} else {
		printResult(stdout, result)
	}

	switch result.Status {
	case harness.StatusPass:
		return exitOK
	case harness.StatusFail:
		return exitFailed
	default:
		return exitError
	}
}

// prepareRunner loads the manifest and the optional fault config and sets up
// the builder.
func prepareRunner(ctx context.Context, loc *locations, faultsPath string) (*harness.Runner, *harness.FaultConfig, error) {
	manifest, err := loc.loadManifest()
	if err != nil {
		return nil, nil, err
	}
	var faults *harness.FaultConfig
	if faultsPath != "" {
		faults, err = harness.LoadFaultConfig(faultsPath)
		if err != nil {
			return nil, nil, err
		}
	}
	builder, err := harness.NewBuilder(ctx, loc.root, loc.buildDir)
	if err != nil {
		return nil, nil, err
	}
	return harness.NewRunner(manifest, builder), faults, nil
}

func defaultLogPath(outDir string, test string, seed uint64) string {
	return filepath.Join(outDir, "logs", fmt.Sprintf("%s_seed%d.log", test, seed))
}

func printResult(stdout io.Writer, result harness.Result) {
	fmt.Fprintf(stdout, "%s  %s seed=%d  cycles=%d  wall=%.2fs\n",
		strings.ToUpper(result.Status), result.Test, result.Seed, result.Cycles, result.WallSeconds)
	if result.Status != harness.StatusPass {
		fmt.Fprintf(stdout, "  kind:    %s\n", result.FailureKind)
		fmt.Fprintf(stdout, "  message: %s\n", result.FailureMessage)
	}
	if result.Fault.Class != "" {
		fmt.Fprintf(stdout, "  fault injection: class=%s kind=%s fired=%t\n",
			result.Fault.Class, result.Fault.Kind, result.Fault.Fired)
	}
	if !result.ModelReused && result.Status != harness.StatusError {
		fmt.Fprintf(stdout, "  model built in %.1fs\n", result.BuildSeconds)
	}
	if result.BuildRetries > 0 {
		fmt.Fprintf(stdout, "  model build: %d compile run(s) failed and were retried; see the log\n", result.BuildRetries)
	}
	fmt.Fprintf(stdout, "  log: %s\n", result.LogPath)
}

// ------------------------------------------------------------------ sweep

func harnessSweep(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet("tidepool harness sweep", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var loc locations
	addLocationFlags(flags, &loc)
	testList := flags.String("tests", "", "comma-separated tests to run (default: every test)")
	seedCount := flags.Uint64("seeds", 5, "run seeds first-seed .. first-seed+seeds-1 of each test")
	firstSeed := flags.Uint64("first-seed", 1, "first seed of the range")
	cycleBudget := flags.Uint64("cycle-budget", 0, "override every test's cycle budget")
	faultsPath := flags.String("faults", "", "fault injection config (default: no fault injection)")
	quiet := flags.Bool("quiet", false, "print only failures and the summary")
	if err := flags.Parse(args); err != nil {
		return exitError
	}
	loc.applyDefaults()

	runner, faults, err := prepareRunner(ctx, &loc, *faultsPath)
	if err != nil {
		fmt.Fprintf(stderr, "tidepool: %v\n", err)
		return exitError
	}

	tests := runner.Manifest.TestNames()
	if *testList != "" {
		tests = strings.Split(*testList, ",")
		for _, name := range tests {
			if _, _, err := runner.Manifest.FindTest(name); err != nil {
				fmt.Fprintf(stderr, "tidepool: %v\n", err)
				return exitError
			}
		}
	}

	passed := 0
	failed := 0
	buildRetries := 0
	failuresByKind := make(map[string]int)
	jobsByFaultClass := make(map[string]int)
	var totalWallSeconds float64
	var totalBuildSeconds float64
	sweepStarted := time.Now()

	for _, test := range tests {
		for offset := uint64(0); offset < *seedCount; offset++ {
			seed := *firstSeed + offset
			result, err := runner.Run(ctx, harness.RunRequest{
				Test:        test,
				Seed:        seed,
				CycleBudget: *cycleBudget,
				Faults:      faults,
				LogPath:     defaultLogPath(loc.outDir, test, seed),
			})
			if err != nil {
				fmt.Fprintf(stderr, "tidepool: %v\n", err)
				return exitError
			}

			// A model that cannot be built would fail every remaining job
			// the same way, so stop at the first one.
			if result.Status == harness.StatusError {
				fmt.Fprintf(stderr, "tidepool: %s seed %d: %s\n  log: %s\n",
					test, seed, result.FailureMessage, result.LogPath)
				return exitError
			}

			totalWallSeconds += result.WallSeconds
			totalBuildSeconds += result.BuildSeconds
			buildRetries += result.BuildRetries
			if result.Fault.Class != "" {
				jobsByFaultClass[result.Fault.Class]++
			}
			if result.Status == harness.StatusPass {
				passed++
				if !*quiet {
					fmt.Fprintf(stdout, "pass  %-13s seed=%-6d %.2fs\n", test, seed, result.WallSeconds)
				}
				continue
			}
			failed++
			failuresByKind[result.FailureKind]++
			fmt.Fprintf(stdout, "FAIL  %-13s seed=%-6d %.2fs  %s\n", test, seed, result.WallSeconds, result.FailureMessage)
		}
	}

	fmt.Fprintf(stdout, "\n%d jobs: %d passed, %d failed, %.1fs of simulation\n",
		passed+failed, passed, failed, totalWallSeconds)
	if buildRetries > 0 {
		fmt.Fprintf(stdout, "model build: %d compile run(s) failed and were retried\n", buildRetries)
	}
	printCounts(stdout, "failures by kind", failuresByKind)
	printCounts(stdout, "jobs selected for fault injection, by class", jobsByFaultClass)

	// One line for programs to read: the benchmark uses the sweep as its
	// sequential baseline. wall_seconds is everything from the first job to
	// the last, including compiling the models.
	fmt.Fprintf(stdout, "%s jobs=%d passed=%d failed=%d wall_seconds=%.3f simulation_seconds=%.3f build_seconds=%.3f\n",
		sweepResultPrefix, passed+failed, passed, failed,
		time.Since(sweepStarted).Seconds(), totalWallSeconds, totalBuildSeconds)

	if failed > 0 {
		return exitFailed
	}
	return exitOK
}

// sweepResultPrefix starts the machine-readable last line of a sweep.
const sweepResultPrefix = "SWEEP_RESULT"

// printCounts prints a map of counters in a stable order.
func printCounts(stdout io.Writer, title string, counts map[string]int) {
	if len(counts) == 0 {
		return
	}
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	fmt.Fprintf(stdout, "%s:\n", title)
	for _, key := range keys {
		fmt.Fprintf(stdout, "  %-22s %d\n", key, counts[key])
	}
}
