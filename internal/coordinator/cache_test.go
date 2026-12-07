package coordinator_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/client"
	"github.com/abishekprabakar/tidepool/internal/coordinator"
	"github.com/abishekprabakar/tidepool/internal/harness"
	"github.com/abishekprabakar/tidepool/internal/verify"
	"github.com/abishekprabakar/tidepool/internal/worker"
)

// workerEnvironment is what a worker would report with a cache lookup.
func workerEnvironment() api.CacheEnvironment {
	return api.CacheEnvironment{
		ModelFingerprint: strings.Repeat("ab", 32),
		SimulatorVersion: "Verilator 5.052 2026-09-05 rev v5.052",
		CycleBudget:      1000,
		TimeoutSeconds:   120,
		FaultKinds:       []string{harness.FaultScoreboardMismatch},
		ImageDigest:      "sha256:" + strings.Repeat("cd", 32),
		Platform:         "linux/arm64",
	}
}

// ranReport is the report of a passing run in the given environment.
func ranReport(lease *api.Lease, environment api.CacheEnvironment, log string) api.ResultReport {
	return api.ResultReport{
		LeaseToken: lease.Token,
		Result: api.JobResult{
			Status:           harness.StatusPass,
			Cycles:           1003,
			WallSeconds:      0.8,
			CycleBudget:      environment.CycleBudget,
			OutputHash:       "output-hash",
			ModelFingerprint: environment.ModelFingerprint,
		},
		Log: log,
	}
}

func singleJobSpec() *api.RegressionSpec {
	return &api.RegressionSpec{
		Name: "one job", Priority: api.PriorityNightly, Tests: []string{"rand_alu"}, Seeds: api.SeedRange{First: 1, Count: 1},
	}
}

func mustLookup(t *testing.T, ts *testServer, lease *api.Lease, environment api.CacheEnvironment) api.CacheLookupResponse {
	t.Helper()
	response, err := ts.client.CacheLookup(context.Background(), lease.JobID, lease.Token, environment)
	if err != nil {
		t.Fatalf("CacheLookup: %v", err)
	}
	return response
}

// fillCache runs the single-job regression once over HTTP, so its result is
// stored. It returns the key.
func fillCache(t *testing.T, ts *testServer, log string) string {
	t.Helper()
	mustSubmit(t, ts, singleJobSpec())
	lease := mustClaim(t, ts, "worker-a")
	response := mustLookup(t, ts, lease, workerEnvironment())
	if response.Outcome != api.CacheMiss {
		t.Fatalf("first run: cache said %q, want miss", response.Outcome)
	}
	if err := ts.client.Report(context.Background(), lease.JobID, ranReport(lease, workerEnvironment(), log)); err != nil {
		t.Fatalf("Report: %v", err)
	}
	return response.CacheKey
}

// The second time a job comes up, the worker's lookup finishes it: the job
// has the stored result and the stored log, byte for byte.
func TestCacheHitReturnsTheStoredResultAndLog(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	ctx := context.Background()
	const log = "[soc_tb] PASS\nTB_RESULT status=pass cycles=1003\n"
	key := fillCache(t, ts, log)

	regressionID := mustSubmit(t, ts, singleJobSpec())
	lease := mustClaim(t, ts, "worker-b")
	response := mustLookup(t, ts, lease, workerEnvironment())
	if response.Outcome != api.CacheHit || response.CacheKey != key {
		t.Fatalf("second run: %+v, want a hit on %s", response, key)
	}

	status := mustStatus(t, ts, regressionID)
	if !status.Finished || status.Passed != 1 || status.CacheHits != 1 || status.CacheMisses != 0 {
		t.Errorf("status after the hit: %+v", status)
	}
	storedLog, err := ts.client.JobLog(ctx, lease.JobID)
	if err != nil || storedLog != log {
		t.Errorf("log of the job that hit: %q (%v), want the stored log", storedLog, err)
	}
	detail, err := ts.client.Job(ctx, lease.JobID)
	if err != nil {
		t.Fatalf("Job: %v", err)
	}
	if detail.Job.CacheOutcome != api.CacheHit || len(detail.Attempts) != 1 {
		t.Fatalf("job detail: %+v", detail)
	}
	attempt := detail.Attempts[0]
	if attempt.Result == nil || attempt.Result.Status != harness.StatusPass || attempt.Result.Cycles != 1003 {
		t.Errorf("result of the hit: %+v", attempt.Result)
	}
	// The attempt says what its key was made of.
	if attempt.CacheKey != key || attempt.CacheInputs == nil || attempt.CacheInputs.Test != "rand_alu" ||
		attempt.CacheInputs.Seed != 1 || attempt.CacheInputs.ImageDigest != workerEnvironment().ImageDigest {
		t.Errorf("cache record of the attempt: key=%s inputs=%+v", attempt.CacheKey, attempt.CacheInputs)
	}

	// The worker has nothing to report; if it tries, nothing changes.
	jobs, err := ts.client.Jobs(ctx, regressionID)
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := ts.client.Attempts(ctx, regressionID)
	if err != nil {
		t.Fatal(err)
	}
	for _, problem := range verify.ExactlyOnce(status, jobs, attempts) {
		t.Error(problem)
	}
}

