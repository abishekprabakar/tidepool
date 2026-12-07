package coordinator_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
)

// One job taken through lease, cache lookup and result with the clock under
// the test's control, so its timings are known exactly.
func TestJobTimingsAndRegressionMetricsOverHTTP(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	ctx := context.Background()
	regressionID := mustSubmit(t, ts, singleJobSpec())

	ts.clock.Advance(3 * time.Second) // 3 s in the queue
	lease := mustClaim(t, ts, "worker-a")
	ts.clock.Advance(1 * time.Second) // 1 s until the cache has answered
	mustLookup(t, ts, lease, workerEnvironment())
	ts.clock.Advance(4 * time.Second)
	report := ranReport(lease, workerEnvironment(), "log\n")
	report.Result.WallSeconds = 2.5
	if err := ts.client.Report(ctx, lease.JobID, report); err != nil {
		t.Fatalf("Report: %v", err)
	}

	jobs, err := ts.client.Jobs(ctx, regressionID)
	if err != nil {
		t.Fatal(err)
	}
	job := jobs[0]
	if job.QueueWaitSeconds != 3 || job.CacheLookupSeconds != 1 || job.SimulationSeconds != 2.5 || job.TurnaroundSeconds != 8 {
		t.Errorf("job timings: queue %v, lookup %v, simulation %v, turnaround %v; want 3, 1, 2.5, 8",
			job.QueueWaitSeconds, job.CacheLookupSeconds, job.SimulationSeconds, job.TurnaroundSeconds)
	}

	metrics, err := ts.client.RegressionMetrics(ctx, regressionID)
	if err != nil {
		t.Fatalf("RegressionMetrics: %v", err)
	}
	if metrics.Jobs != 1 || metrics.Workers != 1 || metrics.QueueWait.Median != 3 || metrics.CacheLookup.Total != 1 ||
		metrics.Simulation.Total != 2.5 || metrics.Turnaround.Max != 8 {
		t.Errorf("metrics: %+v", metrics)
	}
	if _, err := ts.client.RegressionMetrics(ctx, 999); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("metrics of an unknown regression: %v", err)
	}
}

func TestRegressionsAreListedOverHTTP(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	ctx := context.Background()
	empty, err := ts.client.Regressions(ctx)
	if err != nil || len(empty) != 0 {
		t.Fatalf("regressions before any submission: %+v, %v", empty, err)
	}

	first := mustSubmit(t, ts, singleJobSpec())
	second := mustSubmit(t, ts, smallSpec())
	listed, err := ts.client.Regressions(ctx)
	if err != nil {
		t.Fatalf("Regressions: %v", err)
	}
	if len(listed) != 2 || listed[0].ID != second || listed[1].ID != first || listed[0].Jobs != 10 {
		t.Errorf("listed: %+v, want regression %d (10 jobs) and then %d", listed, second, first)
	}
}

func TestPrometheusEndpoint(t *testing.T) {
	ts := newTestServerWithFakeClock(t)
	mustSubmit(t, ts, smallSpec()) // 10 jobs
	lease := mustClaim(t, ts, "worker-a")
	if err := ts.client.Report(context.Background(), lease.JobID, passReport(lease, "log\n")); err != nil {
		t.Fatal(err)
	}

	response, err := http.Get(ts.url + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("status %d, content type %q", response.StatusCode, response.Header.Get("Content-Type"))
	}
	for _, want := range []string{
		`tidepool_jobs{state="queued"} 9`,
		`tidepool_jobs{state="done"} 1`,
		`tidepool_job_verdicts_total{verdict="pass"} 1`,
		`tidepool_cache_outcomes_total{outcome="bypass"} 1`,
		"tidepool_regressions_total 1",
	} {
		if !strings.Contains(string(body), want+"\n") {
			t.Errorf("/metrics lacks %q:\n%s", want, body)
		}
	}
}
