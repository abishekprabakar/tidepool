// Package verify checks a regression against the promise the coordinator
// makes: no job is lost and no run of a job is counted twice. It works from
// what the REST API returns, so it can be pointed at a live system as well as
// used in tests.
package verify

import (
	"fmt"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/flaky"
	"github.com/abishekprabakar/tidepool/internal/harness"
)

// ExactlyOnce returns one message per violation it finds, and nothing if the
// regression is consistent:
//
//   - the regression has the number of jobs it was submitted with, and no
//     (test, seed) pair appears twice;
//   - no run of a job has more than one result, and no job has more than one
//     live lease;
//   - the results a job has are those of its runs 1, 2, ... without a gap,
//     as many as the job says it has had;
//   - a job that passed ran once, and a flaky job ran at least twice;
//   - if the regression has finished, every job is done and nothing is still
//     running.
//
// A job normally has one run and one result. A job that failed is run again
// and then has one result per run. A job that was given up after its leases
// kept expiring may be done without a result; that is reported by its error
// status, not as a violation here.
func ExactlyOnce(status api.RegressionStatus, jobs []api.Job, attempts []api.Attempt) []string {
	var problems []string

	if len(jobs) != status.Jobs {
		problems = append(problems, fmt.Sprintf("the regression was submitted with %d jobs but %d exist", status.Jobs, len(jobs)))
	}

	type testAndSeed struct {
		test string
		seed uint64
	}
	seenPairs := make(map[testAndSeed]int64)
	for _, job := range jobs {
		pair := testAndSeed{job.Test, job.Seed}
		if otherID, duplicate := seenPairs[pair]; duplicate {
			problems = append(problems, fmt.Sprintf("%s seed %d exists twice, as jobs %d and %d", job.Test, job.Seed, otherID, job.ID))
		}
		seenPairs[pair] = job.ID
	}

	// resultsPerRun[job][run] is the number of results recorded for that run.
	resultsPerRun := make(map[int64]map[int]int)
	running := make(map[int64]int)
	for _, attempt := range attempts {
		switch attempt.Outcome {
		case api.AttemptCompleted:
			if resultsPerRun[attempt.JobID] == nil {
				resultsPerRun[attempt.JobID] = make(map[int]int)
			}
			resultsPerRun[attempt.JobID][attempt.Run]++
		case api.AttemptRunning:
			running[attempt.JobID]++
		}
	}

	for _, job := range jobs {
		name := fmt.Sprintf("job %d (%s seed %d)", job.ID, job.Test, job.Seed)
		results := resultsPerRun[job.ID]

		for run, count := range results {
			if count > 1 {
				problems = append(problems, fmt.Sprintf("%s has %d results for run %d", name, count, run))
			}
		}
		// The runs that have a result must be 1, 2, ..., job.Runs.
		if len(results) != job.Runs {
			problems = append(problems, fmt.Sprintf("%s says it has had %d runs but %d runs have a result", name, job.Runs, len(results)))
		}
		for run := 1; run <= len(results); run++ {
			if results[run] == 0 {
				problems = append(problems, fmt.Sprintf("%s has results for %d runs, but none for run %d", name, len(results), run))
			}
		}

		if running[job.ID] > 1 {
			problems = append(problems, fmt.Sprintf("%s has %d live leases", name, running[job.ID]))
		}
		if job.State == api.JobDone && running[job.ID] > 0 {
			problems = append(problems, fmt.Sprintf("%s is done but still has a live lease", name))
		}

		givenUp := job.FailureKind == api.FailureWorkerLost
		if job.State == api.JobDone && !givenUp && len(results) == 0 {
			problems = append(problems, fmt.Sprintf("%s is done without a result", name))
		}
		if job.Status == harness.StatusPass && len(results) != 1 {
			problems = append(problems, fmt.Sprintf("%s passed, but has %d results; a job that passes its first run is not run again", name, len(results)))
		}
		if job.Status == flaky.VerdictFlaky && len(results) < 2 {
			problems = append(problems, fmt.Sprintf("%s is marked flaky after %d runs; it takes two runs that disagree", name, len(results)))
		}
		if status.Finished && job.State != api.JobDone {
			problems = append(problems, fmt.Sprintf("%s is %s although the regression is reported finished", name, job.State))
		}
	}
	return problems
}

// MatchesSpec returns one message for every (test, seed) pair of the spec
// that does not have exactly one job, and for every job the spec does not
// ask for. It is for callers that still have the spec they submitted.
func MatchesSpec(spec *api.RegressionSpec, jobs []api.Job) []string {
	type testAndSeed struct {
		test string
		seed uint64
	}
	jobsPerPair := make(map[testAndSeed]int)
	for _, job := range jobs {
		jobsPerPair[testAndSeed{job.Test, job.Seed}]++
	}

	var problems []string
	expected := make(map[testAndSeed]bool)
	for _, test := range spec.Tests {
		for offset := 0; offset < spec.Seeds.Count; offset++ {
			pair := testAndSeed{test, spec.Seeds.First + uint64(offset)}
			expected[pair] = true
			if jobsPerPair[pair] != 1 {
				problems = append(problems, fmt.Sprintf("%s seed %d has %d jobs, want exactly 1", pair.test, pair.seed, jobsPerPair[pair]))
			}
		}
	}
	for _, job := range jobs {
		if !expected[testAndSeed{job.Test, job.Seed}] {
			problems = append(problems, fmt.Sprintf("job %d (%s seed %d) is not part of the submitted regression", job.ID, job.Test, job.Seed))
		}
	}
	return problems
}
