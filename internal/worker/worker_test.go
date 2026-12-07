package worker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/client"
	"github.com/abishekprabakar/tidepool/internal/harness"
)

// fakeCoordinator hands out a fixed list of leases and records what the
// worker sends back.
type fakeCoordinator struct {
	mutex sync.Mutex

	leases       []*api.Lease // handed out in order; then the queue is empty
	heartbeatErr error        // returned by every Heartbeat
	reportErrs   []error      // returned by the first Report calls, one each

	// cacheOutcome is the answer to every cache lookup; cacheErr, if set,
	// is returned instead.
	cacheOutcome string
	cacheErr     error

	heartbeats  int
	reportCalls int
	reports     []api.ResultReport // the reports that were accepted
	// reportReplied gets a value after every Report call.
	reportReplied chan struct{}
	// lookups are the environments the worker sent with its cache lookups.
	lookups []api.CacheEnvironment
	// lookupReplied gets a value after every CacheLookup call.
	lookupReplied chan struct{}
}

func newFakeCoordinator(leases ...*api.Lease) *fakeCoordinator {
	return &fakeCoordinator{
		leases:        leases,
		cacheOutcome:  api.CacheMiss,
		reportReplied: make(chan struct{}, 100),
		lookupReplied: make(chan struct{}, 100),
	}
}

func (f *fakeCoordinator) CacheLookup(ctx context.Context, jobID int64, leaseToken string, environment api.CacheEnvironment) (api.CacheLookupResponse, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	defer func() { f.lookupReplied <- struct{}{} }()

	f.lookups = append(f.lookups, environment)
	if f.cacheErr != nil {
		return api.CacheLookupResponse{}, f.cacheErr
	}
	return api.CacheLookupResponse{Outcome: f.cacheOutcome, CacheKey: "key"}, nil
}

func (f *fakeCoordinator) lookupsSoFar() []api.CacheEnvironment {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return append([]api.CacheEnvironment(nil), f.lookups...)
}

func (f *fakeCoordinator) Claim(ctx context.Context, workerID string) (*api.Lease, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	if len(f.leases) == 0 {
		return nil, nil
	}
	lease := f.leases[0]
	f.leases = f.leases[1:]
	return lease, nil
}

func (f *fakeCoordinator) Heartbeat(ctx context.Context, jobID int64, leaseToken string) error {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.heartbeats++
	return f.heartbeatErr
}

func (f *fakeCoordinator) Report(ctx context.Context, jobID int64, report api.ResultReport) error {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	defer func() { f.reportReplied <- struct{}{} }()

	f.reportCalls++
	if len(f.reportErrs) > 0 {
		err := f.reportErrs[0]
		f.reportErrs = f.reportErrs[1:]
		if err != nil {
			return err
		}
	}
	f.reports = append(f.reports, report)
	return nil
}

func (f *fakeCoordinator) snapshot() (heartbeats int, reportCalls int, reports []api.ResultReport) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return f.heartbeats, f.reportCalls, append([]api.ResultReport(nil), f.reports...)
}

// fakeRunner stands in for the harness. run decides what a job does.
type fakeRunner struct {
	run func(ctx context.Context, request harness.RunRequest) (harness.Result, error)
	// factsErr, if set, is what Facts returns.
	factsErr error

	mutex sync.Mutex
	runs  int
}

func (f *fakeRunner) Run(ctx context.Context, request harness.RunRequest) (harness.Result, error) {
	f.mutex.Lock()
	f.runs++
	f.mutex.Unlock()
	return f.run(ctx, request)
}

func (f *fakeRunner) runCount() int {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return f.runs
}

// testFacts is what the fake harness says about every job.
func testFacts(cycleBudget uint64) harness.JobFacts {
	facts := harness.JobFacts{
		Testbench:        "soc",
		ModelFingerprint: strings.Repeat("ab", 32),
		SimulatorVersion: "Verilator 5.052",
		CycleBudget:      12500000,
		TimeoutSeconds:   120,
		FaultKinds:       []string{harness.FaultCPUTrap},
	}
	if cycleBudget != 0 {
		facts.CycleBudget = cycleBudget
	}
	return facts
}

