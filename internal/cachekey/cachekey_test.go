package cachekey

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abishekprabakar/tidepool/internal/harness"
)

const testSimulatorVersion = "Verilator 5.052 2026-09-05 rev v5.052"

func exampleFaults() *harness.FaultConfig {
	return &harness.FaultConfig{
		Salt: "example",
		Deterministic: harness.DeterministicFaults{
			Percent: 6,
			Kinds:   []string{harness.FaultScoreboardMismatch, harness.FaultCPUTrap},
		},
		Flaky: harness.FlakyFaults{
			Percent:         2,
			FailProbability: 0.5,
			Kinds:           []string{harness.FaultSimCrash},
		},
	}
}

// baseInputs returns a complete, valid set of inputs without fault injection.
func baseInputs() Inputs {
	return Inputs{
		Test:             "rand_mix",
		Seed:             42,
		Faults:           nil,
		CycleBudget:      12500000,
		ModelFingerprint: strings.Repeat("ab", 32),
		SimulatorVersion: testSimulatorVersion,
		FaultKinds:       []string{harness.FaultScoreboardMismatch, harness.FaultCPUTrap, harness.FaultSimCrash},
		TimeoutSeconds:   120,
		ImageDigest:      "sha256:" + strings.Repeat("cd", 32),
		Platform:         "linux/arm64",
	}
}

func mustKey(t *testing.T, inputs Inputs) string {
	t.Helper()
	key, err := Compute(inputs)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	return key
}

func TestKeyIsASHA256AndStable(t *testing.T) {
	first := mustKey(t, baseInputs())
	second := mustKey(t, baseInputs())
	if first != second {
		t.Errorf("the same inputs gave two keys: %s and %s", first, second)
	}
	if len(first) != 64 || strings.ToLower(first) != first {
		t.Errorf("key %q is not 64 lower-case hex digits", first)
	}
}

// The key of fixed inputs is written down here. If this test fails, the way
// keys are built has changed: every existing cache entry is then filed under
// a key the new code computes differently. Change formatVersion together with
// this value, so the change is deliberate.
func TestKeyFormatIsPinned(t *testing.T) {
	const want = "1fc52d91a2a6cb71f8f279dd8e75db26becc4641d031f9f161b6beab43a6cd8e"
	if got := mustKey(t, baseInputs()); got != want {
		t.Errorf("key of the reference inputs is %s, want %s", got, want)
	}
}

// Every input must change the key. Each case edits one thing; the edited key
// must differ from the base key and from every other case's key.
func TestEveryInputChangesTheKey(t *testing.T) {
	cases := []struct {
		name string
		edit func(in *Inputs)
	}{
		{"test name", func(in *Inputs) { in.Test = "rand_alu" }},
		{"seed", func(in *Inputs) { in.Seed = 43 }},
		{"cycle budget", func(in *Inputs) { in.CycleBudget = 12500001 }},
		{"model fingerprint", func(in *Inputs) { in.ModelFingerprint = strings.Repeat("ac", 32) }},
		{"simulator version", func(in *Inputs) { in.SimulatorVersion = "Verilator 5.053 2026-10-01 rev v5.053" }},
		{"timeout", func(in *Inputs) { in.TimeoutSeconds = 121 }},
		{"image digest", func(in *Inputs) { in.ImageDigest = "sha256:" + strings.Repeat("ce", 32) }},
		{"platform", func(in *Inputs) { in.Platform = "linux/amd64" }},
		{"fault kind removed", func(in *Inputs) { in.FaultKinds = in.FaultKinds[:2] }},
		{"fault kinds reordered", func(in *Inputs) {
			in.FaultKinds = []string{harness.FaultCPUTrap, harness.FaultScoreboardMismatch, harness.FaultSimCrash}
		}},
		{"faults turned on", func(in *Inputs) { in.Faults = exampleFaults() }},
		{"faults on with zero percentages", func(in *Inputs) { in.Faults = &harness.FaultConfig{} }},
		{"fault salt", func(in *Inputs) { in.Faults = exampleFaults(); in.Faults.Salt = "other" }},
		{"deterministic percent", func(in *Inputs) { in.Faults = exampleFaults(); in.Faults.Deterministic.Percent = 6.5 }},
		{"deterministic kinds", func(in *Inputs) {
			in.Faults = exampleFaults()
			in.Faults.Deterministic.Kinds = []string{harness.FaultCPUTrap}
		}},
		{"deterministic kinds reordered", func(in *Inputs) {
			in.Faults = exampleFaults()
			in.Faults.Deterministic.Kinds = []string{harness.FaultCPUTrap, harness.FaultScoreboardMismatch}
		}},
		{"flaky percent", func(in *Inputs) { in.Faults = exampleFaults(); in.Faults.Flaky.Percent = 3 }},
		{"flaky fail probability", func(in *Inputs) { in.Faults = exampleFaults(); in.Faults.Flaky.FailProbability = 0.25 }},
		{"flaky kinds", func(in *Inputs) {
			in.Faults = exampleFaults()
			in.Faults.Flaky.Kinds = []string{harness.FaultWatchdogTimeout}
		}},
	}

	seen := map[string]string{mustKey(t, baseInputs()): "the unchanged inputs"}
	for _, testCase := range cases {
		inputs := baseInputs()
		testCase.edit(&inputs)
		key := mustKey(t, inputs)
		if other, duplicate := seen[key]; duplicate {
			t.Errorf("changing %s gave the same key as %s", testCase.name, other)
		}
		seen[key] = "changing " + testCase.name
	}
}

