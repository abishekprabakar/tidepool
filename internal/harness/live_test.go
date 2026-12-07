package harness

import (
	"path/filepath"
	"strings"
	"testing"
)

const liveManifestYAML = `
testbenches:
  - name: alpha
    description: first testbench
    top_module: top
    rtl_files: [rtl/top.v]
    tb_files: [tb/alpha.cpp]
    included_files: [tb/util.h]
    include_dirs: [tb]
    verilator_flags: ["-O3"]
    cxx_flags: ["-O2"]
    timeout_seconds: 60
    fault_kinds: [scoreboard_mismatch, cpu_trap]
    tests:
      - name: alpha_one
        description: a test
        cycle_budget: 1000
  - name: beta
    description: second testbench
    top_module: other
    rtl_files: [rtl/other.v]
    tb_files: [tb/beta.cpp]
    include_dirs: [tb]
    verilator_flags: ["-O3"]
    cxx_flags: ["-O2"]
    timeout_seconds: 30
    fault_kinds: [scoreboard_mismatch]
    tests:
      - name: beta_one
        description: another test
        cycle_budget: 2000
`

// liveFixture creates a small repository with two testbenches and returns
// its root and a LiveRunner on it. No simulator is needed: Facts only reads
// and hashes files.
func liveFixture(t *testing.T) (string, *LiveRunner) {
	t.Helper()
	root := t.TempDir()
	writeTestFile(t, root, "tb/manifest.yaml", liveManifestYAML)
	writeTestFile(t, root, "rtl/top.v", "module top; endmodule\n")
	writeTestFile(t, root, "rtl/other.v", "module other; endmodule\n")
	writeTestFile(t, root, "tb/alpha.cpp", "int main() { return 0; }\n")
	writeTestFile(t, root, "tb/beta.cpp", "int main() { return 1; }\n")
	writeTestFile(t, root, "tb/util.h", "#define UTIL 1\n")

	builder := &Builder{
		root:             root,
		buildDir:         filepath.Join(root, "build"),
		verilator:        "verilator",
		simulatorVersion: testSimulatorVersion,
	}
	return root, NewLiveRunner(builder)
}

func mustFacts(t *testing.T, runner *LiveRunner, test string, cycleBudget uint64) JobFacts {
	t.Helper()
	facts, err := runner.Facts(test, cycleBudget)
	if err != nil {
		t.Fatalf("Facts(%s): %v", test, err)
	}
	return facts
}

func TestFactsDescribeTheTestAsTheManifestSays(t *testing.T) {
	_, runner := liveFixture(t)
	facts := mustFacts(t, runner, "alpha_one", 0)

	if facts.Testbench != "alpha" || facts.CycleBudget != 1000 || facts.TimeoutSeconds != 60 {
		t.Errorf("facts: %+v", facts)
	}
	if facts.SimulatorVersion != testSimulatorVersion {
		t.Errorf("simulator version: %q", facts.SimulatorVersion)
	}
	if strings.Join(facts.FaultKinds, ",") != "scoreboard_mismatch,cpu_trap" {
		t.Errorf("fault kinds: %v", facts.FaultKinds)
	}
	if len(facts.ModelFingerprint) != 64 {
		t.Errorf("model fingerprint %q is not a SHA-256", facts.ModelFingerprint)
	}
}

func TestFactsUseTheBudgetOverride(t *testing.T) {
	_, runner := liveFixture(t)
	if got := mustFacts(t, runner, "alpha_one", 777).CycleBudget; got != 777 {
		t.Errorf("cycle budget with an override of 777: got %d", got)
	}
}

// A source edit must be seen by the very next job, with no restart. If the
// runner remembered file hashes, a cached result could be returned for
// sources that have since changed.
func TestFactsSeeASourceEditImmediately(t *testing.T) {
	root, runner := liveFixture(t)
	before := mustFacts(t, runner, "alpha_one", 0)

	writeTestFile(t, root, "rtl/top.v", "module top; wire changed; endmodule\n")
	after := mustFacts(t, runner, "alpha_one", 0)

	if before.ModelFingerprint == after.ModelFingerprint {
		t.Error("the fingerprint did not change after an RTL file was edited")
	}
}

func TestFactsSeeAnIncludedHeaderEdit(t *testing.T) {
	root, runner := liveFixture(t)
	before := mustFacts(t, runner, "alpha_one", 0)

	writeTestFile(t, root, "tb/util.h", "#define UTIL 2\n")
	after := mustFacts(t, runner, "alpha_one", 0)

	if before.ModelFingerprint == after.ModelFingerprint {
		t.Error("the fingerprint did not change after an included header was edited")
	}
}

// The other half of the dependency sets: a test is not affected by a file
// that only another testbench uses.
func TestFactsIgnoreAnotherTestbenchsFiles(t *testing.T) {
	root, runner := liveFixture(t)
	before := mustFacts(t, runner, "alpha_one", 0)

	writeTestFile(t, root, "rtl/other.v", "module other; wire changed; endmodule\n")
	writeTestFile(t, root, "tb/beta.cpp", "int main() { return 2; }\n")
	after := mustFacts(t, runner, "alpha_one", 0)

	if before.ModelFingerprint != after.ModelFingerprint {
		t.Error("alpha's fingerprint changed after an edit to files only beta uses")
	}
	// And beta did notice.
	root2, runner2 := liveFixture(t)
	betaBefore := mustFacts(t, runner2, "beta_one", 0)
	writeTestFile(t, root2, "rtl/other.v", "module other; wire changed; endmodule\n")
	if betaBefore.ModelFingerprint == mustFacts(t, runner2, "beta_one", 0).ModelFingerprint {
		t.Error("beta's fingerprint did not change after an edit to its own RTL")
	}
}

// The manifest is read again for every job, so a changed flag, budget or
// timeout is used by the next job.
func TestFactsSeeAManifestEditImmediately(t *testing.T) {
	root, runner := liveFixture(t)
	before := mustFacts(t, runner, "alpha_one", 0)

	edited := strings.Replace(liveManifestYAML, `verilator_flags: ["-O3"]`, `verilator_flags: ["-O0"]`, 1)
	edited = strings.Replace(edited, "cycle_budget: 1000", "cycle_budget: 5000", 1)
	edited = strings.Replace(edited, "timeout_seconds: 60", "timeout_seconds: 90", 1)
	writeTestFile(t, root, "tb/manifest.yaml", edited)
	after := mustFacts(t, runner, "alpha_one", 0)

	if before.ModelFingerprint == after.ModelFingerprint {
		t.Error("the fingerprint did not change after a compile flag was changed in the manifest")
	}
	if after.CycleBudget != 5000 || after.TimeoutSeconds != 90 {
		t.Errorf("budget and timeout after the edit: %d, %d; want 5000, 90", after.CycleBudget, after.TimeoutSeconds)
	}
}

func TestFactsOfAnUnknownTestIsAnError(t *testing.T) {
	_, runner := liveFixture(t)
	if _, err := runner.Facts("no_such_test", 0); err == nil {
		t.Error("an unknown test was accepted")
	}
}

func TestFactsWithAMissingSourceFileIsAnError(t *testing.T) {
	root, runner := liveFixture(t)
	writeTestFile(t, root, "tb/manifest.yaml", strings.Replace(liveManifestYAML, "rtl/top.v", "rtl/missing.v", 1))
	if _, err := runner.Facts("alpha_one", 0); err == nil {
		t.Error("a testbench with a missing RTL file produced facts")
	}
}
