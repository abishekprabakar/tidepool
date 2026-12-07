package main

import (
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/abishekprabakar/tidepool/internal/api"
)

// runReport writes RESULTS.md to standard output from the result files it
// finds. A section is written only if its measurements exist. With --readme
// it also rewrites the short table of the main benchmark in the README.
func runReport(args []string) error {
	flags := flag.NewFlagSet("benchmark report", flag.ContinueOnError)
	resultsDir := flags.String("results", "benchmark/results", "directory with the result files")
	readmePath := flags.String("readme", "", "a README whose benchmark summary is rewritten from the same results (default: none)")
	if err := flags.Parse(args); err != nil {
		return err
	}

	var baseline BaselineFile
	haveBaseline, err := readJSON(filepath.Join(*resultsDir, "baseline.json"), &baseline)
	if err != nil {
		return err
	}
	tidepoolPaths, err := filepath.Glob(filepath.Join(*resultsDir, "tidepool-*.json"))
	if err != nil {
		return err
	}
	sort.Strings(tidepoolPaths)
	var repetitions []TidepoolFile
	for _, path := range tidepoolPaths {
		var file TidepoolFile
		if _, err := readJSON(path, &file); err != nil {
			return err
		}
		repetitions = append(repetitions, file)
	}
	var priorityOn, priorityOff PriorityFile
	haveOn, err := readJSON(filepath.Join(*resultsDir, "priority-on.json"), &priorityOn)
	if err != nil {
		return err
	}
	haveOff, err := readJSON(filepath.Join(*resultsDir, "priority-off.json"), &priorityOff)
	if err != nil {
		return err
	}
	var flakyFile FlakyFile
	haveFlaky, err := readJSON(filepath.Join(*resultsDir, "flaky.json"), &flakyFile)
	if err != nil {
		return err
	}

	if *readmePath != "" {
		if err := updateReadme(*readmePath, readmeSummary(baseline, haveBaseline, repetitions)); err != nil {
			return fmt.Errorf("update the README: %w", err)
		}
	}

	out := os.Stdout
	fmt.Fprintln(out, "# Benchmark results")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Every number in this file was measured by the scripts in this directory, on the")
	fmt.Fprintln(out, "machine named with each measurement, or is computed from such numbers where the")
	fmt.Fprintln(out, "text says so. Nothing is estimated. The file is generated: `go run ./benchmark report`")
	fmt.Fprintln(out, "writes it from the raw measurements in `benchmark/results/`.")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "The numbers describe these workloads on this machine: short Verilator simulations")
	fmt.Fprintln(out, "of a small SoC, run by a few workers in containers on one laptop. They say nothing")
	fmt.Fprintln(out, "about other designs, other simulators or a real compute farm.")

	if haveBaseline && len(repetitions) > 0 {
		printThroughput(out, baseline, repetitions)
	} else {
		fmt.Fprintln(out)
		fmt.Fprintln(out, "**The main benchmark has not been measured yet.** It runs one 2,000-job regression")
		fmt.Fprintln(out, "sequentially, on four workers with a cold cache, and with a warm cache after an RTL")
		fmt.Fprintln(out, "edit. `make benchmark` measures it and adds its section to this file. Until then")
		fmt.Fprintln(out, "this file has no number for how much faster tidepool runs a regression.")
	}
	if haveOn && haveOff {
		printPriority(out, priorityOn, priorityOff)
	}
	if haveFlaky {
		printFlaky(out, flakyFile)
	}

	fmt.Fprintln(out)
	fmt.Fprintln(out, "## Reproducing")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "```sh")
	fmt.Fprintln(out, "make benchmark            # the 2,000-job regression, four ways")
	fmt.Fprintln(out, "make benchmark-priority   # priority scheduling")
	fmt.Fprintln(out, "make benchmark-flaky      # flaky detection against the injector's record")
	fmt.Fprintln(out, "make benchmark-report     # rewrite this file from benchmark/results/ without measuring")
	fmt.Fprintln(out, "```")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Each of the first three starts a stack of its own under the compose project")
	fmt.Fprintln(out, "`tidepool-bench`, removes it afterwards, and rewrites this file. They need Docker with")
	fmt.Fprintln(out, "Compose, and Go. The machine should be doing nothing else while they run.")
	return nil
}

