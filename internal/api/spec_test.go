package api

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/abishekprabakar/tidepool/internal/harness"
)

func loadManifest(t *testing.T) *harness.Manifest {
	t.Helper()
	manifest, err := harness.LoadManifest(filepath.Join("..", "..", "tb", "manifest.yaml"))
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	return manifest
}

const validSpecYAML = `
name: nightly-full
priority: nightly
tests: [rand_alu, sha_multi]
seeds:
  first: 100
  count: 50
cycle_budget: 250000
faults:
  salt: demo
  deterministic:
    percent: 5
    kinds: [scoreboard_mismatch, cpu_trap]
`

func TestParseSpecYAML(t *testing.T) {
	spec, err := ParseSpecYAML([]byte(validSpecYAML))
	if err != nil {
		t.Fatalf("ParseSpecYAML: %v", err)
	}
	if spec.Name != "nightly-full" || spec.Priority != PriorityNightly {
		t.Errorf("name=%q priority=%q", spec.Name, spec.Priority)
	}
	if len(spec.Tests) != 2 || spec.Seeds.First != 100 || spec.Seeds.Count != 50 || spec.CycleBudget != 250000 {
		t.Errorf("spec parsed wrongly: %+v", spec)
	}
	if spec.Faults == nil || spec.Faults.Salt != "demo" || spec.Faults.Deterministic.Percent != 5 {
		t.Errorf("faults parsed wrongly: %+v", spec.Faults)
	}
	if spec.JobCount() != 100 {
		t.Errorf("JobCount() = %d, want 100 (2 tests x 50 seeds)", spec.JobCount())
	}
	if err := spec.Validate(loadManifest(t)); err != nil {
		t.Errorf("valid spec rejected: %v", err)
	}
}

// A misspelled key must be an error. If it were ignored, "cycle_budgt: 1000"
// would silently run the regression at full length.
func TestParseSpecYAMLRejectsUnknownKeys(t *testing.T) {
	_, err := ParseSpecYAML([]byte("name: x\npriority: nightly\ntests: [rand_alu]\nseeds: {first: 1, count: 1}\ncycle_budgt: 1000\n"))
	if err == nil || !strings.Contains(err.Error(), "cycle_budgt") {
		t.Errorf("got %v, want an error naming the unknown key", err)
	}
}

func TestValidateRejectsBadSpecs(t *testing.T) {
	manifest := loadManifest(t)
	cases := []struct {
		name      string
		edit      func(spec *RegressionSpec)
		wantError string
	}{
		{"empty name", func(s *RegressionSpec) { s.Name = "" }, "name is empty"},
		{"long name", func(s *RegressionSpec) { s.Name = strings.Repeat("n", 101) }, "longer than"},
		{"missing priority", func(s *RegressionSpec) { s.Priority = "" }, "priority"},
		{"unknown priority", func(s *RegressionSpec) { s.Priority = "weekly" }, "priority"},
		{"no tests", func(s *RegressionSpec) { s.Tests = nil }, "tests is empty"},
		{"unknown test", func(s *RegressionSpec) { s.Tests = []string{"rand_alu", "rand_nothing"} }, "rand_nothing"},
		{"duplicate test", func(s *RegressionSpec) { s.Tests = []string{"rand_alu", "rand_alu"} }, "listed twice"},
		{"zero seeds", func(s *RegressionSpec) { s.Seeds.Count = 0 }, "seeds.count"},
		{"negative seeds", func(s *RegressionSpec) { s.Seeds.Count = -3 }, "seeds.count"},
		{"first seed too large", func(s *RegressionSpec) { s.Seeds.First = 1 << 63 }, "seeds must not exceed"},
		{"last seed too large", func(s *RegressionSpec) { s.Seeds.First = 1<<63 - 10 }, "seeds must not exceed"},
		{"too many jobs", func(s *RegressionSpec) { s.Seeds.Count = MaxJobsPerRegression/2 + 1 }, "the limit is"},
		{"bad fault settings", func(s *RegressionSpec) { s.Faults.Flaky.Percent = 200 }, "faults:"},
		{"fault kind the testbench lacks", func(s *RegressionSpec) {
			s.Faults.Deterministic.Kinds = []string{harness.FaultCPUTrap}
		}, `test "sha_multi"`},
	}

	for _, testCase := range cases {
		spec, err := ParseSpecYAML([]byte(validSpecYAML))
		if err != nil {
			t.Fatal(err)
		}
		testCase.edit(spec)
		err = spec.Validate(manifest)
		if err == nil {
			t.Errorf("%s: spec was accepted", testCase.name)
			continue
		}
		if !strings.Contains(err.Error(), testCase.wantError) {
			t.Errorf("%s: error %q does not mention %q", testCase.name, err, testCase.wantError)
		}
	}
}

