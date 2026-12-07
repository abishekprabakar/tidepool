package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/harness"
	"github.com/abishekprabakar/tidepool/internal/store"
	"github.com/abishekprabakar/tidepool/internal/store/storetest"
)

// Stand-ins for the random source that decides audits.
func neverAudit() float64  { return 0.999999 }
func alwaysAudit() float64 { return 0 }

// testEnvironment is what a worker would report about itself.
func testEnvironment() api.CacheEnvironment {
	return api.CacheEnvironment{
		ModelFingerprint: strings.Repeat("ab", 32),
		SimulatorVersion: "Verilator 5.052 2026-09-05 rev v5.052",
		CycleBudget:      1000,
		TimeoutSeconds:   120,
		FaultKinds:       []string{harness.FaultScoreboardMismatch, harness.FaultCPUTrap, harness.FaultSimCrash},
		ImageDigest:      "sha256:" + strings.Repeat("cd", 32),
		Platform:         "linux/arm64",
	}
}

// passFrom is the passing result of a run in the given environment.
func passFrom(environment api.CacheEnvironment) api.JobResult {
	return api.JobResult{
		Status:           harness.StatusPass,
		Cycles:           1003,
		WallSeconds:      0.9,
		CycleBudget:      environment.CycleBudget,
		OutputHash:       "output-of-the-first-run",
		ModelFingerprint: environment.ModelFingerprint,
	}
}

// oneJob returns the spec of a regression with a single job.
func oneJob(test string, seed uint64) *api.RegressionSpec {
	return &api.RegressionSpec{
		Name:     "cache test",
		Priority: api.PriorityNightly,
		Tests:    []string{test},
		Seeds:    api.SeedRange{First: seed, Count: 1},
	}
}

func submitSpec(t *testing.T, s *store.Store, spec *api.RegressionSpec) int64 {
	t.Helper()
	id, err := s.CreateRegression(context.Background(), spec, startTime)
	if err != nil {
		t.Fatalf("CreateRegression: %v", err)
	}
	return id
}

func checkCache(t *testing.T, s *store.Store, lease *api.Lease, environment api.CacheEnvironment, random func() float64) api.CacheLookupResponse {
	t.Helper()
	response, err := s.CheckCache(context.Background(), lease.JobID, lease.Token, environment, random, after(1))
	if err != nil {
		t.Fatalf("CheckCache: %v", err)
	}
	return response
}

func complete(t *testing.T, s *store.Store, lease *api.Lease, result api.JobResult, logHash string) {
	t.Helper()
	if _, err := s.CompleteJob(context.Background(), lease.JobID, lease.Token, result, logHash, after(2)); err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}
}

// lookup submits the spec, leases its one job and asks the cache about it.
// It returns the regression id, the lease and the cache's answer.
func lookup(t *testing.T, s *store.Store, spec *api.RegressionSpec, environment api.CacheEnvironment, random func() float64) (int64, *api.Lease, api.CacheLookupResponse) {
	t.Helper()
	regressionID := submitSpec(t, s, spec)
	lease := claim(t, s, "worker-a", startTime)
	if lease.RegressionID != regressionID {
		t.Fatalf("leased a job of regression %d, want %d; an earlier job was left unfinished", lease.RegressionID, regressionID)
	}
	return regressionID, lease, checkCache(t, s, lease, environment, random)
}

// runAndReport does what a worker does with a job: ask the cache, and if the
// answer is not a hit, run (here: use the given result) and report. It
// returns the regression id, the job id and the cache's answer.
func runAndReport(t *testing.T, s *store.Store, spec *api.RegressionSpec, environment api.CacheEnvironment, result api.JobResult, logHash string) (int64, int64, api.CacheLookupResponse) {
	t.Helper()
	regressionID, lease, response := lookup(t, s, spec, environment, neverAudit)
	if response.Outcome != api.CacheHit {
		complete(t, s, lease, result, logHash)
	}
	return regressionID, lease.JobID, response
}

// warmCache runs rand_alu seed 1 once so that its passing result is stored,
// and returns the key it is stored under.
func warmCache(t *testing.T, s *store.Store) string {
	t.Helper()
	environment := testEnvironment()
	_, _, response := runAndReport(t, s, oneJob("rand_alu", 1), environment, passFrom(environment), "log-of-the-first-run")
	if response.Outcome != api.CacheMiss {
		t.Fatalf("first run of a job: cache said %q, want miss", response.Outcome)
	}
	return response.CacheKey
}

func regressionStatus(t *testing.T, s *store.Store, regressionID int64) api.RegressionStatus {
	t.Helper()
	status, err := s.RegressionStatus(context.Background(), regressionID, after(10))
	if err != nil {
		t.Fatalf("RegressionStatus: %v", err)
	}
	return status
}

func cacheEntry(t *testing.T, s *store.Store, key string) api.CacheEntry {
	t.Helper()
	entry, err := s.CacheEntry(context.Background(), key)
	if err != nil {
		t.Fatalf("CacheEntry: %v", err)
	}
	return entry
}

