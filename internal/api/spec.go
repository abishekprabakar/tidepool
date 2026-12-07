package api

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"

	"go.yaml.in/yaml/v3"

	"github.com/abishekprabakar/tidepool/internal/harness"
)

// Priorities of a regression.
const (
	PriorityPremerge = "premerge" // blocks someone's change from merging
	PriorityNightly  = "nightly"  // nobody is waiting for it
)

// Limits on a submitted regression.
const (
	MaxJobsPerRegression = 100000
	maxNameLength        = 100
)

// RegressionSpec is a regression as submitted: every listed test is run with
// every seed in the range. It is the content of a regress.yaml file and the
// JSON body of a submission.
type RegressionSpec struct {
	Name     string    `json:"name" yaml:"name"`
	Priority string    `json:"priority" yaml:"priority"`
	Tests    []string  `json:"tests" yaml:"tests"`
	Seeds    SeedRange `json:"seeds" yaml:"seeds"`

	// CycleBudget overrides every test's own cycle budget when non-zero.
	CycleBudget uint64 `json:"cycle_budget,omitempty" yaml:"cycle_budget"`
	// Faults turns on fault injection for the regression's jobs.
	Faults *harness.FaultConfig `json:"faults,omitempty" yaml:"faults"`

	// NoCache makes every job run: the result cache is neither read nor
	// written.
	NoCache bool `json:"no_cache,omitempty" yaml:"no_cache"`
	// CacheAuditPercent is the share of cache hits, from 0 to 100, that are
	// run again so the stored result can be checked against a fresh one.
	CacheAuditPercent float64 `json:"cache_audit_percent,omitempty" yaml:"cache_audit_percent"`
}

// SeedRange is the seeds First, First+1, ..., First+Count-1.
type SeedRange struct {
	First uint64 `json:"first" yaml:"first"`
	Count int    `json:"count" yaml:"count"`
}

// JobCount returns the number of jobs the regression expands to.
func (s *RegressionSpec) JobCount() int {
	return len(s.Tests) * s.Seeds.Count
}

// LoadSpecFile reads a regress.yaml file. The result still has to be
// validated against a manifest; the coordinator does that on submission.
func LoadSpecFile(path string) (*RegressionSpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read regression file: %w", err)
	}
	spec, err := ParseSpecYAML(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return spec, nil
}

// ParseSpecYAML parses the content of a regress.yaml file. Unknown keys are
// rejected, so a misspelled key is an error and not a silently ignored line.
func ParseSpecYAML(data []byte) (*RegressionSpec, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)

	var spec RegressionSpec
	if err := decoder.Decode(&spec); err != nil {
		return nil, fmt.Errorf("parse regression: %w", err)
	}
	return &spec, nil
}

// Validate checks a spec against the tests the manifest defines.
func (s *RegressionSpec) Validate(manifest *harness.Manifest) error {
	if s.Name == "" {
		return errors.New("name is empty")
	}
	if len(s.Name) > maxNameLength {
		return fmt.Errorf("name is longer than %d characters", maxNameLength)
	}
	if s.Priority != PriorityPremerge && s.Priority != PriorityNightly {
		return fmt.Errorf("priority is %q; it must be %q or %q", s.Priority, PriorityPremerge, PriorityNightly)
	}
	if err := s.validateSeeds(); err != nil {
		return err
	}
	if s.Faults != nil {
		if err := s.Faults.Validate(); err != nil {
			return fmt.Errorf("faults: %w", err)
		}
	}
	// The comparison is written so that NaN is rejected too.
	if !(s.CacheAuditPercent >= 0 && s.CacheAuditPercent <= 100) {
		return errors.New("cache_audit_percent must be between 0 and 100")
	}
	if s.NoCache && s.CacheAuditPercent > 0 {
		return errors.New("no_cache and cache_audit_percent are both set; with the cache bypassed there are no hits to audit")
	}
	return s.validateTests(manifest)
}

func (s *RegressionSpec) validateSeeds() error {
	if s.Seeds.Count < 1 {
		return errors.New("seeds.count must be at least 1")
	}
	// Seeds are stored in a signed 64-bit database column.
	lastSeedLimit := uint64(math.MaxInt64)
	if s.Seeds.First > lastSeedLimit || uint64(s.Seeds.Count-1) > lastSeedLimit-s.Seeds.First {
		return fmt.Errorf("seeds must not exceed %d", lastSeedLimit)
	}
	return nil
}

func (s *RegressionSpec) validateTests(manifest *harness.Manifest) error {
	if len(s.Tests) == 0 {
		return errors.New("tests is empty")
	}
	seen := make(map[string]bool)
	for _, name := range s.Tests {
		if seen[name] {
			return fmt.Errorf("test %q is listed twice", name)
		}
		seen[name] = true

		tb, _, err := manifest.FindTest(name)
		if err != nil {
			return err
		}
		if s.Faults != nil {
			if err := s.Faults.CheckTestbench(tb); err != nil {
				return fmt.Errorf("faults: test %q: %w", name, err)
			}
		}
	}
	if s.JobCount() > MaxJobsPerRegression {
		return fmt.Errorf("%d tests x %d seeds is %d jobs; the limit is %d",
			len(s.Tests), s.Seeds.Count, s.JobCount(), MaxJobsPerRegression)
	}
	return nil
}
