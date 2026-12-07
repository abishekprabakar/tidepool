package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/flaky"
	"github.com/abishekprabakar/tidepool/internal/harness"
	"github.com/abishekprabakar/tidepool/internal/store"
	"github.com/abishekprabakar/tidepool/internal/store/storetest"
)

// rerunOptions is the coordinator's default for flaky detection: a failing
// job is run again up to two times.
var rerunOptions = store.SubmitOptions{MaxReruns: 2}

func submitWithReruns(t *testing.T, s *store.Store, spec *api.RegressionSpec) int64 {
	t.Helper()
	id, err := s.CreateRegression(context.Background(), spec, rerunOptions, startTime)
	if err != nil {
		t.Fatalf("CreateRegression: %v", err)
	}
	return id
}

func trapFailure(environment api.CacheEnvironment) api.JobResult {
	result := passFrom(environment)
	result.Status = harness.StatusFail
	result.FailureKind = harness.FaultCPUTrap
	result.FailureMessage = "%Error: [soc_tb] CPU trap at cycle 16878 pc=0x00001098 insn=0x00000000"
	result.ExitCode = 1
	return result
}

func crashFailure(environment api.CacheEnvironment) api.JobResult {
	result := passFrom(environment)
	result.Status = harness.StatusFail
	result.FailureKind = harness.FailureSimCrash
	result.FailureMessage = "%Error: [harness] simulator terminated by signal: killed, after 0.412s"
	result.ExitCode = -1
	return result
}

// runOnce does one run of the next queued job the way a worker does: lease,
// ask the cache, report the given result. It returns the lease, the cache's
// answer and what recording the result led to.
func runOnce(t *testing.T, s *store.Store, result api.JobResult, logHash string) (*api.Lease, api.CacheLookupResponse, store.Completion) {
	t.Helper()
	lease := claim(t, s, "worker-a", startTime)
	response := checkCache(t, s, lease, testEnvironment(), neverAudit)
	if response.Outcome == api.CacheHit {
		t.Fatalf("job %d was answered from the cache; the test meant to run it", lease.JobID)
	}
	completion, err := s.CompleteJob(context.Background(), lease.JobID, lease.Token, result, logHash, after(2))
	if err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}
	return lease, response, completion
}

// runSequence runs one job through the given results, one run each, and
// returns the job's id and the last completion.
func runSequence(t *testing.T, s *store.Store, results ...api.JobResult) (int64, store.Completion) {
	t.Helper()
	var jobID int64
	var completion store.Completion
	for index, result := range results {
		lease, _, done := runOnce(t, s, result, "log-of-run-"+string(rune('1'+index)))
		if index > 0 && lease.JobID != jobID {
			t.Fatalf("run %d was given job %d, want another run of job %d", index+1, lease.JobID, jobID)
		}
		if lease.Run != index+1 {
			t.Fatalf("lease for run %d says run %d", index+1, lease.Run)
		}
		jobID = lease.JobID
		completion = done
	}
	return jobID, completion
}

// ------------------------------------------------------------ verdicts

