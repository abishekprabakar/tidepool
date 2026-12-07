package store_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/harness"
	"github.com/abishekprabakar/tidepool/internal/store"
	"github.com/abishekprabakar/tidepool/internal/store/storetest"
)

// The lease tests pass explicit times to the store, so they can step past a
// lease's expiry without sleeping.
var startTime = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

const (
	leaseDuration = 10 * time.Second
	maxAttempts   = 3
)

// plainOptions switches off priorities and reruns. The lease and cache tests
// are about one run of each job, taken in the order the jobs were queued.
var plainOptions = store.SubmitOptions{}

func after(seconds int) time.Time {
	return startTime.Add(time.Duration(seconds) * time.Second)
}

// submit stores a regression of the given tests, each with `seeds` seeds
// starting at 1, and returns its id.
func submit(t *testing.T, s *store.Store, tests []string, seeds int) int64 {
	t.Helper()
	spec := &api.RegressionSpec{
		Name:     "test regression",
		Priority: api.PriorityNightly,
		Tests:    tests,
		Seeds:    api.SeedRange{First: 1, Count: seeds},
	}
	id, err := s.CreateRegression(context.Background(), spec, plainOptions, startTime)
	if err != nil {
		t.Fatalf("CreateRegression: %v", err)
	}
	return id
}

// claim leases the next job and fails the test if there is none.
func claim(t *testing.T, s *store.Store, workerID string, now time.Time) *api.Lease {
	t.Helper()
	lease, err := s.ClaimJob(context.Background(), workerID, now, leaseDuration)
	if err != nil {
		t.Fatalf("ClaimJob(%s): %v", workerID, err)
	}
	if lease == nil {
		t.Fatalf("ClaimJob(%s): the queue is empty, expected a job", workerID)
	}
	return lease
}

func expire(t *testing.T, s *store.Store, now time.Time) []store.ExpiredLease {
	t.Helper()
	expired, err := s.ExpireLeases(context.Background(), now, maxAttempts)
	if err != nil {
		t.Fatalf("ExpireLeases: %v", err)
	}
	return expired
}

func passResult() api.JobResult {
	return api.JobResult{Status: harness.StatusPass, Cycles: 1000, WallSeconds: 0.5, ModelReused: true}
}

func failResult() api.JobResult {
	return api.JobResult{
		Status:         harness.StatusFail,
		FailureKind:    harness.FaultCPUTrap,
		FailureMessage: "%Error: [soc_tb] CPU trapped at pc=0x00000a3c",
		ExitCode:       1,
	}
}

func getJob(t *testing.T, s *store.Store, jobID int64) api.JobDetail {
	t.Helper()
	detail, err := s.GetJob(context.Background(), jobID)
	if err != nil {
		t.Fatalf("GetJob(%d): %v", jobID, err)
	}
	return detail
}

func countOutcomes(attempts []api.Attempt) map[string]int {
	counts := make(map[string]int)
	for _, attempt := range attempts {
		counts[attempt.Outcome]++
	}
	return counts
}

func TestMigrateIsRepeatable(t *testing.T) {
	s := storetest.Open(t) // has already migrated once
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
}

func TestCreateRegressionQueuesOneJobPerTestAndSeed(t *testing.T) {
	s := storetest.Open(t)
	tests := []string{"rand_alu", "sha_single", "rand_mem"}
	id := submit(t, s, tests, 4)

	jobs, err := s.ListJobs(context.Background(), id)
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if len(jobs) != 12 {
		t.Fatalf("got %d jobs, want 12 (3 tests x 4 seeds)", len(jobs))
	}

	seen := make(map[string]bool)
	for index, job := range jobs {
		if job.State != api.JobQueued || job.Attempts != 0 || job.Status != "" {
			t.Errorf("job %d: state=%q attempts=%d status=%q, want a fresh queued job", job.ID, job.State, job.Attempts, job.Status)
		}
		// Queue order is seed by seed, with the tests in the listed order.
		wantSeed := uint64(index/len(tests) + 1)
		wantTest := tests[index%len(tests)]
		if job.Seed != wantSeed || job.Test != wantTest {
			t.Errorf("job at position %d is %s seed %d, want %s seed %d", index, job.Test, job.Seed, wantTest, wantSeed)
		}
		key := fmt.Sprintf("%s/%d", job.Test, job.Seed)
		if seen[key] {
			t.Errorf("%s seed %d appears twice", job.Test, job.Seed)
		}
		seen[key] = true
	}
}

