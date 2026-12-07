package coordinator

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/flaky"
	"github.com/abishekprabakar/tidepool/internal/harness"
	"github.com/abishekprabakar/tidepool/internal/store"
)

// handlePrometheus serves the coordinator's totals in the Prometheus text
// format, for a monitoring system to scrape. The numbers come from the
// database on every request, so they survive a coordinator restart and never
// drift from what the REST API reports.
func (s *Server) handlePrometheus(w http.ResponseWriter, r *http.Request) {
	counters, err := s.store.Counters(r.Context())
	if err != nil {
		s.logger.Error("read counters", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	writePrometheus(w, counters)
}

// writePrometheus writes the counters as Prometheus metrics. Every label
// value is written even when its count is zero, so a graph of failures does
// not start at the first failure.
func writePrometheus(w io.Writer, counters store.Counters) {
	writeLabelled(w, "tidepool_jobs", "gauge", "Jobs by state.",
		"state", []string{api.JobQueued, api.JobLeased, api.JobDone}, counters.JobsByState)
	writeLabelled(w, "tidepool_job_verdicts_total", "counter", "Finished jobs by verdict.",
		"verdict", []string{harness.StatusPass, harness.StatusFail, flaky.VerdictFlaky, harness.StatusError}, counters.JobsByVerdict)
	writeLabelled(w, "tidepool_cache_outcomes_total", "counter",
		"Jobs by what the result cache did for their first run.",
		"outcome", []string{api.CacheHit, api.CacheMiss, api.CacheAudit, api.CacheBypass}, counters.CacheOutcomes)
	writeLabelled(w, "tidepool_cache_audits_total", "counter",
		"Audited cache hits by how the re-run compared with the stored result.",
		"outcome", []string{api.AuditMatch, api.AuditMismatch, api.AuditInconclusive}, counters.AuditOutcomes)
	writeLabelled(w, "tidepool_cache_entries", "gauge", "Cache entries by state.",
		"state", []string{api.CacheEntryValid, api.CacheEntryQuarantined}, counters.CacheEntries)

	writeSingle(w, "tidepool_regressions_total", "counter", "Regressions submitted.", float64(counters.Regressions))
	writeSingle(w, "tidepool_expired_leases_total", "counter",
		"Leases that ran out because the worker stopped sending heartbeats.", float64(counters.ExpiredLeases))
	writeSingle(w, "tidepool_reruns_total", "counter", "Reruns of failing jobs.", float64(counters.Reruns))
	writeSingle(w, "tidepool_build_retries_total", "counter",
		"Model compile runs that failed and were retried.", float64(counters.BuildRetries))
	writeSingle(w, "tidepool_simulation_seconds_total", "counter",
		"Simulator run time, summed over every run.", counters.SimulationSeconds)
}

func writeHeader(w io.Writer, name string, kind string, help string) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
}

func writeSingle(w io.Writer, name string, kind string, help string, value float64) {
	writeHeader(w, name, kind, help)
	fmt.Fprintf(w, "%s %g\n", name, value)
}

// writeLabelled writes one sample per label value, in the given order.
func writeLabelled(w io.Writer, name string, kind string, help string, label string, values []string, counts map[string]int) {
	writeHeader(w, name, kind, help)
	for _, value := range values {
		fmt.Fprintf(w, "%s{%s=%q} %d\n", name, label, escapeLabel(value), counts[value])
	}
}

// escapeLabel keeps a label value on one line. The values written here are
// fixed words; this only guards against a surprise in the database.
func escapeLabel(value string) string {
	return strings.ReplaceAll(value, "\n", " ")
}