// ------------------------------------------------------------ formatting

func roundToTenth(value float64) float64 {
	return math.Round(value*10) / 10
}

// thousands formats a count with a comma between groups of three digits.
func thousands(count int) string {
	text := fmt.Sprintf("%d", count)
	var groups []string
	for len(text) > 3 {
		groups = append([]string{text[len(text)-3:]}, groups...)
		text = text[:len(text)-3]
	}
	groups = append([]string{text}, groups...)
	return strings.Join(groups, ",")
}

// seconds formats a duration in seconds, adding minutes when it is long.
func seconds(value float64) string {
	if value >= 120 {
		return fmt.Sprintf("%.1f s (%.1f min)", value, value/60)
	}
	return fmt.Sprintf("%.1f s", value)
}

// ratio formats how many times faster one run is than another. A large ratio
// comes from dividing by a small number, and a tenth of a second more or less
// in that number moves it by several units, so it is rounded to the nearest
// ten and marked as approximate.
func ratio(value float64) string {
	if value >= 100 {
		return fmt.Sprintf("about %.0fx", math.Round(value/10)*10)
	}
	return fmt.Sprintf("%.1fx", value)
}

// times says how often something was done: "once", "twice", "3 times".
func times(count int) string {
	switch count {
	case 1:
		return "once"
	case 2:
		return "twice"
	default:
		return fmt.Sprintf("%d times", count)
	}
}

// milliseconds formats a short duration given in seconds.
func milliseconds(value float64) string {
	return fmt.Sprintf("%.1f ms", value*1000)
}

func percent(share float64) string {
	return fmt.Sprintf("%.1f%%", 100*share)
}

// listOf formats the individual values behind a median.
func listOf(values []float64) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		parts = append(parts, fmt.Sprintf("%.1f", value))
	}
	return strings.Join(parts, ", ") + " s"
}

// ------------------------------------------------------------ throughput

// configuration is one column of the throughput tables: one way of running
// the regression, with one TidepoolRun per repetition.
type configuration struct {
	letter string
	name   string
	runs   []TidepoolRun
}

// medianOver returns the median, over a configuration's repetitions, of one
// number taken from each run.
func (c configuration) medianOver(pick func(TidepoolRun) float64) float64 {
	values := make([]float64, 0, len(c.runs))
	for _, run := range c.runs {
		values = append(values, pick(run))
	}
	return median(values)
}

func (c configuration) walls() []float64 {
	values := make([]float64, 0, len(c.runs))
	for _, run := range c.runs {
		values = append(values, run.ElapsedSeconds)
	}
	return values
}

func elapsed(run TidepoolRun) float64 { return run.ElapsedSeconds }

