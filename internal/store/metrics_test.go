package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/harness"
	"github.com/abishekprabakar/tidepool/internal/store"
	"github.com/abishekprabakar/tidepool/internal/store/storetest"
)

// runTimed takes the next queued job through one run at chosen times: leased
// at leaseSecond, cache asked at lookupSecond, result in at doneSecond (all
// seconds after the start time), with the given simulation time.
func runTimed(t *testing.T, s *store.Store, leaseSecond int, lookupSecond int, doneSecond int, simulationSeconds float64) *api.Lease {
	t.Helper()
	ctx := context.Background()
	environment := testEnvironment()
	lease, err := s.ClaimJob(ctx, "worker-a", after(leaseSecond), leaseDuration)
	if err != nil || lease == nil {
		t.Fatalf("ClaimJob: %+v, %v", lease, err)
	}
	if _, err := s.CheckCache(ctx, lease.JobID, lease.Token, environment, neverAudit, after(lookupSecond)); err != nil {
		t.Fatalf("CheckCache: %v", err)
	}
	result := passFrom(environment)
	result.WallSeconds = simulationSeconds
	if _, err := s.CompleteJob(ctx, lease.JobID, lease.Token, result, "log", after(doneSecond)); err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}
	return lease
}

// Queue wait, cache lookup and simulation time are recorded per job.
func TestJobTimingsAreRecorded(t *testing.T) {
	s := storetest.Open(t)
	regressionID := submit(t, s, []string{"rand_alu"}, 3) // queued at second 0

	// Job 1: leased at 2 s, cache answered at 3 s, result at 10 s, 6 s of
	// simulation. Job 2: leased at 4 s, cache answered at once, result at
	// 5 s, half a second of simulation. Job 3 is never taken.
	runTimed(t, s, 2, 3, 10, 6)
	runTimed(t, s, 4, 4, 5, 0.5)

	jobs, err := s.ListJobs(context.Background(), regressionID)
	if err != nil {
		t.Fatal(err)
	}
	wantFirst := [4]float64{2, 1, 6, 10}
	wantSecond := [4]float64{4, 0, 0.5, 5}
	for index, want := range [][4]float64{wantFirst, wantSecond} {
		job := jobs[index]
		got := [4]float64{job.QueueWaitSeconds, job.CacheLookupSeconds, job.SimulationSeconds, job.TurnaroundSeconds}
		if got != want {
			t.Errorf("job %d: queue wait, cache lookup, simulation, turnaround = %v, want %v", job.ID, got, want)
		}
	}
	if third := jobs[2]; third.QueueWaitSeconds != 0 || third.SimulationSeconds != 0 || third.TurnaroundSeconds != 0 {
		t.Errorf("a job that has not run has timings: %+v", third)
	}

	metrics, err := s.RegressionMetrics(context.Background(), regressionID)
	if err != nil {
		t.Fatalf("RegressionMetrics: %v", err)
	}
	want := api.RegressionMetrics{
		RegressionID: regressionID,
		Jobs:         2, // the third job has no result yet
		Workers:      1,
		QueueWait:    api.Distribution{Median: 3, P95: 3.9, Max: 4, Total: 6},
		CacheLookup:  api.Distribution{Median: 0.5, P95: 0.95, Max: 1, Total: 1},
		Simulation:   api.Distribution{Median: 3.25, P95: 5.725, Max: 6, Total: 6.5},
		Turnaround:   api.Distribution{Median: 7.5, P95: 9.75, Max: 10, Total: 15},
	}
	if !closeEnough(metrics, want) {
		t.Errorf("metrics:\n got  %+v\n want %+v", metrics, want)
	}
}

