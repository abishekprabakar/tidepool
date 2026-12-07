package dashboard_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/dashboard"
	"github.com/abishekprabakar/tidepool/internal/harness"
	"github.com/abishekprabakar/tidepool/internal/logstore"
	"github.com/abishekprabakar/tidepool/internal/store"
	"github.com/abishekprabakar/tidepool/internal/store/storetest"
)

var startTime = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

const leaseDuration = 10 * time.Second

// after returns a time the given number of seconds after the start.
func after(seconds int) time.Time {
	return startTime.Add(time.Duration(seconds) * time.Second)
}

// site is a dashboard on an empty database, with its store and log
// directory, served by a test HTTP server.
type site struct {
	store  *store.Store
	logs   *logstore.Store
	server *httptest.Server
}

func newSite(t *testing.T) *site {
	t.Helper()
	jobStore := storetest.Open(t)
	logs, err := logstore.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open log store: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pages, err := dashboard.New(jobStore, logs, logger, func() time.Time { return after(60) })
	if err != nil {
		t.Fatalf("dashboard.New: %v", err)
	}
	mux := http.NewServeMux()
	pages.Register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return &site{store: jobStore, logs: logs, server: server}
}

// get fetches a page and returns its status, headers and body. Runs of
// white space in the body are collapsed to one space, so that tests can look
// for a piece of markup without depending on how the template is indented.
func (s *site) get(t *testing.T, path string) (int, http.Header, string) {
	t.Helper()
	response, err := http.Get(s.server.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return response.StatusCode, response.Header, strings.Join(strings.Fields(string(body)), " ")
}

// page fetches a page that must be there and returns its body.
func (s *site) page(t *testing.T, path string) string {
	t.Helper()
	status, _, body := s.get(t, path)
	if status != http.StatusOK {
		t.Fatalf("GET %s: status %d, want 200\n%s", path, status, body)
	}
	return body
}

func requireContains(t *testing.T, body string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Errorf("the page does not contain %q", want)
		}
	}
}

func requireAbsent(t *testing.T, body string, unwanted ...string) {
	t.Helper()
	for _, piece := range unwanted {
		if strings.Contains(body, piece) {
			t.Errorf("the page contains %q", piece)
		}
	}
}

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

// The log of the failing runs. It contains markup, to show that the pages
// print a log as text.
const failingLog = `[harness] test=rand_alu seed=2 testbench=soc
[soc_tb] reset released at cycle 10
%Error: [soc_tb] CPU trap at cycle 16878 pc=0x00001098 insn=0x00000000
<script>alert("from the log")</script>
[harness] finished status=fail
`

const passingLog = "[harness] test=rand_alu\n[soc_tb] PASS\n"

func neverAudit() float64 { return 1 }

// seedRegression stores a regression of one test and five seeds and takes
// its jobs to five different places:
//
//	seed 1  passes, after a model build that needed two retries
//	seed 2  fails on every run: verdict fail
//	seed 3  fails once, then passes: verdict flaky
//	seed 4  is leased and has no result
//	seed 5  is still queued
//
// It returns the regression's id.
func seedRegression(t *testing.T, s *site, name string) int64 {
	t.Helper()
	ctx := context.Background()
	spec := &api.RegressionSpec{
		Name:     name,
		Priority: api.PriorityNightly,
		Tests:    []string{"rand_alu"},
		Seeds:    api.SeedRange{First: 1, Count: 5},
	}
	regressionID, err := s.store.CreateRegression(ctx, spec, store.SubmitOptions{MaxReruns: 2}, startTime)
	if err != nil {
		t.Fatalf("CreateRegression: %v", err)
	}
	failHash, err := s.logs.Put([]byte(failingLog))
	if err != nil {
		t.Fatalf("store log: %v", err)
	}
	passHash, err := s.logs.Put([]byte(passingLog))
	if err != nil {
		t.Fatalf("store log: %v", err)
	}

	environment := testEnvironment()
	for {
		lease, err := s.store.ClaimJob(ctx, "worker-0123456789abcdef", after(2), leaseDuration)
		if err != nil || lease == nil {
			t.Fatalf("ClaimJob: %+v, %v", lease, err)
		}
		if lease.Seed == 4 {
			return regressionID // left leased; seed 5 stays queued
		}
		if _, err := s.store.CheckCache(ctx, lease.JobID, lease.Token, environment, neverAudit, after(3)); err != nil {
			t.Fatalf("CheckCache: %v", err)
		}

		result := api.JobResult{
			Status:           harness.StatusPass,
			Cycles:           1234567,
			WallSeconds:      0.75,
			CycleBudget:      environment.CycleBudget,
			OutputHash:       "output",
			ModelFingerprint: environment.ModelFingerprint,
			ModelReused:      true,
		}
		logHash := passHash
		if lease.Seed == 1 {
			result.ModelReused = false
			result.BuildSeconds = 12
			result.BuildRetries = 2
		}
		fails := lease.Seed == 2 || (lease.Seed == 3 && lease.Run == 1)
		if fails {
			result.Status = harness.StatusFail
			result.FailureKind = harness.FaultCPUTrap
			result.FailureMessage = "%Error: [soc_tb] CPU trap at cycle 16878 pc=0x00001098 insn=0x00000000"
			result.ExitCode = 1
			logHash = failHash
		}
		if _, err := s.store.CompleteJob(ctx, lease.JobID, lease.Token, result, logHash, after(4)); err != nil {
			t.Fatalf("CompleteJob: %v", err)
		}
	}
}