func printThroughput(out io.Writer, baseline BaselineFile, repetitions []TidepoolFile) {
	first := repetitions[0]
	jobs := first.Cold.Jobs
	workers := first.Cold.Metrics.Workers
	editedName := filepath.Base(first.EditedFile)

	cold := configuration{letter: "b", name: fmt.Sprintf("tidepool, %d workers, cold cache", workers)}
	warmEdit := configuration{letter: "c", name: fmt.Sprintf("tidepool, %d workers, warm cache after editing `%s`", workers, editedName)}
	warmSame := configuration{letter: "d", name: fmt.Sprintf("tidepool, %d workers, warm cache, nothing changed", workers)}
	for _, repetition := range repetitions {
		cold.runs = append(cold.runs, repetition.Cold)
		warmEdit.runs = append(warmEdit.runs, repetition.WarmAfterEdit)
		warmSame.runs = append(warmSame.runs, repetition.WarmUnchanged)
	}
	configurations := []configuration{cold, warmEdit, warmSame}

	var baselineWalls, baselineSimulation, baselineBuild []float64
	for _, run := range baseline.Runs {
		baselineWalls = append(baselineWalls, run.WallSeconds)
		baselineSimulation = append(baselineSimulation, run.SimulationSeconds)
		baselineBuild = append(baselineBuild, run.BuildSeconds)
	}
	baselineWall := median(baselineWalls)

	fmt.Fprintln(out)
	fmt.Fprintln(out, "## One regression, four ways")
	fmt.Fprintln(out)
	fmt.Fprintf(out, "Measured on %s. Machine: %s\n", first.Environment.MeasuredAt, first.Environment.describe())
	printLoads(out, baseline, repetitions)
	fmt.Fprintln(out)
	fmt.Fprintf(out, "The regression is all %d tests with %d seeds each: %s jobs, each about one second of\n",
		len(allTests()), jobs/len(allTests()), thousands(jobs))
	fmt.Fprintln(out, "simulation. Half the tests run on the SoC model and half on the SHA-256 model.")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "* **(a) Sequential baseline.** `tidepool harness sweep` in the worker image: one job")
	fmt.Fprintln(out, "  after another, no coordinator, no cache. This stands for a script that runs the")
	fmt.Fprintln(out, "  tests in a loop.")
	fmt.Fprintf(out, "* **(b) tidepool, cold cache.** A fresh stack with %d workers and an empty cache.\n", workers)
	fmt.Fprintf(out, "* **(c) tidepool, warm cache after an edit.** The same regression again after a\n")
	fmt.Fprintf(out, "  comment line was added to `%s`, a file that only the SoC model contains.\n", first.EditedFile)
	fmt.Fprintln(out, "* **(d) tidepool, warm cache, nothing changed.** The same regression once more.")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Wall-clock for (a) is from the first job to the last, including compiling the two")
	fmt.Fprintln(out, "models. For (b) to (d) it is from the submission to the last result, by the")
	fmt.Fprintln(out, "coordinator's clock; (b) includes compiling the models, (c) recompiling the SoC model.")
	fmt.Fprintln(out, "Starting the containers is not included in any of them.")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "| | Configuration | Wall-clock | Individual runs | Jobs simulated | Jobs from the cache | Against (a) |")
	fmt.Fprintln(out, "|---|---|---|---|---|---|---|")
	fmt.Fprintf(out, "| (a) | Sequential, one job at a time, no cache | %s | %s | %s | no cache | 1.0x |\n",
		seconds(baselineWall), listOf(baselineWalls), thousands(baseline.Runs[0].Jobs))
	for _, config := range configurations {
		wall := config.medianOver(elapsed)
		sample := config.runs[0]
		fmt.Fprintf(out, "| (%s) | %s | %s | %s | %s | %s (%s) | %s |\n",
			config.letter, config.name, seconds(wall), listOf(config.walls()),
			thousands(sample.Jobs-sample.CacheHits), thousands(sample.CacheHits), percent(sample.hitRate()),
			speedup(baselineWall, wall))
	}
	fmt.Fprintln(out)
	fmt.Fprintf(out, "Where a configuration was run more than once, the wall-clock is the median. (b), (c) and\n")
	fmt.Fprintf(out, "(d) were each run %s, every time on a freshly started stack.", times(len(repetitions)))
	if len(baseline.Runs) > 1 {
		fmt.Fprintf(out, " (a) was run %s.\n", times(len(baseline.Runs)))
	} else {
		// Why only once: three times the one baseline run, plus the other
		// runs as they were measured.
		others := 0.0
		for _, config := range configurations {
			for _, wall := range config.walls() {
				others += wall
			}
		}
		withThree := (3*baselineWall + others) / 60
		fmt.Fprintf(out, " (a) was run once.\n")
		fmt.Fprintf(out, "One sequential run took %s.", seconds(baselineWall))
		if withThree > 120 {
			fmt.Fprintf(out, " Three times that is %.0f minutes, and the runs of (b) to (d) took\n", 3*baselineWall/60)
			fmt.Fprintf(out, "%.0f minutes together: %.0f minutes, past the two hours set for the whole benchmark.", others/60, withThree)
		}
		fmt.Fprintln(out, " (a) is a")
		fmt.Fprintln(out, "single measurement and should be read as one: there is no second run to show how much")
		fmt.Fprintln(out, "it varies.")
	}

	printBreakdown(out, baseline, baselineWall, median(baselineSimulation), median(baselineBuild), configurations)
	printThroughputFindings(out, baseline, baselineWall, median(baselineSimulation), cold, warmEdit, warmSame, editedName)
}

