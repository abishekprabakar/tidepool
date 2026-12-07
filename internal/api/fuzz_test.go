package api

import (
	"path/filepath"
	"testing"

	"github.com/abishekprabakar/tidepool/internal/harness"
)

// A regression file comes from whoever can reach the coordinator. Parsing
// and checking one must not crash, and whatever passes the check must be
// something the coordinator can store: a bounded number of jobs, a known
// priority, seeds that fit the database.
//
// "go test" runs the examples below. To let Go search for more:
//
//	go test ./internal/api -run '^$' -fuzz FuzzParseSpecYAML -fuzztime 30s
func FuzzParseSpecYAML(f *testing.F) {
	manifest, err := harness.LoadManifest(filepath.Join("..", "..", "tb", "manifest.yaml"))
	if err != nil {
		f.Fatalf("load manifest: %v", err)
	}
	examples := []string{
		validSpecYAML,
		"",
		"name: a\npriority: premerge\ntests: [rand_alu]\nseeds: {first: 1, count: 1}\n",
		"name: a\npriority: nightly\ntests: [rand_alu]\nseeds: {first: 9223372036854775807, count: 2}\n",
		"name: a\npriority: nightly\ntests: [rand_alu]\nseeds: {first: 0, count: 100001}\n",
		"name: a\npriority: nightly\ntests: [rand_alu, rand_alu]\nseeds: {count: 1}\n",
		"name: a\npriority: nightly\ntests: [rand_alu]\nseeds: {count: -5}\n",
		"name: a\npriority: nightly\ntests: [rand_alu]\nseeds: {count: 1}\ncache_audit_percent: .nan\n",
		"name: a\npriority: nightly\ntests: [rand_alu]\nseeds: {count: 1}\nno_cache: true\ncache_audit_percent: 5\n",
		"name: a\npriority: nightly\ntests: [rand_alu]\nseeds: {count: 1}\nfaults: {salt: s, deterministic: {percent: 200, kinds: [cpu_trap]}}\n",
		"name: [1, 2]\n",
		"- a\n- b\n",
		"name: &anchor a\npriority: *anchor\n",
		"unknown_key: 1\n",
		"{",
	}
	for _, example := range examples {
		f.Add(example)
	}
	f.Fuzz(func(t *testing.T, document string) {
		spec, err := ParseSpecYAML([]byte(document))
		if err != nil {
			return
		}
		if err := spec.Validate(manifest); err != nil {
			return
		}
		// The document was accepted. What it describes has to be storable.
		if spec.Name == "" || len(spec.Name) > maxNameLength {
			t.Errorf("accepted a name of %d characters", len(spec.Name))
		}
		if spec.Priority != PriorityPremerge && spec.Priority != PriorityNightly {
			t.Errorf("accepted priority %q", spec.Priority)
		}
		if spec.JobCount() < 1 || spec.JobCount() > MaxJobsPerRegression {
			t.Errorf("accepted a regression of %d jobs", spec.JobCount())
		}
		lastSeed := spec.Seeds.First + uint64(spec.Seeds.Count-1)
		if lastSeed < spec.Seeds.First || lastSeed > 1<<63-1 {
			t.Errorf("accepted seeds %d to %d, which do not fit the database", spec.Seeds.First, lastSeed)
		}
		if !(spec.CacheAuditPercent >= 0 && spec.CacheAuditPercent <= 100) {
			t.Errorf("accepted cache_audit_percent %v", spec.CacheAuditPercent)
		}
	})
}
