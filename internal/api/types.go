// Package api defines the data the coordinator exchanges with the CLI and
// with workers. The same types are stored by internal/store, so the JSON a
// client sees matches what is in the database.
package api

import (
	"errors"
	"time"

	"github.com/abishekprabakar/tidepool/internal/cachekey"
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

// What the result cache did for an attempt.
const (
	CacheHit    = "hit"    // a stored result was used; nothing ran
	CacheMiss   = "miss"   // nothing was stored under the key; the job ran
	CacheAudit  = "audit"  // a result was stored, and the job ran anyway to check it
	CacheBypass = "bypass" // the cache was not consulted
)

// How an audit re-run compared with the stored result.
const (
	AuditMatch        = "match"        // the re-run reproduced the stored result
	AuditMismatch     = "mismatch"     // it did not; the stored result was withdrawn
	AuditInconclusive = "inconclusive" // the re-run could not be compared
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

// ErrInvalidRequest means a request was understood but cannot be accepted,
// for example a cache lookup that leaves out part of the worker's
// environment.
var ErrInvalidRequest = errors.New("invalid request")

// CoordinatorInfo is the coordinator's settings, as far as they affect how
// regressions run. It lets a client, or a measurement, record what it ran
// against.
type CoordinatorInfo struct {
	LeaseSeconds float64 `json:"lease_seconds"`
	// MaxExpiredLeases is how many of a job's leases may expire before the
	// job is given up.
	MaxExpiredLeases int `json:"max_expired_leases"`
	// NightlyDelaySeconds is how long a nightly job yields to premerge
	// jobs; 0 means priorities are switched off.
	NightlyDelaySeconds float64 `json:"nightly_delay_seconds"`
	// MaxReruns is how many times a failing job is run again; 0 means flaky
	// detection is switched off.
	MaxReruns int `json:"max_reruns"`
}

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
	// Flaky counts jobs whose runs disagreed: they failed and, run again,
	// passed, or failed in a different way.
	Flaky  int `json:"flaky"`
	Errors int `json:"errors"`

	// MaxReruns is how many times a failing job of this regression is run
	// again before its failure is final. Reruns counts the reruns made.
	MaxReruns int `json:"max_reruns"`
	Reruns    int `json:"reruns"`

	// ExpiredLeases counts leases that ran out because the worker stopped
	// sending heartbeats.
	ExpiredLeases int `json:"expired_leases"`
	// BuildRetries counts model compile runs that failed and were retried.
	BuildRetries int `json:"build_retries"`

	// The regression's cache settings.
	NoCache           bool    `json:"no_cache"`
	CacheAuditPercent float64 `json:"cache_audit_percent"`

	// What the cache did, counted over jobs that have a result. Each such
	// job is in exactly one of the four.
	CacheHits     int `json:"cache_hits"`     // stored result used, nothing ran
	CacheMisses   int `json:"cache_misses"`   // nothing stored, the job ran
	CacheAudited  int `json:"cache_audited"`  // stored result found, job ran anyway to check it
	CacheBypassed int `json:"cache_bypassed"` // cache not consulted
	// CacheStored counts results written to the cache.
	CacheStored int `json:"cache_stored"`

	// How the audited jobs compared with the stored results.
	AuditMatched      int `json:"audit_matched"`
	AuditMismatched   int `json:"audit_mismatched"`
	AuditInconclusive int `json:"audit_inconclusive"`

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
	// Runs is the number of runs that have a result so far: 1 normally,
	// more if the job failed and was run again.
	Runs int `json:"runs"`
	// WorkerID is the worker that holds the lease, or that produced the
	// last result once the job is done.
	WorkerID string `json:"worker_id,omitempty"`

	QueuedAt   time.Time  `json:"queued_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`

	// The verdict; empty until the job is done. It is pass, fail, flaky or
	// error. For a failed or flaky job the failure is that of its first
	// failing run.
	Status         string `json:"status,omitempty"`
	FailureKind    string `json:"failure_kind,omitempty"`
	FailureMessage string `json:"failure_message,omitempty"`
	// FailureSignature identifies the cause of the failure; jobs with the
	// same signature failed for the same reason.
	FailureSignature string `json:"failure_signature,omitempty"`

	// What the cache did for the job's first run, and for an audited job
	// how the re-run compared with the stored result.
	CacheOutcome string `json:"cache_outcome,omitempty"`
	AuditOutcome string `json:"audit_outcome,omitempty"`
	AuditDetail  string `json:"audit_detail,omitempty"`

	// Where the job's time went, in seconds. The first three are 0 until
	// the job's first run has a result.
	//
	// QueueWaitSeconds is from the job being queued to the lease that
	// produced its first result. If an earlier lease expired, the time lost
	// to it is included: the job was still waiting to be done.
	QueueWaitSeconds float64 `json:"queue_wait_seconds"`
	// CacheLookupSeconds is from that lease to the coordinator's answer
	// about the cache: the worker hashing its sources and one round trip.
	CacheLookupSeconds float64 `json:"cache_lookup_seconds"`
	// SimulationSeconds is the simulator's run time, summed over the job's
	// runs. It is 0 for a job answered from the cache.
	SimulationSeconds float64 `json:"simulation_seconds"`
	// BuildSeconds is the time the job's runs spent compiling a model or
	// waiting for another worker to compile it.
	BuildSeconds float64 `json:"build_seconds"`
	// TurnaroundSeconds is from the job being queued to its verdict; 0
	// until the job is done.
	TurnaroundSeconds float64 `json:"turnaround_seconds"`
}

// Attempt is one lease on a job and, if the worker finished, its result.
type Attempt struct {
	JobID  int64 `json:"job_id"`
	Number int   `json:"number"` // 1 for the job's first lease
	// Run is which run of the job the lease is for: 1 for the first run, 2
	// and up for reruns after a failure. A lease that expired is followed
	// by another with the same run number.
	Run      int        `json:"run"`
	WorkerID string     `json:"worker_id"`
	LeasedAt time.Time  `json:"leased_at"`
	EndedAt  *time.Time `json:"ended_at,omitempty"`
	Outcome  string     `json:"outcome"`

	// Result and LogHash are set when Outcome is "completed". For a cache
	// hit they are the stored result and the stored log.
	Result  *JobResult `json:"result,omitempty"`
	LogHash string     `json:"log_hash,omitempty"`
	// FailureSignature is set when the run failed or ended in an error.
	FailureSignature string `json:"failure_signature,omitempty"`

	// CacheOutcome is empty until the cache has been consulted or the
	// attempt has ended.
	CacheOutcome string `json:"cache_outcome,omitempty"`
	CacheKey     string `json:"cache_key,omitempty"`
	// CacheInputs is what the key was computed from.
	CacheInputs *cachekey.Inputs `json:"cache_inputs,omitempty"`
	// CacheStored is true if this attempt's result was written to the cache.
	CacheStored  bool   `json:"cache_stored,omitempty"`
	AuditOutcome string `json:"audit_outcome,omitempty"`
	AuditDetail  string `json:"audit_detail,omitempty"`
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

// FailureGroup is the jobs of a regression that failed for the same reason:
// they share a failure signature.
type FailureGroup struct {
	Signature   string `json:"signature"`
	FailureKind string `json:"failure_kind"`
	// NormalizedMessage is the failure message with its variable parts
	// (numbers, addresses, paths, times) replaced by placeholders.
	NormalizedMessage string `json:"normalized_message"`

	// Jobs is the size of the group; Failed, Flaky and Errors split it by
	// verdict.
	Jobs   int `json:"jobs"`
	Failed int `json:"failed"`
	Flaky  int `json:"flaky"`
	Errors int `json:"errors"`
	// Tests are the tests the group's jobs belong to, in alphabetical order.
	Tests []string `json:"tests"`

	// The example is the group's job with the lowest id. Its log shows the
	// failure; ExampleMessage is its message as printed.
	ExampleJobID   int64  `json:"example_job_id"`
	ExampleTest    string `json:"example_test"`
	ExampleSeed    uint64 `json:"example_seed"`
	ExampleMessage string `json:"example_message"`
}

// FailureGroupList wraps the groups so the JSON has a named top-level field.
type FailureGroupList struct {
	Groups []FailureGroup `json:"groups"`
}

// TestStats says how the jobs of one test ended.
type TestStats struct {
	Test string `json:"test"`
	// Runs counts jobs that were actually run and gave a verdict about the
	// design: Passed + Failed + Flaky. Jobs answered from the cache and
	// jobs that ended in an error are not in it.
	Runs   int `json:"runs"`
	Passed int `json:"passed"`
	Failed int `json:"failed"`
	Flaky  int `json:"flaky"`
	// FlakyRate is Flaky divided by Runs; 0 if the test has no runs.
	FlakyRate float64 `json:"flaky_rate"`
	Errors    int     `json:"errors"`
	CacheHits int     `json:"cache_hits"`
}

// TestStatsList wraps the list so the JSON has a named top-level field.
type TestStatsList struct {
	Tests []TestStats `json:"tests"`
}

// Distribution summarizes one timing over the jobs of a regression, in
// seconds.
type Distribution struct {
	Median float64 `json:"median"`
	P95    float64 `json:"p95"`
	Max    float64 `json:"max"`
	Total  float64 `json:"total"`
}

// RegressionMetrics says where the time of a regression went. Only jobs
// whose first run has a result are counted.
type RegressionMetrics struct {
	RegressionID int64 `json:"regression_id"`
	Jobs         int   `json:"jobs"`
	// Workers is the number of distinct workers that produced results.
	Workers int `json:"workers"`

	// Per job: time in the queue, time for the cache lookup, simulation
	// time and time from queued to verdict. The simulation distribution
	// covers only jobs that ran; a job answered from the cache has none.
	QueueWait   Distribution `json:"queue_wait"`
	CacheLookup Distribution `json:"cache_lookup"`
	Simulation  Distribution `json:"simulation"`
	Turnaround  Distribution `json:"turnaround"`

	// Totals over every run: time spent compiling models, and time spent
	// waiting for another worker's compile.
	BuildSecondsTotal     float64 `json:"build_seconds_total"`
	BuildWaitSecondsTotal float64 `json:"build_wait_seconds_total"`
}

// RegressionList wraps the list so the JSON has a named top-level field.
type RegressionList struct {
	Regressions []RegressionStatus `json:"regressions"`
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
	// Run is which run of the job this is: 1, or more for a rerun after a
	// failure.
	Run int `json:"run"`

	LeaseSeconds     float64 `json:"lease_seconds"`
	HeartbeatSeconds float64 `json:"heartbeat_seconds"`
}

// HeartbeatRequest extends a lease.
type HeartbeatRequest struct {
	LeaseToken string `json:"lease_token"`
}

// CacheEnvironment is what a worker reports about itself and its checkout
// when it asks the cache about a job. Together with the job's own test,
// seed and fault settings, which the coordinator has on record, it makes up
// the cache key. Field by field it matches cachekey.Inputs.
type CacheEnvironment struct {
	ModelFingerprint string   `json:"model_fingerprint"`
	SimulatorVersion string   `json:"simulator_version"`
	CycleBudget      uint64   `json:"cycle_budget"`
	TimeoutSeconds   int      `json:"timeout_seconds"`
	FaultKinds       []string `json:"fault_kinds"`
	ImageDigest      string   `json:"image_digest"`
	Platform         string   `json:"platform"`
}

// CacheLookupRequest asks whether a leased job's result is already known.
type CacheLookupRequest struct {
	LeaseToken  string           `json:"lease_token"`
	Environment CacheEnvironment `json:"environment"`
}

// CacheLookupResponse tells the worker what to do with the job.
//
//	hit     the job has been completed with the stored result; drop it
//	miss    run the job and report the result
//	audit   same as miss for the worker; the coordinator will compare
//	bypass  run the job and report the result; the cache is not used
type CacheLookupResponse struct {
	Outcome  string `json:"outcome"`
	CacheKey string `json:"cache_key,omitempty"`
}

// CacheEntry is a stored result, as shown by the cache inspection endpoint.
type CacheEntry struct {
	CacheKey string `json:"cache_key"`
	// State is "valid" or "quarantined".
	State  string `json:"state"`
	Status string `json:"status,omitempty"`
	Cycles uint64 `json:"cycles,omitempty"`
	// WallSeconds is how long the run that produced the result took.
	WallSeconds float64          `json:"wall_seconds,omitempty"`
	OutputHash  string           `json:"output_hash,omitempty"`
	LogHash     string           `json:"log_hash,omitempty"`
	Inputs      *cachekey.Inputs `json:"inputs,omitempty"`
	// SourceJobID is the job whose run produced the result; 0 if unknown.
	SourceJobID      int64      `json:"source_job_id,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	QuarantinedAt    *time.Time `json:"quarantined_at,omitempty"`
	QuarantineReason string     `json:"quarantine_reason,omitempty"`
}

// Cache entry states.
const (
	CacheEntryValid       = "valid"
	CacheEntryQuarantined = "quarantined"
)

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
	// CycleBudget is the budget the run used.
	CycleBudget uint64 `json:"cycle_budget,omitempty"`
	// OutputHash is the SHA-256 of what the testbench printed.
	OutputHash string `json:"output_hash,omitempty"`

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
		CycleBudget:      result.CycleBudget,
		OutputHash:       result.OutputHash,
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
	CodeLeaseLost      = "lease_lost"
	CodeNotFound       = "not_found"
	CodeInvalidRequest = "invalid_request"
)
