package dashboard

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/logstore"
)

type jobPage struct {
	Job        api.Job
	Regression api.RegressionStatus
	// Verdict is the job's status once it is done, otherwise its state.
	Verdict string
	Facts   []tile
	Runs    []runRow

	// The result cache: the key of the job's first run, what it was computed
	// from, and what is stored under it now.
	CacheKey    string
	CacheInputs []fact
	Entry       *api.CacheEntry

	// The log being shown.
	LogRun   int
	LogLines []logLine
	LogNote  string
	// SignatureURL lists the jobs of the regression with the same failure.
	SignatureURL string
}

// runRow is one lease on the job.
type runRow struct {
	api.Attempt
	// LogURL shows the log of this run, if the run has a result.
	LogURL string
	// Shown is true for the run whose log is on the page.
	Shown bool
}

// fact is one name and value of a definition list.
type fact struct {
	Name  string
	Value string
	// Mono asks for the value in a monospace face: hashes and digests.
	Mono bool
}

// logLine is one line of a log with the way to show it.
type logLine struct {
	Number int
	Text   string
	// Kind is "error" for a line that reports a failure, "harness" for a
	// line the harness wrote, and empty for the testbench's own output.
	Kind string
}

// How the harness and the testbenches mark their lines; see
// internal/harness/logparse.go.
const (
	logErrorPrefix   = "%Error"
	logHarnessMarker = "[harness]"
)

// maxLogLines bounds how much of a log the page shows. The complete log is
// always available from the REST API.
const maxLogLines = 5000

func (d *Dashboard) handleJob(w http.ResponseWriter, r *http.Request) {
	jobID, ok := pathID(r)
	if !ok {
		d.notFound(w, r)
		return
	}
	ctx := r.Context()
	detail, err := d.store.GetJob(ctx, jobID)
	if err != nil {
		d.fail(w, r, err)
		return
	}
	regression, err := d.store.RegressionStatus(ctx, detail.Job.RegressionID, d.now())
	if err != nil {
		d.fail(w, r, err)
		return
	}

	job := detail.Job
	page := jobPage{
		Job:        job,
		Regression: regression,
		Verdict:    job.State,
		Facts:      jobFacts(job),
	}
	if job.State == api.JobDone {
		page.Verdict = job.Status
	}
	if job.FailureSignature != "" {
		page.SignatureURL = jobListURL(fmt.Sprintf("/regressions/%d", job.RegressionID), "", job.FailureSignature, 0) + "#jobs"
	}

	// Which run's log to show: the one asked for, or else the run the
	// verdict describes.
	requestedRun, _ := strconv.Atoi(r.URL.Query().Get("run"))
	if requestedRun < 0 {
		requestedRun = 0
	}
	page.LogRun = requestedRun
	if requestedRun == 0 {
		page.LogRun = decidingRun(detail)
	}
	for _, attempt := range detail.Attempts {
		row := runRow{Attempt: attempt}
		if attempt.Outcome == api.AttemptCompleted {
			row.LogURL = fmt.Sprintf("/jobs/%d?run=%d#log", job.ID, attempt.Run)
			row.Shown = attempt.Run == page.LogRun
		}
		page.Runs = append(page.Runs, row)

		// Every run of a job is asked about under the same key, unless a
		// source file changed in between; the first one is shown.
		if page.CacheKey == "" && attempt.CacheKey != "" {
			page.CacheKey = attempt.CacheKey
			page.CacheInputs = cacheFacts(attempt)
		}
	}
	if page.CacheKey != "" {
		entry, err := d.store.CacheEntry(ctx, page.CacheKey)
		if err == nil {
			page.Entry = &entry
		} else if !errors.Is(err, api.ErrNotFound) {
			d.fail(w, r, err)
			return
		}
	}

	page.LogLines, page.LogNote = d.loadLog(r, job.ID, page.LogRun)
	d.render(w, r, http.StatusOK, "job", page)
}

// decidingRun returns the number of the run whose failure the job's verdict
// shows, or 1 if the job passed or has no result yet.
func decidingRun(detail api.JobDetail) int {
	for _, attempt := range detail.Attempts {
		if attempt.Outcome == api.AttemptCompleted && attempt.FailureSignature == detail.Job.FailureSignature &&
			detail.Job.FailureSignature != "" {
			return attempt.Run
		}
	}
	return 1
}