func TestClaimOnEmptyQueueReturnsNothing(t *testing.T) {
	s := storetest.Open(t)
	lease, err := s.ClaimJob(context.Background(), "worker-a", startTime, leaseDuration)
	if err != nil {
		t.Fatalf("ClaimJob: %v", err)
	}
	if lease != nil {
		t.Fatalf("got a lease on job %d from an empty queue", lease.JobID)
	}
}

func TestClaimCarriesTheRegressionSettings(t *testing.T) {
	s := storetest.Open(t)
	faults := &harness.FaultConfig{
		Salt:          "s",
		Deterministic: harness.DeterministicFaults{Percent: 5, Kinds: []string{harness.FaultCPUTrap}},
	}
	spec := &api.RegressionSpec{
		Name:        "with settings",
		Priority:    api.PriorityPremerge,
		Tests:       []string{"rand_mix"},
		Seeds:       api.SeedRange{First: 40, Count: 2},
		CycleBudget: 150000,
		Faults:      faults,
	}
	regressionID, err := s.CreateRegression(context.Background(), spec, plainOptions, startTime)
	if err != nil {
		t.Fatalf("CreateRegression: %v", err)
	}

	lease := claim(t, s, "worker-a", startTime)
	if lease.RegressionID != regressionID || lease.Test != "rand_mix" || lease.Seed != 40 || lease.Attempt != 1 {
		t.Errorf("lease is for regression %d, %s seed %d, attempt %d; want regression %d, rand_mix seed 40, attempt 1",
			lease.RegressionID, lease.Test, lease.Seed, lease.Attempt, regressionID)
	}
	if lease.CycleBudget != 150000 {
		t.Errorf("cycle budget: got %d, want 150000", lease.CycleBudget)
	}
	if lease.Faults == nil || lease.Faults.Salt != "s" || lease.Faults.Deterministic.Percent != 5 ||
		len(lease.Faults.Deterministic.Kinds) != 1 {
		t.Errorf("fault settings did not survive the round trip: %+v", lease.Faults)
	}
	if lease.Token == "" {
		t.Error("lease has no token")
	}

	// A regression without fault settings must not get an empty config.
	plainID := submit(t, s, []string{"rand_alu"}, 1)
	claim(t, s, "worker-a", startTime) // seed 41 of the first regression
	plain := claim(t, s, "worker-a", startTime)
	if plain.RegressionID != plainID || plain.Faults != nil || plain.CycleBudget != 0 {
		t.Errorf("lease of the plain regression: regression=%d faults=%+v budget=%d, want %d, nil, 0",
			plain.RegressionID, plain.Faults, plain.CycleBudget, plainID)
	}
}

// Workers that ask at the same moment must each get a different job, and
// together they must get every job.
func TestConcurrentClaimsNeverShareAJob(t *testing.T) {
	s := storetest.Open(t)
	const jobCount = 60
	const workers = 8
	submit(t, s, []string{"rand_alu", "rand_mem", "sha_multi"}, jobCount/3)

	var mutex sync.Mutex
	claimedBy := make(map[int64]int)
	var group sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		group.Add(1)
		go func(worker int) {
			defer group.Done()
			for {
				lease, err := s.ClaimJob(context.Background(), "worker", startTime, leaseDuration)
				if err != nil {
					t.Errorf("ClaimJob: %v", err)
					return
				}
				if lease == nil {
					return
				}
				mutex.Lock()
				claimedBy[lease.JobID]++
				mutex.Unlock()
			}
		}(worker)
	}
	group.Wait()

	if len(claimedBy) != jobCount {
		t.Errorf("%d distinct jobs were claimed, want %d", len(claimedBy), jobCount)
	}
	for jobID, times := range claimedBy {
		if times != 1 {
			t.Errorf("job %d was leased %d times at once", jobID, times)
		}
	}
}

