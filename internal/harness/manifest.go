// Package harness builds simulation models with Verilator and runs single
// tests on them. One test run is identified by a test name and a seed.
package harness

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Manifest is the parsed form of tb/manifest.yaml.
type Manifest struct {
	Testbenches []Testbench `yaml:"testbenches"`
}

// Testbench describes one compiled simulation model: the files that go into
// it, how to compile it, and the tests it can run.
type Testbench struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	TopModule   string `yaml:"top_module"`

	// RTLFiles and TBFiles are passed to Verilator. IncludedFiles are read
	// during the build because one of the other files includes them. All
	// three lists feed the model fingerprint.
	RTLFiles      []string `yaml:"rtl_files"`
	TBFiles       []string `yaml:"tb_files"`
	IncludedFiles []string `yaml:"included_files"`
	IncludeDirs   []string `yaml:"include_dirs"`

	VerilatorFlags []string `yaml:"verilator_flags"`
	CXXFlags       []string `yaml:"cxx_flags"`

	// TimeoutSeconds is the wall-clock limit for one test run.
	TimeoutSeconds int `yaml:"timeout_seconds"`

	// FaultKinds lists the injected faults this testbench implements.
	FaultKinds []string `yaml:"fault_kinds"`

	Tests []Test `yaml:"tests"`
}

// Test is one named test of a testbench.
type Test struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`

	// CycleBudget is roughly how many clock cycles one run simulates.
	CycleBudget uint64 `yaml:"cycle_budget"`
}

const defaultTimeoutSeconds = 120

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// LoadManifest reads and validates a manifest file.
func LoadManifest(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	manifest, err := ParseManifest(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return manifest, nil
}

// ParseManifest parses and validates manifest YAML. Unknown keys are errors,
// so a misspelled key cannot be silently ignored.
func ParseManifest(data []byte) (*Manifest, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)

	var manifest Manifest
	if err := decoder.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	for i := range manifest.Testbenches {
		if manifest.Testbenches[i].TimeoutSeconds == 0 {
			manifest.Testbenches[i].TimeoutSeconds = defaultTimeoutSeconds
		}
	}
	if err := manifest.validate(); err != nil {
		return nil, err
	}
	return &manifest, nil
}

func (m *Manifest) validate() error {
	if len(m.Testbenches) == 0 {
		return errors.New("manifest has no testbenches")
	}

	testbenchNames := make(map[string]bool)
	// Test names must be unique across the whole manifest, because a
	// regression refers to a test by name alone.
	testOwners := make(map[string]string)

	for _, tb := range m.Testbenches {
		if !namePattern.MatchString(tb.Name) {
			return fmt.Errorf("testbench name %q must match %s", tb.Name, namePattern)
		}
		if testbenchNames[tb.Name] {
			return fmt.Errorf("testbench %q is defined twice", tb.Name)
		}
		testbenchNames[tb.Name] = true

		if err := tb.validate(); err != nil {
			return fmt.Errorf("testbench %q: %w", tb.Name, err)
		}
		for _, test := range tb.Tests {
			owner, taken := testOwners[test.Name]
			if taken {
				return fmt.Errorf("test %q is defined in both %q and %q", test.Name, owner, tb.Name)
			}
			testOwners[test.Name] = tb.Name
		}
	}
	return nil
}

func (tb *Testbench) validate() error {
	if tb.TopModule == "" {
		return errors.New("top_module is required")
	}
	if len(tb.RTLFiles) == 0 {
		return errors.New("rtl_files is empty")
	}
	if len(tb.TBFiles) == 0 {
		return errors.New("tb_files is empty")
	}
	if tb.TimeoutSeconds < 0 {
		return errors.New("timeout_seconds must not be negative")
	}

	seenFiles := make(map[string]bool)
	for _, path := range tb.InputFiles() {
		if err := checkRelativePath(path); err != nil {
			return err
		}
		if seenFiles[path] {
			return fmt.Errorf("file %q is listed twice", path)
		}
		seenFiles[path] = true
	}
	for _, dir := range tb.IncludeDirs {
		if err := checkRelativePath(dir); err != nil {
			return err
		}
	}

	for _, kind := range tb.FaultKinds {
		if !IsKnownFaultKind(kind) {
			return fmt.Errorf("unknown fault kind %q", kind)
		}
	}

	if len(tb.Tests) == 0 {
		return errors.New("no tests")
	}
	for _, test := range tb.Tests {
		if !namePattern.MatchString(test.Name) {
			return fmt.Errorf("test name %q must match %s", test.Name, namePattern)
		}
		if test.CycleBudget == 0 {
			return fmt.Errorf("test %q: cycle_budget must be greater than zero", test.Name)
		}
	}
	return nil
}

// checkRelativePath rejects paths that could point outside the repository.
// The fingerprint only covers files inside it.
func checkRelativePath(path string) error {
	if path == "" {
		return errors.New("empty path")
	}
	if filepath.IsAbs(path) {
		return fmt.Errorf("path %q must be relative to the repository root", path)
	}
	cleaned := filepath.ToSlash(filepath.Clean(path))
	if cleaned != path {
		return fmt.Errorf("path %q is not in its simplest form (expected %q)", path, cleaned)
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("path %q leaves the repository root", path)
	}
	return nil
}

// InputFiles returns every file that goes into the testbench's model, in
// manifest order: RTL files, then testbench files, then included files.
func (tb *Testbench) InputFiles() []string {
	files := make([]string, 0, len(tb.RTLFiles)+len(tb.TBFiles)+len(tb.IncludedFiles))
	files = append(files, tb.RTLFiles...)
	files = append(files, tb.TBFiles...)
	files = append(files, tb.IncludedFiles...)
	return files
}

// SupportsFault reports whether the testbench implements a fault kind.
func (tb *Testbench) SupportsFault(kind string) bool {
	for _, supported := range tb.FaultKinds {
		if supported == kind {
			return true
		}
	}
	return false
}

// FindTest looks a test up by name and returns it with its testbench.
func (m *Manifest) FindTest(name string) (Testbench, Test, error) {
	for _, tb := range m.Testbenches {
		for _, test := range tb.Tests {
			if test.Name == name {
				return tb, test, nil
			}
		}
	}
	return Testbench{}, Test{}, fmt.Errorf("unknown test %q", name)
}

// FindTestbench looks a testbench up by name.
func (m *Manifest) FindTestbench(name string) (Testbench, error) {
	for _, tb := range m.Testbenches {
		if tb.Name == name {
			return tb, nil
		}
	}
	return Testbench{}, fmt.Errorf("unknown testbench %q", name)
}

// TestNames returns the names of all tests, in manifest order.
func (m *Manifest) TestNames() []string {
	var names []string
	for _, tb := range m.Testbenches {
		for _, test := range tb.Tests {
			names = append(names, test.Name)
		}
	}
	return names
}
