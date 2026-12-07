package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/client"
)

// The main benchmark runs one regression in several ways:
//
//	(a) sequential baseline   one job after another with "tidepool harness
//	                          sweep": no coordinator, no workers, no cache
//	(b) tidepool, cold cache  a fresh stack with four workers
//	(c) tidepool, warm cache  the same regression again after one RTL file
//	                          that only the SoC tests use has been edited
//	(d) tidepool, warm cache  the same regression once more, nothing changed
//
// The regression is every test with 250 seeds: 2,000 jobs of about one
// second each. benchmark/run.sh starts the stacks and calls the subcommands.

// editedFile is the RTL file changed between (b) and (c), relative to the
// sources directory. The UART is part of the SoC model, which the four
// rand_* tests use; the four sha_* tests use a model without it.
const editedFile = "dut/rv-secure-boot-soc/rtl/uart.v"

// ------------------------------------------------------------ (a) baseline

// BaselineRun is one sequential sweep.
type BaselineRun struct {
	Jobs   int `json:"jobs"`
	Passed int `json:"passed"`
	Failed int `json:"failed"`
	// WallSeconds is from the first job to the last, including the time to
	// compile the two models.
	WallSeconds float64 `json:"wall_seconds"`
	// SimulationSeconds is the simulator's run time, summed over the jobs.
	SimulationSeconds float64 `json:"simulation_seconds"`
	BuildSeconds      float64 `json:"build_seconds"`
	// LoadBefore is what else the machine was doing before the sweep.
	LoadBefore Load `json:"load_before"`
}

// BaselineFile holds the sequential runs.
type BaselineFile struct {
	Environment Environment   `json:"environment"`
	Runs        []BaselineRun `json:"runs"`
}

// sweepResultPrefix starts the line "tidepool harness sweep" prints for
// programs to read.
const sweepResultPrefix = "SWEEP_RESULT "

// parseSweepLog finds the SWEEP_RESULT line in the output of a sweep.
func parseSweepLog(path string) (BaselineRun, error) {
	file, err := os.Open(path)
	if err != nil {
		return BaselineRun{}, err
	}
	defer file.Close()

	var resultLine string
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), sweepResultPrefix) {
			resultLine = scanner.Text()
		}
	}
	if err := scanner.Err(); err != nil {
		return BaselineRun{}, err
	}
	if resultLine == "" {
		return BaselineRun{}, fmt.Errorf("%s has no %sline; the sweep did not finish", path, sweepResultPrefix)
	}

	var run BaselineRun
	for _, field := range strings.Fields(resultLine[len(sweepResultPrefix):]) {
		key, value, found := strings.Cut(field, "=")
		if !found {
			continue
		}
		number, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return BaselineRun{}, fmt.Errorf("%s: %q is not a number", path, field)
		}
		switch key {
		case "jobs":
			run.Jobs = int(number)
		case "passed":
			run.Passed = int(number)
		case "failed":
			run.Failed = int(number)
		case "wall_seconds":
			run.WallSeconds = number
		case "simulation_seconds":
			run.SimulationSeconds = number
		case "build_seconds":
			run.BuildSeconds = number
		}
	}
	if run.Jobs == 0 || run.Passed != run.Jobs {
		return BaselineRun{}, fmt.Errorf("%s: %d of %d jobs passed; the measurement is not valid", path, run.Passed, run.Jobs)
	}
	return run, nil
}

// runBaseline records one sequential sweep from its log. With --append it
// adds the run to an existing result file.
func runBaseline(args []string) error {
	flags := flag.NewFlagSet("benchmark baseline", flag.ContinueOnError)
	logPath := flags.String("log", "", "output of \"tidepool harness sweep\" (required)")
	outPath := flags.String("out", "", "result file to write (required)")
	appendRun := flags.Bool("append", false, "add the run to the runs already in the result file")
	loadBefore := flags.String("load-before", "", "output of \"benchmark load\", taken before the sweep started")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *logPath == "" || *outPath == "" {
		return errors.New("--log and --out are required")
	}

	run, err := parseSweepLog(*logPath)
	if err != nil {
		return err
	}
	if *loadBefore != "" {
		if err := json.Unmarshal([]byte(*loadBefore), &run.LoadBefore); err != nil {
			return fmt.Errorf("--load-before: %w", err)
		}
	}
	result := BaselineFile{}
	if *appendRun {
		if _, err := readJSON(*outPath, &result); err != nil {
			return err
		}
	}
	result.Environment = describeEnvironment(api.CoordinatorInfo{})
	result.Runs = append(result.Runs, run)
	fmt.Printf("sequential baseline: %d jobs in %.1fs (%.1fs of simulation, %.1fs compiling)\n",
		run.Jobs, run.WallSeconds, run.SimulationSeconds, run.BuildSeconds)
	return writeJSON(*outPath, result)
}

// ------------------------------------------------------------ (b) (c) (d)

// TidepoolRun is one regression run through the coordinator.
type TidepoolRun struct {
	RegressionID int64 `json:"regression_id"`
	Jobs         int   `json:"jobs"`
	Passed       int   `json:"passed"`
	// ElapsedSeconds is from the submission to the last result, by the
	// coordinator's clock.
	ElapsedSeconds float64 `json:"elapsed_seconds"`

	CacheHits   int `json:"cache_hits"`
	CacheMisses int `json:"cache_misses"`
	CacheStored int `json:"cache_stored"`

	// Metrics is the per-job breakdown: queue wait, cache lookup,
	// simulation.
	Metrics api.RegressionMetrics `json:"metrics"`
}

