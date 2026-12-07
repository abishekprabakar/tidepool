package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/cachekey"
	"github.com/abishekprabakar/tidepool/internal/harness"
)

// CacheableStatus reports whether a result with this status may be stored in
// the cache. Only a pass is.
//
// An error is an infrastructure problem (a failed build, a harness fault) and
// says nothing about the design; storing it would replay the outage. A
// failure is not stored either: it will be looked at or run again anyway,
// and a failure seen once may be a flaky one.
func CacheableStatus(status string) bool {
	return status == harness.StatusPass
}

// Reasons a cache key is quarantined.
const (
	QuarantineAuditMismatch = "audit_mismatch" // an audit re-run did not reproduce the stored result
	QuarantineFlaky         = "flaky"          // the job was found to pass on some runs and fail on others
)

// cacheEntryRow is the part of a cache_entries row the store works with.
type cacheEntryRow struct {
	state       string
	status      string
	cycles      uint64
	outputHash  string
	logHash     string
	faultClass  string
	faultKind   string
	faultFired  bool
	wallSeconds float64
}

// CheckCache asks the cache about a leased job, on behalf of the worker that
// holds the lease and has reported its environment.
//
// The key is computed here, inside the transaction, from the job's own test,
// seed and fault settings as the database has them, plus the worker's
// environment. A worker can therefore never get a hit for a different job
// than the one it leased.
//
// On a hit the job is completed with the stored result in the same
// transaction, under the same lease check as a normal result, so a cache hit
// counts once like any other result. If the regression asks for audits,
// random decides whether this hit is re-run instead; it must return values
// in [0, 1).
func (s *Store) CheckCache(ctx context.Context, jobID int64, token string, environment api.CacheEnvironment, random func() float64, now time.Time) (api.CacheLookupResponse, error) {
	var response api.CacheLookupResponse
	err := s.inTransaction(ctx, func(tx *sql.Tx) error {
		job, err := lockLeasedJob(ctx, tx, jobID, token)
		if errors.Is(err, sql.ErrNoRows) {
			response, err = repeatedCacheCheck(ctx, tx, jobID, token)
			return err
		}
		if err != nil {
			return err
		}

		inputs, key, err := job.cacheKey(environment)
		if err != nil {
			return err
		}
		inputsJSON, err := json.Marshal(inputs)
		if err != nil {
			return fmt.Errorf("encode cache key inputs: %w", err)
		}
		response.CacheKey = key

		// A regression that bypasses the cache, and a rerun of a job that
		// has already failed, always run. The key is still recorded on the
		// attempt: if the job turns out to be flaky, that is the key to
		// quarantine.
		if job.noCache || job.runs > 0 {
			response.Outcome = api.CacheBypass
			return recordCacheCheck(ctx, tx, jobID, token, response.Outcome, key, inputsJSON, now)
		}

		entry, found, err := readValidEntry(ctx, tx, key)
		if err != nil {
			return err
		}
		if !found {
			response.Outcome = api.CacheMiss
			return recordCacheCheck(ctx, tx, jobID, token, response.Outcome, key, inputsJSON, now)
		}
		if job.auditPercent > 0 && random()*100 < job.auditPercent {
			response.Outcome = api.CacheAudit
			return recordCacheCheck(ctx, tx, jobID, token, response.Outcome, key, inputsJSON, now)
		}

		response.Outcome = api.CacheHit
		return completeFromCache(ctx, tx, jobID, token, key, inputsJSON, inputs, entry, now)
	})
	if err != nil {
		return api.CacheLookupResponse{}, err
	}
	return response, nil
}

// leasedJob is what CheckCache and CompleteJob need to know about a job and
// its regression.
type leasedJob struct {
	test             string
	seed             uint64
	runs             int // runs of the job that already have a result
	faults           *harness.FaultConfig
	regressionBudget uint64 // the regression's cycle budget override; 0 for none
	noCache          bool
	auditPercent     float64
	maxReruns        int
}

