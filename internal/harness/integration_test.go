package harness

// Integration tests: these compile the real testbenches with Verilator and
// run real simulations. They are skipped when Verilator is not installed and
// in -short mode. To run them in the same environment the workers use:
//
//	docker compose run --rm dev

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abishekprabakar/tidepool/internal/testrepo"
)

// Small cycle budgets keep each simulation to a few milliseconds.
const (
	smallSoCBudget = 60000
	smallShaBudget = 20000
)

var (
	integrationOnce sync.Once
	integrationDir  string
	integrationErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if integrationDir != "" {
		os.RemoveAll(integrationDir)
	}
	os.Exit(code)
}

// integrationBuilder returns a Builder whose build directory is shared by all
// integration tests, so each model is compiled once per test run.
func integrationBuilder(t *testing.T) *Builder {
	t.Helper()
	if testing.Short() {
		t.Skip("needs Verilator; skipped in -short mode")
	}
	if _, err := exec.LookPath("verilator"); err != nil {
		t.Skip("verilator is not installed")
	}
	integrationOnce.Do(func() {
		integrationDir, integrationErr = os.MkdirTemp("", "tidepool-harness-test-")
	})
	if integrationErr != nil {
		t.Fatalf("create build directory: %v", integrationErr)
	}
	builder, err := NewBuilder(context.Background(), repositoryRoot(t), filepath.Join(integrationDir, "build"))
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	return builder
}

func integrationRunner(t *testing.T) *Runner {
	t.Helper()
	return NewRunner(loadRepositoryManifest(t), integrationBuilder(t))
}

// smallBudget returns a short cycle budget suited to the test's testbench.
func smallBudget(t *testing.T, manifest *Manifest, test string) uint64 {
	t.Helper()
	tb, _, err := manifest.FindTest(test)
	if err != nil {
		t.Fatal(err)
	}
	if tb.Name == "sha256" {
		return smallShaBudget
	}
	return smallSoCBudget
}

// runOnce runs one test and fails the calling test if the run itself could
// not be carried out. A failing simulation is returned as a normal result.
func runOnce(t *testing.T, runner *Runner, test string, seed uint64, faults *FaultConfig) Result {
	t.Helper()
	request := RunRequest{
		Test:        test,
		Seed:        seed,
		CycleBudget: smallBudget(t, runner.Manifest, test),
		Faults:      faults,
		LogPath:     filepath.Join(t.TempDir(), "run.log"),
	}
	result, err := runner.Run(context.Background(), request)
	if err != nil {
		t.Fatalf("run %s seed %d: %v", test, seed, err)
	}
	return result
}

// testbenchLines returns the lines of a log that the testbench wrote. The
// harness's own lines carry wall-clock times and are left out, so what
// remains must be identical between two runs of the same job.
func testbenchLines(t *testing.T, logPath string) string {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	var kept []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "[harness]") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// stimulusChecksum extracts the "stimulus checksum" value from a log.
func stimulusChecksum(t *testing.T, logPath string) string {
	t.Helper()
	const marker = "stimulus checksum "
	text := testbenchLines(t, logPath)
	index := strings.Index(text, marker)
	if index < 0 {
		t.Fatalf("no stimulus checksum in log:\n%s", text)
	}
	rest := text[index+len(marker):]
	end := strings.IndexAny(rest, " \n")
	if end < 0 {
		end = len(rest)
	}
	return rest[:end]
}

// alwaysFailWith returns a fault config that makes every job fail with one
// fault kind.
func alwaysFailWith(kind string) *FaultConfig {
	return &FaultConfig{
		Salt:          "integration",
		Deterministic: DeterministicFaults{Percent: 100, Kinds: []string{kind}},
	}
}

// withTestbench returns a copy of the manifest in which one testbench has
// been altered by edit.
func withTestbench(t *testing.T, manifest *Manifest, name string, edit func(tb *Testbench)) *Manifest {
	t.Helper()
	altered := &Manifest{}
	found := false
	for _, tb := range manifest.Testbenches {
		// Copy the slices that edits append to or replace, so the original
		// manifest is left untouched.
		tb.VerilatorFlags = append([]string(nil), tb.VerilatorFlags...)
		tb.IncludedFiles = append([]string(nil), tb.IncludedFiles...)
		if tb.Name == name {
			edit(&tb)
			found = true
		}
		altered.Testbenches = append(altered.Testbenches, tb)
	}
	if !found {
		t.Fatalf("no testbench named %q", name)
	}
	return altered
}