// hitRate is the share of jobs answered from the cache.
func (r TidepoolRun) hitRate() float64 {
	if r.Jobs == 0 {
		return 0
	}
	return float64(r.CacheHits) / float64(r.Jobs)
}

// TidepoolFile is one repetition: a cold run on a fresh stack, then the two
// warm runs.
type TidepoolFile struct {
	Environment Environment `json:"environment"`
	Repetition  int         `json:"repetition"`
	EditedFile  string      `json:"edited_file"`
	// LoadBefore is what else the machine was doing before the cold run.
	LoadBefore Load `json:"load_before"`

	Cold          TidepoolRun `json:"cold"`
	WarmAfterEdit TidepoolRun `json:"warm_after_edit"`
	WarmUnchanged TidepoolRun `json:"warm_unchanged"`
}

func runTidepool(args []string) error {
	flags := flag.NewFlagSet("benchmark tidepool", flag.ContinueOnError)
	coordinatorURL := flags.String("coordinator", "http://localhost:8080", "base URL of the coordinator")
	sources := flags.String("sources", "", "the directory with dut/ and tb/ that the workers mount; one file in it is edited (required)")
	repetition := flags.Int("repetition", 1, "number of this repetition, recorded in the result file")
	seeds := flags.Int("seeds", 250, "seeds per test (8 tests)")
	outPath := flags.String("out", "", "result file to write (required)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *sources == "" || *outPath == "" {
		return errors.New("--sources and --out are required")
	}

	ctx := context.Background()
	coordinator := client.New(*coordinatorURL)
	info, err := coordinator.Info(ctx)
	if err != nil {
		return fmt.Errorf("read coordinator settings: %w", err)
	}
	// A cold run needs an empty cache, which means a stack that has not run
	// anything yet.
	earlier, err := coordinator.Regressions(ctx)
	if err != nil {
		return err
	}
	if len(earlier) != 0 {
		return fmt.Errorf("the coordinator already has %d regressions; the cold run needs a fresh stack", len(earlier))
	}

	result := TidepoolFile{
		Environment: describeEnvironment(info),
		Repetition:  *repetition,
		EditedFile:  editedFile,
		LoadBefore:  measureLoad(),
	}
	fmt.Printf("before the cold run: %s\n", result.LoadBefore.describe())
	jobCount := len(allTests()) * *seeds
	socJobs := len(socTests) * *seeds

	result.Cold, err = runBenchmarkRegression(ctx, coordinator, "benchmark, cold cache", *seeds)
	if err != nil {
		return err
	}
	if result.Cold.CacheHits != 0 || result.Cold.CacheStored != jobCount {
		return fmt.Errorf("cold run: %d hits and %d results stored; want 0 and %d", result.Cold.CacheHits, result.Cold.CacheStored, jobCount)
	}

	if err := appendComment(filepath.Join(*sources, editedFile), "// edited by the benchmark"); err != nil {
		return fmt.Errorf("edit %s: %w", editedFile, err)
	}
	fmt.Printf("edited %s\n", editedFile)

	result.WarmAfterEdit, err = runBenchmarkRegression(ctx, coordinator, "benchmark, warm cache after an RTL edit", *seeds)
	if err != nil {
		return err
	}
	if result.WarmAfterEdit.CacheMisses != socJobs || result.WarmAfterEdit.CacheHits != jobCount-socJobs {
		return fmt.Errorf("warm run after the edit: %d hits and %d misses; want %d and %d (the SoC tests rerun, the SHA-256 tests do not)",
			result.WarmAfterEdit.CacheHits, result.WarmAfterEdit.CacheMisses, jobCount-socJobs, socJobs)
	}

	result.WarmUnchanged, err = runBenchmarkRegression(ctx, coordinator, "benchmark, warm cache, nothing changed", *seeds)
	if err != nil {
		return err
	}
	if result.WarmUnchanged.CacheHits != jobCount {
		return fmt.Errorf("warm run with nothing changed: %d hits; want %d", result.WarmUnchanged.CacheHits, jobCount)
	}
	return writeJSON(*outPath, result)
}

// runBenchmarkRegression submits the benchmark regression, waits for it and
// collects its numbers.
func runBenchmarkRegression(ctx context.Context, coordinator *client.Client, name string, seedsPerTest int) (TidepoolRun, error) {
	spec := &api.RegressionSpec{
		Name:     name,
		Priority: api.PriorityNightly,
		Tests:    allTests(),
		Seeds:    api.SeedRange{First: 1, Count: seedsPerTest},
	}
	status, err := submitAndWait(ctx, coordinator, spec)
	if err != nil {
		return TidepoolRun{}, err
	}
	if err := requireAllPassed(status); err != nil {
		return TidepoolRun{}, err
	}
	metrics, err := coordinator.RegressionMetrics(ctx, status.ID)
	if err != nil {
		return TidepoolRun{}, err
	}
	run := TidepoolRun{
		RegressionID:   status.ID,
		Jobs:           status.Jobs,
		Passed:         status.Passed,
		ElapsedSeconds: status.ElapsedSeconds,
		CacheHits:      status.CacheHits,
		CacheMisses:    status.CacheMisses,
		CacheStored:    status.CacheStored,
		Metrics:        metrics,
	}
	fmt.Printf("%s: %d jobs in %.1fs, %d hits, %d misses\n", name, run.Jobs, run.ElapsedSeconds, run.CacheHits, run.CacheMisses)
	return run, nil
}

// appendComment adds one comment line to a source file: the smallest edit
// that changes the file's content without changing what it describes.
func appendComment(path string, comment string) error {
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := file.WriteString(comment + "\n"); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}