func TestLargestSeedRangeIsAccepted(t *testing.T) {
	spec, err := ParseSpecYAML([]byte(validSpecYAML))
	if err != nil {
		t.Fatal(err)
	}
	// The last seed is exactly the largest value the database column holds.
	spec.Seeds.First = 1<<63 - 50
	spec.Seeds.Count = 50
	if err := spec.Validate(loadManifest(t)); err != nil {
		t.Errorf("seed range ending at the maximum was rejected: %v", err)
	}
}

// The example files in the repository must stay submittable.
func TestExampleRegressionsAreValid(t *testing.T) {
	manifest := loadManifest(t)
	paths, err := filepath.Glob(filepath.Join("..", "..", "examples", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatal("no example regressions found")
	}
	for _, path := range paths {
		spec, err := LoadSpecFile(path)
		if err != nil {
			t.Errorf("%v", err)
			continue
		}
		if err := spec.Validate(manifest); err != nil {
			t.Errorf("%s: %v", path, err)
		}
	}
}

func TestJobResultValidate(t *testing.T) {
	valid := []JobResult{
		{Status: harness.StatusPass},
		{Status: harness.StatusFail, FailureKind: harness.FaultCPUTrap, FailureMessage: "%Error: trap"},
		{Status: harness.StatusError, FailureKind: harness.FailureBuildFailed, FailureMessage: "x", BuildRetries: 1},
	}
	for _, result := range valid {
		if err := result.Validate(); err != nil {
			t.Errorf("valid result %+v rejected: %v", result, err)
		}
	}

	invalid := []JobResult{
		{},
		{Status: "flaky"},
		{Status: harness.StatusPass, FailureKind: harness.FaultCPUTrap},
		{Status: harness.StatusFail},
		{Status: harness.StatusPass, BuildRetries: -1},
		{Status: harness.StatusPass, WallSeconds: -0.5},
	}
	for _, result := range invalid {
		if err := result.Validate(); err == nil {
			t.Errorf("invalid result %+v accepted", result)
		}
	}
}

// Everything the harness reports about a model build must reach the
// coordinator, in particular the retry count.
func TestResultFromHarnessKeepsBuildFields(t *testing.T) {
	harnessResult := harness.Result{
		Status:           harness.StatusPass,
		Cycles:           7,
		WallSeconds:      1.5,
		ModelFingerprint: "abc",
		ModelReused:      false,
		BuildSeconds:     4.5,
		BuildWaitSeconds: 0.5,
		BuildRetries:     1,
		Fault:            harness.FaultDecision{Class: harness.FaultClassFlaky, Kind: harness.FaultSimCrash},
	}
	got := ResultFromHarness(harnessResult)
	want := JobResult{
		Status:           harness.StatusPass,
		Cycles:           7,
		WallSeconds:      1.5,
		ModelFingerprint: "abc",
		BuildSeconds:     4.5,
		BuildWaitSeconds: 0.5,
		BuildRetries:     1,
		Fault:            harness.FaultDecision{Class: harness.FaultClassFlaky, Kind: harness.FaultSimCrash},
	}
	if got != want {
		t.Errorf("ResultFromHarness:\n got  %+v\n want %+v", got, want)
	}
}
