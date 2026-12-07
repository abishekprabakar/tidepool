package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"sort"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/client"
)

// The priority experiment measures what queue priorities do for a premerge
// regression that arrives while a nightly regression is running. One
// repetition is:
//
//  1. submit a nightly regression of about 500 one-second jobs;
//  2. wait until 100 of them are done;
//  3. submit a premerge regression of 50 jobs;
//  4. wait for both, and record how long the premerge regression took from
//     its submission to its last result.
//
// The stack is started once with priorities on and once with priorities off
// (nightly delay 0); benchmark/priority.sh does that. Every job runs: both
// regressions bypass the result cache.

// priorityTests are the tests both regressions use.
var priorityTests = []string{"rand_alu", "rand_mem", "rand_branch", "rand_mix", "sha_multi"}

// PriorityMeasurement is the outcome of one repetition.
type PriorityMeasurement struct {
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

// PriorityFile is one result file of the priority experiment: one mode
// (priorities on or off), several repetitions.
type PriorityFile struct {
	Environment  Environment           `json:"environment"`
	Measurements []PriorityMeasurement `json:"measurements"`
}

func runPriority(args []string) error {
	flags := flag.NewFlagSet("benchmark priority", flag.ContinueOnError)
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
	result := PriorityFile{Environment: describeEnvironment(info)}
	fmt.Printf("coordinator: nightly delay %.0fs, reruns %d\n", info.NightlyDelaySeconds, info.MaxReruns)

	// Compile both models before anything is timed.
	fmt.Println("warming up: one job of each test, so the models are built")
	warmup, err := submitAndWait(ctx, coordinator, priorityRegression("warm-up", api.PriorityPremerge, 1, 1))
	if err != nil {
		return fmt.Errorf("warm-up: %w", err)
	}
	if err := requireAllPassed(warmup); err != nil {
		return err
	}

	for repetition := 1; repetition <= *repetitions; repetition++ {
		// Every repetition uses seeds of its own; nothing depends on that,
		// since the cache is bypassed, but it keeps the regressions apart.
		firstSeed := uint64(repetition * 100000)
		nightly := priorityRegression(fmt.Sprintf("nightly, repetition %d", repetition), api.PriorityNightly, firstSeed, *nightlySeeds)
		premerge := priorityRegression(fmt.Sprintf("premerge, repetition %d", repetition), api.PriorityPremerge, firstSeed+50000, *premergeSeeds)

		measurement, err := measurePriorityOnce(ctx, coordinator, nightly, premerge, *submitAfter)
		if err != nil {
			return fmt.Errorf("repetition %d: %w", repetition, err)
		}
		measurement.Repetition = repetition
		result.Measurements = append(result.Measurements, measurement)
		fmt.Printf("repetition %d: premerge took %.1fs (median queue wait %.1fs); nightly took %.1fs\n",
			repetition, measurement.PremergeSeconds, measurement.PremergeMedianQueueWaitSeconds, measurement.NightlySeconds)
	}
	return writeJSON(*outPath, result)
}

// priorityRegression builds a spec over the priority tests that bypasses the
// cache.
func priorityRegression(name string, priority string, firstSeed uint64, seedsPerTest int) *api.RegressionSpec {
	return &api.RegressionSpec{
		Name:     name,
		Priority: priority,
		Tests:    priorityTests,
		Seeds:    api.SeedRange{First: firstSeed, Count: seedsPerTest},
		NoCache:  true,
	}
}

// measurePriorityOnce runs one repetition of the experiment.
func measurePriorityOnce(ctx context.Context, coordinator *client.Client, nightly *api.RegressionSpec, premerge *api.RegressionSpec, submitAfter int) (PriorityMeasurement, error) {
	nightlySubmitted, err := coordinator.Submit(ctx, nightly)
	if err != nil {
		return PriorityMeasurement{}, fmt.Errorf("submit nightly: %w", err)
	}
	nightlyID := nightlySubmitted.RegressionID

	atSubmit, err := waitUntil(ctx, coordinator, nightlyID, func(status api.RegressionStatus) bool {
		return status.Done >= submitAfter
	})
	if err != nil {
		return PriorityMeasurement{}, err
	}
	if atSubmit.Finished {
		return PriorityMeasurement{}, errors.New("the nightly regression finished before the premerge regression was submitted")
	}

	premergeSubmitted, err := coordinator.Submit(ctx, premerge)
	if err != nil {
		return PriorityMeasurement{}, fmt.Errorf("submit premerge: %w", err)
	}
	premergeID := premergeSubmitted.RegressionID

	premergeStatus, err := waitUntil(ctx, coordinator, premergeID, finished)
	if err != nil {
		return PriorityMeasurement{}, err
	}
	nightlyAtPremergeFinish, err := coordinator.RegressionStatus(ctx, nightlyID)
	if err != nil {
		return PriorityMeasurement{}, err
	}
	nightlyStatus, err := waitUntil(ctx, coordinator, nightlyID, finished)
	if err != nil {
		return PriorityMeasurement{}, err
	}
	for _, status := range []api.RegressionStatus{premergeStatus, nightlyStatus} {
		if err := requireAllPassed(status); err != nil {
			return PriorityMeasurement{}, err
		}
		if status.CacheHits != 0 {
			return PriorityMeasurement{}, fmt.Errorf("regression %q: %d jobs came from the cache; every job was meant to run", status.Name, status.CacheHits)
		}
	}

	waits, workers, err := queueWaits(ctx, coordinator, premergeID)
	if err != nil {
		return PriorityMeasurement{}, err
	}
	return PriorityMeasurement{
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
	if len(waits) != len(jobs) || len(waits) == 0 {
		return nil, 0, fmt.Errorf("regression %d: %d jobs but %d first leases", regressionID, len(jobs), len(waits))
	}
	sort.Float64s(waits)
	return waits, len(workers), nil
}
