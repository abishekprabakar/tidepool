// Package e2e holds the end-to-end tests. They start the real stack with
// docker compose: Postgres, the coordinator and four worker containers.
//
// One test kills a worker container in the middle of a regression and checks
// that every job still finishes exactly once. One kills the coordinator
// instead, starts it again and checks the same. One runs a regression twice
// and checks that the second run is served from the result cache.
//
// The tests only run when TIDEPOOL_E2E is set, because they build images and
// start containers. "make e2e" sets it. They use their own compose project
// name and a free host port, so they do not disturb a stack that is already
// running.
package e2e

import (
	"context"
	"fmt"
	"io"
	"net/http"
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
	workerImage    = "tidepool-worker:dev"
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
	// imageDigest is the id of the worker image, handed to the workers the
	// way "make up" does it. Empty until the image is built.
	imageDigest string
	// baseURL is where the coordinator of the stack listens, once it is up.
	baseURL string
}

func (s *stack) command(ctx context.Context, args ...string) *exec.Cmd {
	full := append([]string{"compose", "-p", composeProject, "-f", filepath.Join(s.repoRoot, "compose.yaml")}, args...)
	command := exec.CommandContext(ctx, "docker", full...)
	command.Dir = s.repoRoot
	command.Env = append(os.Environ(),
		"TIDEPOOL_PORT=0", // let Docker pick a free host port
		"TIDEPOOL_LEASE="+leaseDuration,
		fmt.Sprintf("TIDEPOOL_WORKERS=%d", workerCount),
		"TIDEPOOL_WORKER_IMAGE_DIGEST="+s.imageDigest,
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

// startStack builds the images and starts a fresh stack. The stack and its
// data are removed when the test ends; if the test failed, the container
// logs are printed first.
func startStack(t *testing.T) (*stack, *client.Client) {
	t.Helper()
	if os.Getenv("TIDEPOOL_E2E") == "" {
		t.Skip("set TIDEPOOL_E2E=1 (or run \"make e2e\") to run the tests that start the Docker stack")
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

	// Build first, then read the worker image's id and pass it to the
	// workers, exactly as "make up" does.
	s.run(startContext, "build", "worker", "coordinator")
	s.imageDigest = docker(t, "image", "inspect", "--format", "{{.Id}}", workerImage)
	s.run(startContext, "up", "--detach", "--wait")

	return s, s.connect(startContext)
}

// connect finds out where the stack's coordinator listens and returns a
// client for it. Docker picks the host port, and picks a new one whenever
// the coordinator's container is started.
func (s *stack) connect(ctx context.Context) *client.Client {
	s.t.Helper()
	address := strings.TrimSpace(s.run(ctx, "port", "coordinator", "8080"))
	s.baseURL = "http://" + address
	coordinator := client.New(s.baseURL)
	if err := coordinator.Ping(ctx); err != nil {
		s.t.Fatalf("coordinator at %s: %v", address, err)
	}
	return coordinator
}

func TestKilledWorkerLosesNoJobAndNoJobRunsTwice(t *testing.T) {
	s, coordinator := startStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), regressionTimeout)
	defer cancel()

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

	// The dashboard and the metrics of the same stack show what happened:
	// the expired lease is counted, and the job's page shows the lease that
	// expired next to the run that completed.
	regressionPage := s.fetch(ctx, fmt.Sprintf("/regressions/%d", regressionID))
	wantTile := fmt.Sprintf(`<dt>Expired leases</dt> <dd class="tile-value">%d</dd>`, status.ExpiredLeases)
	for _, want := range []string{"e2e worker kill", wantTile, `<span class="legend-count">100</span>`} {
		if !strings.Contains(regressionPage, want) {
			t.Errorf("the regression's page does not contain %q", want)
		}
	}
	jobPage := s.fetch(ctx, fmt.Sprintf("/jobs/%d", victimJob))
	for _, want := range []string{"<span>expired</span>", "<span>pass</span>", "[harness] finished"} {
		if !strings.Contains(jobPage, want) {
			t.Errorf("the page of job %d does not contain %q", victimJob, want)
		}
	}
	if index := s.fetch(ctx, "/"); !strings.Contains(index, "e2e worker kill") {
		t.Errorf("the list of regressions does not name the regression")
	}
	metrics := s.fetch(ctx, "/metrics")
	for _, want := range []string{
		fmt.Sprintf("tidepool_expired_leases_total %d\n", status.ExpiredLeases),
		`tidepool_job_verdicts_total{verdict="pass"} 100`,
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("/metrics does not contain %q", want)
		}
	}
}

