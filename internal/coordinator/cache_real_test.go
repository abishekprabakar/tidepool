package coordinator_test

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/coordinator"
	"github.com/abishekprabakar/tidepool/internal/harness"
	"github.com/abishekprabakar/tidepool/internal/testrepo"
	"github.com/abishekprabakar/tidepool/internal/worker"
)

// A short cycle budget that works for both testbenches.
const realCycleBudget = 60000

// realStack is the whole system except for containers: Postgres, the
// coordinator over HTTP, and two workers that compile and simulate with
// Verilator. The workers use a private copy of the sources, which the test
// may edit.
type realStack struct {
	ts   *testServer
	root string // the private copy of dut/ and tb/
}

func newRealStack(t *testing.T) *realStack {
	t.Helper()
	if testing.Short() {
		t.Skip("needs Verilator; skipped in -short mode")
	}
	if _, err := exec.LookPath("verilator"); err != nil {
		t.Skip("verilator is not installed")
	}
	ts := newTestServer(t, coordinator.DefaultConfig()) // skips without a database

	repositoryRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	root := testrepo.Copy(t, repositoryRoot)
	builder, err := harness.NewBuilder(context.Background(), root, filepath.Join(t.TempDir(), "build"))
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	startWorkers(t, ts, 2, "sha256:image-of-this-test", func() worker.Runner {
		return harness.NewLiveRunner(builder)
	})
	return &realStack{ts: ts, root: root}
}

// everyTest is a regression of all eight tests with two seeds each.
func everyTest(name string) *api.RegressionSpec {
	return &api.RegressionSpec{
		Name:     name,
		Priority: api.PriorityNightly,
		Tests: []string{
			"rand_alu", "rand_mem", "rand_branch", "rand_mix",
			"sha_single", "sha_multi", "sha_boundary", "sha_bswap",
		},
		Seeds:       api.SeedRange{First: 1, Count: 2},
		CycleBudget: realCycleBudget,
	}
}

const (
	everyTestJobs = 16
	socJobs       = 8 // the four rand_* tests
	shaJobs       = 8 // the four sha_* tests
)

// outcomesByTestbench counts cache outcomes separately for the SoC tests and
// the SHA-256 tests of a finished regression.
func outcomesByTestbench(t *testing.T, ts *testServer, regressionID int64) (soc map[string]int, sha map[string]int) {
	t.Helper()
	jobs, err := ts.client.Jobs(context.Background(), regressionID)
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	soc = make(map[string]int)
	sha = make(map[string]int)
	for _, job := range jobs {
		if job.Status != harness.StatusPass {
			t.Errorf("job %d (%s seed %d) is %q: %s", job.ID, job.Test, job.Seed, job.Status, job.FailureMessage)
		}
		if strings.HasPrefix(job.Test, "sha_") {
			sha[job.CacheOutcome]++
		} else {
			soc[job.CacheOutcome]++
		}
	}
	return soc, sha
}

// logsByJob returns each job's log, keyed by test and seed.
func logsByJob(t *testing.T, ts *testServer, regressionID int64) map[string]string {
	t.Helper()
	ctx := context.Background()
	jobs, err := ts.client.Jobs(ctx, regressionID)
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	logs := make(map[string]string)
	for _, job := range jobs {
		log, err := ts.client.JobLog(ctx, job.ID)
		if err != nil {
			t.Fatalf("log of job %d: %v", job.ID, err)
		}
		logs[fmt.Sprintf("%s seed %d", job.Test, job.Seed)] = log
	}
	return logs
}

// The cache from end to end with real simulations: a second run is served
// from the cache, an RTL edit invalidates exactly the tests that depend on
// the edited file, and an edit to a file both testbenches use invalidates
// everything.
func TestRealCacheInvalidatesOnlyWhatDependsOnAnEditedFile(t *testing.T) {
	stack := newRealStack(t)
	ts := stack.ts

	// Run 1: nothing is cached yet.
	firstID, first := runToCompletion(t, ts, everyTest("cold"))
	if first.CacheMisses != everyTestJobs || first.CacheStored != everyTestJobs || first.Passed != everyTestJobs {
		t.Fatalf("cold run: %+v, want %d misses, all passed and stored", first, everyTestJobs)
	}

	// Run 2: nothing changed, so nothing runs, and every job has the log of
	// the first run.
	secondID, second := runToCompletion(t, ts, everyTest("warm"))
	if second.CacheHits != everyTestJobs || second.CacheMisses != 0 || second.Passed != everyTestJobs {
		t.Fatalf("warm run: %+v, want %d hits", second, everyTestJobs)
	}
	firstLogs := logsByJob(t, ts, firstID)
	for job, log := range logsByJob(t, ts, secondID) {
		if log != firstLogs[job] {
			t.Errorf("%s: the warm run's log differs from the cold run's", job)
		}
	}

	// Edit a file that only the SoC testbench uses.
	testrepo.AppendLine(t, stack.root, "dut/rv-secure-boot-soc/rtl/uart.v", "// edited by the cache test")
	thirdID, third := runToCompletion(t, ts, everyTest("after a UART edit"))
	soc, sha := outcomesByTestbench(t, ts, thirdID)
	if soc[api.CacheMiss] != socJobs || sha[api.CacheHit] != shaJobs {
		t.Errorf("after editing uart.v: SoC tests %v, SHA-256 tests %v; want %d SoC misses and %d SHA-256 hits",
			soc, sha, socJobs, shaJobs)
	}
	if third.CacheStored != socJobs {
		t.Errorf("after editing uart.v: %d results stored, want %d", third.CacheStored, socJobs)
	}

	// And the new SoC results are themselves cached.
	_, fourth := runToCompletion(t, ts, everyTest("warm again"))
	if fourth.CacheHits != everyTestJobs {
		t.Errorf("run after the UART edit was absorbed: %+v, want %d hits", fourth, everyTestJobs)
	}

	// Edit a header both testbenches include: everything is invalid.
	testrepo.AppendLine(t, stack.root, "tb/common/prng.h", "// edited by the cache test")
	_, fifth := runToCompletion(t, ts, everyTest("after a shared header edit"))
	if fifth.CacheMisses != everyTestJobs || fifth.CacheHits != 0 {
		t.Errorf("after editing prng.h: %+v, want %d misses", fifth, everyTestJobs)
	}
}