func TestFailureThenPassIsFlaky(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	regressionID := submitWithReruns(t, s, oneJob("rand_alu", 1))

	lease, _, first := runOnce(t, s, trapFailure(environment), "log-of-the-failure")
	if !first.Rerun || first.Verdict != "" || first.Run != 1 {
		t.Fatalf("after a first failure: %+v, want a rerun and no verdict yet", first)
	}
	job := getJob(t, s, lease.JobID).Job
	if job.State != api.JobQueued || job.Status != "" || job.Runs != 1 {
		t.Fatalf("job after a first failure: state=%q status=%q runs=%d, want queued, no verdict, 1 run", job.State, job.Status, job.Runs)
	}
	if status := regressionStatus(t, s, regressionID); status.Finished || status.Failed != 0 {
		t.Errorf("regression counts a job that is still waiting for its rerun: %+v", status)
	}

	second, _, done := runOnce(t, s, passFrom(environment), "log-of-the-pass")
	if second.JobID != lease.JobID || second.Run != 2 {
		t.Fatalf("second lease: job %d run %d, want job %d run 2", second.JobID, second.Run, lease.JobID)
	}
	if done.Rerun || done.Verdict != flaky.VerdictFlaky {
		t.Fatalf("after a pass on the rerun: %+v, want verdict flaky", done)
	}

	detail := getJob(t, s, lease.JobID)
	if detail.Job.State != api.JobDone || detail.Job.Status != flaky.VerdictFlaky || detail.Job.Runs != 2 {
		t.Errorf("job: state=%q status=%q runs=%d, want done, flaky, 2", detail.Job.State, detail.Job.Status, detail.Job.Runs)
	}
	// The job shows the failure that made it flaky, and its signature.
	if detail.Job.FailureKind != harness.FaultCPUTrap || !strings.Contains(detail.Job.FailureMessage, "CPU trap") ||
		len(detail.Job.FailureSignature) != 16 {
		t.Errorf("job failure: kind=%q message=%q signature=%q", detail.Job.FailureKind, detail.Job.FailureMessage, detail.Job.FailureSignature)
	}
	if len(detail.Attempts) != 2 || detail.Attempts[0].Run != 1 || detail.Attempts[1].Run != 2 {
		t.Fatalf("attempts: %+v, want runs 1 and 2", detail.Attempts)
	}
	if detail.Attempts[0].Result.Status != harness.StatusFail || detail.Attempts[1].Result.Status != harness.StatusPass {
		t.Errorf("attempt results: %s then %s, want fail then pass",
			detail.Attempts[0].Result.Status, detail.Attempts[1].Result.Status)
	}

	status := regressionStatus(t, s, regressionID)
	if !status.Finished || status.Flaky != 1 || status.Passed != 0 || status.Failed != 0 || status.Reruns != 1 || status.MaxReruns != 2 {
		t.Errorf("status: %+v, want finished with 1 flaky job and 1 rerun", status)
	}
	// The cache counts are per job, by its first run. The rerun bypassed
	// the cache, but the job is counted once, as the miss its first run was.
	if status.CacheMisses != 1 || status.CacheBypassed != 0 || status.CacheHits != 0 {
		t.Errorf("cache counts: %d misses, %d bypassed, %d hits; want 1, 0, 0",
			status.CacheMisses, status.CacheBypassed, status.CacheHits)
	}
	// The log shown for a flaky job is that of its failing run. The log of
	// each run can be asked for by number.
	logHash, err := s.CompletedLogHash(context.Background(), lease.JobID, 0)
	if err != nil || logHash != "log-of-the-failure" {
		t.Errorf("log of the flaky job: %q (%v), want the failing run's", logHash, err)
	}
	for run, want := range map[int]string{1: "log-of-the-failure", 2: "log-of-the-pass"} {
		logHash, err := s.CompletedLogHash(context.Background(), lease.JobID, run)
		if err != nil || logHash != want {
			t.Errorf("log of run %d: %q (%v), want %q", run, logHash, err, want)
		}
	}
	if _, err := s.CompletedLogHash(context.Background(), lease.JobID, 3); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("log of a run that never happened: got %v, want ErrNotFound", err)
	}
}

func TestThreeFailuresOfTheSameKindAreAFailure(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	regressionID := submitWithReruns(t, s, oneJob("rand_alu", 1))

	jobID, done := runSequence(t, s, trapFailure(environment), trapFailure(environment), trapFailure(environment))
	if done.Rerun || done.Verdict != harness.StatusFail || done.Run != 3 {
		t.Fatalf("after three failures: %+v, want verdict fail on run 3", done)
	}
	detail := getJob(t, s, jobID)
	if detail.Job.Status != harness.StatusFail || detail.Job.Runs != 3 || len(detail.Attempts) != 3 {
		t.Errorf("job: status=%q runs=%d attempts=%d, want fail, 3, 3", detail.Job.Status, detail.Job.Runs, len(detail.Attempts))
	}
	status := regressionStatus(t, s, regressionID)
	if status.Failed != 1 || status.Flaky != 0 || status.Reruns != 2 {
		t.Errorf("status: %+v, want 1 failed job and 2 reruns", status)
	}
	// No fourth run.
	if lease, err := s.ClaimJob(context.Background(), "worker-a", startTime, leaseDuration); err != nil || lease != nil {
		t.Errorf("a job with a verdict was handed out again: %+v, %v", lease, err)
	}
}

func TestPassOnTheLastRerunIsFlaky(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	submitWithReruns(t, s, oneJob("rand_alu", 1))

	_, done := runSequence(t, s, trapFailure(environment), trapFailure(environment), passFrom(environment))
	if done.Verdict != flaky.VerdictFlaky || done.Run != 3 {
		t.Errorf("fail, fail, pass: %+v, want verdict flaky on run 3", done)
	}
}

// A job that traps on one run and crashes on the next is not deterministic,
// even though it never passed.
func TestFailuresOfDifferentKindsAreFlaky(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	submitWithReruns(t, s, oneJob("rand_alu", 1))

	_, done := runSequence(t, s, trapFailure(environment), crashFailure(environment))
	if done.Verdict != flaky.VerdictFlaky || done.Run != 2 {
		t.Errorf("trap, then crash: %+v, want verdict flaky after 2 runs", done)
	}
}