// A run with fault injection must never reuse a result from a run without
// it, whatever the settings are, and the other way round.
func TestFaultsOnNeverSharesAKeyWithFaultsOff(t *testing.T) {
	off := mustKey(t, baseInputs())

	configs := map[string]*harness.FaultConfig{
		"the example config":    exampleFaults(),
		"an empty config":       {},
		"a config with a salt":  {Salt: "x"},
		"zero percent, kinds":   {Deterministic: harness.DeterministicFaults{Kinds: []string{harness.FaultCPUTrap}}},
		"a config named 'none'": {Salt: "none"},
	}
	for name, config := range configs {
		inputs := baseInputs()
		inputs.Faults = config
		if mustKey(t, inputs) == off {
			t.Errorf("%s has the same key as no fault injection", name)
		}
	}
}

// Values must not be able to slide from one field into the next.
func TestFieldBoundariesAreUnambiguous(t *testing.T) {
	pairs := []struct {
		name  string
		left  func(in *Inputs)
		right func(in *Inputs)
	}{
		{
			name:  "test name and seed",
			left:  func(in *Inputs) { in.Test = "t1"; in.Seed = 2 },
			right: func(in *Inputs) { in.Test = "t"; in.Seed = 12 },
		},
		{
			name:  "image digest and platform",
			left:  func(in *Inputs) { in.ImageDigest = "abc"; in.Platform = "def" },
			right: func(in *Inputs) { in.ImageDigest = "abcd"; in.Platform = "ef" },
		},
		{
			name: "a kind moved between the two fault kind lists",
			left: func(in *Inputs) {
				in.Faults = exampleFaults()
				in.Faults.Deterministic.Kinds = []string{"a", "b"}
				in.Faults.Flaky.Kinds = []string{"c"}
			},
			right: func(in *Inputs) {
				in.Faults = exampleFaults()
				in.Faults.Deterministic.Kinds = []string{"a"}
				in.Faults.Flaky.Kinds = []string{"b", "c"}
			},
		},
		{
			name:  "one kind split in two",
			left:  func(in *Inputs) { in.FaultKinds = []string{"ab", "c"} },
			right: func(in *Inputs) { in.FaultKinds = []string{"a", "bc"} },
		},
		{
			name:  "a newline inside a value",
			left:  func(in *Inputs) { in.Test = "a"; in.Platform = "x\nseed 1:9" },
			right: func(in *Inputs) { in.Test = "a\nseed 1:9"; in.Platform = "x" },
		},
	}
	for _, pair := range pairs {
		left := baseInputs()
		pair.left(&left)
		right := baseInputs()
		pair.right(&right)
		if mustKey(t, left) == mustKey(t, right) {
			t.Errorf("%s: two different inputs share a key", pair.name)
		}
	}
}

// A key built from a missing input would be shared by jobs that differ in
// that input, so a missing input is an error, not an empty string.
func TestMissingInputsAreRejected(t *testing.T) {
	cases := map[string]func(in *Inputs){
		"test":              func(in *Inputs) { in.Test = "" },
		"cycle budget":      func(in *Inputs) { in.CycleBudget = 0 },
		"model fingerprint": func(in *Inputs) { in.ModelFingerprint = "" },
		"short fingerprint": func(in *Inputs) { in.ModelFingerprint = "abc123" },
		"simulator version": func(in *Inputs) { in.SimulatorVersion = "" },
		"timeout":           func(in *Inputs) { in.TimeoutSeconds = 0 },
		"image digest":      func(in *Inputs) { in.ImageDigest = "" },
		"platform":          func(in *Inputs) { in.Platform = "" },
	}
	for name, edit := range cases {
		inputs := baseInputs()
		edit(&inputs)
		if key, err := Compute(inputs); err == nil {
			t.Errorf("missing %s: got key %s, want an error", name, key)
		}
	}
}

// ---------------------------------------------------------------------------
// The tests below build the key the way the system does: from files on disk,
// a testbench definition and a simulator version, through the model
// fingerprint. They show that a change to a source file, a compile flag or
// the simulator reaches the cache key.

func writeFile(t *testing.T, root string, relativePath string, content string) {
	t.Helper()
	path := filepath.Join(root, relativePath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create directory for %s: %v", relativePath, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", relativePath, err)
	}
}