func TestLeaseDoesNotExpireBeforeItsTime(t *testing.T) {
	s := storetest.Open(t)
	submit(t, s, []string{"rand_alu"}, 1)
	claim(t, s, "worker-a", startTime)

	if expired := expire(t, s, after(9)); len(expired) != 0 {
		t.Fatalf("lease of %v expired after 9s: %+v", leaseDuration, expired)
	}
}

// The core of recovery from a dead worker: its lease runs out, the job goes
// back in the queue and another worker gets it.
func TestExpiredLeaseIsRequeued(t *testing.T) {
	s := storetest.Open(t)
	submit(t, s, []string{"rand_alu"}, 1)
	first := claim(t, s, "worker-a", startTime)

	// worker-a sends no heartbeat.
	expired := expire(t, s, after(11))
	if len(expired) != 1 || expired[0].JobID != first.JobID || expired[0].WorkerID != "worker-a" || expired[0].Abandoned {
		t.Fatalf("ExpireLeases returned %+v, want job %d of worker-a, requeued", expired, first.JobID)
	}
	detail := getJob(t, s, first.JobID)
	if detail.Job.State != api.JobQueued || detail.Job.WorkerID != "" {
		t.Errorf("after expiry: state=%q worker=%q, want queued and no worker", detail.Job.State, detail.Job.WorkerID)
	}
	if len(detail.Attempts) != 1 || detail.Attempts[0].Outcome != api.AttemptExpired || detail.Attempts[0].EndedAt == nil {
		t.Errorf("after expiry: attempts = %+v, want one expired attempt with an end time", detail.Attempts)
	}

	second := claim(t, s, "worker-b", after(12))
	if second.JobID != first.JobID {
		t.Fatalf("worker-b got job %d, want the requeued job %d", second.JobID, first.JobID)
	}
	if second.Attempt != 2 || second.Token == first.Token {
		t.Errorf("second lease: attempt=%d, same token=%t; want attempt 2 and a new token",
			second.Attempt, second.Token == first.Token)
	}

	// Expiring again right away must not touch the new lease.
	if again := expire(t, s, after(13)); len(again) != 0 {
		t.Errorf("fresh lease was expired: %+v", again)
	}
}

func TestHeartbeatExtendsLease(t *testing.T) {
	s := storetest.Open(t)
	submit(t, s, []string{"rand_alu"}, 1)
	lease := claim(t, s, "worker-a", startTime)

	// Without the heartbeat at 8s the lease would end at 10s.
	if err := s.Heartbeat(context.Background(), lease.JobID, lease.Token, after(8), leaseDuration); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	if expired := expire(t, s, after(12)); len(expired) != 0 {
		t.Fatalf("lease expired at 12s despite a heartbeat at 8s: %+v", expired)
	}
	if expired := expire(t, s, after(19)); len(expired) != 1 {
		t.Fatalf("lease still alive at 19s, 11s after its last heartbeat")
	}
}

func TestHeartbeatWithWrongTokenIsRejected(t *testing.T) {
	s := storetest.Open(t)
	submit(t, s, []string{"rand_alu"}, 1)
	lease := claim(t, s, "worker-a", startTime)

	err := s.Heartbeat(context.Background(), lease.JobID, "not-the-token", after(1), leaseDuration)
	if !errors.Is(err, api.ErrLeaseLost) {
		t.Fatalf("heartbeat with a wrong token: got %v, want ErrLeaseLost", err)
	}
}

