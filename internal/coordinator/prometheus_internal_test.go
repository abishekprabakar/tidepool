package coordinator

import (
	"bytes"
	"strings"
	"testing"

	"github.com/abishekprabakar/tidepool/internal/store"
)

func TestPrometheusOutput(t *testing.T) {
	counters := store.Counters{
		JobsByState:       map[string]int{"queued": 12, "leased": 4, "done": 1984},
		JobsByVerdict:     map[string]int{"pass": 1900, "fail": 80, "flaky": 4},
		CacheOutcomes:     map[string]int{"hit": 1000, "miss": 984},
		AuditOutcomes:     map[string]int{"match": 9, "mismatch": 1},
		CacheEntries:      map[string]int{"valid": 950, "quarantined": 5},
		Regressions:       3,
		ExpiredLeases:     2,
		Reruns:            168,
		BuildRetries:      1,
		SimulationSeconds: 1234.5,
	}
	var output bytes.Buffer
	writePrometheus(&output, counters)
	text := output.String()

	for _, want := range []string{
		"# TYPE tidepool_jobs gauge\n",
		`tidepool_jobs{state="queued"} 12` + "\n",
		`tidepool_jobs{state="done"} 1984` + "\n",
		"# TYPE tidepool_job_verdicts_total counter\n",
		`tidepool_job_verdicts_total{verdict="flaky"} 4` + "\n",
		// A label value without any jobs is still written, as zero.
		`tidepool_job_verdicts_total{verdict="error"} 0` + "\n",
		`tidepool_cache_outcomes_total{outcome="hit"} 1000` + "\n",
		`tidepool_cache_outcomes_total{outcome="bypass"} 0` + "\n",
		`tidepool_cache_audits_total{outcome="mismatch"} 1` + "\n",
		`tidepool_cache_entries{state="quarantined"} 5` + "\n",
		"tidepool_regressions_total 3\n",
		"tidepool_expired_leases_total 2\n",
		"tidepool_reruns_total 168\n",
		"tidepool_build_retries_total 1\n",
		"tidepool_simulation_seconds_total 1234.5\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("output lacks %q:\n%s", want, text)
		}
	}

	// Every sample line is "name value" or "name{label="value"} value", and
	// every metric has a HELP and a TYPE line before its samples.
	described := make(map[string]bool)
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		if strings.HasPrefix(line, "# TYPE ") {
			described[strings.Fields(line)[2]] = true
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Errorf("sample line %q does not have a name and a value", line)
			continue
		}
		name, _, _ := strings.Cut(fields[0], "{")
		if !described[name] {
			t.Errorf("sample %q comes before the TYPE line of its metric", line)
		}
	}
}
