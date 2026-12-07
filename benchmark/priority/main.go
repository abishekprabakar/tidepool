// Command priority measures what queue priorities do for a premerge
// regression that arrives while a nightly regression is running.
//
// It talks to a running tidepool stack. One repetition is:
//
//  1. submit a nightly regression of about 500 one-second jobs;
//  2. wait until 100 of them are done;
//  3. submit a premerge regression of 50 jobs;
//  4. wait for both, and record how long the premerge regression took from
//     its submission to its last result.
//
// The stack is started once with priorities on and once with priorities off
// (nightly delay 0); benchmark/priority.sh does that and calls this program
// for each. Every job runs: both regressions bypass the result cache.
//
//	go run ./benchmark/priority measure --out benchmark/results/priority-on.json
//	go run ./benchmark/priority report benchmark/results/priority-on.json benchmark/results/priority-off.json
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/client"
)

// The tests both regressions use: four SoC tests and one SHA-256 test, each
// about one second per job at its default cycle budget.
var benchmarkTests = []string{"rand_alu", "rand_mem", "rand_branch", "rand_mix", "sha_multi"}

// Measurement is the outcome of one repetition.
type Measurement struct {
	Repetition int `json:"repetition"`

	NightlyJobs  int `json:"nightly_jobs"`
	PremergeJobs int `json:"premerge_jobs"`
	Workers      int `json:"workers"`

	// When the premerge regression was submitted: seconds after the nightly
	// one, and how many nightly jobs were done by then.
	PremergeSubmittedAfterSeconds float64 `json:"premerge_submitted_after_seconds"`
	NightlyDoneAtPremergeSubmit   int     `json:"nightly_done_at_premerge_submit"`

	// PremergeSeconds is the number this experiment is about: from the
	// submission of the premerge regression to its last result, by the
	// coordinator's clock.
	PremergeSeconds float64 `json:"premerge_seconds"`
	// How long the premerge jobs waited in the queue before a worker took
	// them.
	PremergeMedianQueueWaitSeconds float64 `json:"premerge_median_queue_wait_seconds"`
	PremergeMaxQueueWaitSeconds    float64 `json:"premerge_max_queue_wait_seconds"`

	// NightlySeconds is the nightly regression's submission to its last
	// result. NightlyDoneAtPremergeFinish is how far it had got when the
	// premerge regression finished.
	NightlySeconds              float64 `json:"nightly_seconds"`
	NightlyDoneAtPremergeFinish int     `json:"nightly_done_at_premerge_finish"`
}

// Environment describes the machine and the coordinator's settings.
type Environment struct {
	MeasuredAt string `json:"measured_at"`
	CPU        string `json:"cpu"`
	Cores      int    `json:"cores"`
	MemoryGB   string `json:"memory_gb"`
	OS         string `json:"os"`
	Docker     string `json:"docker"`
	GoVersion  string `json:"go_version"`

	Coordinator api.CoordinatorInfo `json:"coordinator"`
}

// ResultFile is what "measure" writes and "report" reads.
type ResultFile struct {
	Environment  Environment   `json:"environment"`
	Measurements []Measurement `json:"measurements"`
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: priority measure [flags] | priority report FILE...")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "measure":
		err = runMeasure(os.Args[2:])
	case "report":
		err = runReport(os.Args[2:])
	default:
		err = fmt.Errorf("unknown subcommand %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "priority: %v\n", err)
		os.Exit(1)
	}
}

// ------------------------------------------------------------ measure

