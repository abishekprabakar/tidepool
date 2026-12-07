package coordinator_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/coordinator"
	"github.com/abishekprabakar/tidepool/internal/flaky"
	"github.com/abishekprabakar/tidepool/internal/harness"
	"github.com/abishekprabakar/tidepool/internal/testrepo"
	"github.com/abishekprabakar/tidepool/internal/verify"
	"github.com/abishekprabakar/tidepool/internal/worker"
)

func trapReport(lease *api.Lease, cycle int) api.ResultReport {
	return api.ResultReport{
		LeaseToken: lease.Token,
		Result: api.JobResult{
			Status:         harness.StatusFail,
			FailureKind:    harness.FaultCPUTrap,
			FailureMessage: fmt.Sprintf("%%Error: [soc_tb] CPU trap at cycle %d pc=0x00001098 insn=0x00000000", cycle),
			ExitCode:       1,
		},
		Log: fmt.Sprintf("[soc_tb] running\n%%Error: [soc_tb] CPU trap at cycle %d pc=0x00001098 insn=0x00000000\n", cycle),
	}
}

func mustReport(t *testing.T, ts *testServer, lease *api.Lease, report api.ResultReport) {
	t.Helper()
	if err := ts.client.Report(context.Background(), lease.JobID, report); err != nil {
		t.Fatalf("Report: %v", err)
	}
}