// printLoads says what else the machine was doing before each measurement,
// if that was recorded. The benchmark does not run on a machine of its own,
// and a reader should be able to see how quiet the machine was.
func printLoads(out io.Writer, baseline BaselineFile, repetitions []TidepoolFile) {
	recorded := false
	for _, run := range baseline.Runs {
		recorded = recorded || run.LoadBefore.Known
	}
	for _, repetition := range repetitions {
		recorded = recorded || repetition.LoadBefore.Known
	}
	if !recorded {
		return
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "The machine was not reserved for the benchmark. What else it was doing, sampled over")
	fmt.Fprintf(out, "%d seconds just before each measurement started:\n", loadSampleSeconds)
	fmt.Fprintln(out)
	for index, run := range baseline.Runs {
		label := "(a)"
		if len(baseline.Runs) > 1 {
			label = fmt.Sprintf("(a), run %d", index+1)
		}
		fmt.Fprintf(out, "* %s: %s\n", label, run.LoadBefore.describe())
	}
	for _, repetition := range repetitions {
		fmt.Fprintf(out, "* (b) to (d), repetition %d: %s\n", repetition.Repetition, repetition.LoadBefore.describe())
	}
}

// printBreakdown writes the table of where the time went. A tidepool column
// shows one run, the one with the median wall-clock.
func printBreakdown(out io.Writer, baseline BaselineFile, baselineWall float64, baselineSimulation float64, baselineBuild float64, configurations []configuration) {
	fmt.Fprintln(out)
	fmt.Fprintln(out, "### Where the time went")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Queue wait is from a job being queued to a worker taking it. Cache lookup is from")
	fmt.Fprintln(out, "there to the coordinator's answer: the worker hashing the test's source files, and one")
	fmt.Fprintln(out, "request. Simulation is the simulator's own run time.")
	fmt.Fprintln(out)

	header := "| | (a) sequential |"
	rule := "|---|---|"
	for _, config := range configurations {
		header += fmt.Sprintf(" (%s) |", config.letter)
		rule += "---|"
	}
	fmt.Fprintln(out, header)
	fmt.Fprintln(out, rule)

	row := func(label string, baselineCell string, pick func(TidepoolRun) string) {
		line := fmt.Sprintf("| %s | %s |", label, baselineCell)
		for _, config := range configurations {
			// The cell shown is that of the run with the median wall-clock,
			// so that the cells of one column belong to one run.
			line += " " + pick(medianRun(config)) + " |"
		}
		fmt.Fprintln(out, line)
	}
	baselineJobs := baseline.Runs[0].Jobs
	row("Wall-clock", seconds(baselineWall), func(run TidepoolRun) string { return seconds(run.ElapsedSeconds) })
	row("Jobs simulated", thousands(baselineJobs), func(run TidepoolRun) string { return thousands(run.Jobs - run.CacheHits) })
	row("Simulation, summed over the jobs", seconds(baselineSimulation), func(run TidepoolRun) string {
		return seconds(run.Metrics.Simulation.Total)
	})
	row("Simulation per simulated job, mean", fmt.Sprintf("%.2f s", baselineSimulation/float64(baselineJobs)), func(run TidepoolRun) string {
		simulated := run.Jobs - run.CacheHits
		if simulated == 0 {
			return "none ran"
		}
		return fmt.Sprintf("%.2f s", run.Metrics.Simulation.Total/float64(simulated))
	})
	row("Compiling the models", seconds(baselineBuild), func(run TidepoolRun) string {
		return seconds(run.Metrics.BuildSecondsTotal)
	})
	row("Workers waiting for another worker's compile", "no workers", func(run TidepoolRun) string {
		return seconds(run.Metrics.BuildWaitSecondsTotal)
	})
	row("Cache lookup, summed over the jobs", "no cache", func(run TidepoolRun) string {
		return seconds(run.Metrics.CacheLookup.Total)
	})
	row("Cache lookup per job, median", "no cache", func(run TidepoolRun) string {
		return milliseconds(run.Metrics.CacheLookup.Median)
	})
	row("Queue wait per job, median", "no queue", func(run TidepoolRun) string {
		return seconds(run.Metrics.QueueWait.Median)
	})
	row("Queue wait per job, 95th percentile", "no queue", func(run TidepoolRun) string {
		return seconds(run.Metrics.QueueWait.P95)
	})
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Each tidepool column shows the run whose wall-clock is the median of its configuration.")
	printCompileTimes(out, configurations)
}