// The guard against counting a job twice. Worker A stalls, its lease expires
// and worker B takes the job. A then wakes up and reports. Only B's result
// may be stored.
func TestStaleResultIsRejected(t *testing.T) {
	s := storetest.Open(t)
	ctx := context.Background()
	submit(t, s, []string{"rand_alu"}, 1)

	leaseA := claim(t, s, "worker-a", startTime)
	expire(t, s, after(11))
	leaseB := claim(t, s, "worker-b", after(12))

	_, err := s.CompleteJob(ctx, leaseA.JobID, leaseA.Token, failResult(), "log-of-a", after(13))
	if !errors.Is(err, api.ErrLeaseLost) {
		t.Fatalf("stale result from worker-a: got %v, want ErrLeaseLost", err)
	}
	if err := s.Heartbeat(ctx, leaseA.JobID, leaseA.Token, after(13), leaseDuration); !errors.Is(err, api.ErrLeaseLost) {
		t.Fatalf("stale heartbeat from worker-a: got %v, want ErrLeaseLost", err)
	}
	if state := getJob(t, s, leaseA.JobID).Job.State; state != api.JobLeased {
		t.Fatalf("job state after the rejected result is %q, want it still leased to worker-b", state)
	}

	if _, err := s.CompleteJob(ctx, leaseB.JobID, leaseB.Token, passResult(), "log-of-b", after(14)); err != nil {
		t.Fatalf("result from worker-b: %v", err)
	}

	detail := getJob(t, s, leaseB.JobID)
	if detail.Job.State != api.JobDone || detail.Job.Status != harness.StatusPass || detail.Job.WorkerID != "worker-b" {
		t.Errorf("job: state=%q status=%q worker=%q, want done, pass, worker-b",
			detail.Job.State, detail.Job.Status, detail.Job.WorkerID)
	}
	outcomes := countOutcomes(detail.Attempts)
	if outcomes[api.AttemptCompleted] != 1 || outcomes[api.AttemptExpired] != 1 || len(detail.Attempts) != 2 {
		t.Errorf("attempts: %v, want exactly one completed and one expired", outcomes)
	}
	for _, attempt := range detail.Attempts {
		if attempt.Outcome == api.AttemptCompleted && (attempt.WorkerID != "worker-b" || attempt.LogHash != "log-of-b") {
			t.Errorf("the stored result is from %s with log %s, want worker-b's", attempt.WorkerID, attempt.LogHash)
		}
	}
}

// A lease that has expired but was not given to anyone else: the job is back
// in the queue, and the old worker's result is still rejected.
func TestResultAfterRequeueIsRejected(t *testing.T) {
	s := storetest.Open(t)
	submit(t, s, []string{"rand_alu"}, 1)
	lease := claim(t, s, "worker-a", startTime)
	expire(t, s, after(11))

	_, err := s.CompleteJob(context.Background(), lease.JobID, lease.Token, passResult(), "log", after(12))
	if !errors.Is(err, api.ErrLeaseLost) {
		t.Fatalf("result after requeue: got %v, want ErrLeaseLost", err)
	}
	if state := getJob(t, s, lease.JobID).Job.State; state != api.JobQueued {
		t.Errorf("job state is %q, want queued", state)
	}
}

// A result that arrives after the lease's expiry time, but before the
// coordinator has expired it, is still that lease's result: nobody else has
// the job, so accepting it loses nothing and saves a rerun.
func TestLateResultOnAnUnexpiredLeaseIsAccepted(t *testing.T) {
	s := storetest.Open(t)
	submit(t, s, []string{"rand_alu"}, 1)
	lease := claim(t, s, "worker-a", startTime)

	if _, err := s.CompleteJob(context.Background(), lease.JobID, lease.Token, passResult(), "log", after(15)); err != nil {
		t.Fatalf("late result: %v", err)
	}
	if expired := expire(t, s, after(16)); len(expired) != 0 {
		t.Errorf("a finished job had its lease expired: %+v", expired)
	}
}

// A worker that does not see the reply to its report sends it again. The
// second copy must succeed and must not change what is stored.
func TestRepeatedResultReportIsHarmless(t *testing.T) {
	s := storetest.Open(t)
	ctx := context.Background()
	submit(t, s, []string{"rand_alu"}, 1)
	lease := claim(t, s, "worker-a", startTime)

	if _, err := s.CompleteJob(ctx, lease.JobID, lease.Token, passResult(), "log-1", after(1)); err != nil {
		t.Fatalf("first report: %v", err)
	}
	if _, err := s.CompleteJob(ctx, lease.JobID, lease.Token, failResult(), "log-2", after(2)); err != nil {
		t.Fatalf("repeated report: %v", err)
	}

	detail := getJob(t, s, lease.JobID)
	if detail.Job.Status != harness.StatusPass {
		t.Errorf("job status is %q; the repeated report overwrote the first", detail.Job.Status)
	}
	if len(detail.Attempts) != 1 || detail.Attempts[0].LogHash != "log-1" {
		t.Errorf("attempts after a repeated report: %+v", detail.Attempts)
	}
}

