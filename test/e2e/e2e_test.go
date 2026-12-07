// Package e2e holds the end-to-end test: it starts the real stack with
// docker compose, kills a worker container in the middle of a regression and
// checks that every job still finishes exactly once.
//
// The test only runs when TIDEPOOL_E2E is set, because it builds images and
// starts containers. "make e2e" sets it. It uses its own compose project
// name and a free host port, so it does not disturb a stack that is already
// running.
package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/client"
	"github.com/abishekprabakar/tidepool/internal/harness"
	"github.com/abishekprabakar/tidepool/internal/verify"
)

const (
	composeProject = "tidepool-e2e"
	workerCount    = 4
	// A short lease keeps the test quick: the killed worker's job is
	// available again after this long.
	leaseDuration = "4s"

	startupTimeout    = 15 * time.Minute // includes building the images the first time
	regressionTimeout = 5 * time.Minute
)

// stack runs docker compose commands for the test's own project.
type stack struct {
	t        *testing.T
	repoRoot string
}

func (s *stack) command(ctx context.Context, args ...string) *exec.Cmd {
	full := append([]string{"compose", "-p", composeProject, "-f", filepath.Join(s.repoRoot, "compose.yaml")}, args...)
	command := exec.CommandContext(ctx, "docker", full...)
	command.Dir = s.repoRoot
	command.Env = append(os.Environ(),
		"TIDEPOOL_PORT=0", // let Docker pick a free host port
		"TIDEPOOL_LEASE="+leaseDuration,
		fmt.Sprintf("TIDEPOOL_WORKERS=%d", workerCount),
	)
	return command
}