func TestPassingJobIsNotRunAgain(t *testing.T) {
	s := storetest.Open(t)
	regressionID := submitWithReruns(t, s, oneJob("rand_alu", 1))

	_, done := runSequence(t, s, passFrom(testEnvironment()))
	if done.Rerun || done.Verdict != harness.StatusPass {
		t.Errorf("after a pass: %+v, want verdict pass and no rerun", done)
	}
	if status := regressionStatus(t, s, regressionID); !status.Finished || status.Reruns != 0 || status.Passed != 1 {
		t.Errorf("status: %+v", status)
	}
}

// An error is an infrastructure problem. Running the job again would test
// the infrastructure, so the job ends as an error at once.
func TestErrorIsNotRunAgain(t *testing.T) {
	s := storetest.Open(t)
	regressionID := submitWithReruns(t, s, oneJob("rand_alu", 1))
	buildError := api.JobResult{
		Status:         harness.StatusError,
		FailureKind:    harness.FailureBuildFailed,
		FailureMessage: "%Error: [harness] model build failed for testbench soc after 2 compile runs: verilator failed",
	}

	_, done := runSequence(t, s, buildError)
	if done.Rerun || done.Verdict != harness.StatusError {
		t.Errorf("after an error: %+v, want verdict error and no rerun", done)
	}
	if status := regressionStatus(t, s, regressionID); !status.Finished || status.Errors != 1 || status.Reruns != 0 {
		t.Errorf("status: %+v", status)
	}
}

// An error on a rerun ends the job as an error, not as flaky and not as a
// failure: the failing run stays on record, but nothing was learned about
// whether it repeats.
func TestErrorOnARerunEndsTheJobAsAnError(t *testing.T) {
	s := storetest.Open(t)
	submitWithReruns(t, s, oneJob("rand_alu", 1))
	harnessError := api.JobResult{Status: harness.StatusError, FailureKind: api.FailureHarnessError, FailureMessage: "%Error: [worker] could not run the test"}

	jobID, done := runSequence(t, s, trapFailure(testEnvironment()), harnessError)
	if done.Verdict != harness.StatusError {
		t.Fatalf("fail, then error: %+v, want verdict error", done)
	}
	job := getJob(t, s, jobID).Job
	if job.FailureKind != api.FailureHarnessError {
		t.Errorf("the job shows failure kind %q, want the error's", job.FailureKind)
	}
	// The log shown goes with the verdict: the erroring run's, not the
	// earlier failure's.
	logHash, err := s.CompletedLogHash(context.Background(), jobID, 0)
	if err != nil || logHash != "log-of-run-2" {
		t.Errorf("log of the job: %q (%v), want the log of the run that ended in an error", logHash, err)
	}
}

func TestWithRerunsOffTheFirstFailureIsFinal(t *testing.T) {
	s := storetest.Open(t)
	regressionID := submitSpec(t, s, oneJob("rand_alu", 1)) // plainOptions: no reruns

	_, done := runSequence(t, s, trapFailure(testEnvironment()))
	if done.Rerun || done.Verdict != harness.StatusFail {
		t.Errorf("first failure with reruns off: %+v, want verdict fail", done)
	}
	if status := regressionStatus(t, s, regressionID); !status.Finished || status.Failed != 1 || status.MaxReruns != 0 {
		t.Errorf("status: %+v", status)
	}
}

// ------------------------------------------------------------ flaky and the cache

// A rerun always runs. Even if a passing result for the same key was stored
// in the meantime, the rerun must not be answered from the cache: the point
// of a rerun is to see what the job does now.
func TestRerunIsNeverAnsweredFromTheCache(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	submitWithReruns(t, s, oneJob("rand_alu", 1))

	lease, first, _ := runOnce(t, s, trapFailure(environment), "log")
	if first.Outcome != api.CacheMiss {
		t.Fatalf("first run: cache said %q, want miss", first.Outcome)
	}

	// Another regression runs the same job, passes, and stores its result.
	submitSpec(t, s, oneJob("rand_alu", 1))
	// The rerun was queued first and is first in line; take it, then let the
	// other regression's job run and pass.
	rerun := claim(t, s, "worker-a", startTime)
	if rerun.JobID != lease.JobID || rerun.Run != 2 {
		t.Fatalf("expected the rerun of job %d, got job %d run %d", lease.JobID, rerun.JobID, rerun.Run)
	}
	_, other, _ := runOnce(t, s, passFrom(environment), "log-other")
	if other.Outcome != api.CacheMiss || other.CacheKey != first.CacheKey {
		t.Fatalf("the other regression's job: %+v, want a miss on the same key", other)
	}
	if entry := cacheEntry(t, s, first.CacheKey); entry.State != api.CacheEntryValid {
		t.Fatalf("the other regression's pass was not stored: %+v", entry)
	}

	// Now the rerun asks. A pass is stored under its key, and still it runs.
	response := checkCache(t, s, rerun, environment, neverAudit)
	if response.Outcome != api.CacheBypass {
		t.Errorf("rerun: cache said %q, want bypass", response.Outcome)
	}
	if response.CacheKey != first.CacheKey {
		t.Errorf("rerun has key %s, the first run had %s", response.CacheKey, first.CacheKey)
	}
}