// jobWithSeed returns the job of a regression that has the given seed.
func jobWithSeed(t *testing.T, s *site, regressionID int64, seed uint64) api.Job {
	t.Helper()
	jobs, err := s.store.ListJobs(context.Background(), regressionID)
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range jobs {
		if job.Seed == seed {
			return job
		}
	}
	t.Fatalf("no job with seed %d", seed)
	return api.Job{}
}

func TestIndexOfAnEmptyDatabaseSaysHowToStart(t *testing.T) {
	s := newSite(t)
	body := s.page(t, "/")
	requireContains(t, body, "No regressions yet", "tidepool submit")
}

func TestIndexListsRegressionsWithTheirCounts(t *testing.T) {
	s := newSite(t)
	regressionID := seedRegression(t, s, "nightly soc")
	body := s.page(t, "/")

	requireContains(t, body,
		`href="/regressions/`+itoa(regressionID)+`"`,
		"nightly soc",
		"<span>running</span>", // one job is leased and one queued
		`data-live-url="/?fragment=1"`,
		// The bar has a column to itself and the count of done jobs stands
		// in the next one, right after it.
		`<th colspan="2">Progress</th>`,
		`</svg></td> <td class="bar-caption">3 of 5</td>`,
	)
}

// A count of failed jobs above zero is tinted red and a count of flaky jobs
// amber. Every zero is dimmed in the same way, whatever it counts: a count,
// a percentage, or a figure in a tile.
func TestFailuresAreTintedAndZerosAreDimmed(t *testing.T) {
	s := newSite(t)
	regressionID := seedRegression(t, s, "nightly soc")

	// The list of regressions: one failed, one flaky, no errors, and no job
	// was answered from the cache.
	index := s.page(t, "/")
	requireContains(t, index,
		`<td class="num"><span class="figure-fail">1</span></td>`,
		`<td class="num"><span class="figure-flaky">1</span></td>`,
		`<td class="num"><span class="dim">0</span></td>`,
		`<td class="num"><span class="dim">0.0%</span></td>`,
	)
	requireAbsent(t, index, `<td class="num">0</td>`, `<td class="num">0.0%</td>`)

	// The regression's page: the legend, the tiles and the table of tests.
	page := s.page(t, "/regressions/"+itoa(regressionID))
	requireContains(t, page,
		`<span class="legend-count"><span class="figure-fail">1</span></span>`,
		`<span class="legend-count"><span class="figure-flaky">1</span></span>`,
		`<dd class="tile-value dim">0.0%</dd>`,
		`<dd class="tile-value dim">0</dd>`,
		// rand_alu: three runs with a verdict, one passed, one failed, one
		// flaky, no errors, no cache hits.
		`<td class="num">3</td> <td class="num">1</td>`+
			` <td class="num"><span class="figure-fail">1</span></td>`+
			` <td class="num"><span class="figure-flaky">1</span></td>`+
			` <td class="num">33.3%</td>`+
			` <td class="num"><span class="dim">0</span></td>`+
			` <td class="num"><span class="dim">0</span></td>`,
	)
	requireAbsent(t, page, `<td class="num">0</td>`, `<dd class="tile-value">0</dd>`, `<dd class="tile-value">0.0%</dd>`)

	// A regression in which nothing failed has no tint anywhere.
	clean := newSite(t)
	cleanID := seedPassingRegression(t, clean)
	for _, path := range []string{"/", "/regressions/" + itoa(cleanID), "/tests"} {
		requireAbsent(t, clean.page(t, path), "figure-fail", "figure-flaky")
	}
}