func TestCacheLookupWithAnIncompleteEnvironmentIsRejected(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	mustSubmit(t, ts, singleJobSpec())
	lease := mustClaim(t, ts, "worker-a")

	environment := workerEnvironment()
	environment.ImageDigest = ""
	_, err := ts.client.CacheLookup(context.Background(), lease.JobID, lease.Token, environment)
	if !errors.Is(err, api.ErrInvalidRequest) {
		t.Fatalf("lookup without an image digest: got %v, want ErrInvalidRequest", err)
	}
	var statusErr *client.StatusError
	if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusBadRequest || !strings.Contains(statusErr.Message, "image digest") {
		t.Errorf("reply: %v, want 400 naming the missing input", err)
	}
}

func TestCacheLookupWithAStaleLeaseIsRejected(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	ctx := context.Background()
	fillCache(t, ts, "log\n")
	mustSubmit(t, ts, singleJobSpec())
	stale := mustClaim(t, ts, "worker-a")

	ts.clock.Advance(testLeaseDuration + time.Second)
	if _, err := ts.server.ExpireLeases(ctx); err != nil {
		t.Fatal(err)
	}
	_, err := ts.client.CacheLookup(ctx, stale.JobID, stale.Token, workerEnvironment())
	if !errors.Is(err, api.ErrLeaseLost) {
		t.Errorf("lookup with an expired lease: got %v, want ErrLeaseLost", err)
	}
}

// An audit that does not reproduce the stored result shows in the status
// counts and on the job, and the stored result is withdrawn.
func TestAuditMismatchIsReportedInStatus(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	ctx := context.Background()
	key := fillCache(t, ts, "log of the first run\n")

	audited := singleJobSpec()
	audited.CacheAuditPercent = 10
	regressionID := mustSubmit(t, ts, audited)
	lease := mustClaim(t, ts, "worker-b")
	ts.server.SetRandom(func() float64 { return 0.05 }) // below 10%: this hit is audited
	if response := mustLookup(t, ts, lease, workerEnvironment()); response.Outcome != api.CacheAudit {
		t.Fatalf("cache said %q, want audit", response.Outcome)
	}

	// The re-run fails where the stored result passed.
	report := ranReport(lease, workerEnvironment(), "log of the re-run\n")
	report.Result.Status = harness.StatusFail
	report.Result.FailureKind = harness.FaultWatchdogTimeout
	report.Result.FailureMessage = "%Error: [soc_tb] watchdog"
	if err := ts.client.Report(ctx, lease.JobID, report); err != nil {
		t.Fatalf("Report: %v", err)
	}

	status := mustStatus(t, ts, regressionID)
	if status.CacheAudited != 1 || status.AuditMismatched != 1 || status.AuditMatched != 0 || status.Failed != 1 {
		t.Errorf("status: %+v, want 1 audited, 1 mismatched, the job failed", status)
	}
	if status.CacheAuditPercent != 10 {
		t.Errorf("status shows an audit setting of %v, want 10", status.CacheAuditPercent)
	}
	jobs, err := ts.client.Jobs(ctx, regressionID)
	if err != nil {
		t.Fatal(err)
	}
	if jobs[0].AuditOutcome != api.AuditMismatch || !strings.Contains(jobs[0].AuditDetail, "stored result is pass, the re-run is fail") {
		t.Errorf("job in the list: audit=%q detail=%q", jobs[0].AuditOutcome, jobs[0].AuditDetail)
	}

	entry, err := ts.client.CacheEntry(ctx, key)
	if err != nil {
		t.Fatalf("CacheEntry: %v", err)
	}
	if entry.State != api.CacheEntryQuarantined || entry.QuarantineReason == "" {
		t.Errorf("entry after the mismatch: %+v", entry)
	}

	// A hit that is not chosen (random value above the percentage) would
	// have been served; now there is nothing to serve.
	ts.server.SetRandom(func() float64 { return 0.99 })
	mustSubmit(t, ts, singleJobSpec())
	next := mustClaim(t, ts, "worker-b")
	if response := mustLookup(t, ts, next, workerEnvironment()); response.Outcome != api.CacheMiss {
		t.Errorf("after the mismatch: cache said %q, want miss", response.Outcome)
	}
}