// printCompileTimes lists the compile time of every run. It is the one row of
// the table that can differ several times over between runs of the same
// configuration, and the reason is not in the table.
func printCompileTimes(out io.Writer, configurations []configuration) {
	var parts []string
	for _, config := range configurations {
		total := 0.0
		builds := make([]float64, 0, len(config.runs))
		for _, run := range config.runs {
			builds = append(builds, run.Metrics.BuildSecondsTotal)
			total += run.Metrics.BuildSecondsTotal
		}
		if total > 0 {
			parts = append(parts, fmt.Sprintf("(%s) %s", config.letter, listOf(builds)))
		}
	}
	if len(parts) == 0 {
		return
	}
	fmt.Fprintln(out)
	fmt.Fprintf(out, "Compiling the models, in every run: %s.\n", strings.Join(parts, "; "))
	fmt.Fprintln(out, "The compile step goes through `ccache`, which the Verilator image contains and which")
	fmt.Fprintln(out, "keeps compiled objects inside each container. A comment line changes none of the C++")
	fmt.Fprintln(out, "that Verilator generates. So the recompile in (c) takes a fraction of a second if the")
	fmt.Fprintln(out, "first SoC job goes to the worker that compiled the SoC model in (b), and longer if it")
	fmt.Fprintln(out, "goes to another worker.")
	fmt.Fprintln(out, "The benchmark does not control or record which worker that is.")
}

// medianRun returns the run of a configuration whose wall-clock is the
// median. With an even number of runs it is the lower of the two middle ones.
func medianRun(config configuration) TidepoolRun {
	sorted := append([]TidepoolRun{}, config.runs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ElapsedSeconds < sorted[j].ElapsedSeconds })
	return sorted[(len(sorted)-1)/2]
}