// closeEnough compares metrics with a small tolerance, because percentiles
// are interpolated in floating point.
func closeEnough(got api.RegressionMetrics, want api.RegressionMetrics) bool {
	if got.RegressionID != want.RegressionID || got.Jobs != want.Jobs || got.Workers != want.Workers {
		return false
	}
	pairs := [][2]api.Distribution{
		{got.QueueWait, want.QueueWait}, {got.CacheLookup, want.CacheLookup},
		{got.Simulation, want.Simulation}, {got.Turnaround, want.Turnaround},
	}
	for _, pair := range pairs {
		values := [][2]float64{
			{pair[0].Median, pair[1].Median}, {pair[0].P95, pair[1].P95},
			{pair[0].Max, pair[1].Max}, {pair[0].Total, pair[1].Total},
		}
		for _, value := range values {
			difference := value[0] - value[1]
			if difference < -1e-6 || difference > 1e-6 {
				return false
			}
		}
	}
	return true
}

// A job answered from the cache has a queue wait and a cache lookup time,
// but no simulation time, and it does not drag the simulation numbers of the
// jobs that ran towards zero.
func TestCacheHitsAreLeftOutOfTheSimulationTimings(t *testing.T) {
	s := storetest.Open(t)
	ctx := context.Background()
	warmCache(t, s) // rand_alu seed 1 is stored

	// Two jobs: seed 1 comes from the cache, seed 2 runs for 4 seconds.
	spec := &api.RegressionSpec{
		Name: "half cached", Priority: api.PriorityNightly, Tests: []string{"rand_alu"}, Seeds: api.SeedRange{First: 1, Count: 2},
	}
	regressionID := submitSpec(t, s, spec)
	hit, err := s.ClaimJob(ctx, "worker-a", after(1), leaseDuration)
	if err != nil || hit == nil {
		t.Fatalf("ClaimJob: %v", err)
	}
	response, err := s.CheckCache(ctx, hit.JobID, hit.Token, testEnvironment(), neverAudit, after(3))
	if err != nil || response.Outcome != api.CacheHit {
		t.Fatalf("CheckCache: %+v, %v; want a hit", response, err)
	}
	runTimed(t, s, 2, 2, 8, 4)

	jobs, err := s.ListJobs(ctx, regressionID)
	if err != nil {
		t.Fatal(err)
	}
	if cached := jobs[0]; cached.CacheLookupSeconds != 2 || cached.SimulationSeconds != 0 || cached.QueueWaitSeconds != 1 || cached.TurnaroundSeconds != 3 {
		t.Errorf("job answered from the cache: %+v, want 1 s queued, 2 s lookup, no simulation, done after 3 s", cached)
	}

	metrics, err := s.RegressionMetrics(ctx, regressionID)
	if err != nil {
		t.Fatal(err)
	}
	if metrics.Jobs != 2 {
		t.Errorf("metrics count %d jobs, want 2", metrics.Jobs)
	}
	if metrics.Simulation.Median != 4 || metrics.Simulation.Total != 4 {
		t.Errorf("simulation: %+v, want the one job that ran (4 s)", metrics.Simulation)
	}
	if metrics.CacheLookup.Total != 2 {
		t.Errorf("cache lookup total %v, want 2 (the hit took 2 s, the miss none)", metrics.CacheLookup.Total)
	}
}

// Compile time is reported apart from simulation time.
func TestBuildTimeIsTotalled(t *testing.T) {
	s := storetest.Open(t)
	ctx := context.Background()
	regressionID := submit(t, s, []string{"rand_alu"}, 2)

	compiled := passResult()
	compiled.ModelReused = false
	compiled.BuildSeconds = 5.5
	waited := passResult()
	waited.BuildWaitSeconds = 5.0
	for _, result := range []api.JobResult{compiled, waited} {
		lease := claim(t, s, "worker-a", startTime)
		if _, err := s.CompleteJob(ctx, lease.JobID, lease.Token, result, "log", after(6)); err != nil {
			t.Fatal(err)
		}
	}

	metrics, err := s.RegressionMetrics(ctx, regressionID)
	if err != nil {
		t.Fatal(err)
	}
	if metrics.BuildSecondsTotal != 5.5 || metrics.BuildWaitSecondsTotal != 5.0 {
		t.Errorf("build totals: %v compiling, %v waiting; want 5.5 and 5.0", metrics.BuildSecondsTotal, metrics.BuildWaitSecondsTotal)
	}
	jobs, err := s.ListJobs(ctx, regressionID)
	if err != nil {
		t.Fatal(err)
	}
	if jobs[0].BuildSeconds != 5.5 || jobs[1].BuildSeconds != 5.0 {
		t.Errorf("per-job build time: %v and %v, want 5.5 and 5.0", jobs[0].BuildSeconds, jobs[1].BuildSeconds)
	}
}

