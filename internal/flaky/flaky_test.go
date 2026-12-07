package flaky

import (
	"testing"

	"github.com/abishekprabakar/tidepool/internal/harness"
)

func pass() Run { return Run{Status: harness.StatusPass} }

func fail(kind string) Run { return Run{Status: harness.StatusFail, FailureKind: kind} }

func errored() Run { return Run{Status: harness.StatusError, FailureKind: harness.FailureBuildFailed} }

func TestDecide(t *testing.T) {
	const trap = harness.FaultCPUTrap
	const hang = harness.FaultWatchdogTimeout

	cases := []struct {
		name      string
		runs      []Run
		maxReruns int
		want      Decision
	}{
		{
			name: "a pass the first time is a pass and is not run again",
			runs: []Run{pass()}, maxReruns: 2,
			want: Decision{Verdict: harness.StatusPass, Deciding: -1},
		},
		{
			name: "a first failure is run again",
			runs: []Run{fail(trap)}, maxReruns: 2,
			want: Decision{Rerun: true, Deciding: 0},
		},
		{
			name: "a second failure of the same kind is run a third time",
			runs: []Run{fail(trap), fail(trap)}, maxReruns: 2,
			want: Decision{Rerun: true, Deciding: 0},
		},
		{
			name: "three failures of the same kind are a failure",
			runs: []Run{fail(trap), fail(trap), fail(trap)}, maxReruns: 2,
			want: Decision{Verdict: harness.StatusFail, Deciding: 0},
		},
		{
			name: "a pass on the first rerun is flaky, without a third run",
			runs: []Run{fail(trap), pass()}, maxReruns: 2,
			want: Decision{Verdict: VerdictFlaky, Deciding: 0},
		},
		{
			name: "a pass on the second rerun is flaky",
			runs: []Run{fail(trap), fail(trap), pass()}, maxReruns: 2,
			want: Decision{Verdict: VerdictFlaky, Deciding: 0},
		},
		{
			name: "two failures of different kinds disagree, so the job is flaky",
			runs: []Run{fail(trap), fail(hang)}, maxReruns: 2,
			want: Decision{Verdict: VerdictFlaky, Deciding: 0},
		},
		{
			name: "a different kind on the last run is flaky too",
			runs: []Run{fail(trap), fail(trap), fail(hang)}, maxReruns: 2,
			want: Decision{Verdict: VerdictFlaky, Deciding: 0},
		},
		{
			name: "an error on the first run ends the job as an error",
			runs: []Run{errored()}, maxReruns: 2,
			want: Decision{Verdict: harness.StatusError, Deciding: 0},
		},
		{
			name: "an error on a rerun ends the job as an error, not as flaky",
			runs: []Run{fail(trap), errored()}, maxReruns: 2,
			want: Decision{Verdict: harness.StatusError, Deciding: 1},
		},
		{
			name: "with reruns switched off a first failure is final",
			runs: []Run{fail(trap)}, maxReruns: 0,
			want: Decision{Verdict: harness.StatusFail, Deciding: 0},
		},
		{
			name: "with one rerun allowed, two failures are final",
			runs: []Run{fail(trap), fail(trap)}, maxReruns: 1,
			want: Decision{Verdict: harness.StatusFail, Deciding: 0},
		},
		{
			name: "with five reruns allowed, three failures are not yet final",
			runs: []Run{fail(trap), fail(trap), fail(trap)}, maxReruns: 5,
			want: Decision{Rerun: true, Deciding: 0},
		},
		{
			name: "before the first run there is nothing to decide but to run",
			runs: nil, maxReruns: 2,
			want: Decision{Rerun: true, Deciding: -1},
		},
	}
	for _, testCase := range cases {
		if got := Decide(testCase.runs, testCase.maxReruns); got != testCase.want {
			t.Errorf("%s: got %+v, want %+v", testCase.name, got, testCase.want)
		}
	}
}

// With two reruns a job runs at most three times, whatever it does.
func TestAJobNeverRunsMoreThanOnePlusMaxReruns(t *testing.T) {
	const maxReruns = 2
	outcomes := []Run{pass(), fail(harness.FaultCPUTrap), fail(harness.FaultSimCrash), errored()}

	// Try every sequence of outcomes of length 4: by the fourth run a
	// decision other than "run again" must have been reached.
	var sequence [4]Run
	var check func(depth int)
	check = func(depth int) {
		if depth == len(sequence) {
			return
		}
		for _, outcome := range outcomes {
			sequence[depth] = outcome
			decision := Decide(sequence[:depth+1], maxReruns)
			if depth+1 > maxReruns && decision.Rerun {
				t.Errorf("after %d runs %v the decision is still to run again", depth+1, sequence[:depth+1])
			}
			if decision.Rerun {
				check(depth + 1)
			}
		}
	}
	check(0)
}
