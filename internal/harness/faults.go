package harness

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"

	"go.yaml.in/yaml/v3"
)

// Fault kinds a testbench can be asked to inject. Each one disturbs the
// simulation so that the testbench's normal checking code reports the failure.
const (
	FaultScoreboardMismatch = "scoreboard_mismatch" // corrupt DUT state; the checker reports a mismatch
	FaultCPUTrap            = "cpu_trap"            // plant an illegal instruction
	FaultWatchdogTimeout    = "watchdog_timeout"    // make the DUT hang
	FaultSimCrash           = "sim_crash"           // kill the simulator process mid-run
)

var knownFaultKinds = []string{
	FaultScoreboardMismatch,
	FaultCPUTrap,
	FaultWatchdogTimeout,
	FaultSimCrash,
}

// IsKnownFaultKind reports whether kind is one of the fault kinds above.
func IsKnownFaultKind(kind string) bool {
	for _, known := range knownFaultKinds {
		if known == kind {
			return true
		}
	}
	return false
}

// Fault classes.
const (
	// FaultClassDeterministic: the job fails every time it runs.
	FaultClassDeterministic = "deterministic"
	// FaultClassFlaky: each run of the job fails with some probability.
	FaultClassFlaky = "flaky"
)

// FaultConfig says what share of jobs should fail, and how. It exists so that
// triage and flaky-test detection have failures to work on; the DUT itself
// passes every test.
type FaultConfig struct {
	// Salt changes which jobs are picked without changing how many.
	Salt          string              `yaml:"salt" json:"salt"`
	Deterministic DeterministicFaults `yaml:"deterministic" json:"deterministic"`
	Flaky         FlakyFaults         `yaml:"flaky" json:"flaky"`
}

// DeterministicFaults configures jobs that fail on every run.
type DeterministicFaults struct {
	Percent float64  `yaml:"percent" json:"percent"`
	Kinds   []string `yaml:"kinds" json:"kinds"`
}

// FlakyFaults configures jobs that fail on some runs and pass on others.
type FlakyFaults struct {
	Percent float64 `yaml:"percent" json:"percent"`
	// FailProbability is the chance that one run of a flaky job fails.
	FailProbability float64  `yaml:"fail_probability" json:"fail_probability"`
	Kinds           []string `yaml:"kinds" json:"kinds"`
}

// FaultDecision is the outcome of applying a FaultConfig to one run of one
// job. The zero value means no fault. It is stored with the result as ground
// truth, so tests can score triage and flaky detection against it.
type FaultDecision struct {
	Class string `json:"class"` // "", "deterministic" or "flaky"
	Kind  string `json:"kind"`  // the fault to inject when Fired is true
	Fired bool   `json:"fired"` // whether this particular run injects the fault
}

// bucketCount is the resolution of the percentages: one bucket is 0.01%.
const bucketCount = 10000

// LoadFaultConfig reads and validates a fault configuration file.
func LoadFaultConfig(path string) (*FaultConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read fault config: %w", err)
	}
	config, err := ParseFaultConfig(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return config, nil
}

// ParseFaultConfig parses and validates fault configuration YAML.
func ParseFaultConfig(data []byte) (*FaultConfig, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)

	var config FaultConfig
	if err := decoder.Decode(&config); err != nil {
		return nil, fmt.Errorf("parse fault config: %w", err)
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	return &config, nil
}

// Validate checks the percentages, the probability and the kind names.
func (c *FaultConfig) Validate() error {
	if c.Deterministic.Percent < 0 || c.Flaky.Percent < 0 {
		return errors.New("percent must not be negative")
	}
	if c.Deterministic.Percent+c.Flaky.Percent > 100 {
		return errors.New("deterministic.percent and flaky.percent add up to more than 100")
	}
	if c.Deterministic.Percent > 0 && len(c.Deterministic.Kinds) == 0 {
		return errors.New("deterministic.kinds is empty")
	}
	if c.Flaky.Percent > 0 {
		if len(c.Flaky.Kinds) == 0 {
			return errors.New("flaky.kinds is empty")
		}
		if c.Flaky.FailProbability <= 0 || c.Flaky.FailProbability > 1 {
			return errors.New("flaky.fail_probability must be greater than 0 and at most 1")
		}
	}
	for _, kind := range c.Deterministic.Kinds {
		if !IsKnownFaultKind(kind) {
			return fmt.Errorf("deterministic.kinds: unknown fault kind %q", kind)
		}
	}
	for _, kind := range c.Flaky.Kinds {
		if !IsKnownFaultKind(kind) {
			return fmt.Errorf("flaky.kinds: unknown fault kind %q", kind)
		}
	}
	return nil
}