// When a job is found to be flaky, its cache key is quarantined: nothing is
// served from it and nothing is stored under it, including the pass of the
// rerun that revealed the flakiness.
func TestFlakyJobQuarantinesItsCacheKey(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	submitWithReruns(t, s, oneJob("rand_alu", 1))

	_, first, _ := runOnce(t, s, trapFailure(environment), "log-fail")
	_, _, done := runOnce(t, s, passFrom(environment), "log-pass")
	if done.Verdict != flaky.VerdictFlaky {
		t.Fatalf("verdict %q, want flaky", done.Verdict)
	}
	if done.CacheStored {
		t.Error("the pass of the rerun was stored in the cache")
	}

	entry := cacheEntry(t, s, first.CacheKey)
	if entry.State != api.CacheEntryQuarantined || !strings.HasPrefix(entry.QuarantineReason, store.QuarantineFlaky) {
		t.Fatalf("cache entry of the flaky job: state=%q reason=%q, want quarantined as flaky", entry.State, entry.QuarantineReason)
	}
	if !strings.Contains(entry.QuarantineReason, "rand_alu seed 1") {
		t.Errorf("quarantine reason does not name the job: %q", entry.QuarantineReason)
	}

	// Later regressions run the job every time, and a lucky pass does not
	// put a result back.
	for run := 1; run <= 2; run++ {
		regressionID, _, later := runAndReport(t, s, oneJob("rand_alu", 1), environment, passFrom(environment), "log-later")
		if later.Outcome != api.CacheMiss {
			t.Errorf("run %d after the job was found flaky: cache said %q, want miss", run, later.Outcome)
		}
		if status := regressionStatus(t, s, regressionID); status.CacheStored != 0 {
			t.Errorf("run %d after the job was found flaky: its pass was stored", run)
		}
	}
}

// The case the quarantine exists for. A flaky job passed by luck once and
// that pass is in the cache. Later the job is run for real (here by a
// regression that bypasses the cache), fails, and passes on the rerun. The
// stored pass must be withdrawn, or every later regression would be served
// it and the test would look healthy.
func TestFlakyVerdictWithdrawsAnEarlierStoredPass(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	key := warmCache(t, s) // rand_alu seed 1 passed once and is stored

	bypass := oneJob("rand_alu", 1)
	bypass.NoCache = true
	submitWithReruns(t, s, bypass)
	_, first, _ := runOnce(t, s, trapFailure(environment), "log-fail")
	if first.Outcome != api.CacheBypass || first.CacheKey != key {
		t.Fatalf("no-cache run: %+v, want bypass with the key %s on record", first, key)
	}
	_, _, done := runOnce(t, s, passFrom(environment), "log-pass")
	if done.Verdict != flaky.VerdictFlaky {
		t.Fatalf("verdict %q, want flaky", done.Verdict)
	}

	if entry := cacheEntry(t, s, key); entry.State != api.CacheEntryQuarantined {
		t.Fatalf("the stored pass is still served: %+v", entry)
	}
	_, _, later := runAndReport(t, s, oneJob("rand_alu", 1), environment, passFrom(environment), "log")
	if later.Outcome != api.CacheMiss {
		t.Errorf("after the flaky verdict: cache said %q, want miss", later.Outcome)
	}
}

// An audit re-run that fails is a mismatch and is then rerun like any other
// failure. If the rerun passes, the job is flaky; the entry was already
// withdrawn by the audit and keeps that first reason.
func TestAuditedJobThatFlakesIsBothAMismatchAndFlaky(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	key := warmCache(t, s)

	audited := oneJob("rand_alu", 1)
	audited.CacheAuditPercent = 100
	regressionID := submitWithReruns(t, s, audited)

	lease := claim(t, s, "worker-a", startTime)
	if response := checkCache(t, s, lease, environment, alwaysAudit); response.Outcome != api.CacheAudit {
		t.Fatalf("cache said %q, want audit", response.Outcome)
	}
	first, err := s.CompleteJob(context.Background(), lease.JobID, lease.Token, crashFailure(environment), "log-fail", after(2))
	if err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}
	if first.AuditOutcome != api.AuditMismatch || !first.Rerun {
		t.Fatalf("audit re-run that failed: %+v, want a mismatch and a rerun", first)
	}
	_, _, done := runOnce(t, s, passFrom(environment), "log-pass")
	if done.Verdict != flaky.VerdictFlaky {
		t.Fatalf("verdict %q, want flaky", done.Verdict)
	}

	status := regressionStatus(t, s, regressionID)
	if status.Flaky != 1 || status.AuditMismatched != 1 || status.CacheAudited != 1 {
		t.Errorf("status: %+v, want 1 flaky job that was also 1 audit mismatch", status)
	}
	entry := cacheEntry(t, s, key)
	if entry.State != api.CacheEntryQuarantined || !strings.HasPrefix(entry.QuarantineReason, store.QuarantineAuditMismatch) {
		t.Errorf("entry: state=%q reason=%q, want quarantined with the audit's reason", entry.State, entry.QuarantineReason)
	}
}