// ------------------------------------------------------------ hits

func TestSecondRunOfTheSameJobIsACacheHit(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	firstRegression, firstJob, first := runAndReport(t, s, oneJob("rand_alu", 1), environment, passFrom(environment), "log-of-the-first-run")
	if first.Outcome != api.CacheMiss {
		t.Fatalf("first run: cache said %q, want miss", first.Outcome)
	}
	if status := regressionStatus(t, s, firstRegression); status.CacheMisses != 1 || status.CacheStored != 1 || status.CacheHits != 0 {
		t.Errorf("first regression: %+v, want 1 miss, 1 stored", status)
	}

	secondRegression, secondJob, second := runAndReport(t, s, oneJob("rand_alu", 1), environment, api.JobResult{}, "")
	if second.Outcome != api.CacheHit {
		t.Fatalf("second run: cache said %q, want hit", second.Outcome)
	}
	if second.CacheKey != first.CacheKey || len(second.CacheKey) != 64 {
		t.Errorf("keys: %q then %q, want the same SHA-256", first.CacheKey, second.CacheKey)
	}

	// The hit finished the job by itself, with the stored result and log.
	detail := getJob(t, s, secondJob)
	if detail.Job.State != api.JobDone || detail.Job.Status != harness.StatusPass || detail.Job.CacheOutcome != api.CacheHit {
		t.Errorf("job after a hit: state=%q status=%q cache=%q", detail.Job.State, detail.Job.Status, detail.Job.CacheOutcome)
	}
	if len(detail.Attempts) != 1 || detail.Attempts[0].Result == nil {
		t.Fatalf("attempts after a hit: %+v", detail.Attempts)
	}
	attempt := detail.Attempts[0]
	if attempt.LogHash != "log-of-the-first-run" {
		t.Errorf("the hit points at log %q, want the stored log", attempt.LogHash)
	}
	if attempt.Result.Cycles != 1003 || attempt.Result.OutputHash != "output-of-the-first-run" || attempt.Result.CycleBudget != 1000 {
		t.Errorf("the hit's result differs from the stored one: %+v", attempt.Result)
	}
	if attempt.Result.WallSeconds != 0 || attempt.CacheStored {
		t.Errorf("a hit ran nothing and stores nothing; got wall=%v stored=%t", attempt.Result.WallSeconds, attempt.CacheStored)
	}
	if status := regressionStatus(t, s, secondRegression); status.CacheHits != 1 || status.CacheMisses != 0 || !status.Finished || status.Passed != 1 {
		t.Errorf("second regression: %+v, want 1 hit, finished, passed", status)
	}

	// The entry remembers what it was computed from and where it came from.
	entry := cacheEntry(t, s, first.CacheKey)
	if entry.State != api.CacheEntryValid || entry.SourceJobID != firstJob || entry.Inputs == nil {
		t.Fatalf("entry: %+v", entry)
	}
	if entry.Inputs.Test != "rand_alu" || entry.Inputs.Seed != 1 || entry.Inputs.ImageDigest != environment.ImageDigest ||
		entry.Inputs.ModelFingerprint != environment.ModelFingerprint {
		t.Errorf("entry inputs: %+v", entry.Inputs)
	}
}