// Three jobs driven by hand over HTTP: one fails three times, one fails and
// then passes, one passes. Status, triage and per-test statistics must tell
// them apart.
func TestFlakyDetectionTriageAndStatisticsOverHTTP(t *testing.T) {
	config := coordinator.DefaultConfig() // two reruns
	config.LeaseDuration = testLeaseDuration
	ts := newTestServer(t, config)
	ctx := context.Background()
	spec := &api.RegressionSpec{
		Name: "three jobs", Priority: api.PriorityPremerge, Tests: []string{"rand_alu"}, Seeds: api.SeedRange{First: 1, Count: 3},
	}
	regressionID := mustSubmit(t, ts, spec)

	// First runs, in queue order: seeds 1, 2, 3.
	seed1 := mustClaim(t, ts, "worker-a")
	seed2 := mustClaim(t, ts, "worker-a")
	seed3 := mustClaim(t, ts, "worker-a")
	if seed1.Run != 1 || seed2.Run != 1 || seed3.Run != 1 {
		t.Fatalf("first leases are for runs %d, %d, %d; want 1, 1, 1", seed1.Run, seed2.Run, seed3.Run)
	}
	mustReport(t, ts, seed1, trapReport(seed1, 100))
	mustReport(t, ts, seed2, trapReport(seed2, 200))
	mustReport(t, ts, seed3, passReport(seed3, "[soc_tb] PASS\n"))

	status := mustStatus(t, ts, regressionID)
	if status.Done != 1 || status.Queued != 2 || status.Failed != 0 || status.Finished {
		t.Fatalf("after the first runs: %+v, want 1 job done and 2 queued for a rerun", status)
	}

	// Reruns. Seed 1 keeps failing, seed 2 passes.
	rerun1 := mustClaim(t, ts, "worker-a")
	rerun2 := mustClaim(t, ts, "worker-a")
	if rerun1.JobID != seed1.JobID || rerun1.Run != 2 || rerun2.JobID != seed2.JobID || rerun2.Run != 2 {
		t.Fatalf("reruns: job %d run %d and job %d run %d; want jobs %d and %d, run 2",
			rerun1.JobID, rerun1.Run, rerun2.JobID, rerun2.Run, seed1.JobID, seed2.JobID)
	}
	mustReport(t, ts, rerun1, trapReport(rerun1, 300))
	mustReport(t, ts, rerun2, passReport(rerun2, "[soc_tb] PASS\n"))
	last := mustClaim(t, ts, "worker-a")
	if last.JobID != seed1.JobID || last.Run != 3 {
		t.Fatalf("third run: job %d run %d, want job %d run 3", last.JobID, last.Run, seed1.JobID)
	}
	mustReport(t, ts, last, trapReport(last, 400))

	status = mustStatus(t, ts, regressionID)
	if !status.Finished || status.Passed != 1 || status.Failed != 1 || status.Flaky != 1 || status.Reruns != 3 || status.MaxReruns != 2 {
		t.Errorf("final status: %+v, want 1 passed, 1 failed, 1 flaky, 3 reruns", status)
	}

	// The job list gives each job its verdict.
	jobs, err := ts.client.Jobs(ctx, regressionID)
	if err != nil {
		t.Fatal(err)
	}
	verdicts := []string{jobs[0].Status, jobs[1].Status, jobs[2].Status}
	if strings.Join(verdicts, " ") != "fail flaky pass" {
		t.Errorf("verdicts of seeds 1, 2, 3: %v, want fail flaky pass", verdicts)
	}
	if jobs[0].Runs != 3 || jobs[1].Runs != 2 || jobs[2].Runs != 1 {
		t.Errorf("runs of seeds 1, 2, 3: %d %d %d, want 3 2 1", jobs[0].Runs, jobs[1].Runs, jobs[2].Runs)
	}

	// Triage: the two traps are one cause, although they happened at
	// different cycles.
	groups, err := ts.client.FailureGroups(ctx, regressionID)
	if err != nil {
		t.Fatalf("FailureGroups: %v", err)
	}
	if len(groups) != 1 {
		t.Fatalf("%d failure groups, want 1: %+v", len(groups), groups)
	}
	group := groups[0]
	if group.Jobs != 2 || group.Failed != 1 || group.Flaky != 1 || group.FailureKind != harness.FaultCPUTrap {
		t.Errorf("group: %+v, want 2 jobs: 1 failed, 1 flaky", group)
	}
	if group.NormalizedMessage != "%Error: [soc_tb] CPU trap at cycle <n> pc=<hex> insn=<hex>" {
		t.Errorf("normalized message: %q", group.NormalizedMessage)
	}
	if group.ExampleJobID != seed1.JobID || !strings.Contains(group.ExampleMessage, "cycle 100") {
		t.Errorf("example: job %d %q, want job %d with its first failure", group.ExampleJobID, group.ExampleMessage, seed1.JobID)
	}
	// The example's log is the log of the failing run that the group shows.
	exampleLog, err := ts.client.JobLog(ctx, group.ExampleJobID)
	if err != nil || !strings.Contains(exampleLog, "CPU trap at cycle 100") {
		t.Errorf("example log: %q (%v)", exampleLog, err)
	}
	// So is the log of the flaky job: its failing run, not the pass.
	flakyLog, err := ts.client.JobLog(ctx, seed2.JobID)
	if err != nil || !strings.Contains(flakyLog, "CPU trap at cycle 200") {
		t.Errorf("log of the flaky job: %q (%v), want its failing run", flakyLog, err)
	}

	// The log of the passing rerun can be asked for by its run number.
	passLog, err := ts.client.JobRunLog(ctx, seed2.JobID, 2)
	if err != nil || passLog != "[soc_tb] PASS\n" {
		t.Errorf("log of run 2 of the flaky job: %q (%v), want the passing run's", passLog, err)
	}
	if _, err := ts.client.JobRunLog(ctx, seed2.JobID, 3); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("log of a run that never happened: got %v, want ErrNotFound", err)
	}

	// Flakiness rate: three runs of rand_alu, one of them flaky.
	want := api.TestStats{Test: "rand_alu", Runs: 3, Passed: 1, Failed: 1, Flaky: 1, FlakyRate: 1.0 / 3.0}
	for name, regression := range map[string]int64{"this regression": regressionID, "all regressions": 0} {
		stats, err := ts.client.TestStats(ctx, regression)
		if err != nil {
			t.Fatalf("TestStats: %v", err)
		}
		if len(stats) != 1 || stats[0] != want {
			t.Errorf("statistics for %s: %+v, want %+v", name, stats, want)
		}
	}

	attempts, err := ts.client.Attempts(ctx, regressionID)
	if err != nil {
		t.Fatal(err)
	}
	checkExactlyOnce(t, spec, status, jobs, attempts)
}

func TestTriageAndStatisticsOfAnUnknownRegressionAreNotFound(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	ctx := context.Background()
	if _, err := ts.client.FailureGroups(ctx, 999); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("failure groups of an unknown regression: %v", err)
	}
	if _, err := ts.client.TestStats(ctx, 999); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("test statistics of an unknown regression: %v", err)
	}
	// A regression that exists and has no failures gives an empty list.
	regressionID := mustSubmit(t, ts, singleJobSpec())
	groups, err := ts.client.FailureGroups(ctx, regressionID)
	if err != nil || len(groups) != 0 {
		t.Errorf("failure groups of a fresh regression: %+v, %v", groups, err)
	}
}