// ---------------------------------------------------------------------------

// With no fault injection the DUT must pass every test.
func TestIntegrationEveryTestPasses(t *testing.T) {
	runner := integrationRunner(t)
	for _, test := range runner.Manifest.TestNames() {
		for seed := uint64(1); seed <= 3; seed++ {
			result := runOnce(t, runner, test, seed, nil)
			if result.Status != StatusPass {
				t.Errorf("%s seed %d: status %s, message %q", test, seed, result.Status, result.FailureMessage)
				continue
			}
			if result.Cycles == 0 {
				t.Errorf("%s seed %d: passed but reported no simulated cycles", test, seed)
			}
			if result.Fault != (FaultDecision{}) {
				t.Errorf("%s seed %d: fault recorded without a fault config: %+v", test, seed, result.Fault)
			}
		}
	}
}

// (test, seed) must fully determine the stimulus and the outcome. The result
// cache is only sound if this holds.
func TestIntegrationSameSeedSameRun(t *testing.T) {
	runner := integrationRunner(t)
	for _, test := range []string{"rand_mix", "rand_branch", "sha_multi", "sha_boundary"} {
		first := runOnce(t, runner, test, 7, nil)
		second := runOnce(t, runner, test, 7, nil)
		other := runOnce(t, runner, test, 8, nil)

		firstLog := testbenchLines(t, first.LogPath)
		secondLog := testbenchLines(t, second.LogPath)
		if firstLog != secondLog {
			t.Errorf("%s: two runs with the same seed produced different logs:\n--- first\n%s\n--- second\n%s",
				test, firstLog, secondLog)
		}
		if first.Cycles != second.Cycles {
			t.Errorf("%s: cycle count changed between identical runs: %d then %d", test, first.Cycles, second.Cycles)
		}
		if stimulusChecksum(t, first.LogPath) == stimulusChecksum(t, other.LogPath) {
			t.Errorf("%s: seeds 7 and 8 produced the same stimulus", test)
		}
	}
}

// Two tests given the same seed must not share a stimulus stream.
func TestIntegrationTestsDoNotShareStimulus(t *testing.T) {
	runner := integrationRunner(t)
	alu := runOnce(t, runner, "rand_alu", 5, nil)
	mix := runOnce(t, runner, "rand_mix", 5, nil)
	if stimulusChecksum(t, alu.LogPath) == stimulusChecksum(t, mix.LogPath) {
		t.Error("rand_alu and rand_mix produced the same stimulus for seed 5")
	}
}

// Every fault kind a testbench claims to implement must produce a failure of
// that kind, with an error message, on every test of the testbench.
func TestIntegrationInjectedFaultsFail(t *testing.T) {
	runner := integrationRunner(t)
	for _, tb := range runner.Manifest.Testbenches {
		for _, kind := range tb.FaultKinds {
			for _, test := range tb.Tests {
				result := runOnce(t, runner, test.Name, 11, alwaysFailWith(kind))
				label := test.Name + " with " + kind

				if result.Status != StatusFail {
					t.Errorf("%s: status %s, want fail", label, result.Status)
					continue
				}
				if result.FailureKind != kind {
					t.Errorf("%s: failure kind %q, want %q", label, result.FailureKind, kind)
				}
				if !strings.HasPrefix(result.FailureMessage, errorPrefix) {
					t.Errorf("%s: failure message %q does not start with %s", label, result.FailureMessage, errorPrefix)
				}
				want := FaultDecision{Class: FaultClassDeterministic, Kind: kind, Fired: true}
				if result.Fault != want {
					t.Errorf("%s: recorded fault %+v, want %+v", label, result.Fault, want)
				}
				if kind == FaultSimCrash && (result.Signal == "" || result.ExitCode != -1) {
					t.Errorf("%s: signal %q exit code %d, want a signal and -1", label, result.Signal, result.ExitCode)
				}
				// The log must not give the injection away.
				if strings.Contains(testbenchLines(t, result.LogPath), "inject") {
					t.Errorf("%s: the log mentions fault injection", label)
				}
			}
		}
	}
}

