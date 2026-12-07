package harness

import (
	"context"
	"path/filepath"
)

// JobFacts are the properties of this checkout and this machine's simulator
// that decide what a job's result will be, apart from the job's own test
// name, seed and fault settings. They are computed without building or
// running anything. The result cache key is made from them.
type JobFacts struct {
	Testbench string
	// ModelFingerprint covers the contents of every RTL and testbench file
	// of the test's testbench, the simulator version and the compile flags.
	ModelFingerprint string
	SimulatorVersion string
	// CycleBudget is the budget a run would actually use: the override if
	// there is one, otherwise the test's own budget from the manifest.
	CycleBudget uint64
	// TimeoutSeconds is the wall-clock limit; a run that exceeds it fails.
	TimeoutSeconds int
	// FaultKinds are the fault kinds the testbench implements. With fault
	// injection on, they decide which fault a job gets.
	FaultKinds []string
}

// LiveRunner runs tests against the repository as it is on disk at the
// moment of each call. It reads the manifest again for every job, and hashes
// the source files again, so an edit to either takes effect at the next job
// without restarting the worker. Nothing about the sources is remembered
// between jobs; that is what lets the result cache trust the facts it is
// given.
type LiveRunner struct {
	manifestPath string
	builder      *Builder
	randomFloat  func() float64
}

// NewLiveRunner returns a LiveRunner for the builder's repository root.
func NewLiveRunner(builder *Builder) *LiveRunner {
	return &LiveRunner{
		manifestPath: filepath.Join(builder.Root(), "tb", "manifest.yaml"),
		builder:      builder,
		randomFloat:  CryptoRandomFloat,
	}
}

// Facts returns the facts for one test as the files are right now.
// cycleBudget is the regression's override, or 0 for the test's own budget.
func (r *LiveRunner) Facts(test string, cycleBudget uint64) (JobFacts, error) {
	manifest, err := LoadManifest(r.manifestPath)
	if err != nil {
		return JobFacts{}, err
	}
	tb, testEntry, err := manifest.FindTest(test)
	if err != nil {
		return JobFacts{}, err
	}
	fingerprint, err := ModelFingerprint(r.builder.Root(), tb, r.builder.SimulatorVersion())
	if err != nil {
		return JobFacts{}, err
	}

	facts := JobFacts{
		Testbench:        tb.Name,
		ModelFingerprint: fingerprint,
		SimulatorVersion: r.builder.SimulatorVersion(),
		CycleBudget:      testEntry.CycleBudget,
		TimeoutSeconds:   tb.TimeoutSeconds,
		FaultKinds:       tb.FaultKinds,
	}
	if cycleBudget != 0 {
		facts.CycleBudget = cycleBudget
	}
	return facts, nil
}

// Run runs one test with the manifest as it is right now.
func (r *LiveRunner) Run(ctx context.Context, request RunRequest) (Result, error) {
	manifest, err := LoadManifest(r.manifestPath)
	if err != nil {
		return Result{}, err
	}
	runner := &Runner{Manifest: manifest, Builder: r.builder, RandomFloat: r.randomFloat}
	return runner.Run(ctx, request)
}

// SetRandomFloat replaces the source of randomness that decides whether a
// flaky fault fires on a given run. It is meant for tests, which use it to
// script a job that fails once and then passes.
func (r *LiveRunner) SetRandomFloat(random func() float64) {
	r.randomFloat = random
}