func runMeasure(args []string) error {
	flags := flag.NewFlagSet("priority measure", flag.ContinueOnError)
	coordinatorURL := flags.String("coordinator", "http://localhost:8080", "base URL of the coordinator")
	outPath := flags.String("out", "", "file to write the measurements to, as JSON (required)")
	repetitions := flags.Int("repetitions", 3, "how many times to repeat the experiment")
	nightlySeeds := flags.Int("nightly-seeds", 100, "seeds per test of the nightly regression (5 tests)")
	premergeSeeds := flags.Int("premerge-seeds", 10, "seeds per test of the premerge regression (5 tests)")
	submitAfter := flags.Int("submit-after", 100, "submit the premerge regression when this many nightly jobs are done")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *outPath == "" {
		return errors.New("--out is required")
	}

	ctx := context.Background()
	coordinator := client.New(*coordinatorURL)
	info, err := coordinator.Info(ctx)
	if err != nil {
		return fmt.Errorf("read coordinator settings: %w", err)
	}
	result := ResultFile{Environment: describeEnvironment(info)}
	fmt.Printf("coordinator: nightly delay %.0fs, reruns %d\n", info.NightlyDelaySeconds, info.MaxReruns)

	// Compile both models before anything is timed.
	fmt.Println("warming up: one job of each test, so the models are built")
	warmup := regression("warm-up", api.PriorityPremerge, 1, 1)
	if _, _, err := submitAndWait(ctx, coordinator, warmup); err != nil {
		return fmt.Errorf("warm-up: %w", err)
	}

	for repetition := 1; repetition <= *repetitions; repetition++ {
		// Every repetition uses seeds of its own; nothing depends on that,
		// since the cache is bypassed, but it keeps the regressions apart.
		firstSeed := uint64(repetition * 100000)
		nightly := regression(fmt.Sprintf("nightly, repetition %d", repetition), api.PriorityNightly, firstSeed, *nightlySeeds)
		premerge := regression(fmt.Sprintf("premerge, repetition %d", repetition), api.PriorityPremerge, firstSeed+50000, *premergeSeeds)

		measurement, err := measureOnce(ctx, coordinator, nightly, premerge, *submitAfter)
		if err != nil {
			return fmt.Errorf("repetition %d: %w", repetition, err)
		}
		measurement.Repetition = repetition
		result.Measurements = append(result.Measurements, measurement)
		fmt.Printf("repetition %d: premerge took %.1fs (median queue wait %.1fs); nightly took %.1fs\n",
			repetition, measurement.PremergeSeconds, measurement.PremergeMedianQueueWaitSeconds, measurement.NightlySeconds)
	}

	encoded, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return fmt.Errorf("encode results: %w", err)
	}
	if err := os.WriteFile(*outPath, append(encoded, '\n'), 0o644); err != nil {
		return fmt.Errorf("write results: %w", err)
	}
	fmt.Printf("wrote %s\n", *outPath)
	return nil
}

// regression builds a spec over the benchmark tests that bypasses the cache.
func regression(name string, priority string, firstSeed uint64, seedsPerTest int) *api.RegressionSpec {
	return &api.RegressionSpec{
		Name:     name,
		Priority: priority,
		Tests:    benchmarkTests,
		Seeds:    api.SeedRange{First: firstSeed, Count: seedsPerTest},
		NoCache:  true,
	}
}

const pollInterval = 200 * time.Millisecond

// waitUntil polls a regression until done returns true.
func waitUntil(ctx context.Context, coordinator *client.Client, regressionID int64, done func(api.RegressionStatus) bool) (api.RegressionStatus, error) {
	for {
		status, err := coordinator.RegressionStatus(ctx, regressionID)
		if err != nil {
			return api.RegressionStatus{}, err
		}
		if done(status) {
			return status, nil
		}
		time.Sleep(pollInterval)
	}
}

func finished(status api.RegressionStatus) bool {
	return status.Finished
}

// requireAllPassed makes sure a measurement is not taken from a run in which
// something went wrong.
func requireAllPassed(status api.RegressionStatus) error {
	if status.Passed != status.Jobs {
		return fmt.Errorf("regression %q: %d of %d jobs passed (%d failed, %d flaky, %d errors); the measurement is not valid",
			status.Name, status.Passed, status.Jobs, status.Failed, status.Flaky, status.Errors)
	}
	if status.CacheHits != 0 {
		return fmt.Errorf("regression %q: %d jobs came from the cache; every job was meant to run", status.Name, status.CacheHits)
	}
	return nil
}

func submitAndWait(ctx context.Context, coordinator *client.Client, spec *api.RegressionSpec) (int64, api.RegressionStatus, error) {
	submitted, err := coordinator.Submit(ctx, spec)
	if err != nil {
		return 0, api.RegressionStatus{}, err
	}
	status, err := waitUntil(ctx, coordinator, submitted.RegressionID, finished)
	if err != nil {
		return 0, api.RegressionStatus{}, err
	}
	return submitted.RegressionID, status, requireAllPassed(status)
}

