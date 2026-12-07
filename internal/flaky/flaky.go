// Package flaky decides, after each run of a job, whether the job has a
// verdict or has to run again.
//
// The rule: a job that fails is run again, up to a set number of times. If
// the runs disagree, the job is flaky; if they all fail the same way, it
// fails. A job that passes the first time is not run again.
package flaky

import "github.com/abishekprabakar/tidepool/internal/harness"

// VerdictFlaky is the verdict of a job whose runs disagreed. The other
// verdicts are the harness statuses pass, fail and error.
const VerdictFlaky = "flaky"

// Run is the outcome of one run of a job, as far as this package cares.
type Run struct {
	Status      string // harness.StatusPass, StatusFail or StatusError
	FailureKind string // for a failure, what was observed, e.g. "cpu_trap"
}

// Decision is what to do with a job after its latest run.
type Decision struct {
	// Rerun is true if the job has no verdict yet and must run again.
	Rerun bool
	// Verdict is set when Rerun is false: pass, fail, flaky or error.
	Verdict string
	// Deciding is the index of the run whose failure describes the verdict:
	// the first failing run for fail and flaky, the erroring run for error.
	// It is -1 for a pass.
	Deciding int
}

// Decide looks at all runs of a job so far, oldest first, and returns what
// to do next. maxReruns is how many times a failing job may be run again.
//
// An error ends the job at once: it is an infrastructure problem, and
// running the job again would test the infrastructure, not the design.
//
// Two failures of different kinds count as a disagreement, just like a pass
// after a failure. A job that traps on one run and hangs on the next is not
// deterministic, whatever else it is.
func Decide(runs []Run, maxReruns int) Decision {
	if len(runs) == 0 {
		return Decision{Rerun: true, Deciding: -1}
	}
	last := len(runs) - 1
	if runs[last].Status == harness.StatusError {
		return Decision{Verdict: harness.StatusError, Deciding: last}
	}

	passes := 0
	firstFailure := -1
	kindsDiffer := false
	for index, run := range runs {
		if run.Status == harness.StatusPass {
			passes++
			continue
		}
		if firstFailure == -1 {
			firstFailure = index
			continue
		}
		if run.FailureKind != runs[firstFailure].FailureKind {
			kindsDiffer = true
		}
	}

	if firstFailure == -1 {
		return Decision{Verdict: harness.StatusPass, Deciding: -1}
	}
	if passes > 0 || kindsDiffer {
		return Decision{Verdict: VerdictFlaky, Deciding: firstFailure}
	}
	// Every run so far failed, and in the same way.
	rerunsDone := len(runs) - 1
	if rerunsDone < maxReruns {
		return Decision{Rerun: true, Deciding: firstFailure}
	}
	return Decision{Verdict: harness.StatusFail, Deciding: firstFailure}
}
