package coordinator_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/client"
	"github.com/abishekprabakar/tidepool/internal/coordinator"
	"github.com/abishekprabakar/tidepool/internal/harness"
	"github.com/abishekprabakar/tidepool/internal/logstore"
	"github.com/abishekprabakar/tidepool/internal/store/storetest"
)

// fakeClock is the coordinator's clock in these tests. Advancing it past a
// lease's expiry takes no real time.
type fakeClock struct {
	mutex sync.Mutex
	now   time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.now
}

func (c *fakeClock) Advance(duration time.Duration) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.now = c.now.Add(duration)
}

const testLeaseDuration = 10 * time.Second

func loadManifest(t *testing.T) *harness.Manifest {
	t.Helper()
	manifest, err := harness.LoadManifest(filepath.Join("..", "..", "tb", "manifest.yaml"))
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	return manifest
}

// testServer is a coordinator on a fresh database schema, reachable over
// HTTP. Tests are skipped when no test database is configured.
type testServer struct {
	server *coordinator.Server
	client *client.Client
	clock  *fakeClock
	url    string
	// database is a direct handle, for tests that change rows behind the
	// coordinator's back.
	database *sql.DB
}

func newTestServer(t *testing.T, config coordinator.Config) *testServer {
	t.Helper()
	manifest := loadManifest(t)
	return newTestServerWithManifest(t, config, func() (*harness.Manifest, error) { return manifest, nil })
}