func TestCompletedAttemptHoldsTheReportedResult(t *testing.T) {
	s := storetest.Open(t)
	submit(t, s, []string{"rand_alu"}, 1)
	lease := claim(t, s, "worker-a", startTime)

	reported := api.JobResult{
		Status:           harness.StatusFail,
		FailureKind:      harness.FailureSimCrash,
		FailureMessage:   "%Error: [harness] simulator terminated by signal: killed, after 0.412s",
		ExitCode:         -1,
		Signal:           "killed",
		Cycles:           123456,
		WallSeconds:      0.412,
		ModelFingerprint: "abc123",
		ModelReused:      false,
		BuildSeconds:     5.5,
		BuildWaitSeconds: 0.25,
		BuildRetries:     1,
		Fault:            harness.FaultDecision{Class: harness.FaultClassFlaky, Kind: harness.FaultSimCrash, Fired: true},
	}
	if _, err := s.CompleteJob(context.Background(), lease.JobID, lease.Token, reported, "loghash", after(2)); err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}

	detail := getJob(t, s, lease.JobID)
	if detail.Job.FailureKind != reported.FailureKind || detail.Job.FailureMessage != reported.FailureMessage {
		t.Errorf("job verdict: kind=%q message=%q", detail.Job.FailureKind, detail.Job.FailureMessage)
	}
	if detail.Job.FinishedAt == nil || !detail.Job.FinishedAt.Equal(after(2)) {
		t.Errorf("finished_at: got %v, want %v", detail.Job.FinishedAt, after(2))
	}
	if len(detail.Attempts) != 1 || detail.Attempts[0].Result == nil {
		t.Fatalf("attempts: %+v, want one with a result", detail.Attempts)
	}
	if got := *detail.Attempts[0].Result; got != reported {
		t.Errorf("stored result differs from the reported one:\n got  %+v\n want %+v", got, reported)
	}
}

// A job whose lease keeps expiring is given up after maxAttempts, with an
// error result, instead of being handed to worker after worker forever.
func TestJobIsGivenUpAfterMaxAttempts(t *testing.T) {
	s := storetest.Open(t)
	regressionID := submit(t, s, []string{"rand_alu"}, 1)

	var jobID int64
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		base := (attempt - 1) * 20
		lease := claim(t, s, "worker-a", after(base))
		jobID = lease.JobID
		expired := expire(t, s, after(base+11))
		if len(expired) != 1 {
			t.Fatalf("attempt %d: %d leases expired, want 1", attempt, len(expired))
		}
		wantAbandoned := attempt == maxAttempts
		if expired[0].Abandoned != wantAbandoned {
			t.Fatalf("attempt %d: abandoned=%t, want %t", attempt, expired[0].Abandoned, wantAbandoned)
		}
	}

	detail := getJob(t, s, jobID)
	if detail.Job.State != api.JobDone || detail.Job.Status != harness.StatusError || detail.Job.FailureKind != api.FailureWorkerLost {
		t.Errorf("job: state=%q status=%q kind=%q, want done, error, worker_lost",
			detail.Job.State, detail.Job.Status, detail.Job.FailureKind)
	}
	if outcomes := countOutcomes(detail.Attempts); outcomes[api.AttemptExpired] != maxAttempts || len(detail.Attempts) != maxAttempts {
		t.Errorf("attempts: %v, want %d expired", outcomes, maxAttempts)
	}

	lease, err := s.ClaimJob(context.Background(), "worker-b", after(100), leaseDuration)
	if err != nil || lease != nil {
		t.Errorf("a given-up job was handed out again: lease=%+v err=%v", lease, err)
	}
	status, err := s.RegressionStatus(context.Background(), regressionID, after(100))
	if err != nil {
		t.Fatalf("RegressionStatus: %v", err)
	}
	if !status.Finished || status.Errors != 1 || status.ExpiredLeases != maxAttempts {
		t.Errorf("status: finished=%t errors=%d expired_leases=%d, want true, 1, %d",
			status.Finished, status.Errors, status.ExpiredLeases, maxAttempts)
	}
}

