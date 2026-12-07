package harness

import (
	"os"
	"path/filepath"
	"testing"
)

const testSimulatorVersion = "Verilator 5.052 2026-09-05 rev v5.052"

// writeTestFile creates a file below root, making directories as needed.
func writeTestFile(t *testing.T, root string, relativePath string, content string) {
	t.Helper()
	path := filepath.Join(root, relativePath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create directory for %s: %v", relativePath, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", relativePath, err)
	}
}

// fingerprintFixture creates a small source tree and a testbench that uses it.
func fingerprintFixture(t *testing.T) (string, Testbench) {
	t.Helper()
	root := t.TempDir()
	writeTestFile(t, root, "rtl/top.v", "module top; endmodule\n")
	writeTestFile(t, root, "rtl/sub.v", "module sub; endmodule\n")
	writeTestFile(t, root, "tb/main.cpp", "int main() { return 0; }\n")
	writeTestFile(t, root, "tb/util.h", "#define UTIL 1\n")

	tb := Testbench{
		Name:           "fixture",
		TopModule:      "top",
		RTLFiles:       []string{"rtl/top.v", "rtl/sub.v"},
		TBFiles:        []string{"tb/main.cpp"},
		IncludedFiles:  []string{"tb/util.h"},
		IncludeDirs:    []string{"tb"},
		VerilatorFlags: []string{"-O3", "--x-assign", "fast"},
		CXXFlags:       []string{"-O2"},
	}
	return root, tb
}

func mustFingerprint(t *testing.T, root string, tb Testbench, version string) string {
	t.Helper()
	fingerprint, err := ModelFingerprint(root, tb, version)
	if err != nil {
		t.Fatalf("ModelFingerprint: %v", err)
	}
	return fingerprint
}

func TestFingerprintIsStable(t *testing.T) {
	root, tb := fingerprintFixture(t)
	first := mustFingerprint(t, root, tb, testSimulatorVersion)
	second := mustFingerprint(t, root, tb, testSimulatorVersion)
	if first != second {
		t.Fatalf("same inputs gave two fingerprints: %s and %s", first, second)
	}
	if len(first) != 64 {
		t.Errorf("fingerprint is %d characters, want 64 hex digits", len(first))
	}
}

// The fingerprint must not depend on where the repository is checked out,
// or two workers with different mount points could never share a model.
func TestFingerprintIgnoresRepositoryLocation(t *testing.T) {
	rootA, tb := fingerprintFixture(t)
	rootB, _ := fingerprintFixture(t)
	if rootA == rootB {
		t.Fatal("fixture directories are the same")
	}
	a := mustFingerprint(t, rootA, tb, testSimulatorVersion)
	b := mustFingerprint(t, rootB, tb, testSimulatorVersion)
	if a != b {
		t.Fatal("identical trees in two locations gave different fingerprints")
	}
}

// Every input that can change what the model does must change the
// fingerprint. Each case alters exactly one thing.
func TestFingerprintChangesWithEveryInput(t *testing.T) {
	cases := []struct {
		name   string
		change func(t *testing.T, root string, tb *Testbench, version *string)
	}{
		{
			name: "RTL file contents",
			change: func(t *testing.T, root string, tb *Testbench, version *string) {
				writeTestFile(t, root, "rtl/sub.v", "module sub; wire x; endmodule\n")
			},
		},
		{
			name: "testbench file contents",
			change: func(t *testing.T, root string, tb *Testbench, version *string) {
				writeTestFile(t, root, "tb/main.cpp", "int main() { return 1; }\n")
			},
		},
		{
			name: "included file contents",
			change: func(t *testing.T, root string, tb *Testbench, version *string) {
				writeTestFile(t, root, "tb/util.h", "#define UTIL 2\n")
			},
		},
		{
			name: "simulator version",
			change: func(t *testing.T, root string, tb *Testbench, version *string) {
				*version = "Verilator 5.054 2026-11-01 rev v5.054"
			},
		},
		{
			name: "verilator flag added",
			change: func(t *testing.T, root string, tb *Testbench, version *string) {
				tb.VerilatorFlags = append(tb.VerilatorFlags, "--x-initial", "0")
			},
		},
		{
			name: "verilator flag value changed",
			change: func(t *testing.T, root string, tb *Testbench, version *string) {
				tb.VerilatorFlags = []string{"-O3", "--x-assign", "unique"}
			},
		},
		{
			name: "verilator flag order",
			change: func(t *testing.T, root string, tb *Testbench, version *string) {
				tb.VerilatorFlags = []string{"--x-assign", "fast", "-O3"}
			},
		},
		{
			name: "C++ flag",
			change: func(t *testing.T, root string, tb *Testbench, version *string) {
				tb.CXXFlags = []string{"-O0"}
			},
		},
		{
			name: "top module",
			change: func(t *testing.T, root string, tb *Testbench, version *string) {
				tb.TopModule = "sub"
			},
		},
		{
			name: "include directory",
			change: func(t *testing.T, root string, tb *Testbench, version *string) {
				tb.IncludeDirs = []string{"rtl"}
			},
		},
		{
			name: "file removed from the list",
			change: func(t *testing.T, root string, tb *Testbench, version *string) {
				tb.RTLFiles = []string{"rtl/top.v"}
			},
		},
		{
			name: "file order",
			change: func(t *testing.T, root string, tb *Testbench, version *string) {
				tb.RTLFiles = []string{"rtl/sub.v", "rtl/top.v"}
			},
		},
		{
			name: "file renamed, same contents",
			change: func(t *testing.T, root string, tb *Testbench, version *string) {
				writeTestFile(t, root, "rtl/sub2.v", "module sub; endmodule\n")
				tb.RTLFiles = []string{"rtl/top.v", "rtl/sub2.v"}
			},
		},
		{
			name: "file moved between lists",
			change: func(t *testing.T, root string, tb *Testbench, version *string) {
				tb.TBFiles = []string{"tb/main.cpp", "tb/util.h"}
				tb.IncludedFiles = nil
			},
		},
	}

	for _, testCase := range cases {
		root, tb := fingerprintFixture(t)
		version := testSimulatorVersion
		before := mustFingerprint(t, root, tb, version)

		testCase.change(t, root, &tb, &version)
		after := mustFingerprint(t, root, tb, version)

		if before == after {
			t.Errorf("%s: fingerprint did not change", testCase.name)
		}
	}
}