// lockLeasedJob locks the job's row if the token is its current lease. It
// returns sql.ErrNoRows if not. Locking the row is what CompleteJob and
// ExpireLeases do as well, so the three never interleave on one job.
func lockLeasedJob(ctx context.Context, tx *sql.Tx, jobID int64, token string) (leasedJob, error) {
	var job leasedJob
	var seed int64
	var regressionBudget int64
	var faults []byte
	err := tx.QueryRowContext(ctx, `
		SELECT jobs.test, jobs.seed, jobs.runs, regressions.faults, regressions.cycle_budget,
		       regressions.no_cache, regressions.cache_audit_percent, regressions.max_reruns
		FROM jobs
		JOIN regressions ON regressions.id = jobs.regression_id
		WHERE jobs.id = $1 AND jobs.state = 'leased' AND jobs.lease_token = $2
		FOR UPDATE OF jobs`,
		jobID, token,
	).Scan(&job.test, &seed, &job.runs, &faults, &regressionBudget, &job.noCache, &job.auditPercent, &job.maxReruns)
	if errors.Is(err, sql.ErrNoRows) {
		return leasedJob{}, sql.ErrNoRows
	}
	if err != nil {
		return leasedJob{}, fmt.Errorf("read leased job: %w", err)
	}
	job.seed = uint64(seed)
	job.regressionBudget = uint64(regressionBudget)
	if faults != nil {
		job.faults = &harness.FaultConfig{}
		if err := json.Unmarshal(faults, job.faults); err != nil {
			return leasedJob{}, fmt.Errorf("decode fault settings: %w", err)
		}
	}
	return job, nil
}

// cacheKey combines the job's own properties with the worker's environment
// and computes the key.
func (job leasedJob) cacheKey(environment api.CacheEnvironment) (cachekey.Inputs, string, error) {
	if job.regressionBudget != 0 && environment.CycleBudget != job.regressionBudget {
		return cachekey.Inputs{}, "", fmt.Errorf("%w: the worker reports a cycle budget of %d, but the regression sets %d",
			api.ErrInvalidRequest, environment.CycleBudget, job.regressionBudget)
	}
	inputs := cachekey.Inputs{
		Test:             job.test,
		Seed:             job.seed,
		Faults:           job.faults,
		CycleBudget:      environment.CycleBudget,
		ModelFingerprint: environment.ModelFingerprint,
		SimulatorVersion: environment.SimulatorVersion,
		FaultKinds:       environment.FaultKinds,
		TimeoutSeconds:   environment.TimeoutSeconds,
		ImageDigest:      environment.ImageDigest,
		Platform:         environment.Platform,
	}
	key, err := cachekey.Compute(inputs)
	if err != nil {
		return cachekey.Inputs{}, "", fmt.Errorf("%w: %v", api.ErrInvalidRequest, err)
	}
	return inputs, key, nil
}

// repeatedCacheCheck handles a lookup whose token is not the job's current
// lease. If the same lookup already completed the job as a cache hit, the
// worker is repeating a request whose reply it did not see, and gets the
// same answer. Otherwise the lease is gone.
func repeatedCacheCheck(ctx context.Context, tx *sql.Tx, jobID int64, token string) (api.CacheLookupResponse, error) {
	var outcome, cacheOutcome, key string
	err := tx.QueryRowContext(ctx, `
		SELECT outcome, cache_outcome, cache_key FROM attempts
		WHERE job_id = $1 AND lease_token = $2`, jobID, token,
	).Scan(&outcome, &cacheOutcome, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return api.CacheLookupResponse{}, api.ErrLeaseLost
	}
	if err != nil {
		return api.CacheLookupResponse{}, fmt.Errorf("look up attempt: %w", err)
	}
	if outcome == api.AttemptCompleted && cacheOutcome == api.CacheHit {
		return api.CacheLookupResponse{Outcome: api.CacheHit, CacheKey: key}, nil
	}
	return api.CacheLookupResponse{}, api.ErrLeaseLost
}

// readValidEntry returns the entry stored under key if lookups may use it.
// A quarantined entry counts as absent.
func readValidEntry(ctx context.Context, tx *sql.Tx, key string) (cacheEntryRow, bool, error) {
	entry, found, err := readEntry(ctx, tx, key, false)
	if err != nil || !found || entry.state != api.CacheEntryValid {
		return cacheEntryRow{}, false, err
	}
	return entry, true, nil
}