// newTestServerWithManifest is newTestServer with a manifest source the test
// controls.
func newTestServerWithManifest(t *testing.T, config coordinator.Config, loader coordinator.ManifestLoader) *testServer {
	t.Helper()
	jobStore, database := storetest.OpenWithDB(t)
	logs, err := logstore.Open(filepath.Join(t.TempDir(), "logs"))
	if err != nil {
		t.Fatalf("open log store: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server, err := coordinator.New(jobStore, logs, loader, config, logger)
	if err != nil {
		t.Fatalf("coordinator.New: %v", err)
	}
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)

	return &testServer{server: server, client: client.New(httpServer.URL), url: httpServer.URL, database: database}
}

// newTestServerWithFakeClock is newTestServer with a clock the test controls.
// Reruns of failing jobs are switched off: these tests drive each job by
// hand through a single run.
func newTestServerWithFakeClock(t *testing.T) *testServer {
	t.Helper()
	config := coordinator.DefaultConfig()
	config.LeaseDuration = testLeaseDuration
	config.MaxReruns = 0
	ts := newTestServer(t, config)
	ts.clock = &fakeClock{now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	ts.server.SetClock(ts.clock.Now)
	return ts
}

func smallSpec() *api.RegressionSpec {
	return &api.RegressionSpec{
		Name:     "small",
		Priority: api.PriorityNightly,
		Tests:    []string{"rand_alu", "sha_single"},
		Seeds:    api.SeedRange{First: 1, Count: 5},
	}
}

func mustSubmit(t *testing.T, ts *testServer, spec *api.RegressionSpec) int64 {
	t.Helper()
	reply, err := ts.client.Submit(context.Background(), spec)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	return reply.RegressionID
}

func mustClaim(t *testing.T, ts *testServer, workerID string) *api.Lease {
	t.Helper()
	lease, err := ts.client.Claim(context.Background(), workerID)
	if err != nil {
		t.Fatalf("Claim(%s): %v", workerID, err)
	}
	if lease == nil {
		t.Fatalf("Claim(%s): queue is empty, expected a job", workerID)
	}
	return lease
}

func mustStatus(t *testing.T, ts *testServer, regressionID int64) api.RegressionStatus {
	t.Helper()
	status, err := ts.client.RegressionStatus(context.Background(), regressionID)
	if err != nil {
		t.Fatalf("RegressionStatus: %v", err)
	}
	return status
}

func passReport(lease *api.Lease, log string) api.ResultReport {
	return api.ResultReport{
		LeaseToken: lease.Token,
		Result:     api.JobResult{Status: harness.StatusPass, Cycles: 100, WallSeconds: 0.1, ModelReused: true},
		Log:        log,
	}
}

func TestHealthCheck(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	if err := ts.client.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

func TestInfoReportsTheSettings(t *testing.T) {
	config := coordinator.DefaultConfig()
	config.NightlyDelay = 90 * time.Second
	config.MaxReruns = 1
	ts := newTestServer(t, config)

	info, err := ts.client.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	want := api.CoordinatorInfo{LeaseSeconds: 15, MaxExpiredLeases: 3, NightlyDelaySeconds: 90, MaxReruns: 1}
	if info != want {
		t.Errorf("info: %+v, want %+v", info, want)
	}
}

func TestSubmitQueuesEveryTestWithEverySeed(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	reply, err := ts.client.Submit(context.Background(), smallSpec())
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if reply.Jobs != 10 {
		t.Errorf("reply says %d jobs, want 10", reply.Jobs)
	}

	status := mustStatus(t, ts, reply.RegressionID)
	if status.Jobs != 10 || status.Queued != 10 || status.Done != 0 || status.Finished {
		t.Errorf("status after submit: %+v", status)
	}
	if status.Name != "small" || status.Priority != api.PriorityNightly {
		t.Errorf("status: name=%q priority=%q", status.Name, status.Priority)
	}
	jobs, err := ts.client.Jobs(context.Background(), reply.RegressionID)
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	if len(jobs) != 10 {
		t.Errorf("%d jobs listed, want 10", len(jobs))
	}
}

func TestSubmitRejectsInvalidRegressions(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	cases := []struct {
		name      string
		edit      func(spec *api.RegressionSpec)
		wantError string
	}{
		{"no name", func(s *api.RegressionSpec) { s.Name = "" }, "name is empty"},
		{"bad priority", func(s *api.RegressionSpec) { s.Priority = "urgent" }, "priority"},
		{"no tests", func(s *api.RegressionSpec) { s.Tests = nil }, "tests is empty"},
		{"unknown test", func(s *api.RegressionSpec) { s.Tests = []string{"rand_alu", "no_such_test"} }, "no_such_test"},
		{"test listed twice", func(s *api.RegressionSpec) { s.Tests = []string{"rand_alu", "rand_alu"} }, "listed twice"},
		{"no seeds", func(s *api.RegressionSpec) { s.Seeds.Count = 0 }, "seeds.count"},
		{"seed too large", func(s *api.RegressionSpec) { s.Seeds.First = 1 << 63 }, "seeds must not exceed"},
		{"too many jobs", func(s *api.RegressionSpec) { s.Seeds.Count = api.MaxJobsPerRegression }, "the limit is"},
		{"fault percentages over 100", func(s *api.RegressionSpec) {
			s.Faults = &harness.FaultConfig{
				Deterministic: harness.DeterministicFaults{Percent: 90, Kinds: []string{harness.FaultSimCrash}},
				Flaky:         harness.FlakyFaults{Percent: 20, FailProbability: 0.5, Kinds: []string{harness.FaultSimCrash}},
			}
		}, "more than 100"},
		{"fault kind the testbench lacks", func(s *api.RegressionSpec) {
			// sha_single's testbench has no CPU to trap.
			s.Faults = &harness.FaultConfig{
				Deterministic: harness.DeterministicFaults{Percent: 5, Kinds: []string{harness.FaultCPUTrap}},
			}
		}, "sha_single"},
	}

	for _, testCase := range cases {
		spec := smallSpec()
		testCase.edit(spec)
		_, err := ts.client.Submit(context.Background(), spec)

		var statusErr *client.StatusError
		if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: got %v, want a 400 reply", testCase.name, err)
			continue
		}
		if !strings.Contains(statusErr.Message, testCase.wantError) {
			t.Errorf("%s: message %q does not mention %q", testCase.name, statusErr.Message, testCase.wantError)
		}
	}

	// None of the rejected submissions may have left anything behind.
	if _, err := ts.client.RegressionStatus(context.Background(), 1); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("a rejected submission created a regression: %v", err)
	}
}

func TestSubmitRejectsMisspelledFields(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	body := `{"name": "x", "priority": "nightly", "tests": ["rand_alu"], "seeds": {"first": 1, "count": 2}, "cycle_budgt": 1000}`
	response, err := http.Post(ts.url+"/api/v1/regressions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer response.Body.Close()
	reply, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusBadRequest || !strings.Contains(string(reply), "cycle_budgt") {
		t.Errorf("got %d %s; want 400 naming the unknown field", response.StatusCode, reply)
	}
}

func TestClaimOnEmptyQueueReturnsNoLease(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	lease, err := ts.client.Claim(context.Background(), "worker-a")
	if err != nil || lease != nil {
		t.Fatalf("Claim on an empty queue: lease=%+v err=%v, want nil, nil", lease, err)
	}
}

func TestClaimNeedsAWorkerID(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	mustSubmit(t, ts, smallSpec())
	_, err := ts.client.Claim(context.Background(), "")
	var statusErr *client.StatusError
	if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("Claim without a worker id: got %v, want a 400 reply", err)
	}
}

// One job from lease to stored result, the way a worker drives it.
func TestLeaseHeartbeatResultAndLog(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	ctx := context.Background()
	regressionID := mustSubmit(t, ts, smallSpec())

	lease := mustClaim(t, ts, "worker-a")
	if lease.LeaseSeconds != testLeaseDuration.Seconds() {
		t.Errorf("lease_seconds: got %v, want %v", lease.LeaseSeconds, testLeaseDuration.Seconds())
	}
	if lease.HeartbeatSeconds <= 0 || lease.HeartbeatSeconds >= lease.LeaseSeconds/2 {
		t.Errorf("heartbeat_seconds %v leaves no room for a lost heartbeat in a lease of %v",
			lease.HeartbeatSeconds, lease.LeaseSeconds)
	}
	if status := mustStatus(t, ts, regressionID); status.Leased != 1 || status.Queued != 9 {
		t.Errorf("status while leased: %+v", status)
	}

	if err := ts.client.Heartbeat(ctx, lease.JobID, lease.Token); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}

	const log = "[soc_tb] PASS\nTB_RESULT status=pass cycles=100\n"
	ts.clock.Advance(2 * time.Second)
	if err := ts.client.Report(ctx, lease.JobID, passReport(lease, log)); err != nil {
		t.Fatalf("Report: %v", err)
	}

	status := mustStatus(t, ts, regressionID)
	if status.Done != 1 || status.Passed != 1 || status.Leased != 0 {
		t.Errorf("status after the result: %+v", status)
	}
	storedLog, err := ts.client.JobLog(ctx, lease.JobID)
	if err != nil {
		t.Fatalf("JobLog: %v", err)
	}
	if storedLog != log {
		t.Errorf("stored log differs from the reported one:\n got  %q\n want %q", storedLog, log)
	}

	detail, err := ts.client.Job(ctx, lease.JobID)
	if err != nil {
		t.Fatalf("Job: %v", err)
	}
	if detail.Job.State != api.JobDone || detail.Job.Status != harness.StatusPass || detail.Job.WorkerID != "worker-a" {
		t.Errorf("job: %+v", detail.Job)
	}
	if len(detail.Attempts) != 1 || detail.Attempts[0].Result == nil || detail.Attempts[0].Result.Cycles != 100 {
		t.Fatalf("attempts: %+v", detail.Attempts)
	}
	if detail.Attempts[0].LogHash != logstore.Hash([]byte(log)) {
		t.Errorf("log hash %s is not the SHA-256 of the log", detail.Attempts[0].LogHash)
	}
}

