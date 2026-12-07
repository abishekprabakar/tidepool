package harness

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// repositoryRoot returns the root of the tidepool repository. Tests run with
// the package directory (internal/harness) as their working directory.
func repositoryRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	return root
}

func loadRepositoryManifest(t *testing.T) *Manifest {
	t.Helper()
	manifest, err := LoadManifest(filepath.Join(repositoryRoot(t), "tb", "manifest.yaml"))
	if err != nil {
		t.Fatalf("load repository manifest: %v", err)
	}
	return manifest
}

// The manifest checked into the repository must be valid and every file it
// names must exist.
func TestRepositoryManifest(t *testing.T) {
	root := repositoryRoot(t)
	manifest := loadRepositoryManifest(t)

	if len(manifest.Testbenches) != 2 {
		t.Fatalf("got %d testbenches, want 2", len(manifest.Testbenches))
	}
	for _, tb := range manifest.Testbenches {
		for _, path := range tb.InputFiles() {
			if !fileExists(filepath.Join(root, path)) {
				t.Errorf("testbench %s: listed file %s does not exist", tb.Name, path)
			}
		}
		for _, dir := range tb.IncludeDirs {
			info, err := os.Stat(filepath.Join(root, dir))
			if err != nil || !info.IsDir() {
				t.Errorf("testbench %s: include directory %s does not exist", tb.Name, dir)
			}
		}
	}

	tb, test, err := manifest.FindTest("sha_multi")
	if err != nil {
		t.Fatalf("FindTest(sha_multi): %v", err)
	}
	if tb.Name != "sha256" || test.CycleBudget == 0 {
		t.Errorf("FindTest(sha_multi) returned testbench %q, budget %d", tb.Name, test.CycleBudget)
	}
	if _, _, err := manifest.FindTest("no_such_test"); err == nil {
		t.Error("FindTest accepted an unknown test")
	}
}

// The two testbenches must really have different RTL file lists. The
// "change one RTL file, only some tests rerun" behaviour depends on it.
func TestTestbenchesHaveDifferentDependencies(t *testing.T) {
	manifest := loadRepositoryManifest(t)
	soc, err := manifest.FindTestbench("soc")
	if err != nil {
		t.Fatal(err)
	}
	sha, err := manifest.FindTestbench("sha256")
	if err != nil {
		t.Fatal(err)
	}

	socFiles := make(map[string]bool)
	for _, path := range soc.RTLFiles {
		socFiles[path] = true
	}
	shaFiles := make(map[string]bool)
	for _, path := range sha.RTLFiles {
		shaFiles[path] = true
		if !socFiles[path] {
			t.Errorf("sha256 RTL file %s is not part of the SoC", path)
		}
	}

	onlyInSoC := 0
	for path := range socFiles {
		if !shaFiles[path] {
			onlyInSoC++
		}
	}
	if onlyInSoC == 0 {
		t.Error("every SoC RTL file is also in the sha256 testbench; no file affects only some tests")
	}
}

const minimalManifest = `
testbenches:
  - name: one
    top_module: top
    rtl_files: [rtl/a.v]
    tb_files: [tb/main.cpp]
    fault_kinds: [cpu_trap]
    tests:
      - name: first
        cycle_budget: 100
`

func TestParseManifestDefaults(t *testing.T) {
	manifest, err := ParseManifest([]byte(minimalManifest))
	if err != nil {
		t.Fatalf("minimal manifest rejected: %v", err)
	}
	if manifest.Testbenches[0].TimeoutSeconds != defaultTimeoutSeconds {
		t.Errorf("timeout_seconds default: got %d, want %d",
			manifest.Testbenches[0].TimeoutSeconds, defaultTimeoutSeconds)
	}
	names := manifest.TestNames()
	if len(names) != 1 || names[0] != "first" {
		t.Errorf("TestNames: got %v", names)
	}
}

func TestParseManifestRejectsMistakes(t *testing.T) {
	cases := []struct {
		name      string
		edit      func(string) string
		wantError string
	}{
		{
			name:      "absolute path",
			edit:      func(m string) string { return strings.Replace(m, "rtl/a.v", "/etc/a.v", 1) },
			wantError: "relative",
		},
		{
			name:      "path leaving the repository",
			edit:      func(m string) string { return strings.Replace(m, "rtl/a.v", "../a.v", 1) },
			wantError: "leaves the repository",
		},
		{
			name:      "path not in simplest form",
			edit:      func(m string) string { return strings.Replace(m, "rtl/a.v", "rtl/./a.v", 1) },
			wantError: "simplest form",
		},
		{
			name:      "same file listed twice",
			edit:      func(m string) string { return strings.Replace(m, "[tb/main.cpp]", "[tb/main.cpp, rtl/a.v]", 1) },
			wantError: "listed twice",
		},
		{
			name:      "zero cycle budget",
			edit:      func(m string) string { return strings.Replace(m, "cycle_budget: 100", "cycle_budget: 0", 1) },
			wantError: "cycle_budget",
		},
		{
			name:      "unknown fault kind",
			edit:      func(m string) string { return strings.Replace(m, "[cpu_trap]", "[gremlins]", 1) },
			wantError: "unknown fault kind",
		},
		{
			name:      "misspelled key",
			edit:      func(m string) string { return strings.Replace(m, "top_module", "top_modul", 1) },
			wantError: "not found",
		},
		{
			name:      "bad test name",
			edit:      func(m string) string { return strings.Replace(m, "name: first", "name: First-Test", 1) },
			wantError: "must match",
		},
		{
			name: "test defined in two testbenches",
			edit: func(m string) string {
				second := strings.Replace(m, "testbenches:\n", "", 1)
				second = strings.Replace(second, "name: one", "name: two", 1)
				return m + second
			},
			wantError: "defined in both",
		},
		{
			name:      "no testbenches",
			edit:      func(string) string { return "testbenches: []\n" },
			wantError: "no testbenches",
		},
	}

	for _, testCase := range cases {
		_, err := ParseManifest([]byte(testCase.edit(minimalManifest)))
		if err == nil {
			t.Errorf("%s: manifest was accepted", testCase.name)
			continue
		}
		if !strings.Contains(err.Error(), testCase.wantError) {
			t.Errorf("%s: error %q does not mention %q", testCase.name, err, testCase.wantError)
		}
	}
}