// The coordinator keeps nothing in memory that matters: killing it in the
// middle of a regression and starting it again loses no job and runs no job
// twice. While it is away the workers keep their jobs and try again; when it
// is back it waits one lease period before it takes any job away, so that
// every worker that is still alive gets a heartbeat through first.
func TestKilledCoordinatorLosesNoJobAndNoJobRunsTwice(t *testing.T) {
	s, coordinator := startStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), regressionTimeout)
	defer cancel()

	spec := &api.RegressionSpec{
		Name:     "e2e coordinator kill",
		Priority: api.PriorityNightly,
		Tests:    []string{"rand_alu", "rand_mem", "rand_branch", "rand_mix", "sha_multi"},
		Seeds:    api.SeedRange{First: 1, Count: 20},
	}
	submitted, err := coordinator.Submit(ctx, spec)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	regressionID := submitted.RegressionID

	before := waitForStatus(t, ctx, coordinator, regressionID, "30 jobs done", func(status api.RegressionStatus) bool {
		return status.Done >= 30
	})
	if before.Leased == 0 {
		t.Fatalf("no job is running at the moment of the kill: %+v", before)
	}
	// A job that finished before the kill, to read back afterwards.
	jobsBefore, err := coordinator.Jobs(ctx, regressionID)
	if err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	var finishedBefore int64
	for _, job := range jobsBefore {
		if job.State == api.JobDone {
			finishedBefore = job.ID
			break
		}
	}
	logBefore, err := coordinator.JobLog(ctx, finishedBefore)
	if err != nil {
		t.Fatalf("log of job %d before the kill: %v", finishedBefore, err)
	}

	// SIGKILL: the coordinator gets no chance to finish a request or to
	// write anything down.
	s.run(ctx, "kill", "coordinator")
	time.Sleep(2 * time.Second) // the workers notice, and find nobody there
	s.run(ctx, "up", "--detach", "--wait", "coordinator")
	coordinator = s.connect(ctx)

	// The regression is still there, with at least what was done before.
	after, err := coordinator.RegressionStatus(ctx, regressionID)
	if err != nil {
		t.Fatalf("the regression is gone after the restart: %v", err)
	}
	if after.Done < before.Done {
		t.Errorf("%d jobs were done before the kill and %d after the restart", before.Done, after.Done)
	}
	logAfter, err := coordinator.JobLog(ctx, finishedBefore)
	if err != nil {
		t.Fatalf("log of job %d after the restart: %v", finishedBefore, err)
	}
	if logAfter != logBefore {
		t.Errorf("the log of job %d changed across the restart", finishedBefore)
	}

	status := waitForStatus(t, ctx, coordinator, regressionID, "regression finished", func(status api.RegressionStatus) bool {
		return status.Finished
	})
	if status.Done != 100 || status.Passed != 100 || status.Failed != 0 || status.Errors != 0 {
		t.Errorf("final status: %+v, want 100 jobs done and passed", status)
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

	// Every worker went on working after the restart. The status read right
	// after it says what time it was then by the coordinator's clock: an
	// unfinished regression's elapsed time runs from its submission to now.
	restartedAt := after.SubmittedAt.Add(time.Duration(after.ElapsedSeconds * float64(time.Second)))
	finishedAfterRestart := make(map[string]int)
	for _, job := range jobs {
		if job.FinishedAt != nil && job.FinishedAt.After(restartedAt) {
			finishedAfterRestart[job.WorkerID]++
		}
	}
	if len(finishedAfterRestart) != workerCount {
		t.Errorf("after the restart, results came from %d workers, want %d: %v",
			len(finishedAfterRestart), workerCount, finishedAfterRestart)
	}
	t.Logf("%d jobs done at the kill, %d when the coordinator was back; expired leases: %d; results per worker after the restart: %v",
		before.Done, after.Done, status.ExpiredLeases, finishedAfterRestart)
}