func TestRegressionStatusCountsStatesResultsAndBuildRetries(t *testing.T) {
	s := storetest.Open(t)
	ctx := context.Background()
	regressionID := submit(t, s, []string{"rand_alu", "rand_mem"}, 3) // 6 jobs

	// One pass that needed a build retry, one fail, one error, one job left
	// leased, two left queued.
	retried := passResult()
	retried.BuildRetries = 1
	buildError := api.JobResult{Status: harness.StatusError, FailureKind: harness.FailureBuildFailed, FailureMessage: "x", BuildRetries: 1}
	reports := []api.JobResult{retried, failResult(), buildError}
	for index, report := range reports {
		lease := claim(t, s, "worker-a", after(index))
		if _, err := s.CompleteJob(ctx, lease.JobID, lease.Token, report, "log", after(index+1)); err != nil {
			t.Fatalf("CompleteJob: %v", err)
		}
	}
	claim(t, s, "worker-b", after(5))

	status, err := s.RegressionStatus(ctx, regressionID, after(30))
	if err != nil {
		t.Fatalf("RegressionStatus: %v", err)
	}
	want := api.RegressionStatus{
		ID: regressionID, Name: "test regression", Priority: api.PriorityNightly, SubmittedAt: startTime,
		Jobs: 6, Queued: 2, Leased: 1, Done: 3,
		Passed: 1, Failed: 1, Errors: 1,
		ExpiredLeases: 0, BuildRetries: 2,
		// The three results came in without the cache being asked.
		CacheBypassed: 3,
		Finished:      false, ElapsedSeconds: 30,
	}
	status.SubmittedAt = status.SubmittedAt.UTC()
	if status != want {
		t.Errorf("status:\n got  %+v\n want %+v", status, want)
	}
}

func TestFinishedRegressionReportsTimeToLastResult(t *testing.T) {
	s := storetest.Open(t)
	ctx := context.Background()
	regressionID := submit(t, s, []string{"rand_alu"}, 2)
	for index := 0; index < 2; index++ {
		lease := claim(t, s, "worker-a", after(index))
		if _, err := s.CompleteJob(ctx, lease.JobID, lease.Token, passResult(), "log", after(index+4)); err != nil {
			t.Fatalf("CompleteJob: %v", err)
		}
	}

	status, err := s.RegressionStatus(ctx, regressionID, after(500))
	if err != nil {
		t.Fatalf("RegressionStatus: %v", err)
	}
	// The last result arrived 5 seconds after submission; asking much later
	// must not stretch the elapsed time.
	if !status.Finished || status.ElapsedSeconds != 5 {
		t.Errorf("finished=%t elapsed=%.1fs, want true and 5.0s", status.Finished, status.ElapsedSeconds)
	}
}

func TestUnknownIDsAreNotFound(t *testing.T) {
	s := storetest.Open(t)
	ctx := context.Background()

	if _, err := s.RegressionStatus(ctx, 12345, startTime); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("RegressionStatus of an unknown id: got %v, want ErrNotFound", err)
	}
	if _, err := s.GetJob(ctx, 12345); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("GetJob of an unknown id: got %v, want ErrNotFound", err)
	}
	if _, err := s.CompletedLogHash(ctx, 12345, 0); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("CompletedLogHash of an unknown id: got %v, want ErrNotFound", err)
	}
	_, err := s.CompleteJob(ctx, 12345, "token", passResult(), "log", startTime)
	if !errors.Is(err, api.ErrLeaseLost) {
		t.Errorf("CompleteJob of an unknown job: got %v, want ErrLeaseLost", err)
	}
}

// The database itself refuses a second result for a job, whatever the Go code
// does. This inserts one behind the store's back.
func TestDatabaseRefusesASecondResultForAJob(t *testing.T) {
	s, db := storetest.OpenWithDB(t)
	ctx := context.Background()
	submit(t, s, []string{"rand_alu"}, 1)
	lease := claim(t, s, "worker-a", startTime)
	if _, err := s.CompleteJob(ctx, lease.JobID, lease.Token, passResult(), "log", after(1)); err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}

	_, err := db.ExecContext(ctx, `
		INSERT INTO attempts (job_id, number, worker_id, lease_token, leased_at, ended_at, outcome, status)
		VALUES ($1, 2, 'worker-b', 'another-token', $2, $2, 'completed', 'pass')`,
		lease.JobID, after(2))
	if err == nil {
		t.Fatal("the database accepted a second completed attempt for the same job")
	}
}