// A deterministic failure must fail identically on a rerun, message
// included. Flaky detection relies on reruns of a real failure agreeing.
func TestIntegrationDeterministicFailureRepeats(t *testing.T) {
	runner := integrationRunner(t)
	cases := []struct {
		test string
		kind string
	}{
		{"rand_mem", FaultCPUTrap},
		{"rand_mix", FaultScoreboardMismatch},
		{"rand_branch", FaultWatchdogTimeout},
		{"sha_multi", FaultScoreboardMismatch},
		{"sha_bswap", FaultWatchdogTimeout},
	}
	for _, testCase := range cases {
		first := runOnce(t, runner, testCase.test, 3, alwaysFailWith(testCase.kind))
		second := runOnce(t, runner, testCase.test, 3, alwaysFailWith(testCase.kind))
		if first.Status != StatusFail || second.Status != StatusFail {
			t.Errorf("%s with %s: statuses %s and %s, want two failures",
				testCase.test, testCase.kind, first.Status, second.Status)
			continue
		}
		if first.FailureMessage != second.FailureMessage {
			t.Errorf("%s with %s: failure message changed between runs:\n  %s\n  %s",
				testCase.test, testCase.kind, first.FailureMessage, second.FailureMessage)
		}
	}
}

// A flaky job fails or passes according to the random source and nothing
// else.
func TestIntegrationFlakyFaultFollowsRandomSource(t *testing.T) {
	runner := integrationRunner(t)
	flaky := &FaultConfig{
		Salt:  "integration",
		Flaky: FlakyFaults{Percent: 100, FailProbability: 0.5, Kinds: []string{FaultSimCrash}},
	}

	runner.RandomFloat = func() float64 { return 0.1 } // below fail_probability
	failing := runOnce(t, runner, "rand_alu", 21, flaky)
	runner.RandomFloat = func() float64 { return 0.9 } // above fail_probability
	passing := runOnce(t, runner, "rand_alu", 21, flaky)

	if failing.Status != StatusFail || failing.FailureKind != FailureSimCrash {
		t.Errorf("run that should fail: status %s, kind %q", failing.Status, failing.FailureKind)
	}
	if passing.Status != StatusPass {
		t.Errorf("run that should pass: status %s, message %q", passing.Status, passing.FailureMessage)
	}
	wantFailing := FaultDecision{Class: FaultClassFlaky, Kind: FaultSimCrash, Fired: true}
	wantPassing := FaultDecision{Class: FaultClassFlaky, Kind: FaultSimCrash, Fired: false}
	if failing.Fault != wantFailing {
		t.Errorf("failing run recorded %+v, want %+v", failing.Fault, wantFailing)
	}
	if passing.Fault != wantPassing {
		t.Errorf("passing run recorded %+v, want %+v", passing.Fault, wantPassing)
	}
}

// Asking for a fault must not change the stimulus: the failing job is the
// same test as the passing one, plus a disturbance.
func TestIntegrationFaultLeavesStimulusAlone(t *testing.T) {
	runner := integrationRunner(t)
	// Only the SoC testbench is checked: it prints the checksum of its
	// program before simulating, so a failing run has one too.
	for _, test := range []string{"rand_mix", "rand_mem"} {
		clean := runOnce(t, runner, test, 13, nil)
		faulty := runOnce(t, runner, test, 13, alwaysFailWith(FaultScoreboardMismatch))
		if faulty.Status != StatusFail {
			t.Errorf("%s: injected run did not fail", test)
			continue
		}
		if stimulusChecksum(t, clean.LogPath) != stimulusChecksum(t, faulty.LogPath) {
			t.Errorf("%s: fault injection changed the generated program", test)
		}
	}
}