func TestCacheEntryEndpoint(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	ctx := context.Background()
	key := fillCache(t, ts, "log\n")

	entry, err := ts.client.CacheEntry(ctx, key)
	if err != nil {
		t.Fatalf("CacheEntry: %v", err)
	}
	if entry.State != api.CacheEntryValid || entry.Status != harness.StatusPass || entry.Inputs == nil ||
		entry.Inputs.Test != "rand_alu" || entry.Inputs.CycleBudget != 1000 {
		t.Errorf("entry: %+v", entry)
	}
	if _, err := ts.client.CacheEntry(ctx, strings.Repeat("0", 64)); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("unknown key: got %v, want ErrNotFound", err)
	}
}

func TestSubmitRejectsBadCacheSettings(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	cases := map[string]func(spec *api.RegressionSpec){
		"audit percent above 100": func(s *api.RegressionSpec) { s.CacheAuditPercent = 101 },
		"negative audit percent":  func(s *api.RegressionSpec) { s.CacheAuditPercent = -1 },
		"audit with the cache bypassed": func(s *api.RegressionSpec) {
			s.NoCache = true
			s.CacheAuditPercent = 5
		},
	}
	for name, edit := range cases {
		spec := smallSpec()
		edit(spec)
		_, err := ts.client.Submit(context.Background(), spec)
		var statusErr *client.StatusError
		if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: got %v, want a 400 reply", name, err)
		}
	}
}

// A test added to the manifest can be submitted without restarting the
// coordinator, because the manifest is read for every submission.
func TestManifestIsReadForEverySubmission(t *testing.T) {
	full := loadManifest(t)
	// A manifest that lacks the sha256 testbench.
	reduced := *full
	reduced.Testbenches = nil
	for _, tb := range full.Testbenches {
		if tb.Name != "sha256" {
			reduced.Testbenches = append(reduced.Testbenches, tb)
		}
	}

	current := &reduced
	config := coordinator.DefaultConfig()
	ts := newTestServerWithManifest(t, config, func() (*harness.Manifest, error) { return current, nil })

	spec := &api.RegressionSpec{
		Name: "sha", Priority: api.PriorityNightly, Tests: []string{"sha_single"}, Seeds: api.SeedRange{First: 1, Count: 1},
	}
	if _, err := ts.client.Submit(context.Background(), spec); err == nil {
		t.Fatal("a test that the manifest does not have was accepted")
	}
	current = full // the manifest file was edited
	if _, err := ts.client.Submit(context.Background(), spec); err != nil {
		t.Errorf("after the manifest gained the test: %v", err)
	}
}