// run executes a compose command and returns its output, failing the test on
// error.
func (s *stack) run(ctx context.Context, args ...string) string {
	s.t.Helper()
	output, err := s.command(ctx, args...).CombinedOutput()
	if err != nil {
		s.t.Fatalf("docker compose %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	return string(output)
}

// docker runs a plain docker command and returns its trimmed output.
func docker(t *testing.T, args ...string) string {
	t.Helper()
	output, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	return strings.TrimSpace(string(output))
}

func TestKilledWorkerLosesNoJobAndNoJobRunsTwice(t *testing.T) {
	if os.Getenv("TIDEPOOL_E2E") == "" {
		t.Skip("set TIDEPOOL_E2E=1 (or run \"make e2e\") to run the test that starts the Docker stack")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatal("docker is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	s := &stack{t: t, repoRoot: repoRoot}

	// Start from nothing, and leave nothing behind.
	startContext, cancelStart := context.WithTimeout(context.Background(), startupTimeout)
	defer cancelStart()
	s.run(startContext, "down", "--volumes", "--remove-orphans")
	t.Cleanup(func() {
		if t.Failed() {
			logs, _ := s.command(context.Background(), "logs", "--tail", "100", "coordinator", "worker").CombinedOutput()
			t.Logf("container logs:\n%s", logs)
		}
		output, err := s.command(context.Background(), "down", "--volumes", "--remove-orphans").CombinedOutput()
		if err != nil {
			t.Errorf("tear down the stack: %v\n%s", err, output)
		}
	})
	s.run(startContext, "up", "--detach", "--build", "--wait")

	address := strings.TrimSpace(s.run(startContext, "port", "coordinator", "8080"))
	coordinator := client.New("http://" + address)
	ctx, cancel := context.WithTimeout(context.Background(), regressionTimeout)
	defer cancel()
	if err := coordinator.Ping(ctx); err != nil {
		t.Fatalf("coordinator at %s: %v", address, err)
	}

	// 100 jobs of about one second each: long enough that a kill lands in
	// the middle of a simulation.
	spec := &api.RegressionSpec{
		Name:     "e2e worker kill",
		Priority: api.PriorityNightly,
		Tests:    []string{"rand_alu", "rand_mem", "rand_branch", "rand_mix", "sha_multi"},
		Seeds:    api.SeedRange{First: 1, Count: 20},
	}
	submitted, err := coordinator.Submit(ctx, spec)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	regressionID := submitted.RegressionID
	if submitted.Jobs != 100 {
		t.Fatalf("submitted %d jobs, want 100", submitted.Jobs)
	}

	// Let the regression get well under way, so the kill happens
	// mid-regression: the models are built and every worker has finished
	// several jobs and is busy with another.
	waitForStatus(t, ctx, coordinator, regressionID, "30 jobs done", func(status api.RegressionStatus) bool {
		return status.Done >= 30
	})
	victimWorker, victimJob := killWorkerHoldingAJob(t, ctx, coordinator, regressionID)
	t.Logf("killed worker %s while it was running job %d", victimWorker, victimJob)

	status := waitForStatus(t, ctx, coordinator, regressionID, "regression finished", func(status api.RegressionStatus) bool {
		return status.Finished
	})

	// Every job finished, and passed: there is no fault injection here.
	if status.Done != 100 || status.Passed != 100 || status.Failed != 0 || status.Errors != 0 {
		t.Errorf("final status: %+v, want 100 jobs done and passed", status)
	}
	if status.ExpiredLeases < 1 {
		t.Errorf("no lease expired, although a worker was killed while holding one")
	}

	jobs, err := coordinator.Jobs(ctx, regressionID)
	if err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	attempts, err := coordinator.Attempts(ctx, regressionID)
	if err != nil {
		t.Fatalf("list attempts: %v", err)
	}
	for _, problem := range verify.MatchesSpec(spec, jobs) {
		t.Error(problem)
	}
	for _, problem := range verify.ExactlyOnce(status, jobs, attempts) {
		t.Error(problem)
	}

	// The job the victim was running: its first lease expired, and a
	// different worker produced its one result.
	detail, err := coordinator.Job(ctx, victimJob)
	if err != nil {
		t.Fatalf("read job %d: %v", victimJob, err)
	}
	if len(detail.Attempts) < 2 {
		t.Fatalf("job %d has %d attempts, want the expired one and a later one", victimJob, len(detail.Attempts))
	}
	first := detail.Attempts[0]
	last := detail.Attempts[len(detail.Attempts)-1]
	if first.WorkerID != victimWorker || first.Outcome != api.AttemptExpired {
		t.Errorf("job %d, first attempt: worker=%s outcome=%s; want the killed worker %s and expired",
			victimJob, first.WorkerID, first.Outcome, victimWorker)
	}
	if last.Outcome != api.AttemptCompleted || last.WorkerID == victimWorker {
		t.Errorf("job %d, last attempt: worker=%s outcome=%s; want completed by another worker",
			victimJob, last.WorkerID, last.Outcome)
	}
	if detail.Job.Status != harness.StatusPass {
		t.Errorf("job %d ended as %q, want pass", victimJob, detail.Job.Status)
	}

	// The work was shared: the victim finished some jobs before it died, and
	// every surviving worker finished some.
	resultsByWorker := make(map[string]int)
	for _, attempt := range attempts {
		if attempt.Outcome == api.AttemptCompleted {
			resultsByWorker[attempt.WorkerID]++
		}
	}
	if len(resultsByWorker) != workerCount {
		t.Errorf("results came from %d workers, want %d: %v", len(resultsByWorker), workerCount, resultsByWorker)
	}
	t.Logf("results per worker: %v; expired leases: %d; %.1fs from submission to the last result",
		resultsByWorker, status.ExpiredLeases, status.ElapsedSeconds)
}

// waitForStatus polls the regression until done returns true.
func waitForStatus(t *testing.T, ctx context.Context, coordinator *client.Client, regressionID int64,
	what string, done func(api.RegressionStatus) bool) api.RegressionStatus {
	t.Helper()
	for {
		status, err := coordinator.RegressionStatus(ctx, regressionID)
		if err != nil {
			t.Fatalf("waiting for %s: %v", what, err)
		}
		if done(status) {
			return status
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s; last status: %+v", what, status)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// killWorkerHoldingAJob kills a worker container that is in the middle of a
// job, and returns the worker's id and the job's id.
//
// A worker's id is its container's host name, which Docker sets to the
// container id, so the id from a lease can be passed straight to docker.
//
// To be sure the worker really holds a job at the moment it dies, it is
// frozen first (docker pause). A frozen worker cannot finish or report
// anything, so the lease can be checked at leisure and the worker is killed
// only if it still holds one. Otherwise it is unfrozen and another worker is
// tried.
func killWorkerHoldingAJob(t *testing.T, ctx context.Context, coordinator *client.Client, regressionID int64) (string, int64) {
	t.Helper()
	for try := 0; try < 50; try++ {
		jobs, err := coordinator.Jobs(ctx, regressionID)
		if err != nil {
			t.Fatalf("list jobs: %v", err)
		}
		var candidate *api.Job
		for index := range jobs {
			if jobs[index].State == api.JobLeased {
				candidate = &jobs[index]
				break
			}
		}
		if candidate == nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}

		docker(t, "pause", candidate.WorkerID)
		// A result the worker sent just before it froze may still be on its
		// way through the coordinator.
		time.Sleep(300 * time.Millisecond)

		detail, err := coordinator.Job(ctx, candidate.ID)
		if err != nil {
			t.Fatalf("read job %d: %v", candidate.ID, err)
		}
		stillHolds := detail.Job.State == api.JobLeased && detail.Job.WorkerID == candidate.WorkerID
		if !stillHolds {
			docker(t, "unpause", candidate.WorkerID)
			continue
		}

		docker(t, "kill", candidate.WorkerID)
		if running := docker(t, "inspect", "--format", "{{.State.Running}}", candidate.WorkerID); running != "false" {
			t.Fatalf("worker %s is still running after docker kill", candidate.WorkerID)
		}
		return candidate.WorkerID, candidate.ID
	}
	t.Fatal("could not catch a worker in the middle of a job")
	return "", 0
}
