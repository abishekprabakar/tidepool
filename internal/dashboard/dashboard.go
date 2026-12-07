// Package dashboard serves the web pages of the coordinator: the list of
// regressions, one regression with its progress, failures and jobs, one job
// with its runs and log, and the per-test statistics.
//
// The pages are rendered on the server with html/template. A few lines of
// JavaScript refresh the page of a regression while it is running; without
// JavaScript the pages work the same, reloaded by hand.
package dashboard

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/logstore"
	"github.com/abishekprabakar/tidepool/internal/store"
)

//go:embed templates/*.html
var templateFiles embed.FS

//go:embed static/*
var staticFiles embed.FS

// How much the pages show at once.
const (
	regressionsListed = 50
	jobsPerPage       = 50
	groupsListed      = 10
)

// Dashboard renders the pages.
type Dashboard struct {
	store  *store.Store
	logs   *logstore.Store
	logger *slog.Logger
	now    func() time.Time

	// pages holds one template set per page: the shared layout plus that
	// page's own definitions.
	pages map[string]*template.Template
	// static is the stylesheet and the script.
	static fs.FS
}

// pageNames are the page templates in templates/. Each defines "title" and
// "content"; layout.html wraps them.
var pageNames = []string{"index", "regression", "job", "tests", "problem"}

// New parses the templates and returns a Dashboard. now is the clock used
// for elapsed times.
func New(jobStore *store.Store, logs *logstore.Store, logger *slog.Logger, now func() time.Time) (*Dashboard, error) {
	dashboard := &Dashboard{store: jobStore, logs: logs, logger: logger, now: now}
	functions := template.FuncMap{
		"count":    formatCount,
		"count64":  func(count uint64) string { return formatCount(int(count)) },
		"duration": formatDuration,
		"percent":  formatPercent,
		"quiet":    isQuiet,
		"time":     formatTime,
		// The clock is read through the dashboard, so that a test which
		// replaces it also changes what "ago" says.
		"ago":         func(t time.Time) string { return formatAgo(t, dashboard.now()) },
		"short":       shortHash,
		"outcome":     regressionKind,
		"jobKind":     jobKind,
		"attemptKind": attemptKind,
	}
	pages := make(map[string]*template.Template)
	for _, name := range pageNames {
		parsed, err := template.New("layout.html").Funcs(functions).ParseFS(templateFiles,
			"templates/layout.html", "templates/parts.html", "templates/"+name+".html")
		if err != nil {
			return nil, fmt.Errorf("parse dashboard template %q: %w", name, err)
		}
		pages[name] = parsed
	}
	dashboard.pages = pages

	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		return nil, fmt.Errorf("open dashboard static files: %w", err)
	}
	dashboard.static = static
	return dashboard, nil
}

// The words the pages use for the state of a regression, a job or a run.
// Each has its own icon in templates/parts.html.
const (
	kindPass    = "pass"
	kindFail    = "fail"
	kindFlaky   = "flaky"
	kindError   = "error"
	kindRunning = "running"
	kindQueued  = "queued"
	kindExpired = "expired"
)

// regressionKind sums a regression up in one word: running until its last
// job is done, then the worst thing that happened in it.
func regressionKind(status api.RegressionStatus) string {
	switch {
	case !status.Finished:
		return kindRunning
	case status.Failed > 0:
		return kindFail
	case status.Errors > 0:
		return kindError
	case status.Flaky > 0:
		return kindFlaky
	default:
		return kindPass
	}
}

// jobKind is a job's verdict once it has one, otherwise where it is.
func jobKind(job api.Job) string {
	switch job.State {
	case api.JobDone:
		return job.Status
	case api.JobLeased:
		return kindRunning
	default:
		return kindQueued
	}
}

// attemptKind is how one lease on a job ended.
func attemptKind(attempt api.Attempt) string {
	switch {
	case attempt.Outcome == api.AttemptExpired:
		return kindExpired
	case attempt.Outcome == api.AttemptCompleted && attempt.Result != nil:
		return attempt.Result.Status
	default:
		return kindRunning
	}
}

// view is what the layout is rendered with: the page's own data, and which
// section of the site it belongs to.
type view struct {
	Section string
	Page    any
}

// sections says which entry of the navigation each page belongs under.
var sections = map[string]string{
	"index":      "regressions",
	"regression": "regressions",
	"job":        "regressions",
	"tests":      "tests",
}