// A log holds whatever a test printed, markup included. It is served as plain
// text, and every reply tells the browser not to guess a different type.
func TestLogIsServedAsPlainTextThatMayNotBeSniffed(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	ctx := context.Background()
	mustSubmit(t, ts, smallSpec())
	lease := mustClaim(t, ts, "worker-a")
	const log = "<html><script>alert(1)</script>\nTB_RESULT status=pass cycles=100\n"
	if err := ts.client.Report(ctx, lease.JobID, passReport(lease, log)); err != nil {
		t.Fatalf("Report: %v", err)
	}

	logPath := fmt.Sprintf("/api/v1/jobs/%d/log", lease.JobID)
	paths := []string{
		logPath,
		fmt.Sprintf("/api/v1/jobs/%d", lease.JobID), // JSON
		"/healthz",
		"/api/v1/jobs/999999/log", // an error reply
		"/",                       // a page of the dashboard
	}
	for _, path := range paths {
		response, err := http.Get(ts.url + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		response.Body.Close()
		if got := response.Header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("GET %s: X-Content-Type-Options is %q, want nosniff", path, got)
		}
	}

	response, err := http.Get(ts.url + logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if got := response.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("the log's Content-Type is %q, want text/plain", got)
	}
}

// A worker whose lease expired is told so on its next heartbeat and when it
// reports, and its result is not stored. The worker that took over is the
// one whose result counts.
func TestStaleWorkerIsRejectedAfterItsLeaseExpires(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	ctx := context.Background()
	regressionID := mustSubmit(t, ts, &api.RegressionSpec{
		Name: "one job", Priority: api.PriorityPremerge, Tests: []string{"rand_alu"}, Seeds: api.SeedRange{First: 1, Count: 1},
	})

	stale := mustClaim(t, ts, "worker-a")
	ts.clock.Advance(testLeaseDuration + time.Second)
	expired, err := ts.server.ExpireLeases(ctx)
	if err != nil || expired != 1 {
		t.Fatalf("ExpireLeases: %d, %v; want 1 expired lease", expired, err)
	}
	fresh := mustClaim(t, ts, "worker-b")
	if fresh.JobID != stale.JobID || fresh.Attempt != 2 {
		t.Fatalf("worker-b got job %d attempt %d, want job %d attempt 2", fresh.JobID, fresh.Attempt, stale.JobID)
	}

	if err := ts.client.Heartbeat(ctx, stale.JobID, stale.Token); !errors.Is(err, api.ErrLeaseLost) {
		t.Errorf("stale heartbeat: got %v, want ErrLeaseLost", err)
	}
	if err := ts.client.Report(ctx, stale.JobID, passReport(stale, "stale log\n")); !errors.Is(err, api.ErrLeaseLost) {
		t.Errorf("stale report: got %v, want ErrLeaseLost", err)
	}
	if err := ts.client.Report(ctx, fresh.JobID, passReport(fresh, "fresh log\n")); err != nil {
		t.Fatalf("report from the current lease holder: %v", err)
	}

	status := mustStatus(t, ts, regressionID)
	if !status.Finished || status.Done != 1 || status.Passed != 1 || status.ExpiredLeases != 1 {
		t.Errorf("status: %+v, want one job done once, one expired lease", status)
	}
	storedLog, err := ts.client.JobLog(ctx, fresh.JobID)
	if err != nil || storedLog != "fresh log\n" {
		t.Errorf("stored log is %q (%v), want the current lease holder's", storedLog, err)
	}
	attempts, err := ts.client.Attempts(ctx, regressionID)
	if err != nil {
		t.Fatalf("Attempts: %v", err)
	}
	if len(attempts) != 2 || attempts[0].Outcome != api.AttemptExpired || attempts[1].Outcome != api.AttemptCompleted {
		t.Errorf("attempts: %+v, want expired then completed", attempts)
	}
}