// A consistent failure is not a reason to quarantine: nothing was stored and
// nothing nondeterministic was seen.
func TestConsistentFailureDoesNotQuarantine(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	submitWithReruns(t, s, oneJob("rand_alu", 1))

	lease := claim(t, s, "worker-a", startTime)
	response := checkCache(t, s, lease, environment, neverAudit)
	if _, err := s.CompleteJob(context.Background(), lease.JobID, lease.Token, trapFailure(environment), "log", after(2)); err != nil {
		t.Fatal(err)
	}
	runSequenceFrom(t, s, 2, trapFailure(environment), trapFailure(environment))

	if _, err := s.CacheEntry(context.Background(), response.CacheKey); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("a cache row exists for a job that failed three times: %v", err)
	}
}

// runSequenceFrom is runSequence for a job whose first runs were already
// done: firstRun is the number of the next run.
func runSequenceFrom(t *testing.T, s *store.Store, firstRun int, results ...api.JobResult) store.Completion {
	t.Helper()
	var completion store.Completion
	for index, result := range results {
		lease, _, done := runOnce(t, s, result, "log")
		if lease.Run != firstRun+index {
			t.Fatalf("lease says run %d, want %d", lease.Run, firstRun+index)
		}
		completion = done
	}
	return completion
}

// ------------------------------------------------------------ reruns and leases

// A worker that dies during a rerun does not cost the job a run: the next
// worker gets the same run number.
func TestExpiredLeaseDuringARerunKeepsTheRunNumber(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	submitWithReruns(t, s, oneJob("rand_alu", 1))
	runOnce(t, s, trapFailure(environment), "log") // run 1 fails

	dead := claim(t, s, "worker-a", startTime) // run 2, on a worker that dies
	if dead.Run != 2 || dead.Attempt != 2 {
		t.Fatalf("lease: run %d attempt %d, want run 2 attempt 2", dead.Run, dead.Attempt)
	}
	if expired := expire(t, s, after(11)); len(expired) != 1 || expired[0].Abandoned || expired[0].Expired != 1 {
		t.Fatalf("ExpireLeases: %+v, want one lease expired and the job requeued", expired)
	}

	next := claim(t, s, "worker-b", after(12))
	if next.JobID != dead.JobID || next.Run != 2 || next.Attempt != 3 {
		t.Fatalf("lease after the expiry: job %d run %d attempt %d, want job %d run 2 attempt 3",
			next.JobID, next.Run, next.Attempt, dead.JobID)
	}
	done, err := s.CompleteJob(context.Background(), next.JobID, next.Token, passFrom(environment), "log", after(13))
	if err != nil || done.Verdict != flaky.VerdictFlaky || done.Run != 2 {
		t.Fatalf("CompleteJob: %+v, %v; want verdict flaky on run 2", done, err)
	}

	// The dead worker's late result for run 2 is refused.
	if _, err := s.CompleteJob(context.Background(), dead.JobID, dead.Token, trapFailure(environment), "late", after(14)); !errors.Is(err, api.ErrLeaseLost) {
		t.Errorf("late result from the dead worker: got %v, want ErrLeaseLost", err)
	}
	detail := getJob(t, s, next.JobID)
	if detail.Job.Runs != 2 || len(detail.Attempts) != 3 {
		t.Errorf("job: %d runs, %d attempts; want 2 and 3", detail.Job.Runs, len(detail.Attempts))
	}
}

// Giving a job up is about workers that die, so it counts expired leases.
// Leases that ended with a result do not count, however many reruns the job
// has had.
func TestRerunsDoNotCountTowardsGivingUp(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	submitWithReruns(t, s, oneJob("rand_alu", 1))
	runSequence(t, s, trapFailure(environment), trapFailure(environment)) // two leases, two results

	third := claim(t, s, "worker-a", startTime) // third lease; the worker dies
	expired := expire(t, s, after(11))
	if len(expired) != 1 || expired[0].Abandoned {
		t.Fatalf("the job's third lease expired and it was given up: %+v; it had only one expired lease", expired)
	}
	if state := getJob(t, s, third.JobID).Job.State; state != api.JobQueued {
		t.Errorf("job state %q, want queued for another try at run 3", state)
	}
}