func (f *fakeRunner) Facts(test string, cycleBudget uint64) (harness.JobFacts, error) {
	if f.factsErr != nil {
		return harness.JobFacts{}, f.factsErr
	}
	return testFacts(cycleBudget), nil
}

// passingRun writes a short log and passes.
func passingRun(ctx context.Context, request harness.RunRequest) (harness.Result, error) {
	if err := os.WriteFile(request.LogPath, []byte("TB_RESULT status=pass\n"), 0o644); err != nil {
		return harness.Result{}, err
	}
	return harness.Result{Test: request.Test, Seed: request.Seed, Status: harness.StatusPass, WallSeconds: 0.01}, nil
}

func testLease(jobID int64) *api.Lease {
	return &api.Lease{
		JobID:            jobID,
		Test:             "rand_mix",
		Seed:             uint64(jobID),
		Token:            "token",
		Attempt:          1,
		LeaseSeconds:     30,
		HeartbeatSeconds: 10,
	}
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

const testImageDigest = "sha256:test-image"

func testConfig(t *testing.T) Config {
	t.Helper()
	return Config{
		ID:            "test-worker",
		LogDir:        t.TempDir(),
		ImageDigest:   testImageDigest,
		PollInterval:  5 * time.Millisecond,
		RetryInterval: 5 * time.Millisecond,
		ReportTimeout: 5 * time.Second,
	}
}

func newTestWorker(t *testing.T, coordinator Coordinator, run func(context.Context, harness.RunRequest) (harness.Result, error)) *Worker {
	t.Helper()
	worker, err := New(testConfig(t), coordinator, &fakeRunner{run: run}, quietLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return worker
}

// runUntil starts the worker, waits for done to be signalled (or fails after
// a timeout), then stops the worker and waits for it to return.
func runUntil(t *testing.T, worker *Worker, done <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		worker.Run(ctx)
		close(stopped)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Error("timed out waiting for the worker")
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not stop")
	}
}

func TestWorkerReportsWhatTheHarnessReturned(t *testing.T) {
	lease := testLease(7)
	lease.CycleBudget = 5000
	lease.Faults = &harness.FaultConfig{Salt: "s"}
	coordinator := newFakeCoordinator(lease)

	var seen harness.RunRequest
	worker := newTestWorker(t, coordinator, func(ctx context.Context, request harness.RunRequest) (harness.Result, error) {
		seen = request
		if err := os.WriteFile(request.LogPath, []byte("the log\n"), 0o644); err != nil {
			return harness.Result{}, err
		}
		return harness.Result{
			Status:         harness.StatusFail,
			FailureKind:    harness.FaultCPUTrap,
			FailureMessage: "%Error: trap",
			ExitCode:       1,
			Cycles:         4321,
			WallSeconds:    0.5,
			BuildSeconds:   3.5,
			BuildRetries:   1,
			Fault:          harness.FaultDecision{Class: harness.FaultClassDeterministic, Kind: harness.FaultCPUTrap, Fired: true},
		}, nil
	})
	runUntil(t, worker, coordinator.reportReplied)

	if seen.Test != "rand_mix" || seen.Seed != 7 || seen.CycleBudget != 5000 || seen.Faults == nil || seen.Faults.Salt != "s" {
		t.Errorf("the harness was asked to run %+v, which does not match the lease", seen)
	}
	_, _, reports := coordinator.snapshot()
	if len(reports) != 1 {
		t.Fatalf("%d reports, want 1", len(reports))
	}
	report := reports[0]
	if report.LeaseToken != "token" || report.Log != "the log\n" {
		t.Errorf("report: token=%q log=%q", report.LeaseToken, report.Log)
	}
	result := report.Result
	if result.Status != harness.StatusFail || result.FailureKind != harness.FaultCPUTrap || result.Cycles != 4321 ||
		result.BuildSeconds != 3.5 || !result.Fault.Fired {
		t.Errorf("result was changed on the way: %+v", result)
	}
	// A retried model build has to reach the coordinator, or it would never
	// be counted.
	if result.BuildRetries != 1 {
		t.Errorf("BuildRetries: got %d, want 1", result.BuildRetries)
	}
	// The scratch log is removed once the report is sent.
	if _, err := os.Stat(seen.LogPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("scratch log %s still exists after the report", seen.LogPath)
	}
}

func TestWorkerRunsJobsUntilTheQueueIsEmpty(t *testing.T) {
	coordinator := newFakeCoordinator(testLease(1), testLease(2), testLease(3))
	worker := newTestWorker(t, coordinator, passingRun)

	threeReports := make(chan struct{})
	go func() {
		for i := 0; i < 3; i++ {
			<-coordinator.reportReplied
		}
		close(threeReports)
	}()
	runUntil(t, worker, threeReports)

	_, _, reports := coordinator.snapshot()
	if len(reports) != 3 {
		t.Errorf("%d reports, want 3", len(reports))
	}
}

// When the coordinator says the lease is gone, another worker has the job or
// will get it. This worker must stop simulating and must not report.
func TestWorkerStopsWorkWhenLeaseIsLost(t *testing.T) {
	lease := testLease(1)
	lease.HeartbeatSeconds = 0.01
	coordinator := newFakeCoordinator(lease)
	coordinator.heartbeatErr = api.ErrLeaseLost

	cancelled := make(chan struct{})
	worker := newTestWorker(t, coordinator, func(ctx context.Context, request harness.RunRequest) (harness.Result, error) {
		select {
		case <-ctx.Done():
			close(cancelled)
			return harness.Result{}, ctx.Err()
		case <-time.After(10 * time.Second):
			return harness.Result{Status: harness.StatusPass}, nil
		}
	})
	runUntil(t, worker, cancelled)

	_, reportCalls, _ := coordinator.snapshot()
	if reportCalls != 0 {
		t.Errorf("the worker reported a result %d times after losing its lease", reportCalls)
	}
}

func TestWorkerSendsHeartbeatsWhileAJobRuns(t *testing.T) {
	lease := testLease(1)
	lease.HeartbeatSeconds = 0.01
	coordinator := newFakeCoordinator(lease)

	worker := newTestWorker(t, coordinator, func(ctx context.Context, request harness.RunRequest) (harness.Result, error) {
		// Run until a few heartbeats have gone out.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if heartbeats, _, _ := coordinator.snapshot(); heartbeats >= 3 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		return passingRun(ctx, request)
	})
	runUntil(t, worker, coordinator.reportReplied)

	heartbeats, _, reports := coordinator.snapshot()
	if heartbeats < 3 {
		t.Errorf("%d heartbeats during the job, want at least 3", heartbeats)
	}
	if len(reports) != 1 {
		t.Errorf("%d reports, want 1", len(reports))
	}
}

// A heartbeat that fails for another reason than a lost lease, for example
// while the coordinator restarts, must not stop the job.
func TestWorkerKeepsRunningWhenAHeartbeatFails(t *testing.T) {
	lease := testLease(1)
	lease.HeartbeatSeconds = 0.01
	coordinator := newFakeCoordinator(lease)
	coordinator.heartbeatErr = errors.New("connection refused")

	worker := newTestWorker(t, coordinator, func(ctx context.Context, request harness.RunRequest) (harness.Result, error) {
		time.Sleep(50 * time.Millisecond)
		if ctx.Err() != nil {
			return harness.Result{}, ctx.Err()
		}
		return passingRun(ctx, request)
	})
	runUntil(t, worker, coordinator.reportReplied)

	_, _, reports := coordinator.snapshot()
	if len(reports) != 1 || reports[0].Result.Status != harness.StatusPass {
		t.Errorf("reports: %+v, want one passing result", reports)
	}
}

func TestWorkerRetriesTheReportUntilTheCoordinatorAnswers(t *testing.T) {
	coordinator := newFakeCoordinator(testLease(1))
	coordinator.reportErrs = []error{
		errors.New("connection refused"),
		&client.StatusError{StatusCode: 503, Message: "database unreachable"},
	}
	worker := newTestWorker(t, coordinator, passingRun)

	accepted := make(chan struct{})
	go func() {
		for i := 0; i < 3; i++ {
			<-coordinator.reportReplied
		}
		close(accepted)
	}()
	runUntil(t, worker, accepted)

	_, reportCalls, reports := coordinator.snapshot()
	if reportCalls != 3 || len(reports) != 1 {
		t.Errorf("%d report calls and %d accepted reports, want 3 and 1", reportCalls, len(reports))
	}
}

func TestWorkerDoesNotRetryARejectedReport(t *testing.T) {
	rejections := []error{
		&client.StatusError{StatusCode: 409, Code: api.CodeLeaseLost, Message: "lease lost"},
		&client.StatusError{StatusCode: 400, Message: "invalid result"},
	}
	for _, rejection := range rejections {
		coordinator := newFakeCoordinator(testLease(1))
		coordinator.reportErrs = []error{rejection}
		worker := newTestWorker(t, coordinator, passingRun)
		runUntil(t, worker, coordinator.reportReplied)
		// Give a wrong retry time to happen before counting.
		time.Sleep(30 * time.Millisecond)

		_, reportCalls, reports := coordinator.snapshot()
		if reportCalls != 1 || len(reports) != 0 {
			t.Errorf("after %q: %d report calls and %d accepted, want 1 and 0", rejection, reportCalls, len(reports))
		}
	}
}

// If the harness cannot run the test at all, the job still ends: with an
// error result that says why.
func TestWorkerReportsAHarnessErrorAsAnErrorResult(t *testing.T) {
	coordinator := newFakeCoordinator(testLease(1))
	worker := newTestWorker(t, coordinator, func(ctx context.Context, request harness.RunRequest) (harness.Result, error) {
		return harness.Result{}, errors.New("start simulator /build/Vsoc_top: exec format error\nsecond line")
	})
	runUntil(t, worker, coordinator.reportReplied)

	_, _, reports := coordinator.snapshot()
	if len(reports) != 1 {
		t.Fatalf("%d reports, want 1", len(reports))
	}
	result := reports[0].Result
	if result.Status != harness.StatusError || result.FailureKind != api.FailureHarnessError {
		t.Errorf("status=%q kind=%q, want error and harness_error", result.Status, result.FailureKind)
	}
	if !strings.Contains(result.FailureMessage, "exec format error") || strings.Contains(result.FailureMessage, "\n") {
		t.Errorf("failure message should be the first line of the error: %q", result.FailureMessage)
	}
	if err := result.Validate(); err != nil {
		t.Errorf("the coordinator would reject this result: %v", err)
	}
	if !strings.Contains(reports[0].Log, "second line") {
		t.Errorf("log does not contain the full error:\n%s", reports[0].Log)
	}
}

// A shutdown request must let the running job finish and be reported.
func TestWorkerFinishesTheCurrentJobOnShutdown(t *testing.T) {
	coordinator := newFakeCoordinator(testLease(1), testLease(2))
	started := make(chan struct{})
	release := make(chan struct{})
	worker := newTestWorker(t, coordinator, func(ctx context.Context, request harness.RunRequest) (harness.Result, error) {
		close(started)
		<-release
		return passingRun(ctx, request)
	})

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		worker.Run(ctx)
		close(stopped)
	}()

	<-started
	cancel() // shutdown requested while job 1 is running
	select {
	case <-stopped:
		t.Fatal("the worker returned while its job was still running")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not stop after its job finished")
	}

	_, _, reports := coordinator.snapshot()
	if len(reports) != 1 {
		t.Errorf("%d reports, want 1: the running job reported, the second job not started", len(reports))
	}
}

