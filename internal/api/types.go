// Package api defines the data the coordinator exchanges with the CLI and
// with workers. The same types are stored by internal/store, so the JSON a
// client sees matches what is in the database.
package api

import (
	"errors"
	"time"

	"github.com/abishekprabakar/tidepool/internal/harness"
)

// Job states.
const (
	JobQueued = "queued" // waiting for a worker
	JobLeased = "leased" // a worker holds a lease on it
	JobDone   = "done"   // it has its one result
)

// Attempt outcomes. An attempt is one lease on a job.
const (
	AttemptRunning   = "running"   // the lease is live
	AttemptCompleted = "completed" // the worker reported a result and it was accepted
	AttemptExpired   = "expired"   // the worker stopped sending heartbeats
)

// Failure kinds assigned outside the harness.
const (
	// FailureHarnessError: the worker could not run the test at all.
	FailureHarnessError = "harness_error"
	// FailureWorkerLost: every lease on the job expired, so it was given up.
	FailureWorkerLost = "worker_lost"
)

// MaxLogBytes is the largest log a worker may send with a result. A worker
// shortens a longer log before sending it.
const MaxLogBytes = 256 << 10

// ErrLeaseLost means the lease named in a heartbeat or a result is no longer
// the job's current lease: it expired and the job was requeued. The worker
// must stop working on the job and throw its result away.
var ErrLeaseLost = errors.New("lease lost")

// ErrNotFound means the regression or job does not exist.
var ErrNotFound = errors.New("not found")

// SubmitResponse is the reply to a submitted regression.
type SubmitResponse struct {
	RegressionID int64 `json:"regression_id"`
	Jobs         int   `json:"jobs"`
}

// RegressionStatus is the progress of one regression.
type RegressionStatus struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Priority    string    `json:"priority"`
	SubmittedAt time.Time `json:"submitted_at"`

	Jobs   int `json:"jobs"`
	Queued int `json:"queued"`
	Leased int `json:"leased"`
	Done   int `json:"done"`

	Passed int `json:"passed"`
	Failed int `json:"failed"`
	Errors int `json:"errors"`

	// ExpiredLeases counts leases that ran out because the worker stopped
	// sending heartbeats.
	ExpiredLeases int `json:"expired_leases"`
	// BuildRetries counts model compile runs that failed and were retried.
	BuildRetries int `json:"build_retries"`

	Finished bool `json:"finished"`
	// ElapsedSeconds runs from submission to the last result, or to now
	// while the regression is still running.
	ElapsedSeconds float64 `json:"elapsed_seconds"`
}

// Job is one test with one seed, inside a regression.
type Job struct {
	ID           int64  `json:"id"`
	RegressionID int64  `json:"regression_id"`
	Test         string `json:"test"`
	Seed         uint64 `json:"seed"`
	State        string `json:"state"`

	// Attempts is the number of leases granted so far.
	Attempts int `json:"attempts"`
	// WorkerID is the worker that holds the lease, or that produced the
	// result once the job is done.
	WorkerID string `json:"worker_id,omitempty"`

	QueuedAt   time.Time  `json:"queued_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`

	// The verdict; empty until the job is done.
	Status         string `json:"status,omitempty"`
	FailureKind    string `json:"failure_kind,omitempty"`
	FailureMessage string `json:"failure_message,omitempty"`
}

// Attempt is one lease on a job and, if the worker finished, its result.
type Attempt struct {
	JobID    int64      `json:"job_id"`
	Number   int        `json:"number"` // 1 for the job's first lease
	WorkerID string     `json:"worker_id"`
	LeasedAt time.Time  `json:"leased_at"`
	EndedAt  *time.Time `json:"ended_at,omitempty"`
	Outcome  string     `json:"outcome"`

	// Result and LogHash are set when Outcome is "completed".
	Result  *JobResult `json:"result,omitempty"`
	LogHash string     `json:"log_hash,omitempty"`
}

// JobDetail is a job together with every attempt made on it.
type JobDetail struct {
	Job      Job       `json:"job"`
	Attempts []Attempt `json:"attempts"`
}

// JobList and AttemptList wrap lists so the JSON has a named top-level field.
type JobList struct {
	Jobs []Job `json:"jobs"`
}