// Other things that must not share results, checked with real simulations:
// another cycle budget, fault injection switched on, and --no-cache.
func TestRealCacheSeparatesRunsThatDiffer(t *testing.T) {
	stack := newRealStack(t)
	ts := stack.ts
	_, cold := runToCompletion(t, ts, everyTest("cold"))
	if cold.CacheStored != everyTestJobs {
		t.Fatalf("cold run: %+v", cold)
	}

	otherBudget := everyTest("another cycle budget")
	otherBudget.CycleBudget = realCycleBudget + 5000
	if _, status := runToCompletion(t, ts, otherBudget); status.CacheMisses != everyTestJobs {
		t.Errorf("another cycle budget: %+v, want %d misses", status, everyTestJobs)
	}

	// Fault injection that selects no job at all: every job behaves exactly
	// as without it, and still none may reuse a result from a run without.
	withFaults := everyTest("fault injection on")
	withFaults.Faults = &harness.FaultConfig{Salt: "none selected"}
	if _, status := runToCompletion(t, ts, withFaults); status.CacheMisses != everyTestJobs || status.CacheHits != 0 {
		t.Errorf("fault injection on: %+v, want %d misses", status, everyTestJobs)
	}

	noCache := everyTest("no cache")
	noCache.NoCache = true
	if _, status := runToCompletion(t, ts, noCache); status.CacheBypassed != everyTestJobs || status.CacheHits != 0 {
		t.Errorf("no-cache run: %+v, want %d bypassed", status, everyTestJobs)
	}

	// After all that, the plain regression is still fully cached.
	if _, status := runToCompletion(t, ts, everyTest("warm")); status.CacheHits != everyTestJobs {
		t.Errorf("plain run at the end: %+v, want %d hits", status, everyTestJobs)
	}
}

// An audit of every hit, with real simulations. Real runs reproduce their
// stored results exactly (same cycle count, same testbench output), so all
// audits match. Then one stored result is falsified, as if the key had
// missed an input, and the audit finds it.
func TestRealAuditMatchesGoodEntriesAndFindsABadOne(t *testing.T) {
	stack := newRealStack(t)
	ts := stack.ts
	ctx := context.Background()
	_, cold := runToCompletion(t, ts, everyTest("cold"))
	if cold.CacheStored != everyTestJobs {
		t.Fatalf("cold run: %+v", cold)
	}

	auditAll := everyTest("audit everything")
	auditAll.CacheAuditPercent = 100
	auditID, audited := runToCompletion(t, ts, auditAll)
	if audited.CacheAudited != everyTestJobs || audited.AuditMatched != everyTestJobs || audited.AuditMismatched != 0 {
		jobs, _ := ts.client.Jobs(ctx, auditID)
		for _, job := range jobs {
			if job.AuditOutcome != api.AuditMatch {
				t.Logf("job %d (%s seed %d): audit %s: %s", job.ID, job.Test, job.Seed, job.AuditOutcome, job.AuditDetail)
			}
		}
		t.Fatalf("audit of good entries: %+v, want %d audited and all matched", audited, everyTestJobs)
	}

	// Falsify the stored result of one job: claim it simulated one cycle
	// more than it did.
	jobs, err := ts.client.Jobs(ctx, auditID)
	if err != nil {
		t.Fatal(err)
	}
	victim, err := ts.client.Job(ctx, jobs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	victimKey := victim.Attempts[0].CacheKey
	changed, err := ts.database.ExecContext(ctx,
		`UPDATE cache_entries SET cycles = cycles + 1 WHERE cache_key = $1`, victimKey)
	if err != nil {
		t.Fatalf("falsify cache entry: %v", err)
	}
	if rows, _ := changed.RowsAffected(); rows != 1 {
		t.Fatalf("falsified %d cache entries, want 1", rows)
	}

	auditAgain := everyTest("audit everything again")
	auditAgain.CacheAuditPercent = 100
	againID, again := runToCompletion(t, ts, auditAgain)
	if again.AuditMismatched != 1 || again.AuditMatched != everyTestJobs-1 {
		t.Fatalf("audit with one falsified entry: %+v, want 1 mismatch and %d matches", again, everyTestJobs-1)
	}
	againJobs, err := ts.client.Jobs(ctx, againID)
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range againJobs {
		isVictim := job.Test == victim.Job.Test && job.Seed == victim.Job.Seed
		if isVictim != (job.AuditOutcome == api.AuditMismatch) {
			t.Errorf("job %s seed %d: audit outcome %q", job.Test, job.Seed, job.AuditOutcome)
		}
	}
	entry, err := ts.client.CacheEntry(ctx, victimKey)
	if err != nil || entry.State != api.CacheEntryQuarantined {
		t.Errorf("the falsified entry: %+v (%v), want quarantined", entry, err)
	}
}