// fetch returns the body of a page of the stack's coordinator, with runs of
// white space collapsed so that markup can be looked for without regard to
// how it is indented. The page must be served with status 200.
func (s *stack) fetch(ctx context.Context, path string) string {
	s.t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+path, nil)
	if err != nil {
		s.t.Fatalf("GET %s: %v", path, err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		s.t.Fatalf("GET %s: %v", path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		s.t.Fatalf("GET %s: %v", path, err)
	}
	if response.StatusCode != http.StatusOK {
		s.t.Fatalf("GET %s: status %d\n%s", path, response.StatusCode, body)
	}
	if strings.HasPrefix(response.Header.Get("Content-Type"), "text/html") {
		return strings.Join(strings.Fields(string(body)), " ")
	}
	return string(body)
}

// The result cache with real containers: the second run of a regression is
// served from the cache, the key carries the digest of the image the workers
// actually run, --no-cache runs everything again, and an audit of every hit
// reproduces every stored result.
func TestSecondRunIsServedFromTheCache(t *testing.T) {
	s, coordinator := startStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), regressionTimeout)
	defer cancel()

	spec := api.RegressionSpec{
		Name:     "e2e cache, cold",
		Priority: api.PriorityNightly,
		Tests: []string{
			"rand_alu", "rand_mem", "rand_branch", "rand_mix",
			"sha_single", "sha_multi", "sha_boundary", "sha_bswap",
		},
		Seeds:       api.SeedRange{First: 1, Count: 3},
		CycleBudget: 2000000, // about a sixth of a second per job
	}
	const jobCount = 24

	coldID, cold := runRegression(t, ctx, coordinator, spec)
	if cold.Passed != jobCount || cold.CacheMisses != jobCount || cold.CacheStored != jobCount || cold.CacheHits != 0 {
		t.Fatalf("cold run: %+v, want %d misses, all passed and stored", cold, jobCount)
	}

	warmSpec := spec
	warmSpec.Name = "e2e cache, warm"
	warmID, warm := runRegression(t, ctx, coordinator, warmSpec)
	if warm.Passed != jobCount || warm.CacheHits != jobCount || warm.CacheMisses != 0 {
		t.Fatalf("warm run: %+v, want %d hits", warm, jobCount)
	}
	t.Logf("cold run %.1fs, warm run %.1fs from submission to the last result", cold.ElapsedSeconds, warm.ElapsedSeconds)

	// Every job of the warm run has the stored log of the same job of the
	// cold run, and its key was computed from the image the workers run.
	coldLogs := logsByTestAndSeed(t, ctx, coordinator, coldID)
	for name, log := range logsByTestAndSeed(t, ctx, coordinator, warmID) {
		if log != coldLogs[name] {
			t.Errorf("%s: the warm run's log differs from the cold run's", name)
		}
	}
	warmJobs, err := coordinator.Jobs(ctx, warmID)
	if err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	detail, err := coordinator.Job(ctx, warmJobs[0].ID)
	if err != nil {
		t.Fatalf("read job: %v", err)
	}
	inputs := detail.Attempts[0].CacheInputs
	if inputs == nil {
		t.Fatalf("job %d has no record of its cache key inputs", warmJobs[0].ID)
	}
	if inputs.ImageDigest != s.imageDigest || s.imageDigest == "" {
		t.Errorf("cache key was computed with image digest %q; the worker image is %q", inputs.ImageDigest, s.imageDigest)
	}
	if !strings.HasPrefix(inputs.Platform, "linux/") {
		t.Errorf("cache key was computed with platform %q, want linux/...", inputs.Platform)
	}
	warmAttempts, err := coordinator.Attempts(ctx, warmID)
	if err != nil {
		t.Fatalf("list attempts: %v", err)
	}
	for _, problem := range verify.ExactlyOnce(warm, warmJobs, warmAttempts) {
		t.Error(problem)
	}

	// --no-cache: everything runs again.
	bypassSpec := spec
	bypassSpec.Name = "e2e cache, bypass"
	bypassSpec.NoCache = true
	if _, bypass := runRegression(t, ctx, coordinator, bypassSpec); bypass.CacheBypassed != jobCount || bypass.CacheHits != 0 {
		t.Errorf("no-cache run: %+v, want %d bypassed", bypass, jobCount)
	}

	// An audit of every hit: every re-run reproduces its stored result.
	auditSpec := spec
	auditSpec.Name = "e2e cache, audit"
	auditSpec.CacheAuditPercent = 100
	auditID, audit := runRegression(t, ctx, coordinator, auditSpec)
	if audit.CacheAudited != jobCount || audit.AuditMatched != jobCount || audit.AuditMismatched != 0 {
		jobs, _ := coordinator.Jobs(ctx, auditID)
		for _, job := range jobs {
			if job.AuditOutcome != api.AuditMatch {
				t.Logf("job %d (%s seed %d): audit %s: %s", job.ID, job.Test, job.Seed, job.AuditOutcome, job.AuditDetail)
			}
		}
		t.Errorf("audit run: %+v, want %d audited and all matched", audit, jobCount)
	}
}

// runRegression submits a regression and waits for it to finish.
func runRegression(t *testing.T, ctx context.Context, coordinator *client.Client, spec api.RegressionSpec) (int64, api.RegressionStatus) {
	t.Helper()
	submitted, err := coordinator.Submit(ctx, &spec)
	if err != nil {
		t.Fatalf("submit %q: %v", spec.Name, err)
	}
	status := waitForStatus(t, ctx, coordinator, submitted.RegressionID, spec.Name+" finished", func(status api.RegressionStatus) bool {
		return status.Finished
	})
	return submitted.RegressionID, status
}

// logsByTestAndSeed returns the log of every job of a regression.
func logsByTestAndSeed(t *testing.T, ctx context.Context, coordinator *client.Client, regressionID int64) map[string]string {
	t.Helper()
	jobs, err := coordinator.Jobs(ctx, regressionID)
	if err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	logs := make(map[string]string)
	for _, job := range jobs {
		log, err := coordinator.JobLog(ctx, job.ID)
		if err != nil {
			t.Fatalf("log of job %d: %v", job.ID, err)
		}
		logs[fmt.Sprintf("%s seed %d", job.Test, job.Seed)] = log
	}
	return logs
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