// CheckTestbench reports an error if the configuration could pick a job of
// this testbench for a fault but names no fault kind the testbench
// implements. Checking this when a regression is submitted avoids finding it
// out job by job on the workers.
func (c *FaultConfig) CheckTestbench(tb Testbench) error {
	if c.Deterministic.Percent > 0 {
		if _, err := pickKind(c.Deterministic.Kinds, tb, 0); err != nil {
			return fmt.Errorf("deterministic.kinds: %w", err)
		}
	}
	if c.Flaky.Percent > 0 {
		if _, err := pickKind(c.Flaky.Kinds, tb, 0); err != nil {
			return fmt.Errorf("flaky.kinds: %w", err)
		}
	}
	return nil
}

// Decide applies the configuration to one run of the job (test, seed).
//
// Which jobs are affected, and with which fault kind, depends only on the
// salt, the test name and the seed. A deterministic failure therefore fails
// identically on every rerun, on any worker. The only thing that varies
// between runs is whether a flaky job's fault fires this time; that comes
// from the random function, which must return values in [0, 1).
func (c *FaultConfig) Decide(tb Testbench, test string, seed uint64, random func() float64) (FaultDecision, error) {
	digest := c.jobDigest(test, seed)
	bucket := binary.BigEndian.Uint64(digest[0:8]) % bucketCount
	kindSelector := binary.BigEndian.Uint64(digest[8:16])

	// The buckets are split into three ranges:
	//   [0, deterministicEnd)             deterministic failures
	//   [deterministicEnd, flakyEnd)      flaky jobs
	//   [flakyEnd, bucketCount)           untouched
	deterministicEnd := percentToBuckets(c.Deterministic.Percent)
	flakyEnd := deterministicEnd + percentToBuckets(c.Flaky.Percent)

	if bucket < deterministicEnd {
		kind, err := pickKind(c.Deterministic.Kinds, tb, kindSelector)
		if err != nil {
			return FaultDecision{}, fmt.Errorf("deterministic fault for test %q: %w", test, err)
		}
		return FaultDecision{Class: FaultClassDeterministic, Kind: kind, Fired: true}, nil
	}

	if bucket < flakyEnd {
		kind, err := pickKind(c.Flaky.Kinds, tb, kindSelector)
		if err != nil {
			return FaultDecision{}, fmt.Errorf("flaky fault for test %q: %w", test, err)
		}
		fired := random() < c.Flaky.FailProbability
		return FaultDecision{Class: FaultClassFlaky, Kind: kind, Fired: fired}, nil
	}

	return FaultDecision{}, nil
}

// jobDigest hashes the salt, test name and seed. The zero bytes keep the
// fields apart, so ("ab", "c") and ("a", "bc") hash differently.
func (c *FaultConfig) jobDigest(test string, seed uint64) [sha256.Size]byte {
	var buffer bytes.Buffer
	buffer.WriteString("tidepool-fault-v1")
	buffer.WriteByte(0)
	buffer.WriteString(c.Salt)
	buffer.WriteByte(0)
	buffer.WriteString(test)
	buffer.WriteByte(0)
	buffer.WriteString(strconv.FormatUint(seed, 10))
	return sha256.Sum256(buffer.Bytes())
}

func percentToBuckets(percent float64) uint64 {
	return uint64(math.Round(percent * bucketCount / 100))
}

// pickKind chooses one of the configured kinds that the testbench implements.
func pickKind(configured []string, tb Testbench, selector uint64) (string, error) {
	var usable []string
	for _, kind := range configured {
		if tb.SupportsFault(kind) {
			usable = append(usable, kind)
		}
	}
	if len(usable) == 0 {
		return "", fmt.Errorf("testbench %q implements none of the configured kinds %v", tb.Name, configured)
	}
	return usable[selector%uint64(len(usable))], nil
}

// CryptoRandomFloat returns a random number in [0, 1) from the operating
// system's entropy source. It is deliberately not seeded and not
// reproducible: flaky faults are meant to differ from run to run.
func CryptoRandomFloat() float64 {
	var raw [8]byte
	// crypto/rand.Read does not return an error on supported platforms; it
	// aborts the program if the system cannot provide randomness.
	_, _ = rand.Read(raw[:])
	// Keep 53 bits, the precision of a float64, and scale into [0, 1).
	return float64(binary.BigEndian.Uint64(raw[:])>>11) / float64(1<<53)
}