func TestRegressionPageShowsProgressCountsAndCacheRate(t *testing.T) {
	s := newSite(t)
	regressionID := seedRegression(t, s, "nightly soc")
	body := s.page(t, "/regressions/"+itoa(regressionID))

	requireContains(t, body,
		// The legend of the progress bar: one job in each place.
		`<span class="legend-label">Passed</span><span class="legend-count">1</span>`,
		`<span class="legend-label">Flaky</span><span class="legend-count"><span class="figure-flaky">1</span></span>`,
		`<span class="legend-label">Failed</span><span class="legend-count"><span class="figure-fail">1</span></span>`,
		`<span class="legend-label">Errors</span><span class="legend-count"><span class="dim">0</span></span>`,
		`<span class="legend-label">Running</span><span class="legend-count">1</span>`,
		`<span class="legend-label">Queued</span><span class="legend-count">1</span>`,
		// Three jobs asked the cache and none was answered from it.
		`<dt>Cache hit rate</dt> <dd class="tile-value dim">0.0%</dd> <dd class="tile-detail">0 hits, 3 misses</dd>`,
		`<dt>Jobs done</dt> <dd class="tile-value">3</dd> <dd class="tile-detail">of 5</dd>`,
		// The page refreshes itself while the regression runs.
		`data-live-url="/regressions/`+itoa(regressionID)+`?fragment=1"`,
	)
	requireAbsent(t, body, "data-finished")
}

// Retries are not hidden: the build retries and the reruns of a regression
// have their own figures, shown whether or not they are zero.
func TestRegressionPageShowsRetries(t *testing.T) {
	s := newSite(t)
	regressionID := seedRegression(t, s, "nightly soc")
	body := s.page(t, "/regressions/"+itoa(regressionID))

	requireContains(t, body,
		`<dt>Build retries</dt> <dd class="tile-value">2</dd>`,
		// Seed 2 was run again twice and seed 3 once.
		`<dt>Reruns</dt> <dd class="tile-value">3</dd>`,
		`<dt>Expired leases</dt> <dd class="tile-value dim">0</dd>`,
		`<dt>Cache audit</dt> <dd class="tile-value">off</dd>`,
	)
}

func TestRegressionPageGroupsFailuresAndShowsTheFlakyRate(t *testing.T) {
	s := newSite(t)
	regressionID := seedRegression(t, s, "nightly soc")
	body := s.page(t, "/regressions/"+itoa(regressionID))

	failed := jobWithSeed(t, s, regressionID, 2)
	if failed.FailureSignature == "" {
		t.Fatal("the failed job has no signature")
	}
	requireContains(t, body,
		// One group holds both the failed and the flaky job: same cause.
		failed.FailureSignature,
		"1 failed", "1 flaky",
		"CPU trap at cycle &lt;n&gt;", // the message with the variable parts removed
		// Three jobs gave a verdict and one of them was flaky.
		`<td class="num">33.3%</td>`,
	)
}