// The cycle budget must control how long a job runs.
func TestIntegrationCycleBudgetControlsRunLength(t *testing.T) {
	runner := integrationRunner(t)
	logDir := t.TempDir()

	cases := []struct {
		test   string
		budget uint64
		low    uint64 // accepted range of simulated cycles
		high   uint64
	}{
		// SoC tests convert the budget to a loop count with a measured
		// average, so they land near it rather than on it.
		{"rand_alu", 1000000, 850000, 1150000},
		{"rand_mem", 1000000, 850000, 1150000},
		{"rand_branch", 1000000, 850000, 1150000},
		{"rand_mix", 1000000, 850000, 1150000},
		// SHA tests stop at the first message boundary past the budget.
		{"sha_single", 300000, 300000, 300200},
		{"sha_multi", 300000, 300000, 302000},
	}
	for _, testCase := range cases {
		result, err := runner.Run(context.Background(), RunRequest{
			Test:        testCase.test,
			Seed:        4,
			CycleBudget: testCase.budget,
			LogPath:     filepath.Join(logDir, testCase.test+".log"),
		})
		if err != nil {
			t.Fatalf("%s: %v", testCase.test, err)
		}
		if result.Status != StatusPass {
			t.Errorf("%s: status %s", testCase.test, result.Status)
		}
		if result.CycleBudget != testCase.budget {
			t.Errorf("%s: result records budget %d, want %d", testCase.test, result.CycleBudget, testCase.budget)
		}
		if result.Cycles < testCase.low || result.Cycles > testCase.high {
			t.Errorf("%s: budget %d gave %d cycles, want between %d and %d",
				testCase.test, testCase.budget, result.Cycles, testCase.low, testCase.high)
		}
	}
}

// The scoreboard has to catch a real RTL bug, not only injected faults.
// PicoRV32 ships with compile-time switches that plant bugs in its register
// write path; building the SoC with one of them must make the tests fail.
func TestIntegrationPlantedRTLBugIsCaught(t *testing.T) {
	builder := integrationBuilder(t)
	manifest := loadRepositoryManifest(t)

	// TESTBUG_001 writes results to the wrong register; TESTBUG_002 flips
	// the lowest bit of every result.
	for _, define := range []string{"-DPICORV32_TESTBUG_001", "-DPICORV32_TESTBUG_002"} {
		buggy := withTestbench(t, manifest, "soc", func(tb *Testbench) {
			tb.VerilatorFlags = append(tb.VerilatorFlags, define)
		})
		runner := NewRunner(buggy, builder)
		for _, test := range []string{"rand_alu", "rand_mem", "rand_branch", "rand_mix"} {
			result := runOnce(t, runner, test, 1, nil)
			if result.Status != StatusFail {
				t.Errorf("%s with %s: the test passed on a DUT with a planted bug", test, define)
			}
		}
	}
}

// A model is compiled once and then reused.
func TestIntegrationModelIsReused(t *testing.T) {
	builder := integrationBuilder(t)
	manifest := loadRepositoryManifest(t)
	tb, err := manifest.FindTestbench("sha256")
	if err != nil {
		t.Fatal(err)
	}

	first, err := builder.EnsureBuilt(context.Background(), tb)
	if err != nil {
		t.Fatalf("first build: %v", err)
	}
	second, err := builder.EnsureBuilt(context.Background(), tb)
	if err != nil {
		t.Fatalf("second build: %v", err)
	}
	if !second.Reused {
		t.Error("second EnsureBuilt compiled the model again")
	}
	if first.Binary != second.Binary || first.Fingerprint != second.Fingerprint {
		t.Errorf("model changed between calls: %+v then %+v", first, second)
	}
	if !fileExists(filepath.Join(filepath.Dir(second.Binary), "model.json")) {
		t.Error("model.json was not written next to the binary")
	}
}

// Changing a compile flag must give a different model, never the old binary.
func TestIntegrationFlagChangeBuildsNewModel(t *testing.T) {
	builder := integrationBuilder(t)
	manifest := loadRepositoryManifest(t)
	original, err := manifest.FindTestbench("sha256")
	if err != nil {
		t.Fatal(err)
	}
	altered, err := withTestbench(t, manifest, "sha256", func(tb *Testbench) {
		tb.VerilatorFlags = append(tb.VerilatorFlags, "--x-initial", "0")
	}).FindTestbench("sha256")
	if err != nil {
		t.Fatal(err)
	}

	first, err := builder.EnsureBuilt(context.Background(), original)
	if err != nil {
		t.Fatalf("build original: %v", err)
	}
	second, err := builder.EnsureBuilt(context.Background(), altered)
	if err != nil {
		t.Fatalf("build with changed flag: %v", err)
	}
	if first.Fingerprint == second.Fingerprint || first.Binary == second.Binary {
		t.Error("a changed compile flag reused the old model")
	}
}

