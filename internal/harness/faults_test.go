package harness

import (
	"strings"
	"testing"
)

// Testbenches used by the fault tests: one that implements every fault kind
// and one that, like the real sha256 testbench, has no CPU to trap.
var (
	testbenchAllFaults = Testbench{
		Name:       "all",
		FaultKinds: []string{FaultScoreboardMismatch, FaultCPUTrap, FaultWatchdogTimeout, FaultSimCrash},
	}
	testbenchNoCPU = Testbench{
		Name:       "nocpu",
		FaultKinds: []string{FaultScoreboardMismatch, FaultWatchdogTimeout, FaultSimCrash},
	}
)

func exampleFaultConfig() *FaultConfig {
	return &FaultConfig{
		Salt: "test",
		Deterministic: DeterministicFaults{
			Percent: 6,
			Kinds:   []string{FaultScoreboardMismatch, FaultCPUTrap, FaultWatchdogTimeout},
		},
		Flaky: FlakyFaults{
			Percent:         2,
			FailProbability: 0.5,
			Kinds:           []string{FaultSimCrash, FaultWatchdogTimeout},
		},
	}
}

// alwaysFire and neverFire stand in for the random source.
func alwaysFire() float64 { return 0.0 }
func neverFire() float64  { return 0.999 }

func mustDecide(t *testing.T, config *FaultConfig, tb Testbench, test string, seed uint64, random func() float64) FaultDecision {
	t.Helper()
	decision, err := config.Decide(tb, test, seed, random)
	if err != nil {
		t.Fatalf("Decide(%s, %d): %v", test, seed, err)
	}
	return decision
}

// A deterministic failure must be the same decision every time, whatever the
// random source says. Otherwise a rerun could disagree and a real failure
// would be reported as flaky.
func TestDeterministicFaultIsRepeatable(t *testing.T) {
	config := exampleFaultConfig()
	found := 0
	for seed := uint64(0); seed < 2000; seed++ {
		first := mustDecide(t, config, testbenchAllFaults, "rand_mix", seed, alwaysFire)
		if first.Class != FaultClassDeterministic {
			continue
		}
		found++
		second := mustDecide(t, config, testbenchAllFaults, "rand_mix", seed, neverFire)
		if first != second {
			t.Fatalf("seed %d: decisions differ between runs: %+v then %+v", seed, first, second)
		}
		if !first.Fired {
			t.Fatalf("seed %d: deterministic fault did not fire", seed)
		}
	}
	if found == 0 {
		t.Fatal("no deterministic fault among 2000 seeds; the test checked nothing")
	}
}

// The share of affected jobs must match the configured percentages.
func TestFaultPercentagesAreRespected(t *testing.T) {
	config := exampleFaultConfig()
	tests := []string{"rand_alu", "rand_mem", "rand_branch", "rand_mix"}
	const seedsPerTest = 5000

	deterministic := 0
	flaky := 0
	total := 0
	for _, test := range tests {
		for seed := uint64(0); seed < seedsPerTest; seed++ {
			decision := mustDecide(t, config, testbenchAllFaults, test, seed, alwaysFire)
			total++
			switch decision.Class {
			case FaultClassDeterministic:
				deterministic++
			case FaultClassFlaky:
				flaky++
			}
		}
	}

	t.Logf("%d jobs: %d deterministic (%.2f%%), %d flaky (%.2f%%)", total,
		deterministic, 100*float64(deterministic)/float64(total),
		flaky, 100*float64(flaky)/float64(total))

	// 20,000 jobs: expect 1,200 deterministic and 400 flaky. The allowed
	// ranges are about five standard deviations wide, so a correct
	// implementation does not fail this by chance; the hash is fixed anyway.
	if deterministic < 1030 || deterministic > 1370 {
		t.Errorf("deterministic faults: got %d of %d, want about 1200 (6%%)", deterministic, total)
	}
	if flaky < 300 || flaky > 500 {
		t.Errorf("flaky jobs: got %d of %d, want about 400 (2%%)", flaky, total)
	}
}

func TestZeroPercentMeansNoFaults(t *testing.T) {
	config := &FaultConfig{Salt: "none"}
	for seed := uint64(0); seed < 1000; seed++ {
		decision := mustDecide(t, config, testbenchAllFaults, "rand_mix", seed, alwaysFire)
		if decision != (FaultDecision{}) {
			t.Fatalf("seed %d: got %+v, want no fault", seed, decision)
		}
	}
}

func TestHundredPercentHitsEveryJob(t *testing.T) {
	config := &FaultConfig{
		Salt:          "all",
		Deterministic: DeterministicFaults{Percent: 100, Kinds: []string{FaultCPUTrap}},
	}
	for seed := uint64(0); seed < 1000; seed++ {
		decision := mustDecide(t, config, testbenchAllFaults, "rand_mix", seed, neverFire)
		if decision.Class != FaultClassDeterministic || !decision.Fired || decision.Kind != FaultCPUTrap {
			t.Fatalf("seed %d: got %+v", seed, decision)
		}
	}
}

// Whether a flaky job fails on a given run is the only thing that comes from
// the random source. Its class and fault kind are fixed by the job.
func TestFlakyFaultFollowsRandomSource(t *testing.T) {
	config := exampleFaultConfig()
	found := 0
	for seed := uint64(0); seed < 5000; seed++ {
		fired := mustDecide(t, config, testbenchAllFaults, "rand_mem", seed, alwaysFire)
		if fired.Class != FaultClassFlaky {
			continue
		}
		found++
		quiet := mustDecide(t, config, testbenchAllFaults, "rand_mem", seed, neverFire)

		if !fired.Fired {
			t.Errorf("seed %d: random value below fail_probability did not fire", seed)
		}
		if quiet.Fired {
			t.Errorf("seed %d: random value above fail_probability fired", seed)
		}
		if quiet.Class != FaultClassFlaky || quiet.Kind != fired.Kind {
			t.Errorf("seed %d: class or kind changed between runs: %+v then %+v", seed, fired, quiet)
		}
	}
	if found == 0 {
		t.Fatal("no flaky job among 5000 seeds; the test checked nothing")
	}
}