func TestJobListCanBeFiltered(t *testing.T) {
	s := newSite(t)
	regressionID := seedRegression(t, s, "nightly soc")
	base := "/regressions/" + itoa(regressionID)
	passed := jobWithSeed(t, s, regressionID, 1)
	failed := jobWithSeed(t, s, regressionID, 2)
	queued := jobWithSeed(t, s, regressionID, 5)

	all := s.page(t, base)
	requireContains(t, all, jobLink(passed), jobLink(failed), jobLink(queued), "1–5 of 5")

	onlyFailed := s.page(t, base+"?show=fail")
	requireContains(t, onlyFailed, jobLink(failed), "1–1 of 1")
	requireAbsent(t, onlyFailed, jobLink(passed), jobLink(queued))

	onlyQueued := s.page(t, base+"?show=queued")
	requireContains(t, onlyQueued, jobLink(queued))
	requireAbsent(t, onlyQueued, jobLink(passed), jobLink(failed))

	// By failure signature: the failed and the flaky job share one.
	flaky := jobWithSeed(t, s, regressionID, 3)
	bySignature := s.page(t, base+"?signature="+failed.FailureSignature)
	requireContains(t, bySignature, jobLink(failed), jobLink(flaky), "1–2 of 2")
	requireAbsent(t, bySignature, jobLink(passed))

	// The tabs carry the regression's counts. While the list is limited to
	// a signature those counts would not match it, so they are left out.
	requireContains(t, all,
		`All<span class="tab-count">5</span>`,
		`Failed<span class="tab-count"><span class="figure-fail">1</span></span>`,
		`Flaky<span class="tab-count"><span class="figure-flaky">1</span></span>`,
		`Errors<span class="tab-count"><span class="dim">0</span></span>`,
	)
	requireAbsent(t, bySignature, "tab-count")

	// A filter that is not known shows everything under the "All" tab, and
	// an offset past the end shows an empty list, not an error.
	unknown := s.page(t, base+"?show=nonsense")
	requireContains(t, unknown, "1–5 of 5", `aria-current="true">All<`)
	requireContains(t, s.page(t, base+"?offset=500"), "No jobs here.")
}

// Before a job has finished there is nothing to time, and the page shows a
// dash where a zero would be a claim. The same goes for simulation time when
// every job came from the cache.
func TestTimingsAreDashesUntilThereIsSomethingToTime(t *testing.T) {
	s := newSite(t)
	ctx := context.Background()
	spec := &api.RegressionSpec{
		Name:     "not started",
		Priority: api.PriorityNightly,
		Tests:    []string{"rand_alu"},
		Seeds:    api.SeedRange{First: 1, Count: 2},
	}
	regressionID, err := s.store.CreateRegression(ctx, spec, store.SubmitOptions{}, startTime)
	if err != nil {
		t.Fatal(err)
	}
	body := s.page(t, "/regressions/"+itoa(regressionID))
	requireContains(t, body,
		`<dt>Queue wait, median</dt> <dd class="tile-value dim">–</dd> <dd class="tile-detail">no job has finished yet</dd>`,
		`<dt>Simulation, median</dt> <dd class="tile-value dim">–</dd> <dd class="tile-detail">no job has run yet</dd>`,
		`<dt>Cache hit rate</dt> <dd class="tile-value dim">–</dd> <dd class="tile-detail">no job has asked yet</dd>`,
	)
	requireAbsent(t, body, `<td class="num">0 s</td>`)
}

func jobLink(job api.Job) string {
	return `<a href="/jobs/` + itoa(job.ID) + `">` + itoa(job.ID) + `</a>`
}

// The fragment the page refreshes itself with is the page's changing part
// alone, without the surrounding document.
func TestFragmentIsOnlyTheLivePart(t *testing.T) {
	s := newSite(t)
	regressionID := seedRegression(t, s, "nightly soc")

	for _, path := range []string{"/?fragment=1", "/regressions/" + itoa(regressionID) + "?fragment=1"} {
		body := s.page(t, path)
		requireContains(t, body, "nightly soc")
		requireAbsent(t, body, "<html", "<script", "topbar")
	}
}

func TestJobPageShowsRunsTimingsAndTheLog(t *testing.T) {
	s := newSite(t)
	regressionID := seedRegression(t, s, "nightly soc")
	failed := jobWithSeed(t, s, regressionID, 2)
	body := s.page(t, "/jobs/"+itoa(failed.ID))

	requireContains(t, body,
		"<span>fail</span>",
		harness.FaultCPUTrap,
		failed.FailureSignature,
		`<dt>Runs</dt> <dd class="tile-value">3</dd>`,
		// Leased two seconds after it was queued; three runs of 0.75 s.
		`<dt>Queue wait</dt> <dd class="tile-value">2.00 s</dd>`,
		`<dt>Simulation</dt> <dd class="tile-value">2.25 s</dd>`,
		`<dt>Cache</dt> <dd class="tile-value">miss</dd>`,
		"1,234,567", // cycles
		// The log, line by line, with the failing line marked.
		`<tr class="log-error"><td class="log-number">3</td><td class="log-text">%Error: [soc_tb] CPU trap at cycle 16878`,
		`<tr class="log-harness"><td class="log-number">1</td>`,
		// What the cache key was computed from.
		strings.Repeat("ab", 32),
		"Verilator 5.052",
	)
}