func TestBuildRetriesAreCountedPerRegression(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	ctx := context.Background()
	regressionID := mustSubmit(t, ts, smallSpec())

	// The first job's worker had to retry the model build; the second
	// reused the model.
	first := mustClaim(t, ts, "worker-a")
	firstReport := passReport(first, "log 1\n")
	firstReport.Result.ModelReused = false
	firstReport.Result.BuildSeconds = 6.1
	firstReport.Result.BuildRetries = 1
	if err := ts.client.Report(ctx, first.JobID, firstReport); err != nil {
		t.Fatalf("Report: %v", err)
	}
	second := mustClaim(t, ts, "worker-a")
	if err := ts.client.Report(ctx, second.JobID, passReport(second, "log 2\n")); err != nil {
		t.Fatalf("Report: %v", err)
	}

	if status := mustStatus(t, ts, regressionID); status.BuildRetries != 1 {
		t.Errorf("regression build_retries: got %d, want 1", status.BuildRetries)
	}
	detail, err := ts.client.Job(ctx, first.JobID)
	if err != nil {
		t.Fatalf("Job: %v", err)
	}
	if len(detail.Attempts) != 1 || detail.Attempts[0].Result == nil || detail.Attempts[0].Result.BuildRetries != 1 {
		t.Errorf("the job's result record does not show the retry: %+v", detail.Attempts)
	}
}