// sourceTree creates a small source tree and the testbench that uses it.
func sourceTree(t *testing.T) (string, harness.Testbench) {
	t.Helper()
	root := t.TempDir()
	writeFile(t, root, "rtl/top.v", "module top; endmodule\n")
	writeFile(t, root, "rtl/sub.v", "module sub; endmodule\n")
	writeFile(t, root, "rtl/unrelated.v", "module unrelated; endmodule\n")
	writeFile(t, root, "tb/main.cpp", "int main() { return 0; }\n")
	writeFile(t, root, "tb/util.h", "#define UTIL 1\n")

	tb := harness.Testbench{
		Name:           "fixture",
		TopModule:      "top",
		RTLFiles:       []string{"rtl/top.v", "rtl/sub.v"},
		TBFiles:        []string{"tb/main.cpp"},
		IncludedFiles:  []string{"tb/util.h"},
		IncludeDirs:    []string{"tb"},
		VerilatorFlags: []string{"-O3", "--x-assign", "fast"},
		CXXFlags:       []string{"-O2", "-std=c++17"},
		TimeoutSeconds: 120,
		FaultKinds:     []string{harness.FaultScoreboardMismatch},
	}
	return root, tb
}

// keyFromSources fingerprints the testbench's files and builds the key from
// the fingerprint, as the worker and the coordinator do between them.
func keyFromSources(t *testing.T, root string, tb harness.Testbench, simulatorVersion string) string {
	t.Helper()
	fingerprint, err := harness.ModelFingerprint(root, tb, simulatorVersion)
	if err != nil {
		t.Fatalf("ModelFingerprint: %v", err)
	}
	inputs := baseInputs()
	inputs.ModelFingerprint = fingerprint
	inputs.SimulatorVersion = simulatorVersion
	inputs.FaultKinds = tb.FaultKinds
	inputs.TimeoutSeconds = tb.TimeoutSeconds
	return mustKey(t, inputs)
}

func TestSimulatorVersionChangeChangesTheKey(t *testing.T) {
	root, tb := sourceTree(t)
	before := keyFromSources(t, root, tb, "Verilator 5.052 2026-09-05 rev v5.052")
	after := keyFromSources(t, root, tb, "Verilator 5.053 2026-10-01 rev v5.053")
	if before == after {
		t.Error("a new simulator version left the cache key unchanged")
	}
}

func TestCompileFlagChangeChangesTheKey(t *testing.T) {
	changes := map[string]func(tb *harness.Testbench){
		"a simulator flag changed": func(tb *harness.Testbench) { tb.VerilatorFlags = []string{"-O0", "--x-assign", "fast"} },
		"a simulator flag added":   func(tb *harness.Testbench) { tb.VerilatorFlags = append(tb.VerilatorFlags, "--trace") },
		"a simulator flag removed": func(tb *harness.Testbench) { tb.VerilatorFlags = tb.VerilatorFlags[:1] },
		"a C++ flag changed":       func(tb *harness.Testbench) { tb.CXXFlags = []string{"-O3", "-std=c++17"} },
		"a C++ define added":       func(tb *harness.Testbench) { tb.CXXFlags = append(tb.CXXFlags, "-DDEBUG") },
		"the top module changed":   func(tb *harness.Testbench) { tb.TopModule = "sub" },
	}
	for name, change := range changes {
		root, tb := sourceTree(t)
		before := keyFromSources(t, root, tb, testSimulatorVersion)
		change(&tb)
		after := keyFromSources(t, root, tb, testSimulatorVersion)
		if before == after {
			t.Errorf("%s, but the cache key is unchanged", name)
		}
	}
}

func TestSourceFileChangeChangesTheKey(t *testing.T) {
	files := map[string]string{
		"an RTL file":        "rtl/sub.v",
		"a testbench source": "tb/main.cpp",
		"an included header": "tb/util.h",
	}
	for name, path := range files {
		root, tb := sourceTree(t)
		before := keyFromSources(t, root, tb, testSimulatorVersion)
		writeFile(t, root, path, "// one changed byte\n")
		after := keyFromSources(t, root, tb, testSimulatorVersion)
		if before == after {
			t.Errorf("%s changed, but the cache key is unchanged", name)
		}
	}
}

// The reason for per-testbench file lists: a file the testbench does not use
// can change without costing its tests their cached results.
func TestUnrelatedFileChangeKeepsTheKey(t *testing.T) {
	root, tb := sourceTree(t)
	before := keyFromSources(t, root, tb, testSimulatorVersion)
	writeFile(t, root, "rtl/unrelated.v", "module unrelated; wire changed; endmodule\n")
	after := keyFromSources(t, root, tb, testSimulatorVersion)
	if before != after {
		t.Error("a file outside the testbench's list changed the cache key")
	}
}

// Moving the checkout must not empty the cache: the key depends on file
// contents and repository-relative paths, not on where the repository is.
func TestRepositoryLocationDoesNotChangeTheKey(t *testing.T) {
	firstRoot, tb := sourceTree(t)
	secondRoot, _ := sourceTree(t)
	if keyFromSources(t, firstRoot, tb, testSimulatorVersion) != keyFromSources(t, secondRoot, tb, testSimulatorVersion) {
		t.Error("the same files in another directory gave a different cache key")
	}
}