// If the manifest omits a file the build reads, the build must fail and name
// the file. Otherwise that file could change without the fingerprint changing.
func TestIntegrationUndeclaredIncludeFailsBuild(t *testing.T) {
	builder := integrationBuilder(t)
	manifest := loadRepositoryManifest(t)

	incomplete, err := withTestbench(t, manifest, "sha256", func(tb *Testbench) {
		var kept []string
		for _, path := range tb.IncludedFiles {
			if path != "tb/common/prng.h" {
				kept = append(kept, path)
			}
		}
		tb.IncludedFiles = kept
	}).FindTestbench("sha256")
	if err != nil {
		t.Fatal(err)
	}

	_, err = builder.EnsureBuilt(context.Background(), incomplete)
	if err == nil {
		t.Fatal("build succeeded although the manifest omits tb/common/prng.h")
	}
	if !strings.Contains(err.Error(), "tb/common/prng.h") || !strings.Contains(err.Error(), "does not list") {
		t.Errorf("error does not explain the problem: %v", err)
	}

	// The rejected build must not have left a usable model behind.
	_, err = builder.EnsureBuilt(context.Background(), incomplete)
	if err == nil {
		t.Error("second attempt found a model left behind by the rejected build")
	}
}

// A simulator that outlives the wall-clock limit is killed and reported as a
// failure, not left running.
func TestIntegrationWallClockTimeout(t *testing.T) {
	builder := integrationBuilder(t)
	manifest := withTestbench(t, loadRepositoryManifest(t), "soc", func(tb *Testbench) {
		tb.TimeoutSeconds = 1
	})
	runner := NewRunner(manifest, builder)

	started := time.Now()
	result, err := runner.Run(context.Background(), RunRequest{
		Test:        "rand_alu",
		Seed:        1,
		CycleBudget: 2000000000, // several minutes of simulation
		LogPath:     filepath.Join(t.TempDir(), "run.log"),
	})
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Status != StatusFail || result.FailureKind != FailureWallTimeout {
		t.Errorf("status %s kind %q, want fail and %q", result.Status, result.FailureKind, FailureWallTimeout)
	}
	if !strings.Contains(result.FailureMessage, "wall-clock limit") {
		t.Errorf("failure message does not mention the limit: %q", result.FailureMessage)
	}
	if elapsed > 20*time.Second {
		t.Errorf("run took %v; the simulator was not killed at the limit", elapsed)
	}
}

// Cancelling the context stops the simulator and yields an error, not a
// result that could be mistaken for a test failure.
func TestIntegrationCancelledRunReturnsError(t *testing.T) {
	runner := integrationRunner(t)

	// Build the model first, without a deadline, so that the cancellation
	// below hits the simulation and not the compile.
	tb, _, err := runner.Manifest.FindTest("rand_alu")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Builder.EnsureBuilt(context.Background(), tb); err != nil {
		t.Fatalf("build: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	_, err = runner.Run(ctx, RunRequest{
		Test:        "rand_alu",
		Seed:        1,
		CycleBudget: 2000000000,
		LogPath:     filepath.Join(t.TempDir(), "run.log"),
	})
	if err == nil {
		t.Fatal("cancelled run returned a result")
	}
	if !strings.Contains(err.Error(), "cancelled") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestIntegrationUnknownTestIsAnError(t *testing.T) {
	runner := integrationRunner(t)
	_, err := runner.Run(context.Background(), RunRequest{
		Test:    "no_such_test",
		Seed:    1,
		LogPath: filepath.Join(t.TempDir(), "run.log"),
	})
	if err == nil {
		t.Fatal("unknown test was accepted")
	}
}

// fakeVerilator writes a shell script that stands in for the verilator
// command. It passes --version through, fails the first `failures` compile
// runs, and runs the real Verilator after that.
func fakeVerilator(t *testing.T, failures int) string {
	t.Helper()
	dir := t.TempDir()
	counter := filepath.Join(dir, "calls")
	script := filepath.Join(dir, "fake-verilator.sh")
	content := `#!/bin/sh
if [ "$1" = "--version" ]; then
    exec verilator --version
fi
echo x >> "` + counter + `"
calls=$(wc -l < "` + counter + `")
if [ "$calls" -le ` + fmt.Sprint(failures) + ` ]; then
    echo "simulated transient compile failure"
    exit 1
fi
exec verilator "$@"
`
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("write fake verilator: %v", err)
	}
	return script
}

