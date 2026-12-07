// Package cachekey builds the key under which a job's result is cached.
//
// The rule the key has to satisfy: two jobs may share a key only if running
// either of them would give the same result. So the key is a hash over
// everything that can change a result. docs/CACHE_CORRECTNESS.md lists each
// input, why it is there and which test proves it matters.
package cachekey

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"strconv"

	"github.com/abishekprabakar/tidepool/internal/harness"
)

// formatVersion is hashed first. Changing how the key is built means changing
// this string, which makes every old key unreachable instead of letting an
// old entry be read under a new meaning.
const formatVersion = "tidepool-cache-key-v1"

// Inputs is everything a job's result depends on.
//
// The first group describes the job and comes from the coordinator's own
// record of it. The second group describes the worker that would run it and
// is reported by that worker.
type Inputs struct {
	Test string `json:"test"`
	Seed uint64 `json:"seed"`
	// Faults is the regression's fault injection config; nil means none.
	// It is hashed in full, so a result from a run with fault injection is
	// never used for a run without it, or for a run with other settings.
	Faults *harness.FaultConfig `json:"faults"`

	// CycleBudget is the budget the run uses: the regression's override, or
	// the test's budget from the worker's manifest.
	CycleBudget uint64 `json:"cycle_budget"`
	// ModelFingerprint covers the contents of every RTL and testbench file
	// of the test's testbench, the simulator version and the compile flags.
	ModelFingerprint string `json:"model_fingerprint"`
	// SimulatorVersion is also part of ModelFingerprint. It is listed again
	// so that it can be read in a stored key's inputs.
	SimulatorVersion string `json:"simulator_version"`
	// FaultKinds are the fault kinds the testbench implements, in manifest
	// order. With fault injection on, they decide which fault a job gets.
	FaultKinds []string `json:"fault_kinds"`
	// TimeoutSeconds is the wall-clock limit of a run.
	TimeoutSeconds int `json:"timeout_seconds"`
	// ImageDigest identifies the worker's container image: the C++
	// compiler, the libraries, and the tidepool binary with the harness in
	// it.
	ImageDigest string `json:"image_digest"`
	// Platform is the worker's operating system and CPU architecture, for
	// example "linux/arm64".
	Platform string `json:"platform"`
}

// Validate reports an error if an input that must be present is missing. A
// key built from a missing input would be shared by jobs that differ in it.
func (in Inputs) Validate() error {
	if in.Test == "" {
		return errors.New("test is empty")
	}
	if in.CycleBudget == 0 {
		return errors.New("cycle budget is zero")
	}
	if len(in.ModelFingerprint) != sha256.Size*2 {
		return errors.New("model fingerprint is not a SHA-256")
	}
	if in.SimulatorVersion == "" {
		return errors.New("simulator version is empty")
	}
	if in.TimeoutSeconds <= 0 {
		return errors.New("timeout is not positive")
	}
	if in.ImageDigest == "" {
		return errors.New("image digest is empty")
	}
	if in.Platform == "" {
		return errors.New("platform is empty")
	}
	return nil
}

// Compute returns the cache key for the inputs, as 64 hex digits.
func Compute(in Inputs) (string, error) {
	if err := in.Validate(); err != nil {
		return "", fmt.Errorf("cache key inputs: %w", err)
	}

	hasher := sha256.New()
	writeField(hasher, "format", formatVersion)
	writeField(hasher, "test", in.Test)
	writeField(hasher, "seed", strconv.FormatUint(in.Seed, 10))
	writeField(hasher, "cycle_budget", strconv.FormatUint(in.CycleBudget, 10))
	writeField(hasher, "model_fingerprint", in.ModelFingerprint)
	writeField(hasher, "simulator_version", in.SimulatorVersion)
	writeField(hasher, "timeout_seconds", strconv.Itoa(in.TimeoutSeconds))
	writeField(hasher, "image_digest", in.ImageDigest)
	writeField(hasher, "platform", in.Platform)
	writeList(hasher, "fault_kinds", in.FaultKinds)
	writeFaults(hasher, in.Faults)
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// writeField adds one named value to the hash. The value's length is written
// before the value, so no two different sequences of fields produce the same
// bytes: ("ab", "c") and ("a", "bc") hash differently.
func writeField(hasher hash.Hash, name string, value string) {
	fmt.Fprintf(hasher, "%s %d:%s\n", name, len(value), value)
}

// writeList adds a list of values, with its length, so that an element moved
// from the end of one list to the start of the next changes the hash.
func writeList(hasher hash.Hash, name string, values []string) {
	writeField(hasher, name+".count", strconv.Itoa(len(values)))
	for _, value := range values {
		writeField(hasher, name, value)
	}
}

// writeFaults adds the fault injection config. "No fault injection" is
// written as its own value, different from any config, including one whose
// percentages are zero.
func writeFaults(hasher hash.Hash, faults *harness.FaultConfig) {
	if faults == nil {
		writeField(hasher, "faults", "none")
		return
	}
	writeField(hasher, "faults", "configured")
	writeField(hasher, "faults.salt", faults.Salt)
	writeField(hasher, "faults.deterministic.percent", formatFloat(faults.Deterministic.Percent))
	writeList(hasher, "faults.deterministic.kinds", faults.Deterministic.Kinds)
	writeField(hasher, "faults.flaky.percent", formatFloat(faults.Flaky.Percent))
	writeField(hasher, "faults.flaky.fail_probability", formatFloat(faults.Flaky.FailProbability))
	writeList(hasher, "faults.flaky.kinds", faults.Flaky.Kinds)
}

// formatFloat writes a number with as many digits as it takes to tell it
// from every other float64, so 5 and 5.000001 never collapse into one text.
func formatFloat(value float64) string {
	return strconv.FormatFloat(value, 'g', -1, 64)
}