// runToCompletion submits a regression and waits until the workers have
// finished it.
func runToCompletion(t *testing.T, ts *testServer, spec *api.RegressionSpec) (int64, api.RegressionStatus) {
	t.Helper()
	regressionID := mustSubmit(t, ts, spec)
	deadline := time.Now().Add(120 * time.Second)
	for {
		status := mustStatus(t, ts, regressionID)
		if status.Finished {
			return regressionID, status
		}
		if time.Now().After(deadline) {
			t.Fatalf("regression %q not finished in time: %+v", spec.Name, status)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// startWorkers runs count workers against the test server until the test
// ends. Each gets the runner that makeRunner returns.
func startWorkers(t *testing.T, ts *testServer, count int, imageDigest string, makeRunner func() worker.Runner) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{}, count)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for i := 0; i < count; i++ {
		config := worker.DefaultConfig(fmt.Sprintf("worker-%d", i), t.TempDir())
		config.PollInterval = 10 * time.Millisecond
		config.ImageDigest = imageDigest
		jobWorker, err := worker.New(config, ts.client, makeRunner(), logger)
		if err != nil {
			cancel()
			t.Fatalf("worker.New: %v", err)
		}
		go func() {
			jobWorker.Run(ctx)
			stopped <- struct{}{}
		}()
	}
	t.Cleanup(func() {
		cancel()
		for i := 0; i < count; i++ {
			select {
			case <-stopped:
			case <-time.After(30 * time.Second):
				t.Error("a worker did not stop")
				return
			}
		}
	})
}

// Workers, coordinator and database for real, with a fake harness: the
// second time a regression runs, no worker runs anything.
func TestSecondRegressionIsServedFromTheCache(t *testing.T) {
	ts := newTestServer(t, coordinator.DefaultConfig())
	runner := &quickRunner{}
	startWorkers(t, ts, 3, "sha256:quick-image", func() worker.Runner { return runner })

	spec := &api.RegressionSpec{
		Name:     "first",
		Priority: api.PriorityNightly,
		Tests:    []string{"rand_alu", "rand_mem", "sha_single", "sha_multi"},
		Seeds:    api.SeedRange{First: 1, Count: 10},
	}
	const jobCount = 40

	_, first := runToCompletion(t, ts, spec)
	if first.CacheMisses != jobCount || first.CacheStored != jobCount || first.CacheHits != 0 || first.Passed != jobCount {
		t.Fatalf("first run: %+v, want %d misses, all stored", first, jobCount)
	}
	if runs := runner.runs.Load(); runs != jobCount {
		t.Fatalf("first run: the harness ran %d jobs, want %d", runs, jobCount)
	}

	second := *spec
	second.Name = "second"
	secondID, secondStatus := runToCompletion(t, ts, &second)
	if secondStatus.CacheHits != jobCount || secondStatus.CacheMisses != 0 || secondStatus.Passed != jobCount {
		t.Errorf("second run: %+v, want %d hits", secondStatus, jobCount)
	}
	if runs := runner.runs.Load(); runs != jobCount {
		t.Errorf("the harness ran %d more jobs during the second run, want none", runs-jobCount)
	}

	// Each job of the second run has the log of the same job of the first.
	ctx := context.Background()
	jobs, err := ts.client.Jobs(ctx, secondID)
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range jobs {
		log, err := ts.client.JobLog(ctx, job.ID)
		want := fmt.Sprintf("test=%s seed=%d\nTB_RESULT status=pass\n", job.Test, job.Seed)
		if err != nil || log != want {
			t.Errorf("job %d (%s seed %d): log %q (%v), want %q", job.ID, job.Test, job.Seed, log, err, want)
		}
	}
	attempts, err := ts.client.Attempts(ctx, secondID)
	if err != nil {
		t.Fatal(err)
	}
	checkExactlyOnce(t, &second, secondStatus, jobs, attempts)

	// --no-cache runs everything again, and stores nothing.
	third := *spec
	third.Name = "third, no cache"
	third.NoCache = true
	_, thirdStatus := runToCompletion(t, ts, &third)
	if thirdStatus.CacheBypassed != jobCount || thirdStatus.CacheHits != 0 || thirdStatus.CacheStored != 0 {
		t.Errorf("no-cache run: %+v, want %d bypassed", thirdStatus, jobCount)
	}
	if runs := runner.runs.Load(); runs != 2*jobCount {
		t.Errorf("after the no-cache run the harness has run %d jobs, want %d", runs, 2*jobCount)
	}
}