// SetClock replaces the dashboard's clock. It is meant for tests.
func (d *Dashboard) SetClock(now func() time.Time) {
	d.now = now
}

// Register adds the dashboard's routes to a mux.
func (d *Dashboard) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", d.handleIndex)
	mux.HandleFunc("GET /regressions/{id}", d.handleRegression)
	mux.HandleFunc("GET /jobs/{id}", d.handleJob)
	mux.HandleFunc("GET /tests", d.handleTests)
	mux.Handle("GET /static/", http.StripPrefix("/static/", filesOnly(http.FileServerFS(d.static))))
}

// filesOnly keeps a file server from listing directories: a request for a
// directory is answered as if nothing were there.
func filesOnly(files http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "" || strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		files.ServeHTTP(w, r)
	})
}

// render writes a page. With fragment set it writes only the page's "live"
// template: the part that changes while a regression runs, which the
// browser swaps in without reloading.
func (d *Dashboard) render(w http.ResponseWriter, r *http.Request, status int, page string, data any) {
	templates := d.pages[page]
	fragment := r.URL.Query().Get("fragment") != "" && templates.Lookup("live") != nil

	// The page is put together in memory first, so that a template that
	// fails gives an error and not the first half of a page.
	var body bytes.Buffer
	var err error
	if fragment {
		err = templates.ExecuteTemplate(&body, "live", data)
	} else {
		err = templates.ExecuteTemplate(&body, "layout.html", view{Section: sections[page], Page: data})
	}
	if err != nil {
		d.logger.Error("render dashboard page", "page", page, "error", err)
		http.Error(w, "the page could not be rendered; the coordinator's log has the details", http.StatusInternalServerError)
		return
	}

	header := w.Header()
	header.Set("Content-Type", "text/html; charset=utf-8")
	// The pages load nothing from other origins, use no inline script or
	// style and have no forms, so the browser can be told to refuse all of
	// those.
	header.Set("Content-Security-Policy", contentSecurityPolicy)
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Referrer-Policy", "same-origin")
	header.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if _, err := w.Write(body.Bytes()); err != nil {
		// The browser went away. There is nobody left to tell.
		return
	}
}

const contentSecurityPolicy = "default-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// problem is the data of the page shown when something cannot be displayed.
type problem struct {
	Title   string
	Message string
}

// fail writes the error page for an error from the store.
func (d *Dashboard) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, api.ErrNotFound) {
		d.render(w, r, http.StatusNotFound, "problem", problem{
			Title:   "Not found",
			Message: "There is no such regression or job. It may have been on a stack whose data was reset.",
		})
		return
	}
	if r.Context().Err() != nil {
		// The browser went away before the page was ready; there is nobody
		// to answer and nothing wrong to report.
		return
	}
	d.logger.Error("dashboard request failed", "path", r.URL.Path, "error", err)
	d.render(w, r, http.StatusInternalServerError, "problem", problem{
		Title:   "Something went wrong",
		Message: "The page could not be put together. The coordinator's log has the details.",
	})
}

// pathID reads the {id} part of the URL as a positive number.
func pathID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		return 0, false
	}
	return id, true
}

func (d *Dashboard) notFound(w http.ResponseWriter, r *http.Request) {
	d.fail(w, r, api.ErrNotFound)
}

// ------------------------------------------------------------ index

type indexPage struct {
	Regressions []regressionRow
	// LiveURL is set while a regression is running; the page then refreshes
	// itself from it.
	LiveURL string
}

type regressionRow struct {
	Status  api.RegressionStatus
	Bar     []segment
	HitRate string
}

func (d *Dashboard) handleIndex(w http.ResponseWriter, r *http.Request) {
	statuses, err := d.store.ListRegressions(r.Context(), regressionsListed, d.now())
	if err != nil {
		d.fail(w, r, err)
		return
	}
	page := indexPage{}
	for _, status := range statuses {
		page.Regressions = append(page.Regressions, regressionRow{
			Status:  status,
			Bar:     progressBar(status),
			HitRate: hitRate(status),
		})
		if !status.Finished {
			page.LiveURL = "/?fragment=1"
		}
	}
	d.render(w, r, http.StatusOK, "index", page)
}

// hitRate is the share of the jobs that asked the cache and were answered
// from it. An audited job counts as answered: the result was there.
func hitRate(status api.RegressionStatus) string {
	asked := status.CacheHits + status.CacheMisses + status.CacheAudited
	return formatRatio(status.CacheHits+status.CacheAudited, asked)
}