// hangingVerilator writes a shell script that stands in for the verilator
// command and never finishes a compile run. Like the real one it works
// through a child process: the child sleeps for childSeconds and then creates
// a file in survivorsDir. If the whole process group is killed in time, no
// such file appears.
func hangingVerilator(t *testing.T, survivorsDir string, childSeconds int) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "hanging-verilator.sh")
	content := `#!/bin/sh
if [ "$1" = "--version" ]; then
    exec verilator --version
fi
(sleep ` + fmt.Sprint(childSeconds) + `; touch "` + survivorsDir + `/survived-$$") &
wait
sleep 600
`
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("write hanging verilator: %v", err)
	}
	return script
}

// A compile step that hangs is killed at the build timeout, together with
// the processes it started, and the build is reported as failed. Without the
// timeout the worker would wait for ever, holding the model's lock.
func TestIntegrationHangingBuildIsKilledAtTheTimeout(t *testing.T) {
	builder := isolatedBuilder(t)
	survivorsDir := t.TempDir()
	const childSeconds = 3
	builder.verilator = hangingVerilator(t, survivorsDir, childSeconds)
	builder.buildTimeout = 500 * time.Millisecond
	tb, err := loadRepositoryManifest(t).FindTestbench("sha256")
	if err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	_, err = builder.EnsureBuilt(context.Background(), tb)
	elapsed := time.Since(started)

	var buildErr *BuildError
	if !errors.As(err, &buildErr) {
		t.Fatalf("EnsureBuilt returned %v, want a build error", err)
	}
	if buildErr.Attempts != buildAttempts {
		t.Errorf("compile runs: got %d, want %d", buildErr.Attempts, buildAttempts)
	}
	if !strings.Contains(err.Error(), "did not finish within") {
		t.Errorf("the error does not say that the build timed out: %v", err)
	}
	if elapsed > 20*time.Second {
		t.Errorf("the build took %v; the compile step was not killed at the timeout", elapsed)
	}

	// Give the children of both compile runs time to do what they would do
	// had they been left alive.
	time.Sleep(time.Duration(childSeconds)*time.Second + time.Second - elapsed)
	survivors, err := filepath.Glob(filepath.Join(survivorsDir, "survived-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(survivors) != 0 {
		t.Errorf("%d child processes of the killed compile runs were still running", len(survivors))
	}
}

// isolatedBuilder returns a Builder with its own empty build directory, so
// the test is not satisfied by a model another test already built.
func isolatedBuilder(t *testing.T) *Builder {
	t.Helper()
	integrationBuilder(t) // applies the skip rules
	builder, err := NewBuilder(context.Background(), repositoryRoot(t), filepath.Join(t.TempDir(), "build"))
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	return builder
}

// A compile step that fails once is run again, and the failed attempt's log
// is kept.
func TestIntegrationBuildIsRetriedOnce(t *testing.T) {
	builder := isolatedBuilder(t)
	builder.verilator = fakeVerilator(t, 1)
	tb, err := loadRepositoryManifest(t).FindTestbench("sha256")
	if err != nil {
		t.Fatal(err)
	}

	model, err := builder.EnsureBuilt(context.Background(), tb)
	if err != nil {
		t.Fatalf("build failed although the second attempt should succeed: %v", err)
	}
	if model.BuildAttempts != 2 {
		t.Errorf("build attempts: got %d, want 2", model.BuildAttempts)
	}
	if !fileExists(model.Binary) {
		t.Error("no binary after the retried build")
	}
	failedLogs, err := filepath.Glob(filepath.Join(filepath.Dir(filepath.Dir(model.Binary)), "*.build-failed-1.log"))
	if err != nil || len(failedLogs) != 1 {
		t.Errorf("expected one kept log of the failed attempt, found %v (err %v)", failedLogs, err)
	}
}

// A compile step that keeps failing is reported as an error after the last
// attempt, and no model is left behind.
func TestIntegrationBuildGivesUpAfterTwoAttempts(t *testing.T) {
	builder := isolatedBuilder(t)
	builder.verilator = fakeVerilator(t, 100)
	tb, err := loadRepositoryManifest(t).FindTestbench("sha256")
	if err != nil {
		t.Fatal(err)
	}

	_, err = builder.EnsureBuilt(context.Background(), tb)
	if err == nil {
		t.Fatal("build succeeded although every compile attempt fails")
	}
	if !strings.Contains(err.Error(), "after 2 attempts") {
		t.Errorf("error does not say how many attempts were made: %v", err)
	}

	modelsDir := filepath.Join(builder.buildDir, "models")
	entries, err := os.ReadDir(modelsDir)
	if err != nil {
		t.Fatalf("read models directory: %v", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			t.Errorf("directory %s left behind by a failed build", entry.Name())
		}
	}
}

// When a compile run fails and is retried, the job that triggered the build
// says so in its result and log. The next job, which reuses the model, does
// not: a retry is counted once.
func TestIntegrationBuildRetryIsRecordedOnce(t *testing.T) {
	builder := isolatedBuilder(t)
	builder.verilator = fakeVerilator(t, 1)
	runner := NewRunner(loadRepositoryManifest(t), builder)

	first := runOnce(t, runner, "sha_single", 1, nil)
	if first.Status != StatusPass {
		t.Fatalf("first run: status %q, want pass (%s)", first.Status, first.FailureMessage)
	}
	if first.BuildRetries != 1 {
		t.Errorf("first run: BuildRetries = %d, want 1", first.BuildRetries)
	}
	logData, err := os.ReadFile(first.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "compile run 1 of 2 failed") ||
		!strings.Contains(string(logData), "simulated transient compile failure") {
		t.Errorf("log of the first run does not show the failed compile run:\n%s", logData)
	}

	second := runOnce(t, runner, "sha_single", 2, nil)
	if second.BuildRetries != 0 || !second.ModelReused {
		t.Errorf("second run: BuildRetries=%d ModelReused=%t, want 0 and true", second.BuildRetries, second.ModelReused)
	}
}

// A model that cannot be built is a result, not a crash: the job is recorded
// as an error with the retry count and a log.
func TestIntegrationBuildFailureIsAnErrorResult(t *testing.T) {
	builder := isolatedBuilder(t)
	builder.verilator = fakeVerilator(t, 100)
	runner := NewRunner(loadRepositoryManifest(t), builder)

	result := runOnce(t, runner, "sha_single", 1, nil)
	if result.Status != StatusError || result.FailureKind != FailureBuildFailed {
		t.Fatalf("got status=%q kind=%q, want error and build_failed", result.Status, result.FailureKind)
	}
	if result.BuildRetries != 1 {
		t.Errorf("BuildRetries = %d, want 1", result.BuildRetries)
	}
	logData, err := os.ReadFile(result.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), result.FailureMessage) {
		t.Errorf("log does not contain the failure message %q:\n%s", result.FailureMessage, logData)
	}
}