// A hit completes the job once. Asking again with the same lease, as a worker
// does when it did not see the reply, gives the same answer and changes
// nothing.
func TestCacheHitIsRecordedOnce(t *testing.T) {
	s := storetest.Open(t)
	warmCache(t, s)
	regressionID, lease, response := lookup(t, s, oneJob("rand_alu", 1), testEnvironment(), neverAudit)
	if response.Outcome != api.CacheHit {
		t.Fatalf("cache said %q, want hit", response.Outcome)
	}

	again := checkCache(t, s, lease, testEnvironment(), neverAudit)
	if again.Outcome != api.CacheHit || again.CacheKey != response.CacheKey {
		t.Errorf("repeated lookup: %+v, want the same hit", again)
	}
	attempts, err := s.ListAttempts(context.Background(), regressionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 1 || attempts[0].Outcome != api.AttemptCompleted {
		t.Errorf("attempts: %+v, want exactly one, completed", attempts)
	}
	if status := regressionStatus(t, s, regressionID); status.CacheHits != 1 || status.Done != 1 {
		t.Errorf("status: %+v", status)
	}
}

func TestCacheLookupNeedsTheCurrentLease(t *testing.T) {
	s := storetest.Open(t)
	warmCache(t, s)
	submitSpec(t, s, oneJob("rand_alu", 1))
	stale := claim(t, s, "worker-a", startTime)

	_, err := s.CheckCache(context.Background(), stale.JobID, "not-the-token", testEnvironment(), neverAudit, after(1))
	if !errors.Is(err, api.ErrLeaseLost) {
		t.Errorf("lookup with a wrong token: got %v, want ErrLeaseLost", err)
	}

	// After the lease expired and the job went to another worker, the first
	// worker cannot finish the job through the cache either.
	expire(t, s, after(11))
	claim(t, s, "worker-b", after(12))
	_, err = s.CheckCache(context.Background(), stale.JobID, stale.Token, testEnvironment(), neverAudit, after(13))
	if !errors.Is(err, api.ErrLeaseLost) {
		t.Errorf("lookup with an expired lease: got %v, want ErrLeaseLost", err)
	}
	if state := getJob(t, s, stale.JobID).Job.State; state != api.JobLeased {
		t.Errorf("job state is %q, want it still leased to worker-b", state)
	}
}

// ------------------------------------------------------------ the key

func TestOtherTestOrSeedIsAMiss(t *testing.T) {
	s := storetest.Open(t)
	warmCache(t, s) // rand_alu seed 1
	environment := testEnvironment()

	for _, spec := range []*api.RegressionSpec{oneJob("rand_alu", 2), oneJob("rand_mem", 1)} {
		_, _, response := runAndReport(t, s, spec, environment, passFrom(environment), "log")
		if response.Outcome != api.CacheMiss {
			t.Errorf("%s seed %d: cache said %q, want miss", spec.Tests[0], spec.Seeds.First, response.Outcome)
		}
	}
}

// A run with fault injection must never get a result from a run without it,
// and the other way round. Two fault configs that differ must not share
// results either.
func TestFaultInjectionIsPartOfTheKey(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	withoutFaultsKey := warmCache(t, s) // rand_alu seed 1, no fault injection

	faults := &harness.FaultConfig{
		Salt:          "example",
		Deterministic: harness.DeterministicFaults{Percent: 6, Kinds: []string{harness.FaultCPUTrap}},
	}
	withFaults := oneJob("rand_alu", 1)
	withFaults.Faults = faults

	_, _, response := runAndReport(t, s, withFaults, environment, passFrom(environment), "log-with-faults")
	if response.Outcome != api.CacheMiss {
		t.Fatalf("faults on, after a run with faults off: cache said %q, want miss", response.Outcome)
	}
	withFaultsKey := response.CacheKey
	if withFaultsKey == withoutFaultsKey {
		t.Fatal("faults on and faults off share a cache key")
	}

	// Each setting now has its own entry and finds only its own.
	_, offJob, off := runAndReport(t, s, oneJob("rand_alu", 1), environment, api.JobResult{}, "")
	if off.Outcome != api.CacheHit || off.CacheKey != withoutFaultsKey {
		t.Errorf("faults off: %+v, want a hit on the faults-off entry", off)
	}
	if logHash := getJob(t, s, offJob).Attempts[0].LogHash; logHash != "log-of-the-first-run" {
		t.Errorf("faults off got log %q, which belongs to the run with faults on", logHash)
	}
	_, onJob, on := runAndReport(t, s, withFaults, environment, api.JobResult{}, "")
	if on.Outcome != api.CacheHit || on.CacheKey != withFaultsKey {
		t.Errorf("faults on: %+v, want a hit on the faults-on entry", on)
	}
	if logHash := getJob(t, s, onJob).Attempts[0].LogHash; logHash != "log-with-faults" {
		t.Errorf("faults on got log %q, which belongs to the run with faults off", logHash)
	}

	// Any change to the fault settings is a different key again.
	otherSalt := oneJob("rand_alu", 1)
	otherSalt.Faults = &harness.FaultConfig{
		Salt:          "another",
		Deterministic: harness.DeterministicFaults{Percent: 6, Kinds: []string{harness.FaultCPUTrap}},
	}
	_, _, response = runAndReport(t, s, otherSalt, environment, passFrom(environment), "log")
	if response.Outcome != api.CacheMiss {
		t.Errorf("another fault salt: cache said %q, want miss", response.Outcome)
	}
}

func TestCycleBudgetIsPartOfTheKey(t *testing.T) {
	s := storetest.Open(t)
	// The first run has no override; the worker's manifest gives 1000.
	warmCache(t, s)

	// An override to another budget is a different job.
	longer := oneJob("rand_alu", 1)
	longer.CycleBudget = 2000
	longerEnvironment := testEnvironment()
	longerEnvironment.CycleBudget = 2000
	_, _, response := runAndReport(t, s, longer, longerEnvironment, passFrom(longerEnvironment), "log")
	if response.Outcome != api.CacheMiss {
		t.Errorf("budget 2000 after a run with 1000: cache said %q, want miss", response.Outcome)
	}

	// An override to the same number the manifest gives is the same job.
	same := oneJob("rand_alu", 1)
	same.CycleBudget = 1000
	_, _, response = runAndReport(t, s, same, testEnvironment(), api.JobResult{}, "")
	if response.Outcome != api.CacheHit {
		t.Errorf("explicit budget 1000 after a run with the default of 1000: cache said %q, want hit", response.Outcome)
	}
}

// The coordinator knows the regression's budget override. A worker that
// reports another budget is not running the job it was given.
func TestBudgetThatContradictsTheRegressionIsRejected(t *testing.T) {
	s := storetest.Open(t)
	spec := oneJob("rand_alu", 1)
	spec.CycleBudget = 5000
	submitSpec(t, s, spec)
	lease := claim(t, s, "worker-a", startTime)

	_, err := s.CheckCache(context.Background(), lease.JobID, lease.Token, testEnvironment(), neverAudit, after(1))
	if !errors.Is(err, api.ErrInvalidRequest) {
		t.Errorf("worker reports budget 1000 for a regression that sets 5000: got %v, want ErrInvalidRequest", err)
	}
}

func TestEveryPartOfTheEnvironmentIsPartOfTheKey(t *testing.T) {
	changes := map[string]func(environment *api.CacheEnvironment){
		"model fingerprint (a source file, a flag)": func(e *api.CacheEnvironment) { e.ModelFingerprint = strings.Repeat("ef", 32) },
		"simulator version":                         func(e *api.CacheEnvironment) { e.SimulatorVersion = "Verilator 5.053 2026-10-01 rev v5.053" },
		"worker image digest":                       func(e *api.CacheEnvironment) { e.ImageDigest = "sha256:" + strings.Repeat("01", 32) },
		"platform":                                  func(e *api.CacheEnvironment) { e.Platform = "linux/amd64" },
		"wall-clock timeout":                        func(e *api.CacheEnvironment) { e.TimeoutSeconds = 60 },
		"fault kinds of the testbench":              func(e *api.CacheEnvironment) { e.FaultKinds = e.FaultKinds[:1] },
	}
	for name, change := range changes {
		s := storetest.Open(t)
		warmCache(t, s)

		environment := testEnvironment()
		change(&environment)
		_, _, response := runAndReport(t, s, oneJob("rand_alu", 1), environment, passFrom(environment), "log")
		if response.Outcome != api.CacheMiss {
			t.Errorf("changed %s: cache said %q, want miss", name, response.Outcome)
		}
	}
}

// A key computed without one of its inputs would be shared by jobs that
// differ in that input, so the lookup is refused.
func TestIncompleteEnvironmentIsRejected(t *testing.T) {
	gaps := map[string]func(environment *api.CacheEnvironment){
		"no image digest":      func(e *api.CacheEnvironment) { e.ImageDigest = "" },
		"no model fingerprint": func(e *api.CacheEnvironment) { e.ModelFingerprint = "" },
		"no simulator version": func(e *api.CacheEnvironment) { e.SimulatorVersion = "" },
		"no platform":          func(e *api.CacheEnvironment) { e.Platform = "" },
		"no cycle budget":      func(e *api.CacheEnvironment) { e.CycleBudget = 0 },
		"no timeout":           func(e *api.CacheEnvironment) { e.TimeoutSeconds = 0 },
	}
	s := storetest.Open(t)
	warmCache(t, s)
	submitSpec(t, s, oneJob("rand_alu", 1))
	lease := claim(t, s, "worker-a", startTime)

	for name, gap := range gaps {
		environment := testEnvironment()
		gap(&environment)
		_, err := s.CheckCache(context.Background(), lease.JobID, lease.Token, environment, neverAudit, after(1))
		if !errors.Is(err, api.ErrInvalidRequest) {
			t.Errorf("%s: got %v, want ErrInvalidRequest", name, err)
		}
	}
	// The job is untouched and can still be run.
	if state := getJob(t, s, lease.JobID).Job.State; state != api.JobLeased {
		t.Errorf("job state after rejected lookups: %q, want leased", state)
	}
}

// ------------------------------------------------------------ what is stored

// Only a pass is stored. An error is an infrastructure problem; a failure
// may be flaky and will be looked at or rerun anyway.
func TestErrorsAndFailuresAreNeverCached(t *testing.T) {
	environment := testEnvironment()
	buildError := api.JobResult{
		Status:         harness.StatusError,
		FailureKind:    harness.FailureBuildFailed,
		FailureMessage: "%Error: [harness] model build failed",
		BuildRetries:   1,
	}
	harnessError := api.JobResult{
		Status:         harness.StatusError,
		FailureKind:    api.FailureHarnessError,
		FailureMessage: "%Error: [worker] could not run the test",
	}
	failure := passFrom(environment)
	failure.Status = harness.StatusFail
	failure.FailureKind = harness.FaultCPUTrap
	failure.FailureMessage = "%Error: [soc_tb] CPU trap"

	for name, result := range map[string]api.JobResult{
		"build error": buildError, "harness error": harnessError, "failure": failure,
	} {
		s := storetest.Open(t)
		regressionID, _, first := runAndReport(t, s, oneJob("rand_alu", 1), environment, result, "log")
		if first.Outcome != api.CacheMiss {
			t.Fatalf("%s: first run: cache said %q, want miss", name, first.Outcome)
		}
		if status := regressionStatus(t, s, regressionID); status.CacheStored != 0 {
			t.Errorf("%s: the result was stored in the cache", name)
		}
		if _, err := s.CacheEntry(context.Background(), first.CacheKey); !errors.Is(err, api.ErrNotFound) {
			t.Errorf("%s: a cache entry exists: %v", name, err)
		}

		// The same job again must run again.
		_, _, second := runAndReport(t, s, oneJob("rand_alu", 1), environment, passFrom(environment), "log")
		if second.Outcome != api.CacheMiss {
			t.Errorf("%s: second run: cache said %q, want miss", name, second.Outcome)
		}
	}
}

// The database itself refuses a usable cache entry that is not a pass,
// whatever the Go code does.
func TestDatabaseRefusesACacheEntryThatIsNotAPass(t *testing.T) {
	_, db := storetest.OpenWithDB(t)
	for _, status := range []string{"error", "fail", ""} {
		_, err := db.ExecContext(context.Background(), `
			INSERT INTO cache_entries (cache_key, state, status, created_at)
			VALUES ($1, 'valid', $2, $3)`,
			strings.Repeat("a", 64), status, startTime)
		if err == nil {
			t.Errorf("the database accepted a valid cache entry with status %q", status)
		}
	}
}

// The key describes the sources as they were when the cache was asked. If a
// file is edited before the run starts, the run used other sources, and its
// result must not be filed under the old key.
func TestResultFromOtherSourcesIsNotStoredUnderTheKey(t *testing.T) {
	environment := testEnvironment()
	otherModel := passFrom(environment)
	otherModel.ModelFingerprint = strings.Repeat("99", 32)
	otherBudget := passFrom(environment)
	otherBudget.CycleBudget = 4000

	for name, result := range map[string]api.JobResult{"another model": otherModel, "another cycle budget": otherBudget} {
		s := storetest.Open(t)
		regressionID, _, response := runAndReport(t, s, oneJob("rand_alu", 1), environment, result, "log")
		if status := regressionStatus(t, s, regressionID); status.CacheStored != 0 {
			t.Errorf("%s: the result was stored under a key computed from other inputs", name)
		}
		if _, err := s.CacheEntry(context.Background(), response.CacheKey); !errors.Is(err, api.ErrNotFound) {
			t.Errorf("%s: a cache entry exists: %v", name, err)
		}
	}
}

// Two jobs with the same key that both miss: the first result is stored and
// the second leaves it alone.
func TestFirstResultUnderAKeyWins(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	spec := &api.RegressionSpec{
		Name: "two regressions at once", Priority: api.PriorityNightly,
		Tests: []string{"rand_alu"}, Seeds: api.SeedRange{First: 1, Count: 1},
	}
	submitSpec(t, s, spec)
	submitSpec(t, s, spec)
	first := claim(t, s, "worker-a", startTime)
	second := claim(t, s, "worker-b", startTime)
	firstAnswer := checkCache(t, s, first, environment, neverAudit)
	secondAnswer := checkCache(t, s, second, environment, neverAudit)
	if firstAnswer.Outcome != api.CacheMiss || secondAnswer.Outcome != api.CacheMiss {
		t.Fatalf("both jobs should miss: %q, %q", firstAnswer.Outcome, secondAnswer.Outcome)
	}

	complete(t, s, first, passFrom(environment), "log-first")
	complete(t, s, second, passFrom(environment), "log-second")

	if entry := cacheEntry(t, s, firstAnswer.CacheKey); entry.LogHash != "log-first" || entry.SourceJobID != first.JobID {
		t.Errorf("entry: %+v, want the first result", entry)
	}
	if stored := getJob(t, s, second.JobID).Attempts[0].CacheStored; stored {
		t.Error("the second result is marked as stored")
	}
}

// ------------------------------------------------------------ bypass

func TestNoCacheRegressionNeitherReadsNorWrites(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	warmCache(t, s) // rand_alu seed 1 is stored

	// Reading: the stored result is not used.
	bypass := oneJob("rand_alu", 1)
	bypass.NoCache = true
	regressionID := submitSpec(t, s, bypass)
	lease := claim(t, s, "worker-a", startTime)
	if !lease.NoCache {
		t.Error("the lease does not tell the worker that the regression bypasses the cache")
	}
	// A worker normally does not ask at all; if it does, the answer is bypass.
	if response := checkCache(t, s, lease, environment, neverAudit); response.Outcome != api.CacheBypass {
		t.Errorf("lookup for a no-cache regression: %q, want bypass", response.Outcome)
	}
	complete(t, s, lease, passFrom(environment), "log")
	status := regressionStatus(t, s, regressionID)
	if status.CacheBypassed != 1 || status.CacheHits != 0 || status.CacheStored != 0 || !status.NoCache {
		t.Errorf("status: %+v, want 1 bypassed and nothing else", status)
	}

	// Writing: a job that only a no-cache regression ran is not in the cache.
	bypassNew := oneJob("rand_alu", 77)
	bypassNew.NoCache = true
	submitSpec(t, s, bypassNew)
	lease = claim(t, s, "worker-a", startTime)
	complete(t, s, lease, passFrom(environment), "log") // the worker did not ask the cache
	_, _, response := runAndReport(t, s, oneJob("rand_alu", 77), environment, passFrom(environment), "log")
	if response.Outcome != api.CacheMiss {
		t.Errorf("after a no-cache run of the same job: cache said %q, want miss", response.Outcome)
	}
}

// A lookup whose attempt then dies is not a cache outcome of the job.
func TestExpiredAttemptIsNotCountedAsACacheOutcome(t *testing.T) {
	s := storetest.Open(t)
	regressionID, _, response := lookup(t, s, oneJob("rand_alu", 1), testEnvironment(), neverAudit)
	if response.Outcome != api.CacheMiss {
		t.Fatalf("cache said %q, want miss", response.Outcome)
	}
	expire(t, s, after(11))

	status := regressionStatus(t, s, regressionID)
	if status.CacheMisses != 0 || status.CacheHits != 0 || status.CacheBypassed != 0 || status.CacheAudited != 0 {
		t.Errorf("status counts an expired attempt: %+v", status)
	}
}

// ------------------------------------------------------------ audit

func auditedJob(seed uint64, percent float64) *api.RegressionSpec {
	spec := oneJob("rand_alu", seed)
	spec.CacheAuditPercent = percent
	return spec
}

func TestAuditRerunsAHitAndRecordsAMatch(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	key := warmCache(t, s)

	regressionID, lease, response := lookup(t, s, auditedJob(1, 100), environment, neverAudit)
	if response.Outcome != api.CacheAudit {
		t.Fatalf("hit with 100%% audit: cache said %q, want audit", response.Outcome)
	}
	if state := getJob(t, s, lease.JobID).Job.State; state != api.JobLeased {
		t.Fatalf("an audited job must still be run; its state is %q", state)
	}

	// The re-run reproduces the stored result exactly.
	rerun := passFrom(environment)
	rerun.WallSeconds = 1.4 // run time is allowed to differ
	complete(t, s, lease, rerun, "log-of-the-rerun")

	status := regressionStatus(t, s, regressionID)
	if status.CacheAudited != 1 || status.AuditMatched != 1 || status.AuditMismatched != 0 || status.CacheHits != 0 {
		t.Errorf("status: %+v, want 1 audited, 1 matched", status)
	}
	if status.CacheAuditPercent != 100 {
		t.Errorf("status does not show the audit setting: %v", status.CacheAuditPercent)
	}
	job := getJob(t, s, lease.JobID).Job
	if job.CacheOutcome != api.CacheAudit || job.AuditOutcome != api.AuditMatch || job.Status != harness.StatusPass {
		t.Errorf("job: %+v", job)
	}
	// The entry stays, and it is still the original result.
	if entry := cacheEntry(t, s, key); entry.State != api.CacheEntryValid || entry.LogHash != "log-of-the-first-run" {
		t.Errorf("entry after a matching audit: %+v", entry)
	}
}

// The three ways a re-run can differ from the stored result. In each case
// the job gets the fresh result, the mismatch is reported, and the stored
// result is withdrawn.
func TestAuditMismatchIsReportedAndTheEntryWithdrawn(t *testing.T) {
	environment := testEnvironment()

	failed := passFrom(environment)
	failed.Status = harness.StatusFail
	failed.FailureKind = harness.FaultSimCrash
	failed.FailureMessage = "%Error: [harness] simulator terminated by signal: killed"
	otherCycles := passFrom(environment)
	otherCycles.Cycles = 1004
	otherOutput := passFrom(environment)
	otherOutput.OutputHash = "different-output"

	cases := []struct {
		name       string
		rerun      api.JobResult
		wantDetail string
	}{
		{"the re-run fails", failed, "stored result is pass, the re-run is fail (sim_crash)"},
		{"the re-run simulates another number of cycles", otherCycles, "stored result simulated 1003 cycles, the re-run 1004"},
		{"the re-run prints other output", otherOutput, "printed different output"},
	}
	for _, testCase := range cases {
		s := storetest.Open(t)
		key := warmCache(t, s)

		regressionID, lease, response := lookup(t, s, auditedJob(1, 100), environment, alwaysAudit)
		if response.Outcome != api.CacheAudit {
			t.Fatalf("%s: cache said %q, want audit", testCase.name, response.Outcome)
		}
		complete(t, s, lease, testCase.rerun, "log-of-the-rerun")

		status := regressionStatus(t, s, regressionID)
		if status.CacheAudited != 1 || status.AuditMismatched != 1 || status.AuditMatched != 0 {
			t.Errorf("%s: status %+v, want 1 audited, 1 mismatched", testCase.name, status)
		}
		job := getJob(t, s, lease.JobID).Job
		if job.AuditOutcome != api.AuditMismatch || !strings.Contains(job.AuditDetail, testCase.wantDetail) {
			t.Errorf("%s: job audit=%q detail=%q, want mismatch mentioning %q",
				testCase.name, job.AuditOutcome, job.AuditDetail, testCase.wantDetail)
		}
		// The job's own result is what the re-run found.
		if job.Status != testCase.rerun.Status {
			t.Errorf("%s: job status %q, want the re-run's %q", testCase.name, job.Status, testCase.rerun.Status)
		}

		entry := cacheEntry(t, s, key)
		if entry.State != api.CacheEntryQuarantined || !strings.Contains(entry.QuarantineReason, store.QuarantineAuditMismatch) {
			t.Errorf("%s: entry after a mismatch: state=%q reason=%q", testCase.name, entry.State, entry.QuarantineReason)
		}
		// The withdrawn result is not served again, and a later pass does
		// not put a result back under the key.
		for run := 1; run <= 2; run++ {
			_, _, later := runAndReport(t, s, oneJob("rand_alu", 1), environment, passFrom(environment), "log-later")
			if later.Outcome != api.CacheMiss {
				t.Errorf("%s: run %d after the mismatch: cache said %q, want miss", testCase.name, run, later.Outcome)
			}
		}
		if entry := cacheEntry(t, s, key); entry.State != api.CacheEntryQuarantined {
			t.Errorf("%s: a later pass replaced the quarantined entry", testCase.name)
		}
	}
}

// A re-run that ends in an infrastructure error cannot confirm or refute the
// stored result. The entry stays.
func TestAuditRerunThatErrorsIsInconclusive(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	key := warmCache(t, s)

	regressionID, lease, _ := lookup(t, s, auditedJob(1, 100), environment, alwaysAudit)
	buildError := api.JobResult{Status: harness.StatusError, FailureKind: harness.FailureBuildFailed, FailureMessage: "x"}
	complete(t, s, lease, buildError, "log")

	status := regressionStatus(t, s, regressionID)
	if status.AuditInconclusive != 1 || status.AuditMismatched != 0 || status.Errors != 1 {
		t.Errorf("status: %+v, want 1 inconclusive audit and the job an error", status)
	}
	if entry := cacheEntry(t, s, key); entry.State != api.CacheEntryValid {
		t.Errorf("an inconclusive audit withdrew the entry: %+v", entry)
	}
	_, _, later := runAndReport(t, s, oneJob("rand_alu", 1), environment, api.JobResult{}, "")
	if later.Outcome != api.CacheHit {
		t.Errorf("after an inconclusive audit: cache said %q, want hit", later.Outcome)
	}
}

// If a source file changed between the lookup and the re-run, the re-run
// tested other sources and cannot be compared with the stored result.
func TestAuditRerunOnOtherSourcesIsInconclusive(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	key := warmCache(t, s)

	regressionID, lease, _ := lookup(t, s, auditedJob(1, 100), environment, alwaysAudit)
	otherSources := passFrom(environment)
	otherSources.ModelFingerprint = strings.Repeat("99", 32)
	otherSources.Cycles = 5555
	complete(t, s, lease, otherSources, "log")

	if status := regressionStatus(t, s, regressionID); status.AuditInconclusive != 1 || status.AuditMismatched != 0 {
		t.Errorf("status: %+v, want 1 inconclusive audit", status)
	}
	if entry := cacheEntry(t, s, key); entry.State != api.CacheEntryValid {
		t.Errorf("the entry was withdrawn: %+v", entry)
	}
}

// cache_audit_percent is the chance that a hit is re-run.
func TestAuditPercentDecidesWhichHitsAreRerun(t *testing.T) {
	cases := []struct {
		percent float64
		random  float64
		want    string
	}{
		{percent: 5, random: 0.0499, want: api.CacheAudit},
		{percent: 5, random: 0.05, want: api.CacheHit},
		{percent: 5, random: 0.9, want: api.CacheHit},
		{percent: 100, random: 0.999999, want: api.CacheAudit},
		{percent: 0, random: 0, want: api.CacheHit}, // audits off
	}
	for _, testCase := range cases {
		s := storetest.Open(t)
		warmCache(t, s)
		random := func() float64 { return testCase.random }
		_, lease, response := lookup(t, s, auditedJob(1, testCase.percent), testEnvironment(), random)
		if response.Outcome != testCase.want {
			t.Errorf("audit %v%%, random value %v: cache said %q, want %q",
				testCase.percent, testCase.random, response.Outcome, testCase.want)
		}
		if response.Outcome == api.CacheAudit {
			complete(t, s, lease, passFrom(testEnvironment()), "log")
		}
	}
}

// With a real random source, about the requested share of hits is audited.
func TestAuditRateOverManyHits(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()
	const jobs = 400
	const percent = 25

	// Fill the cache with 400 jobs, then run them again with audits on.
	fill := &api.RegressionSpec{
		Name: "fill", Priority: api.PriorityNightly, Tests: []string{"rand_alu"}, Seeds: api.SeedRange{First: 1, Count: jobs},
	}
	submitSpec(t, s, fill)
	for i := 0; i < jobs; i++ {
		lease := claim(t, s, "worker-a", startTime)
		checkCache(t, s, lease, environment, neverAudit)
		complete(t, s, lease, passFrom(environment), "log")
	}

	audited := *fill
	audited.Name = "audited"
	audited.CacheAuditPercent = percent
	regressionID := submitSpec(t, s, &audited)
	// A fixed sequence: a simple linear congruential generator.
	state := uint32(12345)
	random := func() float64 {
		state = state*1664525 + 1013904223
		return float64(state>>8) / float64(1<<24)
	}
	for i := 0; i < jobs; i++ {
		lease := claim(t, s, "worker-a", startTime)
		if checkCache(t, s, lease, environment, random).Outcome == api.CacheAudit {
			complete(t, s, lease, passFrom(environment), "log")
		}
	}

	status := regressionStatus(t, s, regressionID)
	if status.CacheHits+status.CacheAudited != jobs || status.CacheMisses != 0 {
		t.Fatalf("status: %+v, want %d jobs that were all found in the cache", status, jobs)
	}
	// Expect 100 of 400; five standard deviations are 43.
	if status.CacheAudited < 57 || status.CacheAudited > 143 {
		t.Errorf("%d of %d hits were audited at %d%%, want about %d", status.CacheAudited, jobs, percent, jobs*percent/100)
	}
	if status.AuditMatched != status.CacheAudited {
		t.Errorf("%d audited but %d matched", status.CacheAudited, status.AuditMatched)
	}
	t.Logf("%d of %d hits audited at %d%%", status.CacheAudited, jobs, percent)
}

// An audit only ever applies to a hit.
func TestAMissIsNotAudited(t *testing.T) {
	s := storetest.Open(t)
	_, _, response := lookup(t, s, auditedJob(1, 100), testEnvironment(), alwaysAudit)
	if response.Outcome != api.CacheMiss {
		t.Errorf("empty cache with 100%% audit: cache said %q, want miss", response.Outcome)
	}
}

// ------------------------------------------------------------ quarantine

// A result that is later found to be flaky must leave the cache and must not
// come back, however often the job happens to pass afterwards.
func TestQuarantinedKeyIsNeverServedOrRefilled(t *testing.T) {
	s := storetest.Open(t)
	ctx := context.Background()
	environment := testEnvironment()
	key := warmCache(t, s)

	if err := s.QuarantineCacheKey(ctx, key, store.QuarantineFlaky, after(5)); err != nil {
		t.Fatalf("QuarantineCacheKey: %v", err)
	}
	entry := cacheEntry(t, s, key)
	if entry.State != api.CacheEntryQuarantined || entry.QuarantineReason != store.QuarantineFlaky || entry.QuarantinedAt == nil {
		t.Errorf("entry after quarantine: %+v", entry)
	}

	for run := 1; run <= 3; run++ {
		regressionID, _, response := runAndReport(t, s, oneJob("rand_alu", 1), environment, passFrom(environment), "log-later")
		if response.Outcome != api.CacheMiss {
			t.Errorf("run %d after quarantine: cache said %q, want miss", run, response.Outcome)
		}
		if status := regressionStatus(t, s, regressionID); status.CacheStored != 0 {
			t.Errorf("run %d after quarantine: its pass was stored", run)
		}
	}

	// A second quarantine keeps the first reason.
	if err := s.QuarantineCacheKey(ctx, key, "another reason", after(6)); err != nil {
		t.Fatalf("second QuarantineCacheKey: %v", err)
	}
	if reason := cacheEntry(t, s, key).QuarantineReason; reason != store.QuarantineFlaky {
		t.Errorf("reason after a second quarantine: %q", reason)
	}
}

// A job can be found flaky before anything was ever stored for it. The key
// must be blocked all the same.
func TestKeyCanBeQuarantinedBeforeAnythingIsStored(t *testing.T) {
	s := storetest.Open(t)
	environment := testEnvironment()

	// Learn the key from a first lookup, then mark it flaky before a result
	// arrives.
	_, lease, response := lookup(t, s, oneJob("rand_alu", 1), environment, neverAudit)
	if err := s.QuarantineCacheKey(context.Background(), response.CacheKey, store.QuarantineFlaky, after(1)); err != nil {
		t.Fatalf("QuarantineCacheKey: %v", err)
	}
	complete(t, s, lease, passFrom(environment), "log")

	if stored := getJob(t, s, lease.JobID).Attempts[0].CacheStored; stored {
		t.Error("a pass was stored under a quarantined key")
	}
	_, _, later := runAndReport(t, s, oneJob("rand_alu", 1), environment, passFrom(environment), "log")
	if later.Outcome != api.CacheMiss {
		t.Errorf("after quarantine: cache said %q, want miss", later.Outcome)
	}
}

func TestQuarantineRejectsSomethingThatIsNotAKey(t *testing.T) {
	s := storetest.Open(t)
	if err := s.QuarantineCacheKey(context.Background(), "abc", store.QuarantineFlaky, after(1)); !errors.Is(err, api.ErrInvalidRequest) {
		t.Errorf("got %v, want ErrInvalidRequest", err)
	}
}

func TestCacheableStatus(t *testing.T) {
	if !store.CacheableStatus(harness.StatusPass) {
		t.Error("a pass must be cacheable")
	}
	for _, status := range []string{harness.StatusFail, harness.StatusError, "", "flaky"} {
		if store.CacheableStatus(status) {
			t.Errorf("status %q must not be cacheable", status)
		}
	}
}