func TestMetricsOfAnUnknownRegressionAreNotFound(t *testing.T) {
	s := storetest.Open(t)
	if _, err := s.RegressionMetrics(context.Background(), 999); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("got %v, want ErrNotFound", err)
	}
}

func TestRegressionsAreListedNewestFirst(t *testing.T) {
	s := storetest.Open(t)
	ctx := context.Background()
	first := submit(t, s, []string{"rand_alu"}, 1)
	second := submit(t, s, []string{"rand_alu"}, 2)
	third := submit(t, s, []string{"rand_alu"}, 3)

	all, err := s.ListRegressions(ctx, 10, startTime)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[0].ID != third || all[1].ID != second || all[2].ID != first {
		t.Errorf("regressions listed: %+v, want ids %d, %d, %d", all, third, second, first)
	}
	if all[0].Jobs != 3 || all[2].Jobs != 1 {
		t.Errorf("job counts in the list: %d and %d, want 3 and 1", all[0].Jobs, all[2].Jobs)
	}

	limited, err := s.ListRegressions(ctx, 2, startTime)
	if err != nil || len(limited) != 2 || limited[0].ID != third {
		t.Errorf("with a limit of 2: %+v, %v", limited, err)
	}
}

// The job list of the dashboard: filters, a total and pages.
func TestJobsCanBeFilteredAndPaged(t *testing.T) {
	s := storetest.Open(t)
	ctx := context.Background()
	spec := &api.RegressionSpec{
		Name: "filters", Priority: api.PriorityNightly,
		Tests: []string{"rand_alu", "rand_mem"}, Seeds: api.SeedRange{First: 1, Count: 5},
	}
	regressionID := submitSpec(t, s, spec) // 10 jobs: alu/1, mem/1, alu/2, ...

	// Jobs 1 to 4: pass, trap, pass, trap. Job 5 is leased. The rest wait.
	trap := failureWith(harness.FaultCPUTrap, "%Error: [soc_tb] CPU trap at cycle 5 pc=0x00001098 insn=0x00000000")
	for _, result := range []api.JobResult{passResult(), trap, passResult(), trap} {
		finishNextJob(t, s, result)
	}
	claim(t, s, "worker-a", startTime)

	check := func(name string, filter store.JobFilter, wantTotal int) []api.Job {
		t.Helper()
		jobs, total, err := s.ListJobsPage(ctx, regressionID, filter, 100, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if total != wantTotal || len(jobs) != wantTotal {
			t.Errorf("%s: %d jobs listed, total %d; want %d", name, len(jobs), total, wantTotal)
		}
		return jobs
	}
	check("no filter", store.JobFilter{}, 10)
	check("passed", store.JobFilter{Status: harness.StatusPass}, 2)
	failed := check("failed", store.JobFilter{Status: harness.StatusFail}, 2)
	check("leased", store.JobFilter{State: api.JobLeased}, 1)
	check("queued", store.JobFilter{State: api.JobQueued}, 5)
	check("one test", store.JobFilter{Test: "rand_mem"}, 5)
	check("one test, failed", store.JobFilter{Test: "rand_mem", Status: harness.StatusFail}, 2)
	check("a status nothing has", store.JobFilter{Status: "flaky"}, 0)
	if len(failed) == 2 {
		check("by signature", store.JobFilter{Signature: failed[0].FailureSignature}, 2)
	}

	// Pages of four: 4, 4 and 2 jobs, in order, with the full total each time.
	var seen []int64
	for offset := 0; offset < 12; offset += 4 {
		page, total, err := s.ListJobsPage(ctx, regressionID, store.JobFilter{}, 4, offset)
		if err != nil {
			t.Fatal(err)
		}
		if total != 10 {
			t.Errorf("page at offset %d reports a total of %d, want 10", offset, total)
		}
		for _, job := range page {
			seen = append(seen, job.ID)
		}
	}
	if len(seen) != 10 {
		t.Fatalf("paging returned %d jobs, want 10", len(seen))
	}
	for index := 1; index < len(seen); index++ {
		if seen[index] <= seen[index-1] {
			t.Errorf("paging returned jobs out of order or twice: %v", seen)
			break
		}
	}
}

func TestCountersAddUpEverything(t *testing.T) {
	s := storetest.Open(t)
	ctx := context.Background()
	environment := testEnvironment()
	warmCache(t, s) // one job, a miss that is stored

	// A second regression: seed 1 is a hit, seed 2 fails once and passes on
	// the rerun (flaky), seed 3 is leased and expires.
	spec := &api.RegressionSpec{
		Name: "mixed", Priority: api.PriorityNightly, Tests: []string{"rand_alu"}, Seeds: api.SeedRange{First: 1, Count: 3},
	}
	submitWithReruns(t, s, spec)
	hit := claim(t, s, "worker-a", startTime)
	checkCache(t, s, hit, environment, neverAudit)
	flakyLease := claim(t, s, "worker-a", startTime)
	checkCache(t, s, flakyLease, environment, neverAudit)
	retried := trapFailure(environment)
	retried.BuildRetries = 1
	retried.WallSeconds = 2
	if _, err := s.CompleteJob(ctx, flakyLease.JobID, flakyLease.Token, retried, "log", after(2)); err != nil {
		t.Fatal(err)
	}
	rerun := claim(t, s, "worker-a", startTime) // the rerun is first in line
	if rerun.JobID != flakyLease.JobID {
		t.Fatalf("expected the rerun of job %d, got job %d", flakyLease.JobID, rerun.JobID)
	}
	pass := passFrom(environment)
	pass.WallSeconds = 3
	if _, err := s.CompleteJob(ctx, rerun.JobID, rerun.Token, pass, "log", after(3)); err != nil {
		t.Fatal(err)
	}
	claim(t, s, "worker-a", startTime) // seed 3
	expire(t, s, after(11))

	counters, err := s.Counters(ctx)
	if err != nil {
		t.Fatalf("Counters: %v", err)
	}
	if counters.Regressions != 2 {
		t.Errorf("regressions: %d, want 2", counters.Regressions)
	}
	if counters.JobsByState[api.JobDone] != 3 || counters.JobsByState[api.JobQueued] != 1 {
		t.Errorf("jobs by state: %v, want 3 done and 1 queued", counters.JobsByState)
	}
	if counters.JobsByVerdict[harness.StatusPass] != 2 || counters.JobsByVerdict["flaky"] != 1 {
		t.Errorf("jobs by verdict: %v, want 2 passed and 1 flaky", counters.JobsByVerdict)
	}
	if counters.CacheOutcomes[api.CacheHit] != 1 || counters.CacheOutcomes[api.CacheMiss] != 2 {
		t.Errorf("cache outcomes: %v, want 1 hit and 2 misses", counters.CacheOutcomes)
	}
	if counters.ExpiredLeases != 1 || counters.Reruns != 1 || counters.BuildRetries != 1 {
		t.Errorf("expired leases %d, reruns %d, build retries %d; want 1, 1, 1",
			counters.ExpiredLeases, counters.Reruns, counters.BuildRetries)
	}
	// 0.9 s for the warm-up job, 2 s and 3 s for the two runs of the flaky one.
	if difference := counters.SimulationSeconds - 5.9; difference < -1e-9 || difference > 1e-9 {
		t.Errorf("simulation seconds: %v, want 5.9", counters.SimulationSeconds)
	}
	// The warm-up's entry is valid; the flaky job's key is quarantined.
	if counters.CacheEntries[api.CacheEntryValid] != 1 || counters.CacheEntries[api.CacheEntryQuarantined] != 1 {
		t.Errorf("cache entries: %v, want 1 valid and 1 quarantined", counters.CacheEntries)
	}
}