// Fields are length-prefixed, so splitting a value differently gives a
// different fingerprint. Without that, the flag list ["-O3", "-x"] and the
// single flag "-O3 -x" could hash to the same bytes.
func TestFingerprintFieldsCannotRunTogether(t *testing.T) {
	root, tb := fingerprintFixture(t)

	tb.VerilatorFlags = []string{"-O3", "-x"}
	split := mustFingerprint(t, root, tb, testSimulatorVersion)
	tb.VerilatorFlags = []string{"-O3 -x"}
	joined := mustFingerprint(t, root, tb, testSimulatorVersion)

	if split == joined {
		t.Fatal("two different flag lists gave the same fingerprint")
	}
}

func TestFingerprintFailsOnMissingFile(t *testing.T) {
	root, tb := fingerprintFixture(t)
	tb.RTLFiles = append(tb.RTLFiles, "rtl/missing.v")
	if _, err := ModelFingerprint(root, tb, testSimulatorVersion); err == nil {
		t.Fatal("expected an error for a listed file that does not exist")
	}
}

// copyManifestInputs copies every file the repository manifest lists into a
// fresh directory, so a test can edit them without touching the checkout.
func copyManifestInputs(t *testing.T, manifest *Manifest) string {
	t.Helper()
	source := repositoryRoot(t)
	destination := t.TempDir()
	copied := make(map[string]bool)
	for _, tb := range manifest.Testbenches {
		for _, path := range tb.InputFiles() {
			if copied[path] {
				continue
			}
			copied[path] = true
			data, err := os.ReadFile(filepath.Join(source, path))
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			writeTestFile(t, destination, path, string(data))
		}
	}
	return destination
}

// The property the warm-cache benchmark rests on, checked against the real
// manifest: editing a file changes the fingerprint of exactly the testbenches
// that list it.
func TestRepositoryDependencySets(t *testing.T) {
	manifest := loadRepositoryManifest(t)
	soc, err := manifest.FindTestbench("soc")
	if err != nil {
		t.Fatal(err)
	}
	sha, err := manifest.FindTestbench("sha256")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		file        string
		affectsSoC  bool
		affectsSha  bool
		description string
	}{
		{"dut/rv-secure-boot-soc/rtl/uart.v", true, false, "RTL used only by the SoC"},
		{"dut/rv-secure-boot-soc/rtl/third_party/picorv32/picorv32.v", true, false, "the CPU core"},
		{"dut/rv-secure-boot-soc/rtl/sha256_core.v", true, true, "RTL used by both"},
		{"dut/rv-secure-boot-soc/generated/memmap.vh", true, false, "Verilog header included by the SoC top level"},
		{"dut/rv-secure-boot-soc/generated/regs.h", true, true, "C header included by both testbenches"},
		{"tb/common/prng.h", true, true, "shared testbench header"},
		{"tb/soc/refmodel.cpp", true, false, "SoC testbench source"},
		{"tb/soc/soc.vlt", true, false, "SoC signal visibility settings"},
		{"tb/sha256/sha256_ref.cpp", false, true, "SHA-256 testbench source"},
	}

	for _, testCase := range cases {
		root := copyManifestInputs(t, manifest)
		socBefore := mustFingerprint(t, root, soc, testSimulatorVersion)
		shaBefore := mustFingerprint(t, root, sha, testSimulatorVersion)

		path := filepath.Join(root, testCase.file)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", testCase.file, err)
		}
		// A comment is enough: the fingerprint covers file contents, not
		// what the compiler makes of them.
		if err := os.WriteFile(path, append(data, []byte("\n// edited\n")...), 0o644); err != nil {
			t.Fatalf("edit %s: %v", testCase.file, err)
		}

		socChanged := mustFingerprint(t, root, soc, testSimulatorVersion) != socBefore
		shaChanged := mustFingerprint(t, root, sha, testSimulatorVersion) != shaBefore
		if socChanged != testCase.affectsSoC {
			t.Errorf("%s (%s): soc fingerprint changed = %t, want %t",
				testCase.file, testCase.description, socChanged, testCase.affectsSoC)
		}
		if shaChanged != testCase.affectsSha {
			t.Errorf("%s (%s): sha256 fingerprint changed = %t, want %t",
				testCase.file, testCase.description, shaChanged, testCase.affectsSha)
		}
	}
}
