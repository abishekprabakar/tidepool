package main

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/client"
	"github.com/abishekprabakar/tidepool/internal/flaky"
	"github.com/abishekprabakar/tidepool/internal/harness"
)

// The flaky experiment compares the verdicts of flaky detection with what
// the fault injector actually did. The injector knows, for every job,
// whether it made the job fail on every run, fail on some runs, or left it
// alone; it records that with each result. Detection sees none of it: it
// only sees runs pass and fail.
//
// Every job runs: the regressions bypass the result cache.

// VerdictCounts splits a group of jobs by verdict.
type VerdictCounts struct {
	Jobs   int `json:"jobs"`
	Passed int `json:"passed"`
	Failed int `json:"failed"`
	Flaky  int `json:"flaky"`
	Errors int `json:"errors"`
}

func (c *VerdictCounts) add(verdict string) {
	c.Jobs++
	switch verdict {
	case harness.StatusPass:
		c.Passed++
	case harness.StatusFail:
		c.Failed++
	case flaky.VerdictFlaky:
		c.Flaky++
	default:
		c.Errors++
	}
}

func (c *VerdictCounts) addCounts(other VerdictCounts) {
	c.Jobs += other.Jobs
	c.Passed += other.Passed
	c.Failed += other.Failed
	c.Flaky += other.Flaky
	c.Errors += other.Errors
}

// FlakyRun is one regression with fault injection, with its jobs grouped by
// what the injector did to them.
type FlakyRun struct {
	Repetition int    `json:"repetition"`
	Salt       string `json:"salt"`
	Jobs       int    `json:"jobs"`
	Reruns     int    `json:"reruns"`

	// FailsEveryRun: the injector made the job fail on every run.
	FailsEveryRun VerdictCounts `json:"fails_every_run"`
	// FailsSomeRuns: the injector made each run of the job fail with the
	// configured probability.
	FailsSomeRuns VerdictCounts `json:"fails_some_runs"`
	// Untouched: no fault was injected.
	Untouched VerdictCounts `json:"untouched"`
}

// FlakyFile holds the runs of the flaky experiment.
type FlakyFile struct {
	Environment Environment `json:"environment"`
	// The fault settings of every run, apart from the salt.
	DeterministicPercent float64    `json:"deterministic_percent"`
	FlakyPercent         float64    `json:"flaky_percent"`
	FailProbability      float64    `json:"fail_probability"`
	Runs                 []FlakyRun `json:"runs"`
}

const (
	flakyDeterministicPercent = 6
	flakyFlakyPercent         = 2
	flakyFailProbability      = 0.5
	// Short jobs: the experiment is about verdicts, not about speed.
	flakyCycleBudget = 200000
)

func runFlaky(args []string) error {
	flags := flag.NewFlagSet("benchmark flaky", flag.ContinueOnError)
	coordinatorURL := flags.String("coordinator", "http://localhost:8080", "base URL of the coordinator")
	outPath := flags.String("out", "", "result file to write (required)")
	repetitions := flags.Int("repetitions", 3, "how many regressions to run, each with another selection of faulty jobs")
	seeds := flags.Int("seeds", 250, "seeds per test (8 tests)")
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
	if info.MaxReruns == 0 {
		return errors.New("the coordinator has reruns switched off; there is no flaky detection to measure")
	}
	result := FlakyFile{
		Environment:          describeEnvironment(info),
		DeterministicPercent: flakyDeterministicPercent,
		FlakyPercent:         flakyFlakyPercent,
		FailProbability:      flakyFailProbability,
	}

	for repetition := 1; repetition <= *repetitions; repetition++ {
		// The salt decides which jobs get a fault, so each repetition has
		// other faulty jobs.
		salt := fmt.Sprintf("accuracy-%d", repetition)
		run, err := measureFlakyOnce(ctx, coordinator, salt, *seeds)
		if err != nil {
			return fmt.Errorf("repetition %d: %w", repetition, err)
		}
		run.Repetition = repetition
		result.Runs = append(result.Runs, run)
		fmt.Printf("repetition %d: %d jobs fail on some runs: %d marked flaky, %d passed, %d reported as failed\n",
			repetition, run.FailsSomeRuns.Jobs, run.FailsSomeRuns.Flaky, run.FailsSomeRuns.Passed, run.FailsSomeRuns.Failed)
	}
	return writeJSON(*outPath, result)
}

func measureFlakyOnce(ctx context.Context, coordinator *client.Client, salt string, seedsPerTest int) (FlakyRun, error) {
	spec := &api.RegressionSpec{
		Name:        "flaky detection accuracy, salt " + salt,
		Priority:    api.PriorityNightly,
		Tests:       allTests(),
		Seeds:       api.SeedRange{First: 1, Count: seedsPerTest},
		CycleBudget: flakyCycleBudget,
		NoCache:     true,
		Faults: &harness.FaultConfig{
			Salt: salt,
			Deterministic: harness.DeterministicFaults{
				Percent: flakyDeterministicPercent,
				Kinds:   []string{harness.FaultScoreboardMismatch, harness.FaultCPUTrap, harness.FaultWatchdogTimeout},
			},
			Flaky: harness.FlakyFaults{
				Percent:         flakyFlakyPercent,
				FailProbability: flakyFailProbability,
				Kinds:           []string{harness.FaultSimCrash, harness.FaultWatchdogTimeout},
			},
		},
	}
	status, err := submitAndWait(ctx, coordinator, spec)
	if err != nil {
		return FlakyRun{}, err
	}
	jobs, err := coordinator.Jobs(ctx, status.ID)
	if err != nil {
		return FlakyRun{}, err
	}
	attempts, err := coordinator.Attempts(ctx, status.ID)
	if err != nil {
		return FlakyRun{}, err
	}

	// What the injector did to each job. Every run of a job records the
	// same class, so any of its results will do.
	faultClass := make(map[int64]string)
	recorded := make(map[int64]bool)
	for _, attempt := range attempts {
		if attempt.Result != nil {
			faultClass[attempt.JobID] = attempt.Result.Fault.Class
			recorded[attempt.JobID] = true
		}
	}

	run := FlakyRun{Salt: salt, Jobs: status.Jobs, Reruns: status.Reruns}
	for _, job := range jobs {
		if !recorded[job.ID] {
			return FlakyRun{}, fmt.Errorf("job %d has no result", job.ID)
		}
		switch faultClass[job.ID] {
		case harness.FaultClassDeterministic:
			run.FailsEveryRun.add(job.Status)
		case harness.FaultClassFlaky:
			run.FailsSomeRuns.add(job.Status)
		default:
			run.Untouched.add(job.Status)
		}
	}
	return run, nil
}