// loadLog reads the log of one run and splits it into lines. If there is no
// log, the note says why.
func (d *Dashboard) loadLog(r *http.Request, jobID int64, run int) ([]logLine, string) {
	logHash, err := d.store.CompletedLogHash(r.Context(), jobID, run)
	if errors.Is(err, api.ErrNotFound) {
		return nil, "This run has no log yet."
	}
	if err != nil {
		d.logger.Error("read log hash", "job", jobID, "error", err)
		return nil, "The log could not be read."
	}
	content, err := d.logs.Get(logHash)
	if errors.Is(err, logstore.ErrNotFound) {
		d.logger.Error("log is recorded but missing from the log directory", "job", jobID, "log", logHash)
		return nil, "The log is recorded but its file is missing from the log directory."
	}
	if err != nil {
		d.logger.Error("read log", "job", jobID, "error", err)
		return nil, "The log could not be read."
	}

	lines := splitLog(string(content))
	note := ""
	if len(lines) > maxLogLines {
		note = fmt.Sprintf("Showing the last %s of %s lines. The complete log is at /api/v1/jobs/%d/log?run=%d.",
			formatCount(maxLogLines), formatCount(len(lines)), jobID, run)
		lines = lines[len(lines)-maxLogLines:]
	}
	return lines, note
}

// splitLog turns a log into numbered lines and classifies each.
func splitLog(content string) []logLine {
	content = strings.TrimRight(content, "\n")
	if content == "" {
		return nil
	}
	var lines []logLine
	for index, text := range strings.Split(content, "\n") {
		line := logLine{Number: index + 1, Text: strings.TrimRight(text, "\r")}
		switch {
		case strings.HasPrefix(line.Text, logErrorPrefix):
			line.Kind = "error"
		case strings.Contains(line.Text, logHarnessMarker):
			line.Kind = "harness"
		}
		lines = append(lines, line)
	}
	return lines
}

func jobFacts(job api.Job) []tile {
	// The cache outcome is shown in the same word as everywhere else; the
	// line below it says what the word means for this job.
	cache := tile{Label: "Cache", Value: job.CacheOutcome}
	lookup := "lookup " + formatDuration(job.CacheLookupSeconds)
	switch job.CacheOutcome {
	case "":
		cache.Value = "–"
		cache.Detail = "not asked yet"
	case api.CacheHit:
		cache.Detail = "answered from the cache; " + lookup
	case api.CacheMiss:
		cache.Detail = "nothing stored; " + lookup
	case api.CacheAudit:
		cache.Detail = "a hit, run again to check it; " + lookup
	case api.CacheBypass:
		cache.Detail = "the regression does not use the cache"
	}
	// A time that does not exist yet is shown as a dash, not as zero. The
	// queue wait is measured to the lease that produced the first result, so
	// it is not known while that run is still going.
	queueWait := tile{Label: "Queue wait", Value: "–", Detail: "no worker has taken the job yet"}
	if job.Runs > 0 {
		queueWait.Value = formatDuration(job.QueueWaitSeconds)
		queueWait.Detail = "until the first run started"
	} else if job.Attempts > 0 {
		queueWait.Detail = "known when the first run has a result"
	}
	simulation := tile{Label: "Simulation", Value: "–", Detail: "no run has finished"}
	if job.SimulationSeconds > 0 {
		simulation.Value = formatDuration(job.SimulationSeconds)
		simulation.Detail = "summed over the runs"
	} else if job.State == api.JobDone && job.CacheOutcome == api.CacheHit {
		simulation.Detail = "nothing ran; the result came from the cache"
	}
	turnaround := tile{Label: "Turnaround", Value: "–", Detail: "no verdict yet"}
	if job.State == api.JobDone {
		turnaround.Value = formatDuration(job.TurnaroundSeconds)
		turnaround.Detail = "from queued to verdict"
	}
	leases := formatCount(job.Attempts) + " leases"
	if job.Attempts == 1 {
		leases = "1 lease"
	}
	facts := []tile{
		{Label: "Runs", Value: formatCount(job.Runs), Detail: leases},
		queueWait,
		cache,
		simulation,
		turnaround,
	}
	if job.AuditOutcome != "" {
		facts = append(facts, tile{
			Label: "Cache audit", Value: job.AuditOutcome, Detail: job.AuditDetail,
			Alert: job.AuditOutcome == api.AuditMismatch,
		})
	}
	return facts
}

// cacheFacts lists what the cache key of an attempt was computed from.
func cacheFacts(attempt api.Attempt) []fact {
	inputs := attempt.CacheInputs
	if inputs == nil {
		return nil
	}
	faults := "off"
	if inputs.Faults != nil {
		faults = fmt.Sprintf("on (salt %q, %g%% fail every run, %g%% fail some runs)",
			inputs.Faults.Salt, inputs.Faults.Deterministic.Percent, inputs.Faults.Flaky.Percent)
	}
	return []fact{
		{Name: "Test and seed", Value: fmt.Sprintf("%s, seed %d", inputs.Test, inputs.Seed)},
		{Name: "Cycle budget", Value: formatCount(int(inputs.CycleBudget))},
		{Name: "Fault injection", Value: faults},
		{Name: "Model fingerprint", Value: inputs.ModelFingerprint, Mono: true},
		{Name: "Simulator", Value: inputs.SimulatorVersion},
		{Name: "Worker image", Value: inputs.ImageDigest, Mono: true},
		{Name: "Platform", Value: inputs.Platform},
		{Name: "Wall-clock limit", Value: fmt.Sprintf("%d s", inputs.TimeoutSeconds)},
	}
}
