package verify

import (
	"strings"
	"testing"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/flaky"
	"github.com/abishekprabakar/tidepool/internal/harness"
)

// consistent returns a finished three-job regression: job 1 passed, job 2
// lost its first worker and passed on another, and job 3 failed, was run
// again and passed, which makes it flaky.
func consistent() (api.RegressionStatus, []api.Job, []api.Attempt) {
	status := api.RegressionStatus{Jobs: 3, Done: 3, Finished: true}
	jobs := []api.Job{
		{ID: 1, Test: "rand_alu", Seed: 1, State: api.JobDone, Status: harness.StatusPass, Runs: 1},
		{ID: 2, Test: "rand_alu", Seed: 2, State: api.JobDone, Status: harness.StatusPass, Runs: 1},
		{ID: 3, Test: "rand_alu", Seed: 3, State: api.JobDone, Status: flaky.VerdictFlaky, Runs: 2},
	}
	attempts := []api.Attempt{
		{JobID: 1, Number: 1, Run: 1, Outcome: api.AttemptCompleted},
		{JobID: 2, Number: 1, Run: 1, Outcome: api.AttemptExpired},
		{JobID: 2, Number: 2, Run: 1, Outcome: api.AttemptCompleted},
		{JobID: 3, Number: 1, Run: 1, Outcome: api.AttemptCompleted},
		{JobID: 3, Number: 2, Run: 2, Outcome: api.AttemptCompleted},
	}
	return status, jobs, attempts
}

func TestConsistentRegressionHasNoProblems(t *testing.T) {
	status, jobs, attempts := consistent()
	if problems := ExactlyOnce(status, jobs, attempts); len(problems) != 0 {
		t.Errorf("unexpected problems: %v", problems)
	}
}

func TestRunningRegressionHasNoProblems(t *testing.T) {
	status := api.RegressionStatus{Jobs: 4, Done: 1}
	jobs := []api.Job{
		{ID: 1, Test: "rand_alu", Seed: 1, State: api.JobDone, Status: harness.StatusPass, Runs: 1},
		{ID: 2, Test: "rand_alu", Seed: 2, State: api.JobLeased},
		{ID: 3, Test: "rand_alu", Seed: 3, State: api.JobQueued},
		// Failed once and waits in the queue for its rerun.
		{ID: 4, Test: "rand_alu", Seed: 4, State: api.JobQueued, Runs: 1},
	}
	attempts := []api.Attempt{
		{JobID: 1, Number: 1, Run: 1, Outcome: api.AttemptCompleted},
		{JobID: 2, Number: 1, Run: 1, Outcome: api.AttemptRunning},
		{JobID: 4, Number: 1, Run: 1, Outcome: api.AttemptCompleted},
	}
	if problems := ExactlyOnce(status, jobs, attempts); len(problems) != 0 {
		t.Errorf("unexpected problems: %v", problems)
	}
}

// A job that failed three times has three results, one per run. That is not
// a job counted three times.
func TestJobWithThreeRunsIsConsistent(t *testing.T) {
	status := api.RegressionStatus{Jobs: 1, Done: 1, Finished: true}
	jobs := []api.Job{
		{ID: 1, Test: "rand_alu", Seed: 1, State: api.JobDone, Status: harness.StatusFail, Runs: 3},
	}
	attempts := []api.Attempt{
		{JobID: 1, Number: 1, Run: 1, Outcome: api.AttemptCompleted},
		{JobID: 1, Number: 2, Run: 2, Outcome: api.AttemptCompleted},
		{JobID: 1, Number: 3, Run: 3, Outcome: api.AttemptCompleted},
	}
	if problems := ExactlyOnce(status, jobs, attempts); len(problems) != 0 {
		t.Errorf("unexpected problems: %v", problems)
	}
}

// A job that was given up has no result; that is an error result for the
// job, not an inconsistency.
func TestGivenUpJobIsNotAViolation(t *testing.T) {
	status := api.RegressionStatus{Jobs: 1, Done: 1, Finished: true}
	jobs := []api.Job{
		{ID: 1, Test: "rand_alu", Seed: 1, State: api.JobDone, Status: harness.StatusError, FailureKind: api.FailureWorkerLost},
	}
	attempts := []api.Attempt{
		{JobID: 1, Number: 1, Run: 1, Outcome: api.AttemptExpired},
		{JobID: 1, Number: 2, Run: 1, Outcome: api.AttemptExpired},
		{JobID: 1, Number: 3, Run: 1, Outcome: api.AttemptExpired},
	}
	if problems := ExactlyOnce(status, jobs, attempts); len(problems) != 0 {
		t.Errorf("unexpected problems: %v", problems)
	}
}