// Several workers that share a build directory and start at the same moment
// must compile a model once, not once each.
func TestIntegrationConcurrentBuildsCompileOnce(t *testing.T) {
	builder := isolatedBuilder(t)
	builder.verilator = fakeVerilator(t, 0)
	tb, err := loadRepositoryManifest(t).FindTestbench("sha256")
	if err != nil {
		t.Fatal(err)
	}

	const callers = 4
	models := make([]Model, callers)
	errs := make([]error, callers)
	var group sync.WaitGroup
	for i := 0; i < callers; i++ {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			models[index], errs[index] = builder.EnsureBuilt(context.Background(), tb)
		}(i)
	}
	group.Wait()

	compiled := 0
	for i := 0; i < callers; i++ {
		if errs[i] != nil {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
		if !models[i].Reused {
			compiled++
		}
		if !fileExists(models[i].Binary) {
			t.Errorf("caller %d: no binary at %s", i, models[i].Binary)
		}
	}
	if compiled != 1 {
		t.Errorf("%d of %d callers compiled the model, want exactly 1", compiled, callers)
	}
}

// Two runs of the same job print the same testbench output, so they get the
// same output hash. The cache audit depends on this.
func TestIntegrationOutputHashIsTheSameForTheSameJob(t *testing.T) {
	runner := integrationRunner(t)
	for _, test := range []string{"rand_mix", "sha_multi"} {
		first := runOnce(t, runner, test, 11, nil)
		second := runOnce(t, runner, test, 11, nil)
		other := runOnce(t, runner, test, 12, nil)

		if len(first.OutputHash) != 64 {
			t.Errorf("%s: output hash %q is not a SHA-256", test, first.OutputHash)
		}
		if first.OutputHash != second.OutputHash {
			t.Errorf("%s: two runs of seed 11 have different output hashes", test)
		}
		if first.OutputHash == other.OutputHash {
			t.Errorf("%s: seeds 11 and 12 have the same output hash", test)
		}
	}
}