type AttemptList struct {
	Attempts []Attempt `json:"attempts"`
}

// LeaseRequest is a worker asking for a job.
type LeaseRequest struct {
	WorkerID string `json:"worker_id"`
}

// Lease is a job handed to a worker for a limited time. The worker must send
// a heartbeat at least every LeaseSeconds or the job goes back in the queue.
type Lease struct {
	JobID        int64  `json:"job_id"`
	RegressionID int64  `json:"regression_id"`
	Test         string `json:"test"`
	Seed         uint64 `json:"seed"`
	// CycleBudget overrides the test's own budget when non-zero.
	CycleBudget uint64               `json:"cycle_budget,omitempty"`
	Faults      *harness.FaultConfig `json:"faults,omitempty"`

	// Token identifies this lease. Heartbeats and the result must carry it.
	Token   string `json:"token"`
	Attempt int    `json:"attempt"`

	LeaseSeconds     float64 `json:"lease_seconds"`
	HeartbeatSeconds float64 `json:"heartbeat_seconds"`
}

// HeartbeatRequest extends a lease.
type HeartbeatRequest struct {
	LeaseToken string `json:"lease_token"`
}

// ResultReport is a worker handing in the result of a leased job.
type ResultReport struct {
	LeaseToken string    `json:"lease_token"`
	Result     JobResult `json:"result"`
	Log        string    `json:"log"`
}

// JobResult is what a worker observed when it ran a job.
type JobResult struct {
	Status         string `json:"status"` // "pass", "fail" or "error"
	FailureKind    string `json:"failure_kind,omitempty"`
	FailureMessage string `json:"failure_message,omitempty"`

	ExitCode int    `json:"exit_code"`
	Signal   string `json:"signal,omitempty"`

	Cycles      uint64  `json:"cycles"`
	WallSeconds float64 `json:"wall_seconds"` // time spent running the simulator

	ModelFingerprint string  `json:"model_fingerprint,omitempty"`
	ModelReused      bool    `json:"model_reused"`
	BuildSeconds     float64 `json:"build_seconds"`
	BuildWaitSeconds float64 `json:"build_wait_seconds"`
	// BuildRetries counts compile runs that failed and were retried while
	// building the model for this job.
	BuildRetries int `json:"build_retries"`

	// Fault is the ground truth about fault injection for this run.
	Fault harness.FaultDecision `json:"fault"`
}

// ResultFromHarness converts a harness result into the form a worker reports.
func ResultFromHarness(result harness.Result) JobResult {
	return JobResult{
		Status:           result.Status,
		FailureKind:      result.FailureKind,
		FailureMessage:   result.FailureMessage,
		ExitCode:         result.ExitCode,
		Signal:           result.Signal,
		Cycles:           result.Cycles,
		WallSeconds:      result.WallSeconds,
		ModelFingerprint: result.ModelFingerprint,
		ModelReused:      result.ModelReused,
		BuildSeconds:     result.BuildSeconds,
		BuildWaitSeconds: result.BuildWaitSeconds,
		BuildRetries:     result.BuildRetries,
		Fault:            result.Fault,
	}
}

// Validate checks the fields a worker controls before a result is stored.
func (r *JobResult) Validate() error {
	switch r.Status {
	case harness.StatusPass:
		if r.FailureKind != "" || r.FailureMessage != "" {
			return errors.New("a passing result must not carry a failure kind or message")
		}
	case harness.StatusFail, harness.StatusError:
		if r.FailureKind == "" {
			return errors.New("a failing result needs a failure kind")
		}
	default:
		return errors.New(`status must be "pass", "fail" or "error"`)
	}
	if r.BuildRetries < 0 || r.WallSeconds < 0 || r.BuildSeconds < 0 || r.BuildWaitSeconds < 0 {
		return errors.New("counts and durations must not be negative")
	}
	return nil
}

// ErrorResponse is the body of every non-2xx reply.
type ErrorResponse struct {
	// Code is a stable identifier for errors a client reacts to, such as
	// "lease_lost". It is empty for errors that are only shown to a person.
	Code    string `json:"code,omitempty"`
	Message string `json:"error"`
}

// Error codes used in ErrorResponse.
const (
	CodeLeaseLost = "lease_lost"
	CodeNotFound  = "not_found"
)