// measureOnce runs one repetition of the experiment.
func measureOnce(ctx context.Context, coordinator *client.Client, nightly *api.RegressionSpec, premerge *api.RegressionSpec, submitAfter int) (Measurement, error) {
	nightlySubmitted, err := coordinator.Submit(ctx, nightly)
	if err != nil {
		return Measurement{}, fmt.Errorf("submit nightly: %w", err)
	}
	nightlyID := nightlySubmitted.RegressionID

	atSubmit, err := waitUntil(ctx, coordinator, nightlyID, func(status api.RegressionStatus) bool {
		return status.Done >= submitAfter
	})
	if err != nil {
		return Measurement{}, err
	}
	if atSubmit.Finished {
		return Measurement{}, errors.New("the nightly regression finished before the premerge regression was submitted")
	}

	premergeSubmitted, err := coordinator.Submit(ctx, premerge)
	if err != nil {
		return Measurement{}, fmt.Errorf("submit premerge: %w", err)
	}
	premergeID := premergeSubmitted.RegressionID

	premergeStatus, err := waitUntil(ctx, coordinator, premergeID, finished)
	if err != nil {
		return Measurement{}, err
	}
	nightlyAtPremergeFinish, err := coordinator.RegressionStatus(ctx, nightlyID)
	if err != nil {
		return Measurement{}, err
	}
	nightlyStatus, err := waitUntil(ctx, coordinator, nightlyID, finished)
	if err != nil {
		return Measurement{}, err
	}
	if err := requireAllPassed(premergeStatus); err != nil {
		return Measurement{}, err
	}
	if err := requireAllPassed(nightlyStatus); err != nil {
		return Measurement{}, err
	}

	waits, workers, err := queueWaits(ctx, coordinator, premergeID)
	if err != nil {
		return Measurement{}, err
	}
	return Measurement{
		NightlyJobs:                    nightlyStatus.Jobs,
		PremergeJobs:                   premergeStatus.Jobs,
		Workers:                        workers,
		PremergeSubmittedAfterSeconds:  premergeStatus.SubmittedAt.Sub(nightlyStatus.SubmittedAt).Seconds(),
		NightlyDoneAtPremergeSubmit:    atSubmit.Done,
		PremergeSeconds:                premergeStatus.ElapsedSeconds,
		PremergeMedianQueueWaitSeconds: median(waits),
		PremergeMaxQueueWaitSeconds:    waits[len(waits)-1],
		NightlySeconds:                 nightlyStatus.ElapsedSeconds,
		NightlyDoneAtPremergeFinish:    nightlyAtPremergeFinish.Done,
	}, nil
}

// queueWaits returns, sorted, how long each job of a regression waited from
// being queued to being taken by a worker, and how many workers took part.
func queueWaits(ctx context.Context, coordinator *client.Client, regressionID int64) ([]float64, int, error) {
	jobs, err := coordinator.Jobs(ctx, regressionID)
	if err != nil {
		return nil, 0, err
	}
	attempts, err := coordinator.Attempts(ctx, regressionID)
	if err != nil {
		return nil, 0, err
	}
	queuedAt := make(map[int64]time.Time)
	for _, job := range jobs {
		queuedAt[job.ID] = job.QueuedAt
	}

	var waits []float64
	workers := make(map[string]bool)
	for _, attempt := range attempts {
		workers[attempt.WorkerID] = true
		if attempt.Number == 1 {
			waits = append(waits, attempt.LeasedAt.Sub(queuedAt[attempt.JobID]).Seconds())
		}
	}
	if len(waits) != len(jobs) {
		return nil, 0, fmt.Errorf("regression %d: %d jobs but %d first leases", regressionID, len(jobs), len(waits))
	}
	sort.Float64s(waits)
	return waits, len(workers), nil
}

// median returns the middle value of a sorted, non-empty list; for an even
// count, the mean of the two middle values.
func median(sorted []float64) float64 {
	middle := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[middle]
	}
	return (sorted[middle-1] + sorted[middle]) / 2
}