// readEntry returns the row stored under key, whatever its state. With
// forUpdate the row is locked until the transaction ends.
func readEntry(ctx context.Context, tx *sql.Tx, key string, forUpdate bool) (cacheEntryRow, bool, error) {
	query := `
		SELECT state, status, cycles, output_hash, log_hash,
		       fault_class, fault_kind, fault_fired, wall_seconds
		FROM cache_entries WHERE cache_key = $1`
	if forUpdate {
		query += ` FOR UPDATE`
	}
	var entry cacheEntryRow
	var cycles int64
	err := tx.QueryRowContext(ctx, query, key).Scan(&entry.state, &entry.status, &cycles, &entry.outputHash,
		&entry.logHash, &entry.faultClass, &entry.faultKind, &entry.faultFired, &entry.wallSeconds)
	if errors.Is(err, sql.ErrNoRows) {
		return cacheEntryRow{}, false, nil
	}
	if err != nil {
		return cacheEntryRow{}, false, fmt.Errorf("read cache entry: %w", err)
	}
	entry.cycles = uint64(cycles)
	return entry, true, nil
}

// recordCacheCheck notes on the running attempt what the cache said. The
// result that arrives later is handled according to this note.
func recordCacheCheck(ctx context.Context, tx *sql.Tx, jobID int64, token string, outcome string, key string, inputsJSON []byte, now time.Time) error {
	result, err := tx.ExecContext(ctx, `
		UPDATE attempts
		SET cache_outcome = $3, cache_key = $4, cache_inputs = $5, cache_checked_at = $6
		WHERE job_id = $1 AND lease_token = $2 AND outcome = 'running'`,
		jobID, token, outcome, key, string(inputsJSON), now)
	if err != nil {
		return fmt.Errorf("record cache check: %w", err)
	}
	return expectOneRow(result, fmt.Sprintf("job %d is leased but has no running attempt for its lease", jobID))
}

// completeFromCache finishes a leased job with a stored result. The attempt
// records no simulation time and no build work of its own: nothing ran.
func completeFromCache(ctx context.Context, tx *sql.Tx, jobID int64, token string, key string, inputsJSON []byte, inputs cachekey.Inputs, entry cacheEntryRow, now time.Time) error {
	result, err := tx.ExecContext(ctx, `
		UPDATE jobs
		SET state = 'done', lease_token = '', lease_expires_at = NULL,
		    status = $3, failure_kind = '', failure_message = '', finished_at = $4,
		    runs = runs + 1, from_cache = TRUE
		WHERE id = $1 AND state = 'leased' AND lease_token = $2`,
		jobID, token, entry.status, now)
	if err != nil {
		return fmt.Errorf("mark job done from the cache: %w", err)
	}
	if err := expectOneRow(result, fmt.Sprintf("job %d lost its lease inside a transaction that holds its row", jobID)); err != nil {
		return err
	}

	result, err = tx.ExecContext(ctx, `
		UPDATE attempts
		SET outcome = 'completed', ended_at = $3,
		    status = $4, cycles = $5, cycle_budget = $6, output_hash = $7, log_hash = $8,
		    model_fingerprint = $9, model_reused = TRUE,
		    fault_class = $10, fault_kind = $11, fault_fired = $12,
		    cache_outcome = 'hit', cache_key = $13, cache_inputs = $14, cache_checked_at = $3
		WHERE job_id = $1 AND lease_token = $2 AND outcome = 'running'`,
		jobID, token, now,
		entry.status, int64(entry.cycles), int64(inputs.CycleBudget), entry.outputHash, entry.logHash,
		inputs.ModelFingerprint,
		entry.faultClass, entry.faultKind, entry.faultFired,
		key, string(inputsJSON))
	if err != nil {
		return fmt.Errorf("store cached result: %w", err)
	}
	return expectOneRow(result, fmt.Sprintf("job %d is leased but has no running attempt for its lease", jobID))
}

// expectOneRow turns "the statement changed no row" into an error. It is
// used where a missing row means the database is in a state the code does
// not expect.
func expectOneRow(result sql.Result, problem string) error {
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count changed rows: %w", err)
	}
	if changed != 1 {
		return errors.New(problem)
	}
	return nil
}

// Completion is what recording a run's result led to.
type Completion struct {
	// Run is which run of the job the result was for: 1 for the first.
	Run int
	// Rerun is true if the job failed and was put back in the queue to be
	// run again. Verdict is then empty.
	Rerun bool
	// Verdict is the job's final status once it has one: pass, fail, flaky
	// or error.
	Verdict string

	// CacheOutcome is the attempt's final cache outcome: miss, audit or
	// bypass. (A hit never gets here: nothing ran.)
	CacheOutcome string
	// CacheStored is true if the result was written to the cache.
	CacheStored bool
	// AuditOutcome and AuditDetail are set for an audit re-run.
	AuditOutcome string
	AuditDetail  string
}

