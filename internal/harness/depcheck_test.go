package harness

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseDependencyFile(t *testing.T) {
	cases := []struct {
		name string
		data string
		want []string
	}{
		{
			name: "compiler output with continuation lines",
			data: "main.o: /repo/tb/main.cpp \\\n  /repo/tb/util.h \\\n  Vtop.h\n",
			want: []string{"/repo/tb/main.cpp", "/repo/tb/util.h", "Vtop.h"},
		},
		{
			name: "phony rules for headers are skipped",
			data: "main.o: /repo/tb/main.cpp /repo/tb/util.h\n/repo/tb/util.h:\n",
			want: []string{"/repo/tb/main.cpp", "/repo/tb/util.h"},
		},
		{
			name: "simulator output with several targets and a spaced colon",
			data: "/b/Vtop.cpp /b/Vtop.h : /usr/bin/verilator_bin /repo/rtl/top.v /repo/rtl/inc.vh\n",
			want: []string{"/usr/bin/verilator_bin", "/repo/rtl/top.v", "/repo/rtl/inc.vh"},
		},
		{
			name: "escaped space inside a path",
			data: "main.o: /my\\ repo/tb/main.cpp /my\\ repo/tb/util.h\n",
			want: []string{"/my repo/tb/main.cpp", "/my repo/tb/util.h"},
		},
		{
			name: "empty file",
			data: "",
			want: nil,
		},
	}
	for _, testCase := range cases {
		got := parseDependencyFile(testCase.data)
		if !reflect.DeepEqual(got, testCase.want) {
			t.Errorf("%s:\n got  %q\n want %q", testCase.name, got, testCase.want)
		}
	}
}

// dependencyFixture lays out a fake repository with a model directory whose
// dependency files name the given prerequisites.
func dependencyFixture(t *testing.T, prerequisites []string) (root string, buildDir string, modelDir string) {
	t.Helper()
	root = t.TempDir()
	buildDir = filepath.Join(root, "build")
	modelDir = filepath.Join(buildDir, "models", "fixture")

	var lines []string
	for _, prerequisite := range prerequisites {
		// Paths that start with "$ROOT/" are placed inside the repository.
		prerequisite = strings.Replace(prerequisite, "$ROOT", root, 1)
		lines = append(lines, prerequisite)
	}
	content := "main.o: " + strings.Join(lines, " \\\n  ") + "\n"
	writeTestFile(t, modelDir, "main.d", content)
	return root, buildDir, modelDir
}

func TestCheckDeclaredInputsAcceptsExactManifest(t *testing.T) {
	root, buildDir, modelDir := dependencyFixture(t, []string{
		"$ROOT/tb/main.cpp",
		"$ROOT/tb/util.h",
		"$ROOT/dut/top.v",
		"Vtop.h",                            // generated: relative to the model directory
		"$ROOT/build/models/fixture/Vtop.h", // generated: absolute, inside the build directory
		"/usr/include/stdio.h",              // system header: outside the repository
		"/usr/local/share/verilator/include/verilated.h",
	})
	declared := []string{"dut/top.v", "tb/main.cpp", "tb/util.h"}
	if err := checkDeclaredInputs(root, buildDir, modelDir, declared); err != nil {
		t.Fatalf("exact manifest rejected: %v", err)
	}
}

// The check that matters for cache correctness: a file the build read but the
// manifest does not list.
func TestCheckDeclaredInputsRejectsUndeclaredFile(t *testing.T) {
	root, buildDir, modelDir := dependencyFixture(t, []string{
		"$ROOT/tb/main.cpp",
		"$ROOT/tb/util.h",
		"$ROOT/tb/forgotten.h",
	})
	declared := []string{"tb/main.cpp", "tb/util.h"}

	err := checkDeclaredInputs(root, buildDir, modelDir, declared)
	if err == nil {
		t.Fatal("undeclared file was accepted")
	}
	if !strings.Contains(err.Error(), "tb/forgotten.h") {
		t.Errorf("error does not name the undeclared file: %v", err)
	}
	if !strings.Contains(err.Error(), "does not list") {
		t.Errorf("unexpected error text: %v", err)
	}
}

func TestCheckDeclaredInputsRejectsUnusedFile(t *testing.T) {
	root, buildDir, modelDir := dependencyFixture(t, []string{"$ROOT/tb/main.cpp"})
	declared := []string{"tb/main.cpp", "tb/never_included.h"}

	err := checkDeclaredInputs(root, buildDir, modelDir, declared)
	if err == nil {
		t.Fatal("unused manifest entry was accepted")
	}
	if !strings.Contains(err.Error(), "tb/never_included.h") {
		t.Errorf("error does not name the unused file: %v", err)
	}
}

// Without dependency files nothing can be verified, and that must not pass
// silently.
func TestCheckDeclaredInputsNeedsDependencyFiles(t *testing.T) {
	root := t.TempDir()
	buildDir := filepath.Join(root, "build")
	modelDir := filepath.Join(buildDir, "models", "empty")
	writeTestFile(t, modelDir, "build.log", "nothing here\n")

	if err := checkDeclaredInputs(root, buildDir, modelDir, []string{"tb/main.cpp"}); err == nil {
		t.Fatal("expected an error when the model directory has no dependency files")
	}
}

func TestIsInside(t *testing.T) {
	cases := []struct {
		dir  string
		path string
		want bool
	}{
		{"/work", "/work/tb/main.cpp", true},
		{"/work", "/work", true},
		{"/work", "/workspace/main.cpp", false},
		{"/work", "/usr/include/stdio.h", false},
		{"/work/build", "/work/tb/main.cpp", false},
	}
	for _, testCase := range cases {
		got := isInside(testCase.dir, testCase.path)
		if got != testCase.want {
			t.Errorf("isInside(%q, %q) = %t, want %t", testCase.dir, testCase.path, got, testCase.want)
		}
	}
}