// The report of a run that led to a rerun may arrive twice. The second copy
// must not count as another run.
func TestRepeatedReportOfAFailingRunIsHarmless(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	submitWithReruns(t, s, oneJob("rand_alu", 1))

	lease := claim(t, s, "worker-a", startTime)
	for copy := 1; copy <= 2; copy++ {
		if _, err := s.CompleteJob(context.Background(), lease.JobID, lease.Token, trapFailure(environment), "log", after(2)); err != nil {
			t.Fatalf("report %d of the same run: %v", copy, err)
		}
	}
	detail := getJob(t, s, lease.JobID)
	if detail.Job.Runs != 1 || detail.Job.State != api.JobQueued || len(detail.Attempts) != 1 {
		t.Errorf("job after a repeated report: runs=%d state=%q attempts=%d, want 1, queued, 1",
			detail.Job.Runs, detail.Job.State, len(detail.Attempts))
	}
}

// The database refuses a second result for the same run of a job, whatever
// the Go code does.
func TestDatabaseRefusesASecondResultForARun(t *testing.T) {
	s, db := storetest.OpenWithDB(t)
	ctx := context.Background()
	environment := testEnvironment()
	submitWithReruns(t, s, oneJob("rand_alu", 1))
	lease, _, _ := runOnce(t, s, trapFailure(environment), "log")

	// A second completed attempt for run 1 is refused.
	_, err := db.ExecContext(ctx, `
		INSERT INTO attempts (job_id, number, run, worker_id, lease_token, leased_at, ended_at, outcome, status)
		VALUES ($1, 50, 1, 'worker-b', 'token-x', $2, $2, 'completed', 'pass')`, lease.JobID, after(3))
	if err == nil {
		t.Error("the database accepted a second result for run 1")
	}
	// A result for run 2 is a different run and is allowed.
	_, err = db.ExecContext(ctx, `
		INSERT INTO attempts (job_id, number, run, worker_id, lease_token, leased_at, ended_at, outcome, status)
		VALUES ($1, 51, 2, 'worker-b', 'token-y', $2, $2, 'completed', 'pass')`, lease.JobID, after(3))
	if err != nil {
		t.Errorf("the database refused the result of run 2: %v", err)
	}
}

// ------------------------------------------------------------ triage and statistics

// finishNextJob runs the next queued job once with the given result. In a
// regression without reruns that result is the job's verdict.
func finishNextJob(t *testing.T, s *store.Store, result api.JobResult) int64 {
	t.Helper()
	lease := claim(t, s, "worker-a", startTime)
	if _, err := s.CompleteJob(context.Background(), lease.JobID, lease.Token, result, "log", after(2)); err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}
	return lease.JobID
}

func failureWith(kind string, message string) api.JobResult {
	return api.JobResult{Status: harness.StatusFail, FailureKind: kind, FailureMessage: message, ExitCode: 1}
}