// settleCache applies the cache rules to the result of a job that ran. It is
// called by CompleteJob, inside its transaction, with what the earlier
// CheckCache noted on the attempt.
func settleCache(ctx context.Context, tx *sql.Tx, jobID int64, checkedOutcome string, key string, inputsJSON []byte, result api.JobResult, logHash string, now time.Time) (Completion, error) {
	switch checkedOutcome {
	case api.CacheMiss:
		stored, err := storeResult(ctx, tx, jobID, key, inputsJSON, result, logHash, now)
		return Completion{CacheOutcome: api.CacheMiss, CacheStored: stored}, err

	case api.CacheAudit:
		outcome, detail, err := auditResult(ctx, tx, jobID, key, inputsJSON, result, now)
		return Completion{CacheOutcome: api.CacheAudit, AuditOutcome: outcome, AuditDetail: detail}, err

	default:
		// The cache was not asked about this attempt: the regression
		// bypasses it, or the worker cannot use it. Nothing is stored.
		return Completion{CacheOutcome: api.CacheBypass}, nil
	}
}

// ranWithKeyInputs reports whether a run used the model and the cycle budget
// that the cache key was computed from. The key describes the source files
// as they were when the cache was asked. If a file was edited between that
// moment and the run, the result belongs to a different key.
func ranWithKeyInputs(inputsJSON []byte, result api.JobResult) (bool, error) {
	var inputs cachekey.Inputs
	if err := json.Unmarshal(inputsJSON, &inputs); err != nil {
		return false, fmt.Errorf("decode cache key inputs: %w", err)
	}
	return result.ModelFingerprint == inputs.ModelFingerprint && result.CycleBudget == inputs.CycleBudget, nil
}

// storeResult writes a result to the cache if the rules allow it, and
// reports whether it did.
func storeResult(ctx context.Context, tx *sql.Tx, jobID int64, key string, inputsJSON []byte, result api.JobResult, logHash string, now time.Time) (bool, error) {
	if !CacheableStatus(result.Status) {
		return false, nil
	}
	sameInputs, err := ranWithKeyInputs(inputsJSON, result)
	if err != nil || !sameInputs {
		return false, err
	}

	// If a row exists already, it stays. It is either a result another job
	// stored a moment ago under the same key, or a quarantine marker, which
	// must not be replaced by a new result.
	insert, err := tx.ExecContext(ctx, `
		INSERT INTO cache_entries (
			cache_key, state, status, cycles, wall_seconds, output_hash, log_hash,
			fault_class, fault_kind, fault_fired, inputs, source_job_id, created_at)
		VALUES ($1, 'valid', $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (cache_key) DO NOTHING`,
		key, result.Status, int64(result.Cycles), result.WallSeconds, result.OutputHash, logHash,
		result.Fault.Class, result.Fault.Kind, result.Fault.Fired, string(inputsJSON), jobID, now)
	if err != nil {
		return false, fmt.Errorf("store cache entry: %w", err)
	}
	inserted, err := insert.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store cache entry: %w", err)
	}
	return inserted == 1, nil
}

// auditResult compares the result of an audit re-run with the entry it was
// checking, and quarantines the entry if they differ.
func auditResult(ctx context.Context, tx *sql.Tx, jobID int64, key string, inputsJSON []byte, result api.JobResult, now time.Time) (string, string, error) {
	entry, found, err := readEntry(ctx, tx, key, true)
	if err != nil {
		return "", "", err
	}
	if !found {
		return api.AuditInconclusive, "the cache entry no longer exists", nil
	}
	// An error result has no model to compare; auditVerdict handles it.
	if result.Status != harness.StatusError {
		sameInputs, err := ranWithKeyInputs(inputsJSON, result)
		if err != nil {
			return "", "", err
		}
		if !sameInputs {
			return api.AuditInconclusive, "a source file or the cycle budget changed between the cache lookup and the re-run", nil
		}
	}

	outcome, detail := auditVerdict(entry, result)
	if outcome == api.AuditMismatch && entry.state == api.CacheEntryValid {
		reason := fmt.Sprintf("%s: job %d: %s", QuarantineAuditMismatch, jobID, detail)
		if err := quarantine(ctx, tx, key, reason, now); err != nil {
			return "", "", err
		}
	}
	return outcome, detail, nil
}