// printThroughputFindings explains the numbers, with every figure computed
// from the measurements.
func printThroughputFindings(out io.Writer, baseline BaselineFile, baselineWall float64, baselineSimulation float64,
	cold configuration, warmEdit configuration, warmSame configuration, editedName string) {
	coldRun := medianRun(cold)
	editRun := medianRun(warmEdit)
	sameRun := medianRun(warmSame)
	workers := coldRun.Metrics.Workers
	jobs := coldRun.Jobs

	coldWall := roundToTenth(coldRun.ElapsedSeconds)
	editWall := roundToTenth(editRun.ElapsedSeconds)
	sameWall := roundToTenth(sameRun.ElapsedSeconds)
	sequentialWall := roundToTenth(baselineWall)

	perJobSequential := baselineSimulation / float64(baseline.Runs[0].Jobs)
	perJobParallel := coldRun.Metrics.Simulation.Total / float64(jobs)
	simulationFloor := coldRun.Metrics.Simulation.Total / float64(workers)

	fmt.Fprintln(out)
	fmt.Fprintln(out, "### What the numbers say")
	fmt.Fprintln(out)
	fmt.Fprintf(out, "**Running in parallel: %.1fx with %d workers.** ", sequentialWall/coldWall, workers)
	fmt.Fprintf(out, "%d workers cannot be more than %d times faster\n", workers, workers)
	fmt.Fprintf(out, "than one. Where the rest went can be read from the table.\n")
	slowdown := 100 * (perJobParallel/perJobSequential - 1)
	if slowdown >= 2 {
		fmt.Fprintf(out, "A simulation takes longer when %d run at once: %.2f s per job in (b) against %.2f s\n",
			workers, perJobParallel, perJobSequential)
		fmt.Fprintf(out, "in (a), %.0f%% more. The benchmark does not show why; on a laptop the usual suspects are\n", slowdown)
		fmt.Fprintf(out, "cores that are not all equally fast and simulators competing for memory and cache.\n")
	} else {
		fmt.Fprintf(out, "A simulation takes about as long when %d run at once as when one runs alone: %.2f s per\n",
			workers, perJobParallel)
		fmt.Fprintf(out, "job in (b) against %.2f s in (a).\n", perJobSequential)
	}
	fmt.Fprintf(out, "The %s of simulation in (b), spread evenly over\n", seconds(coldRun.Metrics.Simulation.Total))
	fmt.Fprintf(out, "%d workers, would take %s; the run took %s. The other %.1f s are compiling the\n",
		workers, seconds(simulationFloor), seconds(coldRun.ElapsedSeconds), coldRun.ElapsedSeconds-simulationFloor)
	fmt.Fprintf(out, "models at the start, while the other workers wait, and the steps around each job:\n")
	fmt.Fprintf(out, "lease, cache lookup, starting the simulator, uploading the log.\n")

	fmt.Fprintln(out)
	fmt.Fprintf(out, "**The cache after an edit: %s of the jobs skipped, %.0f%% of the time saved.** ",
		percent(editRun.hitRate()), 100*(1-editWall/coldWall))
	fmt.Fprintf(out, "Editing `%s`\n", editedName)
	fmt.Fprintf(out, "changed the SoC model, so the %s SoC jobs ran again; the %s SHA-256 jobs were answered\n",
		thousands(editRun.CacheMisses), thousands(editRun.CacheHits))
	fmt.Fprintf(out, "from the cache. (c) took %s against %s for (b). The saving follows the hit\n", seconds(editWall), seconds(coldWall))
	fmt.Fprintf(out, "rate, and the hit rate follows how much of the design an edit touches. This edit\n")
	fmt.Fprintf(out, "was chosen to touch half of the tests. An edit to a file every test uses would leave\n")
	fmt.Fprintf(out, "nothing to reuse, and the whole regression would run again.\n")

	fmt.Fprintln(out)
	fmt.Fprintf(out, "**Nothing changed: %s for %s jobs.** ", seconds(sameWall), thousands(sameRun.Jobs))
	fmt.Fprintf(out, "No simulation runs and no model is compiled. What is left\n")
	fmt.Fprintf(out, "is one lease and one cache lookup per job; the lookup takes %s at the median. This is\n",
		milliseconds(sameRun.Metrics.CacheLookup.Median))
	fmt.Fprintf(out, "the floor for a regression of this size on this stack.\n")

	lookupShare := coldRun.Metrics.CacheLookup.Total / (float64(workers) * coldRun.ElapsedSeconds)
	fmt.Fprintln(out)
	fmt.Fprintf(out, "**What the cache costs when it does not help.** In (b) every job asks the cache and\n")
	fmt.Fprintf(out, "none gets an answer. The lookups add up to %s, which is %s of the time the %d workers\n",
		seconds(coldRun.Metrics.CacheLookup.Total), percent(lookupShare), workers)
	fmt.Fprintf(out, "had between them during the run.\n")

	fmt.Fprintln(out)
	fmt.Fprintf(out, "**Queue wait is the backlog, not overhead.** All %s jobs are queued at the same moment\n", thousands(jobs))
	fmt.Fprintf(out, "and %d workers take them in turn, so how long a job waits depends on its place in the\n", workers)
	fmt.Fprintf(out, "queue. The median wait in (b) is %s, %.0f%% of the %s the run took.\n",
		seconds(coldRun.Metrics.QueueWait.Median), 100*coldRun.Metrics.QueueWait.Median/coldRun.ElapsedSeconds,
		seconds(coldRun.ElapsedSeconds))
}

// ------------------------------------------------------------ priority

func describeMode(info api.CoordinatorInfo) string {
	if info.NightlyDelaySeconds == 0 {
		return "off"
	}
	return fmt.Sprintf("on (nightly delay %g minutes)", info.NightlyDelaySeconds/60)
}

func priorityMedians(file PriorityFile) (premerge float64, nightly float64) {
	var premergeTimes, nightlyTimes []float64
	for _, m := range file.Measurements {
		premergeTimes = append(premergeTimes, m.PremergeSeconds)
		nightlyTimes = append(nightlyTimes, m.NightlySeconds)
	}
	return median(premergeTimes), median(nightlyTimes)
}