func TestShortenLogLeavesAShortLogAlone(t *testing.T) {
	log := []byte("short log\n")
	if got := shortenLog(log, 1000); !bytes.Equal(got, log) {
		t.Errorf("a log within the limit was changed: %q", got)
	}
}

func TestShortenLogKeepsBeginningAndEnd(t *testing.T) {
	head := "[harness] test=rand_mix seed=1\n"
	tail := "TB_RESULT status=fail reason=cpu_trap\n"
	log := []byte(head + strings.Repeat("filler line\n", 5000) + tail)
	const limit = 2000

	got := shortenLog(log, limit)
	if len(got) > limit {
		t.Errorf("shortened log is %d bytes, over the limit of %d", len(got), limit)
	}
	if !bytes.HasPrefix(got, []byte(head)) {
		t.Error("the beginning of the log was lost")
	}
	if !bytes.HasSuffix(got, []byte(tail)) {
		t.Error("the end of the log was lost")
	}
	if !bytes.Contains(got, []byte("[worker] log shortened")) {
		t.Error("nothing says the log was shortened")
	}
}

// ------------------------------------------------------------ result cache

// A cache hit means the coordinator has finished the job. The worker must
// not simulate and must not report.
func TestWorkerDoesNotRunAJobTheCacheAnswered(t *testing.T) {
	coordinator := newFakeCoordinator(testLease(1))
	coordinator.cacheOutcome = api.CacheHit
	runner := &fakeRunner{run: passingRun}
	worker, err := New(testConfig(t), coordinator, runner, quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	runUntil(t, worker, coordinator.lookupReplied)
	time.Sleep(30 * time.Millisecond) // give a wrong run or report time to happen

	if runner.runCount() != 0 {
		t.Errorf("the job was run %d times after a cache hit", runner.runCount())
	}
	if _, reportCalls, _ := coordinator.snapshot(); reportCalls != 0 {
		t.Errorf("the worker reported %d results after a cache hit", reportCalls)
	}
}

// On a miss, and when a hit is chosen for an audit, the job runs and its
// result is reported. The worker sends the facts of its checkout together
// with its image digest and platform.
func TestWorkerRunsTheJobOnAMissOrAnAudit(t *testing.T) {
	for _, outcome := range []string{api.CacheMiss, api.CacheAudit, api.CacheBypass} {
		lease := testLease(1)
		lease.CycleBudget = 5000
		coordinator := newFakeCoordinator(lease)
		coordinator.cacheOutcome = outcome
		runner := &fakeRunner{run: passingRun}
		worker, err := New(testConfig(t), coordinator, runner, quietLogger())
		if err != nil {
			t.Fatal(err)
		}
		runUntil(t, worker, coordinator.reportReplied)

		if runner.runCount() != 1 {
			t.Errorf("cache said %q: the job was run %d times, want 1", outcome, runner.runCount())
		}
		if _, _, reports := coordinator.snapshot(); len(reports) != 1 {
			t.Errorf("cache said %q: %d reports, want 1", outcome, len(reports))
		}
		lookups := coordinator.lookupsSoFar()
		if len(lookups) != 1 {
			t.Fatalf("cache said %q: %d lookups, want 1", outcome, len(lookups))
		}
		environment := lookups[0]
		facts := testFacts(5000)
		if environment.ModelFingerprint != facts.ModelFingerprint || environment.SimulatorVersion != facts.SimulatorVersion ||
			environment.CycleBudget != 5000 || environment.TimeoutSeconds != facts.TimeoutSeconds ||
			len(environment.FaultKinds) != 1 {
			t.Errorf("the lookup did not carry the job's facts: %+v", environment)
		}
		if environment.ImageDigest != testImageDigest {
			t.Errorf("image digest in the lookup: %q", environment.ImageDigest)
		}
		if !strings.Contains(environment.Platform, "/") {
			t.Errorf("platform in the lookup: %q, want something like linux/arm64", environment.Platform)
		}
	}
}

// A worker that cannot name its image cannot say what produced a result, so
// it must leave the cache alone: no lookup, and the job runs.
func TestWorkerWithoutAnImageDigestDoesNotUseTheCache(t *testing.T) {
	coordinator := newFakeCoordinator(testLease(1))
	coordinator.cacheOutcome = api.CacheHit // would be a hit if it asked
	config := testConfig(t)
	config.ImageDigest = ""
	runner := &fakeRunner{run: passingRun}
	worker, err := New(config, coordinator, runner, quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	runUntil(t, worker, coordinator.reportReplied)

	if len(coordinator.lookupsSoFar()) != 0 {
		t.Error("the worker asked the cache although it has no image digest")
	}
	if runner.runCount() != 1 {
		t.Errorf("the job was run %d times, want 1", runner.runCount())
	}
}

// --no-cache: the lease says so, and the worker runs the job without asking.
func TestWorkerDoesNotAskTheCacheForANoCacheJob(t *testing.T) {
	lease := testLease(1)
	lease.NoCache = true
	coordinator := newFakeCoordinator(lease)
	coordinator.cacheOutcome = api.CacheHit
	runner := &fakeRunner{run: passingRun}
	worker, err := New(testConfig(t), coordinator, runner, quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	runUntil(t, worker, coordinator.reportReplied)

	if len(coordinator.lookupsSoFar()) != 0 {
		t.Error("the worker asked the cache for a job of a no-cache regression")
	}
	if runner.runCount() != 1 {
		t.Errorf("the job was run %d times, want 1", runner.runCount())
	}
}

// If the cache cannot be asked, the job still gets done: it is run.
func TestWorkerRunsTheJobWhenTheCacheCannotBeAsked(t *testing.T) {
	problems := map[string]func(coordinator *fakeCoordinator, runner *fakeRunner){
		"the lookup request fails": func(coordinator *fakeCoordinator, runner *fakeRunner) {
			coordinator.cacheErr = errors.New("connection refused")
		},
		"the coordinator rejects the lookup": func(coordinator *fakeCoordinator, runner *fakeRunner) {
			coordinator.cacheErr = &client.StatusError{StatusCode: 400, Code: api.CodeInvalidRequest, Message: "image digest is empty"}
		},
		"the job's facts cannot be computed": func(coordinator *fakeCoordinator, runner *fakeRunner) {
			runner.factsErr = errors.New("open rtl/missing.v: no such file or directory")
		},
	}
	for name, cause := range problems {
		coordinator := newFakeCoordinator(testLease(1))
		runner := &fakeRunner{run: passingRun}
		cause(coordinator, runner)
		worker, err := New(testConfig(t), coordinator, runner, quietLogger())
		if err != nil {
			t.Fatal(err)
		}
		runUntil(t, worker, coordinator.reportReplied)

		if runner.runCount() != 1 {
			t.Errorf("%s: the job was run %d times, want 1", name, runner.runCount())
		}
		if _, _, reports := coordinator.snapshot(); len(reports) != 1 {
			t.Errorf("%s: %d reports, want 1", name, len(reports))
		}
	}
}

// If the lease is already gone at the lookup, the job belongs to someone
// else: no run, no report.
func TestWorkerDropsAJobWhoseLeaseIsLostAtTheLookup(t *testing.T) {
	coordinator := newFakeCoordinator(testLease(1))
	coordinator.cacheErr = api.ErrLeaseLost
	runner := &fakeRunner{run: passingRun}
	worker, err := New(testConfig(t), coordinator, runner, quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	runUntil(t, worker, coordinator.lookupReplied)
	time.Sleep(30 * time.Millisecond)

	if runner.runCount() != 0 {
		t.Errorf("the job was run %d times after its lease was lost", runner.runCount())
	}
	if _, reportCalls, _ := coordinator.snapshot(); reportCalls != 0 {
		t.Errorf("the worker reported %d results after its lease was lost", reportCalls)
	}
}