// auditVerdict decides whether a fresh result reproduces a stored one.
//
// Passing again is not enough. The stored result and the fresh one must also
// have simulated the same number of cycles and printed the same testbench
// output; a cache key that misses an input shows up as a difference there
// long before it turns a pass into a failure.
func auditVerdict(stored cacheEntryRow, fresh api.JobResult) (outcome string, detail string) {
	if fresh.Status == harness.StatusError {
		return api.AuditInconclusive, fmt.Sprintf("the re-run ended with an error (%s), which says nothing about the stored result", fresh.FailureKind)
	}
	if fresh.Status != stored.status {
		return api.AuditMismatch, fmt.Sprintf("stored result is %s, the re-run is %s (%s)", stored.status, fresh.Status, fresh.FailureKind)
	}
	if fresh.Cycles != stored.cycles {
		return api.AuditMismatch, fmt.Sprintf("stored result simulated %d cycles, the re-run %d", stored.cycles, fresh.Cycles)
	}
	if fresh.OutputHash != stored.outputHash {
		return api.AuditMismatch, "same status and cycle count, but the testbench printed different output"
	}
	return api.AuditMatch, ""
}

// quarantine marks the row under key as not to be used, creating an empty
// marker if there is no row. A row that is quarantined already keeps its
// first reason.
func quarantine(ctx context.Context, tx *sql.Tx, key string, reason string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO cache_entries (cache_key, state, created_at, quarantined_at, quarantine_reason)
		VALUES ($1, 'quarantined', $2, $2, $3)
		ON CONFLICT (cache_key) DO UPDATE
		SET state = 'quarantined', quarantined_at = $2, quarantine_reason = $3
		WHERE cache_entries.state = 'valid'`,
		key, now, reason)
	if err != nil {
		return fmt.Errorf("quarantine cache key: %w", err)
	}
	return nil
}

// QuarantineCacheKey withdraws whatever is stored under key and keeps
// anything from being stored under it again. It is for results that turned
// out not to be reproducible: an audit mismatch (done automatically) or a
// job found to be flaky. The key stays quarantined; when the job's inputs
// change, its key changes and the quarantine no longer applies.
func (s *Store) QuarantineCacheKey(ctx context.Context, key string, reason string, now time.Time) error {
	if len(key) != 64 {
		return fmt.Errorf("%w: %q is not a cache key", api.ErrInvalidRequest, key)
	}
	return s.inTransaction(ctx, func(tx *sql.Tx) error {
		return quarantine(ctx, tx, key, reason, now)
	})
}

// CacheEntry returns the row stored under key, or api.ErrNotFound.
func (s *Store) CacheEntry(ctx context.Context, key string) (api.CacheEntry, error) {
	entry := api.CacheEntry{CacheKey: key}
	var cycles int64
	var inputs []byte
	var sourceJobID sql.NullInt64
	var quarantinedAt sql.NullTime
	err := s.db.QueryRowContext(ctx, `
		SELECT state, status, cycles, wall_seconds, output_hash, log_hash, inputs,
		       source_job_id, created_at, quarantined_at, quarantine_reason
		FROM cache_entries WHERE cache_key = $1`, key,
	).Scan(&entry.State, &entry.Status, &cycles, &entry.WallSeconds, &entry.OutputHash, &entry.LogHash, &inputs,
		&sourceJobID, &entry.CreatedAt, &quarantinedAt, &entry.QuarantineReason)
	if errors.Is(err, sql.ErrNoRows) {
		return api.CacheEntry{}, fmt.Errorf("cache entry %s: %w", key, api.ErrNotFound)
	}
	if err != nil {
		return api.CacheEntry{}, fmt.Errorf("read cache entry: %w", err)
	}
	entry.Cycles = uint64(cycles)
	entry.SourceJobID = sourceJobID.Int64
	if quarantinedAt.Valid {
		entry.QuarantinedAt = &quarantinedAt.Time
	}
	if inputs != nil {
		entry.Inputs = &cachekey.Inputs{}
		if err := json.Unmarshal(inputs, entry.Inputs); err != nil {
			return api.CacheEntry{}, fmt.Errorf("decode cache key inputs: %w", err)
		}
	}
	return entry, nil
}