// segment is one part of a progress bar, and one row of its legend.
type segment struct {
	Kind  string // pass, flaky, fail, error, running or queued; also the CSS class
	Label string
	Count int
	// Start and Width are percentages of the whole bar.
	Start float64
	Width float64
}

// progressBar splits a regression's jobs into the parts of its bar, in a
// fixed order. A part without jobs keeps its place in the legend and takes
// no room in the bar.
func progressBar(status api.RegressionStatus) []segment {
	segments := []segment{
		{Kind: "pass", Label: "Passed", Count: status.Passed},
		{Kind: "flaky", Label: "Flaky", Count: status.Flaky},
		{Kind: "fail", Label: "Failed", Count: status.Failed},
		{Kind: "error", Label: "Errors", Count: status.Errors},
		{Kind: "running", Label: "Running", Count: status.Leased},
		{Kind: "queued", Label: "Queued", Count: status.Queued},
	}
	if status.Jobs == 0 {
		return segments
	}
	start := 0.0
	for index := range segments {
		segments[index].Start = start
		segments[index].Width = 100 * float64(segments[index].Count) / float64(status.Jobs)
		start += segments[index].Width
	}
	return segments
}

// ------------------------------------------------------------ regression

type regressionPage struct {
	Status  api.RegressionStatus
	Bar     []segment
	Tiles   []tile
	Health  []tile
	Timings []timingRow
	Groups  []groupRow
	// MoreGroups is how many failure groups are not shown.
	MoreGroups int
	Tests      []api.TestStats

	Jobs  []api.Job
	Tabs  []tab
	Pages pagination
	// Signature is the failure signature the job list is limited to, if any.
	Signature string

	// LiveURL is set while the regression is running.
	LiveURL string
}

// tile is one figure with its label and an optional line of detail.
type tile struct {
	Label  string
	Value  string
	Detail string
	// Alert marks a figure that needs attention, such as an audit mismatch.
	Alert bool
}

type timingRow struct {
	Label string
	Note  string
	// Measured is false while no job has given the row a value; the page
	// then shows a dash, because a zero would be a claim.
	Measured bool
	api.Distribution
}

type groupRow struct {
	api.FailureGroup
	// Share is the group's size as a percentage of the largest group, for
	// the bar beside the count.
	Share float64
	// JobsURL lists the group's jobs.
	JobsURL string
}

// tab is one filter of the job list.
type tab struct {
	// Kind is what the tab selects: "fail", "flaky", "error", "pass",
	// "running", "queued", or empty for every job.
	Kind  string
	Label string
	Count int
	// ShowCount is false while the list is limited to one failure
	// signature: the counts are those of the whole regression and would not
	// match the list.
	ShowCount bool
	URL       string
	Active    bool
}

type pagination struct {
	First, Last, Total int
	PreviousURL        string
	NextURL            string
}

// jobFilters are the tabs of the job list: the query value, the label, and
// what the tab selects.
var jobFilters = []struct {
	value  string
	label  string
	filter store.JobFilter
}{
	{"", "All", store.JobFilter{}},
	{"fail", "Failed", store.JobFilter{Status: "fail"}},
	{"flaky", "Flaky", store.JobFilter{Status: "flaky"}},
	{"error", "Errors", store.JobFilter{Status: "error"}},
	{"pass", "Passed", store.JobFilter{Status: "pass"}},
	{"running", "Running", store.JobFilter{State: api.JobLeased}},
	{"queued", "Queued", store.JobFilter{State: api.JobQueued}},
}