// editingVerilator writes a stand-in for the verilator command that appends
// a comment to a source file and then runs the real Verilator. It imitates
// someone saving a file while a build is in progress.
func editingVerilator(t *testing.T, fileToEdit string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "editing-verilator.sh")
	content := `#!/bin/sh
if [ "$1" = "--version" ]; then
    exec verilator --version
fi
echo "// edited while the build was running" >> "` + fileToEdit + `"
exec verilator "$@"
`
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("write editing verilator: %v", err)
	}
	return script
}

// A model whose inputs changed while it was being compiled must not be kept:
// its fingerprint was taken before the edit, so it would describe sources
// the model was not built from.
func TestIntegrationInputChangedDuringBuildDiscardsModel(t *testing.T) {
	integrationBuilder(t) // applies the skip rules
	root := testrepo.Copy(t, repositoryRoot(t))
	builder, err := NewBuilder(context.Background(), root, filepath.Join(t.TempDir(), "build"))
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	manifest, err := LoadManifest(filepath.Join(root, "tb", "manifest.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	tb, err := manifest.FindTestbench("sha256")
	if err != nil {
		t.Fatal(err)
	}

	realVerilator := builder.verilator
	builder.verilator = editingVerilator(t, filepath.Join(root, tb.RTLFiles[0]))
	_, err = builder.EnsureBuilt(context.Background(), tb)
	if err == nil {
		t.Fatal("a model was kept although an input file changed during the build")
	}
	if !strings.Contains(err.Error(), "changed while the model was being built") {
		t.Errorf("error does not explain the problem: %v", err)
	}

	// With the file left alone, the next build succeeds, under the
	// fingerprint of the edited sources.
	builder.verilator = realVerilator
	model, err := builder.EnsureBuilt(context.Background(), tb)
	if err != nil {
		t.Fatalf("build after the edit: %v", err)
	}
	if model.Reused {
		t.Error("the discarded model was found and reused")
	}
}

// The fingerprint Facts reports for a job is the fingerprint of the model Run
// then uses. The result cache key is built from the first and checked
// against the second.
func TestIntegrationFactsMatchTheModelThatRuns(t *testing.T) {
	integrationBuilder(t) // applies the skip rules
	root := testrepo.Copy(t, repositoryRoot(t))
	builder, err := NewBuilder(context.Background(), root, filepath.Join(t.TempDir(), "build"))
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	runner := NewLiveRunner(builder)

	facts, err := runner.Facts("sha_single", smallShaBudget)
	if err != nil {
		t.Fatalf("Facts: %v", err)
	}
	result, err := runner.Run(context.Background(), RunRequest{
		Test:        "sha_single",
		Seed:        3,
		CycleBudget: smallShaBudget,
		LogPath:     filepath.Join(t.TempDir(), "run.log"),
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Status != StatusPass {
		t.Fatalf("status %q: %s", result.Status, result.FailureMessage)
	}
	if result.ModelFingerprint != facts.ModelFingerprint || result.CycleBudget != facts.CycleBudget {
		t.Errorf("run used model %s and budget %d; facts said %s and %d",
			result.ModelFingerprint, result.CycleBudget, facts.ModelFingerprint, facts.CycleBudget)
	}

	// After an RTL edit, both move together.
	testrepo.AppendLine(t, root, "dut/rv-secure-boot-soc/rtl/sha256_accel.v", "// a comment")
	factsAfter, err := runner.Facts("sha_single", smallShaBudget)
	if err != nil {
		t.Fatalf("Facts after the edit: %v", err)
	}
	if factsAfter.ModelFingerprint == facts.ModelFingerprint {
		t.Error("facts did not change after the RTL edit")
	}
}