// scriptedRunner is a fake harness whose jobs behave by seed:
//
//	seed divisible by 5:   fails the first time it is ever run, passes after
//	seed with remainder 1 when divided by 7: always fails
//	any other seed:        always passes
type scriptedRunner struct {
	quickRunner

	mutex   sync.Mutex
	runsOf  map[string]int // how often each (test, seed) has been run
	allRuns int
}

func (r *scriptedRunner) Run(ctx context.Context, request harness.RunRequest) (harness.Result, error) {
	r.mutex.Lock()
	if r.runsOf == nil {
		r.runsOf = make(map[string]int)
	}
	key := fmt.Sprintf("%s/%d", request.Test, request.Seed)
	r.runsOf[key]++
	runNumber := r.runsOf[key]
	r.allRuns++
	r.mutex.Unlock()

	result, err := r.quickRunner.Run(ctx, request)
	if err != nil {
		return result, err
	}
	failsNow := request.Seed%7 == 1 || (request.Seed%5 == 0 && runNumber == 1)
	if failsNow {
		result.Status = harness.StatusFail
		result.FailureKind = harness.FaultWatchdogTimeout
		result.FailureMessage = fmt.Sprintf("%%Error: [soc_tb] watchdog: no halt after %d cycles, last pc=0x00001098 loops_left=%d",
			1000+request.Seed, request.Seed)
		result.ExitCode = 1
		log := result.FailureMessage + "\n"
		if err := os.WriteFile(request.LogPath, []byte(log), 0o644); err != nil {
			return harness.Result{}, err
		}
	}
	return result, nil
}

func (r *scriptedRunner) totalRuns() int {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return r.allRuns
}