// ------------------------------------------------------------ environment

// commandOutput runs a command and returns its trimmed output, or an empty
// string if it cannot be run. The environment description is best effort.
func commandOutput(name string, args ...string) string {
	output, err := exec.Command(name, args...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

func describeEnvironment(info api.CoordinatorInfo) Environment {
	environment := Environment{
		MeasuredAt:  time.Now().UTC().Format("2006-01-02"),
		Cores:       runtime.NumCPU(),
		GoVersion:   runtime.Version(),
		Coordinator: info,
	}
	switch runtime.GOOS {
	case "darwin":
		environment.CPU = commandOutput("sysctl", "-n", "machdep.cpu.brand_string")
		environment.MemoryGB = bytesToGB(commandOutput("sysctl", "-n", "hw.memsize"))
		environment.OS = "macOS " + commandOutput("sw_vers", "-productVersion")
	default:
		environment.CPU = commandOutput("sh", "-c", "grep -m1 'model name' /proc/cpuinfo | cut -d: -f2")
		environment.MemoryGB = kilobytesToGB(commandOutput("sh", "-c", "grep MemTotal /proc/meminfo | tr -dc 0-9"))
		environment.OS = runtime.GOOS + " " + commandOutput("uname", "-r")
	}
	// Docker runs in a virtual machine on macOS, with its own share of the
	// processors and memory.
	version := commandOutput("docker", "info", "--format", "{{.ServerVersion}}")
	processors := commandOutput("docker", "info", "--format", "{{.NCPU}}")
	memory := bytesToGB(commandOutput("docker", "info", "--format", "{{.MemTotal}}"))
	if version != "" {
		environment.Docker = fmt.Sprintf("Docker %s with %s CPUs and %s GB of memory", version, processors, memory)
	}
	return environment
}

// bytesToGB formats a byte count as gigabytes, with one decimal unless it is
// a whole number.
func bytesToGB(text string) string {
	var bytes float64
	if _, err := fmt.Sscanf(text, "%f", &bytes); err != nil {
		return ""
	}
	gigabytes := bytes / (1 << 30)
	if gigabytes == float64(int64(gigabytes)) {
		return fmt.Sprintf("%.0f", gigabytes)
	}
	return fmt.Sprintf("%.1f", gigabytes)
}

func kilobytesToGB(text string) string {
	var kilobytes float64
	if _, err := fmt.Sscanf(text, "%f", &kilobytes); err != nil {
		return ""
	}
	return fmt.Sprintf("%.0f", kilobytes/(1<<20))
}

// ------------------------------------------------------------ report

// runReport prints the measurements of one or more result files as a
// Markdown section.
func runReport(paths []string) error {
	if len(paths) == 0 {
		return errors.New("report needs at least one result file")
	}
	var files []ResultFile
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var file ResultFile
		if err := json.Unmarshal(data, &file); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if len(file.Measurements) == 0 {
			return fmt.Errorf("%s holds no measurements", path)
		}
		files = append(files, file)
	}

	first := files[0]
	environment := first.Environment
	sample := first.Measurements[0]
	fmt.Println("# Benchmark results")
	fmt.Println()
	fmt.Println("Every number in this file was measured by the scripts in this directory, on the")
	fmt.Println("machine named with each measurement. Nothing here is estimated. The raw")
	fmt.Println("measurements are in benchmark/results/.")
	fmt.Println()
	fmt.Println("## Priority scheduling")
	fmt.Println()
	fmt.Printf("Measured on %s. Machine: %s, %d cores, %s GB of memory, %s. %s. %s.\n",
		environment.MeasuredAt, environment.CPU, environment.Cores, environment.MemoryGB, environment.OS,
		environment.Docker, environment.GoVersion)
	fmt.Println()
	fmt.Printf("A nightly regression of %d jobs is submitted to %d workers. When %d of its jobs are\n",
		sample.NightlyJobs, sample.Workers, sample.NightlyDoneAtPremergeSubmit)
	fmt.Printf("done, a premerge regression of %d jobs is submitted. Every job simulates for about one\n", sample.PremergeJobs)
	fmt.Println("second and none comes from the cache. The experiment is run with priorities on and")
	fmt.Println("with priorities off (nightly delay 0, which makes the queue first come, first served).")
	fmt.Println("The premerge time is from the submission of the premerge regression to its last")
	fmt.Println("result, by the coordinator's clock.")
	fmt.Println()
	fmt.Println("| Priorities | Run | Premerge: submission to last result | Premerge: median wait in queue | Nightly jobs done when premerge finished | Nightly: submission to last result |")
	fmt.Println("|---|---|---|---|---|---|")
	for _, file := range files {
		for _, m := range file.Measurements {
			fmt.Printf("| %s | %d | %.1f s | %.1f s | %d of %d | %.1f s |\n",
				describeMode(file.Environment.Coordinator), m.Repetition, m.PremergeSeconds,
				m.PremergeMedianQueueWaitSeconds, m.NightlyDoneAtPremergeFinish, m.NightlyJobs, m.NightlySeconds)
		}
	}
	fmt.Println()
	for _, file := range files {
		premerge, nightly := medians(file)
		fmt.Printf("With priorities %s, the median of %d runs is %.1f s for the premerge regression and %.1f s for the nightly one.\n",
			describeMode(file.Environment.Coordinator), len(file.Measurements), premerge, nightly)
	}
	printComparison(files)
	fmt.Println()
	fmt.Println("Reproduce with: sh benchmark/priority.sh")
	return nil
}

func roundToTenth(value float64) float64 {
	return math.Round(value*10) / 10
}

// medians returns the median premerge time and the median nightly time of a
// result file.
func medians(file ResultFile) (premerge float64, nightly float64) {
	var premergeTimes, nightlyTimes []float64
	for _, m := range file.Measurements {
		premergeTimes = append(premergeTimes, m.PremergeSeconds)
		nightlyTimes = append(nightlyTimes, m.NightlySeconds)
	}
	sort.Float64s(premergeTimes)
	sort.Float64s(nightlyTimes)
	return median(premergeTimes), median(nightlyTimes)
}

// printComparison puts the two modes side by side, if the files hold one
// measurement with priorities on and one with priorities off.
func printComparison(files []ResultFile) {
	var on, off *ResultFile
	for index := range files {
		if files[index].Environment.Coordinator.NightlyDelaySeconds == 0 {
			off = &files[index]
		} else {
			on = &files[index]
		}
	}
	if on == nil || off == nil {
		return
	}
	// The medians are rounded to what is printed before they are compared,
	// so that the differences and ratios below agree with the numbers shown.
	premergeOn, nightlyOn := medians(*on)
	premergeOff, nightlyOff := medians(*off)
	premergeOn, nightlyOn = roundToTenth(premergeOn), roundToTenth(nightlyOn)
	premergeOff, nightlyOff = roundToTenth(premergeOff), roundToTenth(nightlyOff)

	fmt.Println()
	fmt.Println("What the numbers say:")
	fmt.Println()
	fmt.Printf("* With priorities off, the premerge regression waits behind every nightly job that was queued\n")
	fmt.Printf("  before it, and finishes when the nightly regression is done: %.1f s after it was submitted.\n", premergeOff)
	fmt.Printf("* With priorities on, it waits only for the jobs that are already running, and finishes in\n")
	fmt.Printf("  %.1f s. That is %.1f times sooner. It cannot get much shorter: %d workers still have to\n",
		premergeOn, premergeOff/premergeOn, on.Measurements[0].Workers)
	fmt.Printf("  run its %d one-second jobs.\n", on.Measurements[0].PremergeJobs)
	fmt.Printf("* The time is not free. The same workers do both regressions, so with priorities on the\n")
	fmt.Printf("  nightly regression finishes %.1f s later (%.1f s against %.1f s): the premerge jobs are run in\n",
		nightlyOn-nightlyOff, nightlyOn, nightlyOff)
	fmt.Printf("  the middle of it instead of after it. The total amount of work is the same in both modes.\n")
}

// describeMode says whether a result file was measured with priorities on.
func describeMode(info api.CoordinatorInfo) string {
	if info.NightlyDelaySeconds == 0 {
		return "off"
	}
	return fmt.Sprintf("on (nightly delay %g minutes)", info.NightlyDelaySeconds/60)
}