// A log is text from a simulation. Whatever it contains, the page prints it
// and the browser does not run it.
func TestLogContentIsEscaped(t *testing.T) {
	s := newSite(t)
	regressionID := seedRegression(t, s, `night <b>&</b> "day"`)
	failed := jobWithSeed(t, s, regressionID, 2)

	status, headers, body := s.get(t, "/jobs/"+itoa(failed.ID))
	if status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	requireContains(t, body, `&lt;script&gt;alert(&#34;from the log&#34;)&lt;/script&gt;`)
	requireAbsent(t, body, `<script>alert`, "night <b>")

	// And if something did slip through, the policy tells the browser to
	// run nothing that is not one of the dashboard's own files.
	policy := headers.Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'self'", "form-action 'none'", "frame-ancestors 'none'"} {
		if !strings.Contains(policy, want) {
			t.Errorf("Content-Security-Policy = %q, want it to contain %q", policy, want)
		}
	}
	if got := headers.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q", got)
	}

	// The regression's name is escaped everywhere it is shown.
	for _, path := range []string{"/", "/regressions/" + itoa(regressionID)} {
		page := s.page(t, path)
		requireContains(t, page, "night &lt;b&gt;&amp;&lt;/b&gt;")
		requireAbsent(t, page, "night <b>")
	}
}

func TestJobPageShowsTheLogOfTheRunAskedFor(t *testing.T) {
	s := newSite(t)
	regressionID := seedRegression(t, s, "nightly soc")
	flaky := jobWithSeed(t, s, regressionID, 3)

	// By default: the run the verdict is about, which is the failing one.
	first := s.page(t, "/jobs/"+itoa(flaky.ID))
	requireContains(t, first, "<span>flaky</span>", "of run 1", "CPU trap at cycle 16878",
		`href="/jobs/`+itoa(flaky.ID)+`?run=2#log"`)

	second := s.page(t, "/jobs/"+itoa(flaky.ID)+"?run=2")
	requireContains(t, second, "of run 2", "[soc_tb] PASS")
	requireAbsent(t, second, `class="log-error"`)

	// A run that never happened has no log; the page says so.
	requireContains(t, s.page(t, "/jobs/"+itoa(flaky.ID)+"?run=9"), "This run has no log yet.")
}

func TestJobPageOfAJobThatHasNotRun(t *testing.T) {
	s := newSite(t)
	regressionID := seedRegression(t, s, "nightly soc")
	queued := jobWithSeed(t, s, regressionID, 5)
	body := s.page(t, "/jobs/"+itoa(queued.ID))
	requireContains(t, body, "<span>queued</span>", "No worker has taken this job yet.", "This run has no log yet.",
		// Times that do not exist yet are dashes, not zeros.
		`<dt>Queue wait</dt> <dd class="tile-value dim">–</dd>`,
		`<dt>Simulation</dt> <dd class="tile-value dim">–</dd>`,
		`<dt>Turnaround</dt> <dd class="tile-value dim">–</dd>`,
	)

	// A job that is running has no times either: its queue wait is measured
	// to the lease that produces the first result, and there is none yet.
	leased := jobWithSeed(t, s, regressionID, 4)
	requireContains(t, s.page(t, "/jobs/"+itoa(leased.ID)), "<span>running</span>",
		`<dd class="tile-detail">1 lease</dd>`,
		`<dt>Queue wait</dt> <dd class="tile-value dim">–</dd>`, "known when the first run has a result",
		`<dt>Simulation</dt> <dd class="tile-value dim">–</dd>`,
		`<dt>Turnaround</dt> <dd class="tile-value dim">–</dd>`,
	)

	// A job with a result has all three.
	passed := jobWithSeed(t, s, regressionID, 1)
	requireAbsent(t, s.page(t, "/jobs/"+itoa(passed.ID)), `<dd class="tile-value dim">–</dd>`)
}

func TestBuildRetriesAreShownPerRun(t *testing.T) {
	s := newSite(t)
	regressionID := seedRegression(t, s, "nightly soc")
	passed := jobWithSeed(t, s, regressionID, 1)
	body := s.page(t, "/jobs/"+itoa(passed.ID))
	// Cycles, simulation, compile time, build retries.
	requireContains(t, body,
		`<td class="num">1,234,567</td> <td class="num">750 ms</td> <td class="num">12.0 s</td> <td class="num">2</td>`,
		"miss, stored",
		"a passing result",
	)
}