// Workers, coordinator and database for real, with a fake harness that has
// flaky and failing jobs. Two regressions in a row show the whole of flaky
// detection: reruns, verdicts, the quarantine of flaky jobs' cache keys, and
// the flakiness rate.
func TestFlakyJobsAreDetectedAndKeptOutOfTheCache(t *testing.T) {
	ts := newTestServer(t, coordinator.DefaultConfig())
	runner := &scriptedRunner{}
	startWorkers(t, ts, 3, "sha256:scripted-image", func() worker.Runner { return runner })
	ctx := context.Background()

	spec := &api.RegressionSpec{
		Name:     "first",
		Priority: api.PriorityNightly,
		Tests:    []string{"rand_alu", "rand_mem", "sha_single", "sha_multi"},
		Seeds:    api.SeedRange{First: 1, Count: 10},
	}
	// Per test, of seeds 1 to 10: seeds 5 and 10 are flaky, seeds 1 and 8
	// always fail, the other six pass.
	const (
		jobCount    = 40
		flakyJobs   = 8
		failingJobs = 8
		passingJobs = 24
	)

	firstID, first := runToCompletion(t, ts, spec)
	if first.Passed != passingJobs || first.Flaky != flakyJobs || first.Failed != failingJobs || first.Errors != 0 {
		t.Fatalf("first regression: %+v, want %d passed, %d flaky, %d failed", first, passingJobs, flakyJobs, failingJobs)
	}
	// A flaky job is run twice, a failing job three times.
	wantReruns := flakyJobs*1 + failingJobs*2
	if first.Reruns != wantReruns || runner.totalRuns() != jobCount+wantReruns {
		t.Errorf("first regression: %d reruns and %d runs in all, want %d and %d",
			first.Reruns, runner.totalRuns(), wantReruns, jobCount+wantReruns)
	}
	// Only the jobs that passed outright are in the cache.
	if first.CacheStored != passingJobs {
		t.Errorf("first regression stored %d results, want %d", first.CacheStored, passingJobs)
	}

	jobs, err := ts.client.Jobs(ctx, firstID)
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := ts.client.Attempts(ctx, firstID)
	if err != nil {
		t.Fatal(err)
	}
	checkExactlyOnce(t, spec, first, jobs, attempts)
	for _, job := range jobs {
		want := harness.StatusPass
		switch {
		case job.Seed%7 == 1:
			want = harness.StatusFail
		case job.Seed%5 == 0:
			want = flaky.VerdictFlaky
		}
		if job.Status != want {
			t.Errorf("job %d (%s seed %d): verdict %q, want %q", job.ID, job.Test, job.Seed, job.Status, want)
		}
	}

	// Every flaky job's cache key is quarantined.
	for _, job := range jobs {
		if job.Status != flaky.VerdictFlaky {
			continue
		}
		detail, err := ts.client.Job(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		entry, err := ts.client.CacheEntry(ctx, detail.Attempts[0].CacheKey)
		if err != nil {
			t.Errorf("flaky job %d: no cache row for its key: %v", job.ID, err)
			continue
		}
		if entry.State != api.CacheEntryQuarantined || !strings.HasPrefix(entry.QuarantineReason, "flaky") {
			t.Errorf("flaky job %d: cache entry state=%q reason=%q, want quarantined as flaky", job.ID, entry.State, entry.QuarantineReason)
		}
	}

	// All failures have one cause: the fake harness has one failure message,
	// with numbers that differ from job to job.
	groups, err := ts.client.FailureGroups(ctx, firstID)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].Jobs != flakyJobs+failingJobs || groups[0].Flaky != flakyJobs || groups[0].Failed != failingJobs {
		t.Errorf("failure groups: %+v, want one group of %d jobs", groups, flakyJobs+failingJobs)
	}

	// The second regression. The 24 passes come from the cache. The 8 jobs
	// that were flaky run again although they pass this time, because their
	// keys are quarantined; and their passes are not stored. The 8 failing
	// jobs run again, three times each, because failures are never cached.
	runsBefore := runner.totalRuns()
	second := *spec
	second.Name = "second"
	_, secondStatus := runToCompletion(t, ts, &second)
	if secondStatus.CacheHits != passingJobs || secondStatus.CacheMisses != flakyJobs+failingJobs {
		t.Errorf("second regression: %d hits and %d misses, want %d and %d",
			secondStatus.CacheHits, secondStatus.CacheMisses, passingJobs, flakyJobs+failingJobs)
	}
	if secondStatus.Passed != passingJobs+flakyJobs || secondStatus.Failed != failingJobs || secondStatus.Flaky != 0 {
		t.Errorf("second regression: %+v, want %d passed and %d failed", secondStatus, passingJobs+flakyJobs, failingJobs)
	}
	if secondStatus.CacheStored != 0 {
		t.Errorf("second regression stored %d results; passes of once-flaky jobs must stay out of the cache", secondStatus.CacheStored)
	}
	wantRuns := flakyJobs + failingJobs*3
	if got := runner.totalRuns() - runsBefore; got != wantRuns {
		t.Errorf("the harness ran %d jobs during the second regression, want %d", got, wantRuns)
	}

	// Flakiness rate per test over both regressions. Each test ran 10 jobs
	// in the first regression (2 of them flaky) and 4 in the second (the 2
	// once-flaky ones, which passed, and the 2 failing ones); its 6 cache
	// hits are not runs.
	stats, err := ts.client.TestStats(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(stats) != 4 {
		t.Fatalf("statistics for %d tests, want 4", len(stats))
	}
	for _, test := range stats {
		want := api.TestStats{Test: test.Test, Runs: 14, Passed: 8, Failed: 4, Flaky: 2, FlakyRate: 2.0 / 14.0, CacheHits: 6}
		if test != want {
			t.Errorf("statistics of %s:\n got  %+v\n want %+v", test.Test, test, want)
		}
	}
}

// Flaky detection with real simulations. One job has a fault injected on
// every run and fails three times: a real, repeatable failure. Another has a
// fault that fires on its first run only: it fails, passes when run again,
// and is flaky.
func TestRealFailingAndFlakyJobs(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Verilator; skipped in -short mode")
	}
	if _, err := exec.LookPath("verilator"); err != nil {
		t.Skip("verilator is not installed")
	}
	ts := newTestServer(t, coordinator.DefaultConfig()) // skips without a database
	ctx := context.Background()

	repositoryRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	root := testrepo.Copy(t, repositoryRoot)
	builder, err := harness.NewBuilder(ctx, root, filepath.Join(t.TempDir(), "build"))
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	// One worker, so the scripted random values are used in a known order.
	// A flaky fault fires when the value is below fail_probability (0.5):
	// the first run fails, every later run passes.
	runner := harness.NewLiveRunner(builder)
	var mutex sync.Mutex
	calls := 0
	runner.SetRandomFloat(func() float64 {
		mutex.Lock()
		defer mutex.Unlock()
		calls++
		if calls == 1 {
			return 0.1
		}
		return 0.9
	})
	startWorkers(t, ts, 1, "sha256:image-of-this-test", func() worker.Runner { return runner })

	// A repeatable failure: every job gets a corrupted digest.
	failing := &api.RegressionSpec{
		Name: "always fails", Priority: api.PriorityPremerge,
		Tests: []string{"sha_single"}, Seeds: api.SeedRange{First: 1, Count: 1},
		CycleBudget: realCycleBudget,
		Faults: &harness.FaultConfig{
			Salt:          "always",
			Deterministic: harness.DeterministicFaults{Percent: 100, Kinds: []string{harness.FaultScoreboardMismatch}},
		},
	}
	failingID, failingStatus := runToCompletion(t, ts, failing)
	if failingStatus.Failed != 1 || failingStatus.Flaky != 0 || failingStatus.Reruns != 2 {
		t.Fatalf("repeatable failure: %+v, want 1 failed job after 2 reruns", failingStatus)
	}
	groups, err := ts.client.FailureGroups(ctx, failingID)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].FailureKind != harness.FaultScoreboardMismatch ||
		!strings.Contains(groups[0].NormalizedMessage, "digest mismatch for message <n>") {
		t.Errorf("failure groups: %+v, want one digest mismatch group", groups)
	}
	log, err := ts.client.JobLog(ctx, groups[0].ExampleJobID)
	if err != nil || !strings.Contains(log, "digest mismatch") || !strings.Contains(log, "TB_RESULT status=fail") {
		t.Errorf("example log does not show the failure (%v):\n%s", err, log)
	}

	// A flaky failure: the simulator is killed on the first run only.
	flakySpec := &api.RegressionSpec{
		Name: "fails once", Priority: api.PriorityPremerge,
		Tests: []string{"sha_single"}, Seeds: api.SeedRange{First: 2, Count: 1},
		CycleBudget: realCycleBudget,
		Faults: &harness.FaultConfig{
			Salt:  "sometimes",
			Flaky: harness.FlakyFaults{Percent: 100, FailProbability: 0.5, Kinds: []string{harness.FaultSimCrash}},
		},
	}
	flakyID, flakyStatus := runToCompletion(t, ts, flakySpec)
	if flakyStatus.Flaky != 1 || flakyStatus.Failed != 0 || flakyStatus.Reruns != 1 {
		t.Fatalf("flaky failure: %+v, want 1 flaky job after 1 rerun", flakyStatus)
	}
	jobs, err := ts.client.Jobs(ctx, flakyID)
	if err != nil {
		t.Fatal(err)
	}
	detail, err := ts.client.Job(ctx, jobs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Job.FailureKind != harness.FailureSimCrash || len(detail.Attempts) != 2 {
		t.Fatalf("flaky job: kind %q, %d attempts; want sim_crash and 2", detail.Job.FailureKind, len(detail.Attempts))
	}
	// The fault injector's own record agrees: the job is in its flaky class,
	// the fault fired on the first run and not on the second.
	firstRun, secondRun := detail.Attempts[0].Result, detail.Attempts[1].Result
	if firstRun.Fault.Class != harness.FaultClassFlaky || !firstRun.Fault.Fired || secondRun.Fault.Fired {
		t.Errorf("fault record: first run %+v, second run %+v", firstRun.Fault, secondRun.Fault)
	}
	entry, err := ts.client.CacheEntry(ctx, detail.Attempts[0].CacheKey)
	if err != nil || entry.State != api.CacheEntryQuarantined {
		t.Errorf("cache entry of the flaky job: %+v (%v), want quarantined", entry, err)
	}

	attempts, err := ts.client.Attempts(ctx, flakyID)
	if err != nil {
		t.Fatal(err)
	}
	for _, problem := range verify.ExactlyOnce(flakyStatus, jobs, attempts) {
		t.Error(problem)
	}
}