func (d *Dashboard) handleRegression(w http.ResponseWriter, r *http.Request) {
	regressionID, ok := pathID(r)
	if !ok {
		d.notFound(w, r)
		return
	}
	ctx := r.Context()
	status, err := d.store.RegressionStatus(ctx, regressionID, d.now())
	if err != nil {
		d.fail(w, r, err)
		return
	}
	metrics, err := d.store.RegressionMetrics(ctx, regressionID)
	if err != nil {
		d.fail(w, r, err)
		return
	}
	groups, err := d.store.FailureGroups(ctx, regressionID)
	if err != nil {
		d.fail(w, r, err)
		return
	}
	tests, err := d.store.TestStats(ctx, regressionID)
	if err != nil {
		d.fail(w, r, err)
		return
	}

	query := r.URL.Query()
	show := query.Get("show")
	signature := query.Get("signature")
	offset, _ := strconv.Atoi(query.Get("offset"))
	if offset < 0 {
		offset = 0
	}
	// A filter that is not one of the tabs is treated as no filter.
	filter := store.JobFilter{}
	known := false
	for _, candidate := range jobFilters {
		if candidate.value == show {
			filter = candidate.filter
			known = true
		}
	}
	if !known {
		show = ""
	}
	filter.Signature = signature
	jobs, total, err := d.store.ListJobsPage(ctx, regressionID, filter, jobsPerPage, offset)
	if err != nil {
		d.fail(w, r, err)
		return
	}

	base := fmt.Sprintf("/regressions/%d", regressionID)
	page := regressionPage{
		Status:    status,
		Bar:       progressBar(status),
		Tiles:     headlineTiles(status, metrics),
		Health:    healthTiles(status),
		Timings:   timingRows(metrics),
		Tests:     tests,
		Jobs:      jobs,
		Tabs:      jobTabs(base, status, show, signature),
		Pages:     paginate(base, show, signature, offset, len(jobs), total),
		Signature: signature,
	}
	page.Groups, page.MoreGroups = groupRows(base, groups)
	if !status.Finished {
		page.LiveURL = liveURL(base, show, signature, offset)
	}
	d.render(w, r, http.StatusOK, "regression", page)
}

// jobListURL builds the URL of a view of the job list.
func jobListURL(base string, show string, signature string, offset int) string {
	values := url.Values{}
	if show != "" {
		values.Set("show", show)
	}
	if signature != "" {
		values.Set("signature", signature)
	}
	if offset > 0 {
		values.Set("offset", strconv.Itoa(offset))
	}
	if len(values) == 0 {
		return base
	}
	return base + "?" + values.Encode()
}

// liveURL is the URL the page refreshes itself from: the same view, as a
// fragment.
func liveURL(base string, show string, signature string, offset int) string {
	view := jobListURL(base, show, signature, offset)
	if view == base {
		return base + "?fragment=1"
	}
	return view + "&fragment=1"
}

func headlineTiles(status api.RegressionStatus, metrics api.RegressionMetrics) []tile {
	asked := status.CacheHits + status.CacheMisses + status.CacheAudited
	cacheDetail := fmt.Sprintf("%s hits, %s misses", formatCount(status.CacheHits+status.CacheAudited), formatCount(status.CacheMisses))
	if status.NoCache {
		cacheDetail = "bypassed for this regression"
	} else if asked == 0 {
		cacheDetail = "no job has asked yet"
	}
	elapsedLabel := "Elapsed"
	if status.Finished {
		elapsedLabel = "Duration"
	}
	queueWait := tile{Label: "Queue wait, median", Value: "–", Detail: "no job has finished yet"}
	if metrics.Jobs > 0 {
		queueWait.Value = formatDuration(metrics.QueueWait.Median)
		queueWait.Detail = "95th percentile " + formatDuration(metrics.QueueWait.P95)
	}
	simulation := tile{Label: "Simulation, median", Value: "–", Detail: "no job has run yet"}
	if simulated(metrics) {
		simulation.Value = formatDuration(metrics.Simulation.Median)
		simulation.Detail = formatDuration(metrics.Simulation.Total) + " in all"
	} else if metrics.Jobs > 0 {
		simulation.Detail = "every job so far came from the cache"
	}
	return []tile{
		{Label: "Jobs done", Value: formatCount(status.Done), Detail: "of " + formatCount(status.Jobs)},
		{Label: elapsedLabel, Value: formatDuration(status.ElapsedSeconds),
			Detail: "submitted " + status.SubmittedAt.UTC().Format("15:04:05") + " UTC"},
		{Label: "Cache hit rate", Value: hitRate(status), Detail: cacheDetail},
		queueWait,
		simulation,
	}
}

// simulated reports whether any job of the regression has been simulated.
// A job answered from the cache has no simulation time, so a regression
// served entirely from the cache has none to show.
func simulated(metrics api.RegressionMetrics) bool {
	return metrics.Simulation.Total > 0
}