func printPriority(out io.Writer, on PriorityFile, off PriorityFile) {
	sample := on.Measurements[0]
	fmt.Fprintln(out)
	fmt.Fprintln(out, "## Priority scheduling")
	fmt.Fprintln(out)
	fmt.Fprintf(out, "Measured on %s. Machine: %s\n", on.Environment.MeasuredAt, on.Environment.describe())
	fmt.Fprintln(out)
	fmt.Fprintf(out, "A nightly regression of %d jobs is submitted to %d workers. When %d of its jobs are\n",
		sample.NightlyJobs, sample.Workers, sample.NightlyDoneAtPremergeSubmit)
	fmt.Fprintf(out, "done, a premerge regression of %d jobs is submitted. Every job simulates for about one\n", sample.PremergeJobs)
	fmt.Fprintln(out, "second and none comes from the cache. The experiment is run with priorities on and")
	fmt.Fprintln(out, "with priorities off (nightly delay 0, which makes the queue first come, first served).")
	fmt.Fprintln(out, "The premerge time is from the submission of the premerge regression to its last")
	fmt.Fprintln(out, "result, by the coordinator's clock.")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "| Priorities | Run | Premerge: submission to last result | Premerge: median wait in queue | Nightly jobs done when premerge finished | Nightly: submission to last result |")
	fmt.Fprintln(out, "|---|---|---|---|---|---|")
	for _, file := range []PriorityFile{on, off} {
		for _, m := range file.Measurements {
			fmt.Fprintf(out, "| %s | %d | %.1f s | %.1f s | %d of %d | %.1f s |\n",
				describeMode(file.Environment.Coordinator), m.Repetition, m.PremergeSeconds,
				m.PremergeMedianQueueWaitSeconds, m.NightlyDoneAtPremergeFinish, m.NightlyJobs, m.NightlySeconds)
		}
	}
	fmt.Fprintln(out)
	for _, file := range []PriorityFile{on, off} {
		premerge, nightly := priorityMedians(file)
		fmt.Fprintf(out, "With priorities %s, the median of %d runs is %.1f s for the premerge regression and %.1f s for the nightly one.\n",
			describeMode(file.Environment.Coordinator), len(file.Measurements), premerge, nightly)
	}

	// The medians are rounded to what is printed before they are compared,
	// so that the differences and ratios below agree with the numbers shown.
	premergeOn, nightlyOn := priorityMedians(on)
	premergeOff, nightlyOff := priorityMedians(off)
	premergeOn, nightlyOn = roundToTenth(premergeOn), roundToTenth(nightlyOn)
	premergeOff, nightlyOff = roundToTenth(premergeOff), roundToTenth(nightlyOff)

	fmt.Fprintln(out)
	fmt.Fprintln(out, "What the numbers say:")
	fmt.Fprintln(out)
	fmt.Fprintf(out, "* With priorities off, the premerge regression waits behind every nightly job that was queued\n")
	fmt.Fprintf(out, "  before it, and finishes when the nightly regression is done: %.1f s after it was submitted.\n", premergeOff)
	fmt.Fprintf(out, "* With priorities on, it waits only for the jobs that are already running, and finishes in\n")
	fmt.Fprintf(out, "  %.1f s. That is %.1f times sooner. It cannot get much shorter: %d workers still have to\n",
		premergeOn, premergeOff/premergeOn, sample.Workers)
	fmt.Fprintf(out, "  run its %d one-second jobs.\n", sample.PremergeJobs)
	fmt.Fprintf(out, "* The time is not free. The same workers do both regressions, so with priorities on the\n")
	fmt.Fprintf(out, "  nightly regression finishes %.1f s later (%.1f s against %.1f s): the premerge jobs are run in\n",
		nightlyOn-nightlyOff, nightlyOn, nightlyOff)
	fmt.Fprintf(out, "  the middle of it instead of after it. The total amount of work is the same in both modes.\n")
}

// ------------------------------------------------------------ flaky