// The salt reshuffles which jobs are picked.
func TestSaltChangesWhichJobsFail(t *testing.T) {
	first := exampleFaultConfig()
	second := exampleFaultConfig()
	second.Salt = "another-salt"

	differences := 0
	for seed := uint64(0); seed < 2000; seed++ {
		a := mustDecide(t, first, testbenchAllFaults, "rand_mix", seed, alwaysFire)
		b := mustDecide(t, second, testbenchAllFaults, "rand_mix", seed, alwaysFire)
		if a.Class != b.Class {
			differences++
		}
	}
	if differences == 0 {
		t.Fatal("two salts selected exactly the same jobs")
	}
}

// Two tests run with the same seed are different jobs and are picked
// independently.
func TestSelectionDependsOnTestName(t *testing.T) {
	config := exampleFaultConfig()
	differences := 0
	for seed := uint64(0); seed < 2000; seed++ {
		a := mustDecide(t, config, testbenchAllFaults, "rand_alu", seed, alwaysFire)
		b := mustDecide(t, config, testbenchAllFaults, "rand_mem", seed, alwaysFire)
		if a.Class != b.Class {
			differences++
		}
	}
	if differences == 0 {
		t.Fatal("selection ignored the test name")
	}
}

// A testbench is only ever asked for a fault kind it implements.
func TestFaultKindIsOneTheTestbenchSupports(t *testing.T) {
	config := exampleFaultConfig()
	kindsSeen := make(map[string]bool)
	for seed := uint64(0); seed < 5000; seed++ {
		decision := mustDecide(t, config, testbenchNoCPU, "sha_multi", seed, alwaysFire)
		if decision.Class == "" {
			continue
		}
		if !testbenchNoCPU.SupportsFault(decision.Kind) {
			t.Fatalf("seed %d: got kind %q, which the testbench does not implement", seed, decision.Kind)
		}
		kindsSeen[decision.Kind] = true
	}
	// Every usable kind should turn up, not just the first one.
	for _, kind := range []string{FaultScoreboardMismatch, FaultWatchdogTimeout, FaultSimCrash} {
		if !kindsSeen[kind] {
			t.Errorf("kind %q was never chosen in 5000 seeds", kind)
		}
	}
}

func TestNoUsableFaultKindIsAnError(t *testing.T) {
	config := &FaultConfig{
		Salt:          "x",
		Deterministic: DeterministicFaults{Percent: 100, Kinds: []string{FaultCPUTrap}},
	}
	_, err := config.Decide(testbenchNoCPU, "sha_multi", 1, alwaysFire)
	if err == nil {
		t.Fatal("expected an error: the testbench implements none of the configured kinds")
	}
}

func TestParseFaultConfig(t *testing.T) {
	valid := `
salt: demo
deterministic:
  percent: 6
  kinds: [scoreboard_mismatch, cpu_trap]
flaky:
  percent: 2
  fail_probability: 0.5
  kinds: [sim_crash]
`
	config, err := ParseFaultConfig([]byte(valid))
	if err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if config.Salt != "demo" || config.Deterministic.Percent != 6 || config.Flaky.FailProbability != 0.5 {
		t.Errorf("config parsed wrongly: %+v", config)
	}

	invalid := []struct {
		name      string
		yaml      string
		wantError string
	}{
		{
			name:      "percentages above 100",
			yaml:      "deterministic: {percent: 80, kinds: [cpu_trap]}\nflaky: {percent: 30, fail_probability: 0.5, kinds: [sim_crash]}",
			wantError: "more than 100",
		},
		{
			name:      "negative percent",
			yaml:      "deterministic: {percent: -1, kinds: [cpu_trap]}",
			wantError: "negative",
		},
		{
			name:      "unknown kind",
			yaml:      "deterministic: {percent: 5, kinds: [cosmic_ray]}",
			wantError: "unknown fault kind",
		},
		{
			name:      "no kinds",
			yaml:      "deterministic: {percent: 5}",
			wantError: "kinds is empty",
		},
		{
			name:      "probability of zero",
			yaml:      "flaky: {percent: 5, fail_probability: 0, kinds: [sim_crash]}",
			wantError: "fail_probability",
		},
		{
			name:      "probability above one",
			yaml:      "flaky: {percent: 5, fail_probability: 1.5, kinds: [sim_crash]}",
			wantError: "fail_probability",
		},
		{
			name:      "misspelled key",
			yaml:      "determinstic: {percent: 5, kinds: [cpu_trap]}",
			wantError: "not found",
		},
	}
	for _, testCase := range invalid {
		_, err := ParseFaultConfig([]byte(testCase.yaml))
		if err == nil {
			t.Errorf("%s: config was accepted", testCase.name)
			continue
		}
		if !strings.Contains(err.Error(), testCase.wantError) {
			t.Errorf("%s: error %q does not mention %q", testCase.name, err, testCase.wantError)
		}
	}
}

func TestCryptoRandomFloatRange(t *testing.T) {
	for i := 0; i < 10000; i++ {
		value := CryptoRandomFloat()
		if value < 0 || value >= 1 {
			t.Fatalf("CryptoRandomFloat returned %v, outside [0, 1)", value)
		}
	}
}
