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

	heartbeats  int
	reportCalls int
	reports     []api.ResultReport // the reports that were accepted
	// reportReplied gets a value after every Report call.
	reportReplied chan struct{}
}

func newFakeCoordinator(leases ...*api.Lease) *fakeCoordinator {
	return &fakeCoordinator{leases: leases, reportReplied: make(chan struct{}, 100)}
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
}

func (f *fakeRunner) Run(ctx context.Context, request harness.RunRequest) (harness.Result, error) {
	return f.run(ctx, request)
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

func newTestWorker(t *testing.T, coordinator Coordinator, run func(context.Context, harness.RunRequest) (harness.Result, error)) *Worker {
	t.Helper()
	config := Config{
		ID:            "test-worker",
		LogDir:        t.TempDir(),
		PollInterval:  5 * time.Millisecond,
		RetryInterval: 5 * time.Millisecond,
		ReportTimeout: 5 * time.Second,
	}
	worker, err := New(config, coordinator, &fakeRunner{run: run}, quietLogger())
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