func TestFailuresAreGroupedBySignature(t *testing.T) {
	s := storetest.Open(t)
	ctx := context.Background()
	spec := &api.RegressionSpec{
		Name: "triage", Priority: api.PriorityNightly,
		Tests: []string{"rand_alu", "rand_mem"}, Seeds: api.SeedRange{First: 1, Count: 4},
	}
	regressionID := submitSpec(t, s, spec) // 8 jobs: alu/1, mem/1, alu/2, mem/2, ...

	// Three traps at different cycles and addresses, two watchdog timeouts,
	// one build error, two passes.
	results := []api.JobResult{
		failureWith(harness.FaultCPUTrap, "%Error: [soc_tb] CPU trap at cycle 16878 pc=0x00001098 insn=0x00000000 (illegal instruction or misaligned access)"),
		failureWith(harness.FaultWatchdogTimeout, "%Error: [soc_tb] watchdog: no halt after 338090 cycles, last pc=0x00001098 loops_left=59"),
		failureWith(harness.FaultCPUTrap, "%Error: [soc_tb] CPU trap at cycle 34922 pc=0x00001004 insn=0xdeadbeef (illegal instruction or misaligned access)"),
		passResult(),
		failureWith(harness.FaultCPUTrap, "%Error: [soc_tb] CPU trap at cycle 7 pc=0x00000ffc insn=0x00000000 (illegal instruction or misaligned access)"),
		failureWith(harness.FaultWatchdogTimeout, "%Error: [soc_tb] watchdog: no halt after 12000 cycles, last pc=0x00001000 loops_left=127"),
		{Status: harness.StatusError, FailureKind: harness.FailureBuildFailed, FailureMessage: "%Error: [harness] model build failed for testbench soc after 2 compile runs: %Error: /work/dut/rtl/uart.v:12:1: syntax error"},
		passResult(),
	}
	var jobIDs []int64
	for _, result := range results {
		jobIDs = append(jobIDs, finishNextJob(t, s, result))
	}

	groups, err := s.FailureGroups(ctx, regressionID)
	if err != nil {
		t.Fatalf("FailureGroups: %v", err)
	}
	if len(groups) != 3 {
		t.Fatalf("%d groups, want 3 (trap, watchdog, build error): %+v", len(groups), groups)
	}

	trap := groups[0] // the largest group comes first
	if trap.FailureKind != harness.FaultCPUTrap || trap.Jobs != 3 || trap.Failed != 3 || trap.Flaky != 0 || trap.Errors != 0 {
		t.Errorf("trap group: %+v", trap)
	}
	if trap.NormalizedMessage != "%Error: [soc_tb] CPU trap at cycle <n> pc=<hex> insn=<hex> (illegal instruction or misaligned access)" {
		t.Errorf("trap group's normalized message: %q", trap.NormalizedMessage)
	}
	if strings.Join(trap.Tests, ",") != "rand_alu" {
		t.Errorf("trap group's tests: %v, want rand_alu only", trap.Tests)
	}
	// The example is the first job of the group, with its message as printed.
	if trap.ExampleJobID != jobIDs[0] || trap.ExampleTest != "rand_alu" || trap.ExampleSeed != 1 ||
		!strings.Contains(trap.ExampleMessage, "cycle 16878") {
		t.Errorf("trap group's example: job %d %s seed %d %q", trap.ExampleJobID, trap.ExampleTest, trap.ExampleSeed, trap.ExampleMessage)
	}

	watchdog := groups[1]
	if watchdog.FailureKind != harness.FaultWatchdogTimeout || watchdog.Jobs != 2 || strings.Join(watchdog.Tests, ",") != "rand_mem" {
		t.Errorf("watchdog group: %+v", watchdog)
	}
	build := groups[2]
	if build.FailureKind != harness.FailureBuildFailed || build.Jobs != 1 || build.Errors != 1 || build.Failed != 0 {
		t.Errorf("build error group: %+v", build)
	}
	if !strings.Contains(build.NormalizedMessage, "<path>:<n>:<n>: syntax error") {
		t.Errorf("build error group's normalized message: %q", build.NormalizedMessage)
	}

	// The same signature is on the job, so a job can be looked up from a
	// group and the other way round.
	if job := getJob(t, s, jobIDs[2]).Job; job.FailureSignature != trap.Signature {
		t.Errorf("job %d has signature %q, its group has %q", jobIDs[2], job.FailureSignature, trap.Signature)
	}
}

// A flaky job is in the group of the failure that made it flaky, counted as
// flaky and not as failed.
func TestFlakyJobsAreGroupedByTheirFailure(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	spec := &api.RegressionSpec{
		Name: "flaky triage", Priority: api.PriorityNightly,
		Tests: []string{"rand_alu"}, Seeds: api.SeedRange{First: 1, Count: 2},
	}
	regressionID := submitWithReruns(t, s, spec)

	// Seed 1: crash, then pass: flaky. Seed 2: crash three times: failed.
	// Reruns are first in line, so the runs interleave: 1, 2, 1, 2, 2.
	first := claim(t, s, "worker-a", startTime)
	second := claim(t, s, "worker-a", startTime)
	ctx := context.Background()
	mustComplete := func(lease *api.Lease, result api.JobResult) {
		t.Helper()
		if _, err := s.CompleteJob(ctx, lease.JobID, lease.Token, result, "log", after(2)); err != nil {
			t.Fatalf("CompleteJob: %v", err)
		}
	}
	mustComplete(first, crashFailure(environment))
	mustComplete(second, crashFailure(environment))
	mustComplete(claim(t, s, "worker-a", startTime), passFrom(environment))     // seed 1, run 2
	mustComplete(claim(t, s, "worker-a", startTime), crashFailure(environment)) // seed 2, run 2
	mustComplete(claim(t, s, "worker-a", startTime), crashFailure(environment)) // seed 2, run 3

	groups, err := s.FailureGroups(ctx, regressionID)
	if err != nil {
		t.Fatalf("FailureGroups: %v", err)
	}
	if len(groups) != 1 {
		t.Fatalf("%d groups, want 1: %+v", len(groups), groups)
	}
	if group := groups[0]; group.Jobs != 2 || group.Flaky != 1 || group.Failed != 1 || group.FailureKind != harness.FailureSimCrash {
		t.Errorf("group: %+v, want 2 jobs, 1 flaky and 1 failed, kind sim_crash", group)
	}
}

func TestRegressionWithoutFailuresHasNoGroups(t *testing.T) {
	s := storetest.Open(t)
	regressionID := submitSpec(t, s, oneJob("rand_alu", 1))
	finishNextJob(t, s, passResult())

	groups, err := s.FailureGroups(context.Background(), regressionID)
	if err != nil || len(groups) != 0 {
		t.Errorf("groups of a regression that passed: %+v, %v", groups, err)
	}
}