func TestTestsPageShowsEveryTest(t *testing.T) {
	s := newSite(t)
	seedRegression(t, s, "nightly soc")
	body := s.page(t, "/tests")
	requireContains(t, body, `<td class="mono">rand_alu</td>`, `<td class="num">33.3%</td>`)

	empty := newSite(t)
	requireContains(t, empty.page(t, "/tests"), "No finished jobs yet")
}

func TestWhatDoesNotExistIsNotFound(t *testing.T) {
	s := newSite(t)
	seedRegression(t, s, "nightly soc")
	paths := []string{
		"/regressions/999", "/regressions/abc", "/regressions/0", "/regressions/-1",
		"/jobs/999", "/jobs/abc", "/jobs/1%202",
		"/nothing", "/static/missing.css",
		"/static/", "/static", // the file server does not list its directory
	}
	for _, path := range paths {
		status, _, _ := s.get(t, path)
		if status != http.StatusNotFound {
			t.Errorf("GET %s: status %d, want 404", path, status)
		}
	}
	_, _, body := s.get(t, "/regressions/999")
	requireContains(t, body, "Not found", `href="/"`)
}

func TestStaticFilesAreServed(t *testing.T) {
	s := newSite(t)
	wantTypes := map[string]string{
		"/static/app.css": "text/css",
		"/static/app.js":  "javascript",
	}
	for path, wantType := range wantTypes {
		status, headers, body := s.get(t, path)
		if status != http.StatusOK || body == "" {
			t.Errorf("GET %s: status %d, %d bytes", path, status, len(body))
		}
		if got := headers.Get("Content-Type"); !strings.Contains(got, wantType) {
			t.Errorf("GET %s: Content-Type %q, want %s", path, got, wantType)
		}
	}
}

// The pages are read-only: nothing can be changed through the dashboard.
func TestPagesRefuseWrites(t *testing.T) {
	s := newSite(t)
	regressionID := seedRegression(t, s, "nightly soc")
	for _, path := range []string{"/", "/regressions/" + itoa(regressionID), "/tests"} {
		response, err := http.Post(s.server.URL+path, "text/plain", strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: status %d, want 405", path, response.StatusCode)
		}
	}
}

// seedPassingRegression stores a regression of one job that passed and
// returns its id. The job was queued at the start, leased after one second
// and finished after three.
func seedPassingRegression(t *testing.T, s *site) int64 {
	t.Helper()
	ctx := context.Background()
	spec := &api.RegressionSpec{
		Name:     "one job",
		Priority: api.PriorityPremerge,
		Tests:    []string{"sha_single"},
		Seeds:    api.SeedRange{First: 1, Count: 1},
	}
	regressionID, err := s.store.CreateRegression(ctx, spec, store.SubmitOptions{}, startTime)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := s.store.ClaimJob(ctx, "worker-a", after(1), leaseDuration)
	if err != nil || lease == nil {
		t.Fatalf("ClaimJob: %+v, %v", lease, err)
	}
	environment := testEnvironment()
	if _, err := s.store.CheckCache(ctx, lease.JobID, lease.Token, environment, neverAudit, after(1)); err != nil {
		t.Fatal(err)
	}
	logHash, err := s.logs.Put([]byte(passingLog))
	if err != nil {
		t.Fatal(err)
	}
	result := api.JobResult{
		Status: harness.StatusPass, Cycles: 10, WallSeconds: 1, CycleBudget: environment.CycleBudget,
		OutputHash: "output", ModelFingerprint: environment.ModelFingerprint,
	}
	if _, err := s.store.CompleteJob(ctx, lease.JobID, lease.Token, result, logHash, after(3)); err != nil {
		t.Fatal(err)
	}
	return regressionID
}

func TestFinishedRegressionStopsRefreshing(t *testing.T) {
	s := newSite(t)
	regressionID := seedPassingRegression(t, s)

	body := s.page(t, "/regressions/"+itoa(regressionID))
	requireContains(t, body, "<span>pass</span>", "data-finished", `<dt>Duration</dt> <dd class="tile-value">3.00 s</dd>`)
	requireAbsent(t, body, "data-live-url")
	requireAbsent(t, s.page(t, "/"), "data-live-url")
}
