package coordinator_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/coordinator"
	"github.com/abishekprabakar/tidepool/internal/harness"
	"github.com/abishekprabakar/tidepool/internal/verify"
	"github.com/abishekprabakar/tidepool/internal/worker"
)

// quickRunner stands in for the harness: every job takes a few milliseconds
// and passes. The tests that use it are about leases and the cache, not
// about simulation. It counts how many jobs it ran.
type quickRunner struct {
	runs atomic.Int64
}

// quickFingerprint is the model fingerprint quickRunner reports for every
// job, both when asked for facts and in its results.
var quickFingerprint = strings.Repeat("5a", 32)

const quickCycleBudget = 1000

func (r *quickRunner) Facts(test string, cycleBudget uint64) (harness.JobFacts, error) {
	return harness.JobFacts{
		Testbench:        "quick",
		ModelFingerprint: quickFingerprint,
		SimulatorVersion: "quick simulator 1.0",
		CycleBudget:      quickCycleBudget,
		TimeoutSeconds:   60,
		FaultKinds:       []string{harness.FaultScoreboardMismatch},
	}, nil
}

func (r *quickRunner) Run(ctx context.Context, request harness.RunRequest) (harness.Result, error) {
	r.runs.Add(1)
	time.Sleep(5 * time.Millisecond)
	log := fmt.Sprintf("test=%s seed=%d\nTB_RESULT status=pass\n", request.Test, request.Seed)
	if err := os.WriteFile(request.LogPath, []byte(log), 0o644); err != nil {
		return harness.Result{}, err
	}
	return harness.Result{
		Test:             request.Test,
		Seed:             request.Seed,
		Status:           harness.StatusPass,
		Cycles:           quickCycleBudget + request.Seed,
		CycleBudget:      quickCycleBudget,
		WallSeconds:      0.005,
		OutputHash:       fmt.Sprintf("output-%s-%d", request.Test, request.Seed),
		ModelFingerprint: quickFingerprint,
	}, nil
}

// The coordinator, its database and three workers run for real here, with
// real time and HTTP; only the simulations are faked. A fourth worker takes
// jobs and then dies: it never sends a heartbeat or a result. Every job must
// still end up with exactly one result.
func TestEveryJobFinishesExactlyOnceWhenAWorkerDies(t *testing.T) {
	config := coordinator.Config{
		LeaseDuration: time.Second,
		ReapInterval:  50 * time.Millisecond,
		MaxAttempts:   3,
	}
	ts := newTestServer(t, config)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ts.server.RunLeaseReaper(ctx)

	spec := &api.RegressionSpec{
		Name:     "worker death",
		Priority: api.PriorityNightly,
		Tests:    []string{"rand_alu", "rand_mem", "sha_single", "sha_multi"},
		Seeds:    api.SeedRange{First: 1, Count: 15},
	}
	const jobCount = 60
	regressionID := mustSubmit(t, ts, spec)

	// The doomed worker takes three jobs and is never heard from again.
	const doomedJobs = 3
	doomedLeases := make(map[int64]*api.Lease)
	for i := 0; i < doomedJobs; i++ {
		lease := mustClaim(t, ts, "doomed")
		doomedLeases[lease.JobID] = lease
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	workersDone := make(chan struct{})
	const healthyWorkers = 3
	for i := 0; i < healthyWorkers; i++ {
		workerConfig := worker.DefaultConfig(fmt.Sprintf("healthy-%d", i), t.TempDir())
		workerConfig.PollInterval = 20 * time.Millisecond
		healthy, err := worker.New(workerConfig, ts.client, &quickRunner{}, logger)
		if err != nil {
			t.Fatalf("worker.New: %v", err)
		}
		go func() {
			healthy.Run(ctx)
			workersDone <- struct{}{}
		}()
	}

	// Wait for the regression to finish. The doomed worker's jobs only
	// become available after their leases expire, about a second in.
	deadline := time.Now().Add(30 * time.Second)
	for {
		status := mustStatus(t, ts, regressionID)
		if status.Finished {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("regression not finished after 30s: %+v", status)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// A dead worker that comes back to life must not be able to add a
	// second result.
	for jobID, lease := range doomedLeases {
		err := ts.client.Report(ctx, jobID, passReport(lease, "late log\n"))
		if !errors.Is(err, api.ErrLeaseLost) {
			t.Errorf("late report from the doomed worker for job %d: got %v, want ErrLeaseLost", jobID, err)
		}
	}

	status := mustStatus(t, ts, regressionID)
	if status.Done != jobCount || status.Passed != jobCount || status.Queued != 0 || status.Leased != 0 {
		t.Errorf("final status: %+v, want %d jobs done and passed", status, jobCount)
	}
	if status.ExpiredLeases != doomedJobs {
		t.Errorf("expired leases: got %d, want %d", status.ExpiredLeases, doomedJobs)
	}

	jobs, err := ts.client.Jobs(ctx, regressionID)
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	attempts, err := ts.client.Attempts(ctx, regressionID)
	if err != nil {
		t.Fatalf("Attempts: %v", err)
	}
	checkExactlyOnce(t, spec, status, jobs, attempts)

	// The doomed worker's jobs were each finished by someone else, on a
	// second attempt.
	for _, job := range jobs {
		_, wasDoomed := doomedLeases[job.ID]
		if wasDoomed && (job.Attempts != 2 || job.WorkerID == "doomed") {
			t.Errorf("job %d was taken by the doomed worker; attempts=%d, finished by %q; want 2 attempts and another worker",
				job.ID, job.Attempts, job.WorkerID)
		}
		if !wasDoomed && job.Attempts != 1 {
			t.Errorf("job %d never met the doomed worker but used %d attempts", job.ID, job.Attempts)
		}
	}

	cancel()
	for i := 0; i < healthyWorkers; i++ {
		select {
		case <-workersDone:
		case <-time.After(10 * time.Second):
			t.Fatal("a worker did not stop")
		}
	}
}

// checkExactlyOnce fails the test if a job was lost or counted twice.
func checkExactlyOnce(t *testing.T, spec *api.RegressionSpec, status api.RegressionStatus, jobs []api.Job, attempts []api.Attempt) {
	t.Helper()
	for _, problem := range verify.MatchesSpec(spec, jobs) {
		t.Error(problem)
	}
	for _, problem := range verify.ExactlyOnce(status, jobs, attempts) {
		t.Error(problem)
	}
}