func printFlaky(out io.Writer, file FlakyFile) {
	var everyRun, someRuns, untouched VerdictCounts
	jobs := 0
	for _, run := range file.Runs {
		everyRun.addCounts(run.FailsEveryRun)
		someRuns.addCounts(run.FailsSomeRuns)
		untouched.addCounts(run.Untouched)
		jobs += run.Jobs
	}
	reruns := file.Environment.Coordinator.MaxReruns

	fmt.Fprintln(out)
	fmt.Fprintln(out, "## Flaky detection against the fault injector's record")
	fmt.Fprintln(out)
	fmt.Fprintf(out, "Measured on %s. Machine: %s\n", file.Environment.MeasuredAt, file.Environment.describe())
	fmt.Fprintln(out)
	fmt.Fprintf(out, "%d regressions of %s short jobs each, %s jobs in all, with fault injection: %g%% of the\n",
		len(file.Runs), thousands(file.Runs[0].Jobs), thousands(jobs), file.DeterministicPercent)
	fmt.Fprintf(out, "jobs are made to fail on every run, and %g%% are made to fail on each run with\n", file.FlakyPercent)
	fmt.Fprintf(out, "probability %g. Each regression picks other jobs. A failing job is run again up to %d\n", file.FailProbability, reruns)
	fmt.Fprintln(out, "times. The injector records what it did to every job; detection does not see that")
	fmt.Fprintln(out, "record, only whether each run passed. The table compares the two. No job came from the")
	fmt.Fprintln(out, "cache.")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "| What the injector did to the job | Jobs | Verdict fail | Verdict flaky | Verdict pass | Verdict error |")
	fmt.Fprintln(out, "|---|---|---|---|---|---|")
	flakyRow := func(label string, counts VerdictCounts) {
		fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s |\n", label, thousands(counts.Jobs),
			thousands(counts.Failed), thousands(counts.Flaky), thousands(counts.Passed), thousands(counts.Errors))
	}
	flakyRow("Made it fail on every run", everyRun)
	flakyRow(fmt.Sprintf("Made each run fail with probability %g", file.FailProbability), someRuns)
	flakyRow("Nothing", untouched)

	fmt.Fprintln(out)
	fmt.Fprintln(out, "What the numbers say:")
	fmt.Fprintln(out)
	falsePositives := everyRun.Flaky + untouched.Flaky
	heading := "No false alarms."
	if falsePositives > 0 {
		heading = fmt.Sprintf("%d false alarms.", falsePositives)
	}
	fmt.Fprintf(out, "* **%s** Of the %s jobs that were left alone or failed every time, %d were\n",
		heading, thousands(everyRun.Jobs+untouched.Jobs), falsePositives)
	fmt.Fprintf(out, "  marked flaky. Of the %s jobs that failed on every run, %s were reported as failures.\n",
		thousands(everyRun.Jobs), thousands(everyRun.Failed))
	if someRuns.Jobs > 0 {
		share := func(count int) string { return percent(float64(count) / float64(someRuns.Jobs)) }
		fmt.Fprintf(out, "* **Detection finds %s of the jobs that fail on some runs** (%d of %d). The rest are missed\n",
			share(someRuns.Flaky), someRuns.Flaky, someRuns.Jobs)
		fmt.Fprintf(out, "  in two ways, and both follow from the rule that only failures are run again.\n")
		fmt.Fprintf(out, "  %d (%s) passed their first run and were never run again; nothing was noticed.\n",
			someRuns.Passed, share(someRuns.Passed))
		fmt.Fprintf(out, "  %d (%s) failed %d times in a row and were reported as real failures.\n",
			someRuns.Failed, share(someRuns.Failed), reruns+1)
		p := file.FailProbability
		fmt.Fprintf(out, "* For comparison, the arithmetic for a job that fails each run with probability %g and is\n", p)
		fmt.Fprintf(out, "  run at most %d times gives flaky %s, pass %s, fail %s. By the same arithmetic a job\n",
			reruns+1, percent(p*(1-math.Pow(p, float64(reruns)))), percent(1-p), percent(math.Pow(p, float64(reruns+1))))
		fmt.Fprintf(out, "  that fails less often is found less often, because its first run is more likely to pass.\n")
	}
}