func TestInvalidResultsAreRejected(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	ctx := context.Background()
	regressionID := mustSubmit(t, ts, smallSpec())
	lease := mustClaim(t, ts, "worker-a")

	noStatus := passReport(lease, "log\n")
	noStatus.Result.Status = "maybe"
	failWithoutKind := passReport(lease, "log\n")
	failWithoutKind.Result.Status = harness.StatusFail
	hugeLog := passReport(lease, strings.Repeat("x", api.MaxLogBytes+1))

	for name, report := range map[string]api.ResultReport{
		"unknown status": noStatus, "failure without a kind": failWithoutKind, "log over the limit": hugeLog,
	} {
		err := ts.client.Report(ctx, lease.JobID, report)
		var statusErr *client.StatusError
		if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: got %v, want a 400 reply", name, err)
		}
	}

	// The job is still leased and can still be completed properly.
	if status := mustStatus(t, ts, regressionID); status.Leased != 1 || status.Done != 0 {
		t.Errorf("a rejected result changed the job: %+v", status)
	}
	if err := ts.client.Report(ctx, lease.JobID, passReport(lease, "log\n")); err != nil {
		t.Errorf("valid report after rejected ones: %v", err)
	}
}

func TestLargestAllowedLogIsAccepted(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	ctx := context.Background()
	mustSubmit(t, ts, smallSpec())
	lease := mustClaim(t, ts, "worker-a")

	// Control characters are the worst case for JSON: six bytes each.
	log := strings.Repeat("\x01", api.MaxLogBytes)
	if err := ts.client.Report(ctx, lease.JobID, passReport(lease, log)); err != nil {
		t.Fatalf("Report with a log of the maximum size: %v", err)
	}
	stored, err := ts.client.JobLog(ctx, lease.JobID)
	if err != nil || stored != log {
		t.Errorf("stored log has %d bytes (%v), want %d", len(stored), err, len(log))
	}
}

func TestUnknownIDsAreNotFound(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	ctx := context.Background()
	regressionID := mustSubmit(t, ts, smallSpec())

	if _, err := ts.client.RegressionStatus(ctx, 999); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("status of an unknown regression: %v", err)
	}
	if _, err := ts.client.Jobs(ctx, 999); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("jobs of an unknown regression: %v", err)
	}
	if _, err := ts.client.Attempts(ctx, 999); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("attempts of an unknown regression: %v", err)
	}
	if _, err := ts.client.Job(ctx, 999); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("unknown job: %v", err)
	}
	if _, err := ts.client.JobLog(ctx, 999); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("log of an unknown job: %v", err)
	}

	// A job that exists but has not finished has no log yet.
	jobs, err := ts.client.Jobs(ctx, regressionID)
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	if _, err := ts.client.JobLog(ctx, jobs[0].ID); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("log of an unfinished job: %v", err)
	}
	// A regression that exists but has no attempts yet is not "not found".
	attempts, err := ts.client.Attempts(ctx, regressionID)
	if err != nil || len(attempts) != 0 {
		t.Errorf("attempts of a fresh regression: %+v, %v", attempts, err)
	}
}

func TestNonNumericIDIsABadRequest(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	response, err := http.Get(ts.url + "/api/v1/jobs/abc")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Errorf("got status %d, want 400", response.StatusCode)
	}
}
