// Package verify checks a regression against the promise the coordinator
// makes: no job is lost and none is counted twice. It works from what the
// REST API returns, so it can be pointed at a live system as well as used in
// tests.
package verify

import (
	"fmt"

	"github.com/abishekprabakar/tidepool/internal/api"
)

// ExactlyOnce returns one message per violation it finds, and nothing if the
// regression is consistent:
//
//   - the regression has the number of jobs it was submitted with, and no
//     (test, seed) pair appears twice;
//   - no job has more than one result, and none has more than one live lease;
//   - if the regression has finished, every job is done and has exactly one
//     result, and nothing is still running.
//
// A job that was given up after its leases kept expiring is done without a
// result; that is reported by its error status, not as a violation here.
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

	completed := make(map[int64]int)
	running := make(map[int64]int)
	for _, attempt := range attempts {
		switch attempt.Outcome {
		case api.AttemptCompleted:
			completed[attempt.JobID]++
		case api.AttemptRunning:
			running[attempt.JobID]++
		}
	}

	for _, job := range jobs {
		name := fmt.Sprintf("job %d (%s seed %d)", job.ID, job.Test, job.Seed)
		if completed[job.ID] > 1 {
			problems = append(problems, fmt.Sprintf("%s has %d results", name, completed[job.ID]))
		}
		if running[job.ID] > 1 {
			problems = append(problems, fmt.Sprintf("%s has %d live leases", name, running[job.ID]))
		}
		if job.State == api.JobDone && running[job.ID] > 0 {
			problems = append(problems, fmt.Sprintf("%s is done but still has a live lease", name))
		}
		if job.State != api.JobDone && completed[job.ID] > 0 {
			problems = append(problems, fmt.Sprintf("%s has a result but is %s", name, job.State))
		}

		givenUp := job.FailureKind == api.FailureWorkerLost
		if job.State == api.JobDone && !givenUp && completed[job.ID] != 1 {
			problems = append(problems, fmt.Sprintf("%s is done with %d results, want exactly 1", name, completed[job.ID]))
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