func TestViolationsAreReported(t *testing.T) {
	cases := []struct {
		name    string
		corrupt func(status *api.RegressionStatus, jobs *[]api.Job, attempts *[]api.Attempt)
		want    string
	}{
		{
			name: "a run counted twice",
			corrupt: func(status *api.RegressionStatus, jobs *[]api.Job, attempts *[]api.Attempt) {
				*attempts = append(*attempts, api.Attempt{JobID: 1, Number: 2, Run: 1, Outcome: api.AttemptCompleted})
			},
			want: "job 1 (rand_alu seed 1) has 2 results for run 1",
		},
		{
			name: "job lost",
			corrupt: func(status *api.RegressionStatus, jobs *[]api.Job, attempts *[]api.Attempt) {
				*jobs = (*jobs)[:2]
			},
			want: "submitted with 3 jobs but 2 exist",
		},
		{
			name: "job done without a result",
			corrupt: func(status *api.RegressionStatus, jobs *[]api.Job, attempts *[]api.Attempt) {
				*attempts = (*attempts)[1:]
			},
			want: "job 1 (rand_alu seed 1) is done without a result",
		},
		{
			name: "more results than the job says it has had runs",
			corrupt: func(status *api.RegressionStatus, jobs *[]api.Job, attempts *[]api.Attempt) {
				(*jobs)[2].Runs = 1
			},
			want: "job 3 (rand_alu seed 3) says it has had 1 runs but 2 runs have a result",
		},
		{
			name: "a gap in the runs",
			corrupt: func(status *api.RegressionStatus, jobs *[]api.Job, attempts *[]api.Attempt) {
				(*attempts)[4].Run = 3 // job 3 now has results for runs 1 and 3
			},
			want: "job 3 (rand_alu seed 3) has results for 2 runs, but none for run 2",
		},
		{
			name: "a passing job that was run again",
			corrupt: func(status *api.RegressionStatus, jobs *[]api.Job, attempts *[]api.Attempt) {
				(*jobs)[0].Runs = 2
				*attempts = append(*attempts, api.Attempt{JobID: 1, Number: 2, Run: 2, Outcome: api.AttemptCompleted})
			},
			want: "job 1 (rand_alu seed 1) passed, but has 2 results",
		},
		{
			name: "a job marked flaky after one run",
			corrupt: func(status *api.RegressionStatus, jobs *[]api.Job, attempts *[]api.Attempt) {
				(*jobs)[1].Status = flaky.VerdictFlaky
			},
			want: "job 2 (rand_alu seed 2) is marked flaky after 1 runs",
		},
		{
			name: "finished regression with a queued job",
			corrupt: func(status *api.RegressionStatus, jobs *[]api.Job, attempts *[]api.Attempt) {
				(*jobs)[0].State = api.JobQueued
			},
			want: "is queued although the regression is reported finished",
		},
		{
			name: "same test and seed twice",
			corrupt: func(status *api.RegressionStatus, jobs *[]api.Job, attempts *[]api.Attempt) {
				(*jobs)[1].Seed = 1
			},
			want: "rand_alu seed 1 exists twice",
		},
		{
			name: "two live leases",
			corrupt: func(status *api.RegressionStatus, jobs *[]api.Job, attempts *[]api.Attempt) {
				*attempts = append(*attempts,
					api.Attempt{JobID: 2, Number: 3, Run: 2, Outcome: api.AttemptRunning},
					api.Attempt{JobID: 2, Number: 4, Run: 2, Outcome: api.AttemptRunning})
			},
			want: "job 2 (rand_alu seed 2) has 2 live leases",
		},
	}

	for _, testCase := range cases {
		status, jobs, attempts := consistent()
		testCase.corrupt(&status, &jobs, &attempts)
		problems := ExactlyOnce(status, jobs, attempts)
		found := false
		for _, problem := range problems {
			if strings.Contains(problem, testCase.want) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: problems %v do not include %q", testCase.name, problems, testCase.want)
		}
	}
}

func TestMatchesSpec(t *testing.T) {
	spec := &api.RegressionSpec{Tests: []string{"rand_alu", "sha_multi"}, Seeds: api.SeedRange{First: 5, Count: 2}}
	jobs := []api.Job{
		{ID: 1, Test: "rand_alu", Seed: 5},
		{ID: 2, Test: "sha_multi", Seed: 5},
		{ID: 3, Test: "rand_alu", Seed: 6},
		{ID: 4, Test: "sha_multi", Seed: 6},
	}
	if problems := MatchesSpec(spec, jobs); len(problems) != 0 {
		t.Errorf("unexpected problems: %v", problems)
	}

	missing := MatchesSpec(spec, jobs[:3])
	if len(missing) != 1 || !strings.Contains(missing[0], "sha_multi seed 6 has 0 jobs") {
		t.Errorf("a missing job was reported as %v", missing)
	}

	extra := append([]api.Job{}, jobs...)
	extra = append(extra, api.Job{ID: 5, Test: "rand_mem", Seed: 5})
	unexpected := MatchesSpec(spec, extra)
	if len(unexpected) != 1 || !strings.Contains(unexpected[0], "job 5 (rand_mem seed 5) is not part") {
		t.Errorf("an extra job was reported as %v", unexpected)
	}
}