// The flakiness rate of a test is its flaky runs divided by its total runs,
// where a run is a job that was actually run and gave a verdict about the
// design.
func TestFlakinessRatePerTest(t *testing.T) {
	s := storetest.Open(t)
	ctx := context.Background()
	environment := testEnvironment()

	// rand_alu, four jobs: seed 1 flaky, seed 2 passes, seed 3 fails three
	// times, seed 4 passes.
	alu := &api.RegressionSpec{
		Name: "alu", Priority: api.PriorityNightly, Tests: []string{"rand_alu"}, Seeds: api.SeedRange{First: 1, Count: 4},
	}
	aluID := submitWithReruns(t, s, alu)
	leases := []*api.Lease{}
	for i := 0; i < 4; i++ {
		lease := claim(t, s, "worker-a", startTime)
		checkCache(t, s, lease, environment, neverAudit)
		leases = append(leases, lease)
	}
	finish := func(lease *api.Lease, result api.JobResult) {
		t.Helper()
		if _, err := s.CompleteJob(ctx, lease.JobID, lease.Token, result, "log", after(2)); err != nil {
			t.Fatalf("CompleteJob: %v", err)
		}
	}
	finish(leases[0], trapFailure(environment))                          // seed 1, run 1: fail
	finish(leases[1], passFrom(environment))                             // seed 2: pass, stored in the cache
	finish(leases[2], trapFailure(environment))                          // seed 3, run 1: fail
	finish(leases[3], passFrom(environment))                             // seed 4: pass, stored in the cache
	finish(claim(t, s, "worker-a", startTime), passFrom(environment))    // seed 1, run 2: pass -> flaky
	finish(claim(t, s, "worker-a", startTime), trapFailure(environment)) // seed 3, run 2
	finish(claim(t, s, "worker-a", startTime), trapFailure(environment)) // seed 3, run 3 -> fail

	// A second regression repeats seed 2, which comes from the cache.
	again := &api.RegressionSpec{
		Name: "alu again", Priority: api.PriorityNightly, Tests: []string{"rand_alu"}, Seeds: api.SeedRange{First: 2, Count: 1},
	}
	submitWithReruns(t, s, again)
	hit := claim(t, s, "worker-a", startTime)
	if response := checkCache(t, s, hit, environment, neverAudit); response.Outcome != api.CacheHit {
		t.Fatalf("repeat of seed 2: cache said %q, want hit", response.Outcome)
	}

	// rand_mem, one job that ends in an error.
	memID := submitWithReruns(t, s, oneJob("rand_mem", 1))
	finish(claim(t, s, "worker-a", startTime), api.JobResult{Status: harness.StatusError, FailureKind: harness.FailureBuildFailed, FailureMessage: "x"})

	all, err := s.TestStats(ctx, 0)
	if err != nil {
		t.Fatalf("TestStats: %v", err)
	}
	byTest := make(map[string]api.TestStats)
	for _, stats := range all {
		byTest[stats.Test] = stats
	}

	// rand_alu: four jobs ran (1 flaky, 2 passed, 1 failed); the cache hit
	// is not a run. Flakiness rate 1 of 4.
	wantAlu := api.TestStats{Test: "rand_alu", Runs: 4, Passed: 2, Failed: 1, Flaky: 1, FlakyRate: 0.25, CacheHits: 1}
	if byTest["rand_alu"] != wantAlu {
		t.Errorf("rand_alu over all regressions:\n got  %+v\n want %+v", byTest["rand_alu"], wantAlu)
	}
	// rand_mem: its one job was an error, which is not a run of the test.
	wantMem := api.TestStats{Test: "rand_mem", Runs: 0, Errors: 1, FlakyRate: 0}
	if byTest["rand_mem"] != wantMem {
		t.Errorf("rand_mem over all regressions:\n got  %+v\n want %+v", byTest["rand_mem"], wantMem)
	}

	// Limited to the first regression, the cache hit of the second is gone.
	first, err := s.TestStats(ctx, aluID)
	if err != nil {
		t.Fatalf("TestStats: %v", err)
	}
	wantFirst := api.TestStats{Test: "rand_alu", Runs: 4, Passed: 2, Failed: 1, Flaky: 1, FlakyRate: 0.25}
	if len(first) != 1 || first[0] != wantFirst {
		t.Errorf("rand_alu in its first regression:\n got  %+v\n want %+v", first, wantFirst)
	}
	if mem, err := s.TestStats(ctx, memID); err != nil || len(mem) != 1 || mem[0] != wantMem {
		t.Errorf("rand_mem's regression: %+v, %v", mem, err)
	}
}