// healthTiles are the figures about the machinery rather than the design:
// things that are retried or checked automatically and would otherwise be
// invisible. They are always shown, zeros included, so that a zero is seen
// to be a zero.
func healthTiles(status api.RegressionStatus) []tile {
	audit := tile{Label: "Cache audit", Value: "off", Detail: "no cache hit is run again to check it"}
	if status.CacheAuditPercent > 0 {
		audit.Value = fmt.Sprintf("%s checked", formatCount(status.CacheAudited))
		audit.Detail = fmt.Sprintf("%s matched, %s mismatched, %s inconclusive",
			formatCount(status.AuditMatched), formatCount(status.AuditMismatched), formatCount(status.AuditInconclusive))
		audit.Alert = status.AuditMismatched > 0
	}
	reruns := tile{Label: "Reruns", Value: formatCount(status.Reruns),
		Detail: fmt.Sprintf("runs repeated after a failure, at most %d per job", status.MaxReruns)}
	if status.MaxReruns == 0 {
		reruns.Value = "off"
		reruns.Detail = "flaky jobs are not detected"
	}
	return []tile{
		reruns,
		{Label: "Expired leases", Value: formatCount(status.ExpiredLeases),
			Detail: "jobs taken back from a worker that stopped responding", Alert: status.ExpiredLeases > 0},
		{Label: "Build retries", Value: formatCount(status.BuildRetries),
			Detail: "model compile runs that failed and were run again", Alert: status.BuildRetries > 0},
		audit,
	}
}

func timingRows(metrics api.RegressionMetrics) []timingRow {
	finished := metrics.Jobs > 0
	return []timingRow{
		{Label: "Queue wait", Note: "from queued to a worker taking the job", Measured: finished, Distribution: metrics.QueueWait},
		{Label: "Cache lookup", Note: "hashing the sources and asking the coordinator", Measured: finished, Distribution: metrics.CacheLookup},
		{Label: "Simulation", Note: "jobs that ran; cache hits have none", Measured: simulated(metrics), Distribution: metrics.Simulation},
		{Label: "Turnaround", Note: "from queued to verdict", Measured: finished, Distribution: metrics.Turnaround},
	}
}

func groupRows(base string, groups []api.FailureGroup) ([]groupRow, int) {
	more := 0
	if len(groups) > groupsListed {
		more = len(groups) - groupsListed
		groups = groups[:groupsListed]
	}
	largest := 0
	for _, group := range groups {
		if group.Jobs > largest {
			largest = group.Jobs
		}
	}
	rows := make([]groupRow, 0, len(groups))
	for _, group := range groups {
		rows = append(rows, groupRow{
			FailureGroup: group,
			Share:        100 * float64(group.Jobs) / float64(largest),
			JobsURL:      jobListURL(base, "", group.Signature, 0) + "#jobs",
		})
	}
	return rows, more
}

func jobTabs(base string, status api.RegressionStatus, show string, signature string) []tab {
	counts := map[string]int{
		"":        status.Jobs,
		"fail":    status.Failed,
		"flaky":   status.Flaky,
		"error":   status.Errors,
		"pass":    status.Passed,
		"running": status.Leased,
		"queued":  status.Queued,
	}
	tabs := make([]tab, 0, len(jobFilters))
	for _, candidate := range jobFilters {
		tabs = append(tabs, tab{
			Kind:      candidate.value,
			Label:     candidate.label,
			Count:     counts[candidate.value],
			ShowCount: signature == "",
			URL:       jobListURL(base, candidate.value, signature, 0) + "#jobs",
			Active:    candidate.value == show,
		})
	}
	return tabs
}

func paginate(base string, show string, signature string, offset int, shown int, total int) pagination {
	pages := pagination{Total: total}
	if shown > 0 {
		pages.First = offset + 1
		pages.Last = offset + shown
	}
	if offset > 0 {
		previous := offset - jobsPerPage
		if previous < 0 {
			previous = 0
		}
		pages.PreviousURL = jobListURL(base, show, signature, previous) + "#jobs"
	}
	if offset+shown < total {
		pages.NextURL = jobListURL(base, show, signature, offset+jobsPerPage) + "#jobs"
	}
	return pages
}

// ------------------------------------------------------------ tests

type testsPage struct {
	Tests []api.TestStats
}

func (d *Dashboard) handleTests(w http.ResponseWriter, r *http.Request) {
	tests, err := d.store.TestStats(r.Context(), 0)
	if err != nil {
		d.fail(w, r, err)
		return
	}
	d.render(w, r, http.StatusOK, "tests", testsPage{Tests: tests})
}
