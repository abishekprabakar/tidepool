package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/flaky"
	"github.com/abishekprabakar/tidepool/internal/harness"
	"github.com/abishekprabakar/tidepool/internal/triage"
)

// recordRun stores the result of one run of a job and then either gives the
// job its verdict or puts it back in the queue to be run again. The caller
// holds the job's row lock and has checked the lease.
func recordRun(ctx context.Context, tx *sql.Tx, jobID int64, token string, job leasedJob, result api.JobResult, logHash string, now time.Time) (Completion, error) {
	// What the cache said when the worker asked about this attempt decides
	// what happens to the result in the cache.
	var checkedOutcome, cacheKey string
	var cacheInputs []byte
	err := tx.QueryRowContext(ctx, `
		SELECT cache_outcome, cache_key, cache_inputs FROM attempts
		WHERE job_id = $1 AND lease_token = $2 AND outcome = 'running'`, jobID, token,
	).Scan(&checkedOutcome, &cacheKey, &cacheInputs)
	if errors.Is(err, sql.ErrNoRows) {
		return Completion{}, fmt.Errorf("job %d is leased but has no running attempt for its lease", jobID)
	}
	if err != nil {
		return Completion{}, fmt.Errorf("read attempt: %w", err)
	}
	completion, err := settleCache(ctx, tx, jobID, checkedOutcome, cacheKey, cacheInputs, result, logHash, now)
	if err != nil {
		return Completion{}, err
	}
	completion.Run = job.runs + 1

	signature := ""
	if result.Status != harness.StatusPass {
		signature, err = recordSignature(ctx, tx, result.FailureKind, result.FailureMessage, now)
		if err != nil {
			return Completion{}, err
		}
	}

	updateResult, err := tx.ExecContext(ctx, `
		UPDATE attempts
		SET outcome = 'completed', ended_at = $3,
		    status = $4, failure_kind = $5, failure_message = $6, failure_signature = $7,
		    exit_code = $8, signal = $9, cycles = $10, wall_seconds = $11,
		    model_fingerprint = $12, model_reused = $13,
		    build_seconds = $14, build_wait_seconds = $15, build_retries = $16,
		    fault_class = $17, fault_kind = $18, fault_fired = $19, log_hash = $20,
		    cycle_budget = $21, output_hash = $22,
		    cache_outcome = $23, cache_stored = $24, audit_outcome = $25, audit_detail = $26
		WHERE job_id = $1 AND lease_token = $2 AND outcome = 'running'`,
		jobID, token, now,
		result.Status, result.FailureKind, result.FailureMessage, signature,
		result.ExitCode, result.Signal, int64(result.Cycles), result.WallSeconds,
		result.ModelFingerprint, result.ModelReused,
		result.BuildSeconds, result.BuildWaitSeconds, result.BuildRetries,
		result.Fault.Class, result.Fault.Kind, result.Fault.Fired, logHash,
		int64(result.CycleBudget), result.OutputHash,
		completion.CacheOutcome, completion.CacheStored, completion.AuditOutcome, completion.AuditDetail)
	if err != nil {
		return Completion{}, fmt.Errorf("store result: %w", err)
	}
	if err := expectOneRow(updateResult, fmt.Sprintf("job %d is leased but has no running attempt for its lease", jobID)); err != nil {
		return Completion{}, err
	}

	runs, err := completedRuns(ctx, tx, jobID)
	if err != nil {
		return Completion{}, err
	}
	decision := flaky.Decide(outcomesOf(runs), job.maxReruns)
	if decision.Rerun {
		completion.Rerun = true
		return completion, requeueForRerun(ctx, tx, jobID)
	}
	completion.Verdict = decision.Verdict
	return completion, finishJob(ctx, tx, jobID, job, runs, decision, now)
}

// recordSignature computes the signature of a failure and makes sure the
// failure_signatures table has a row for it. It returns the signature.
func recordSignature(ctx context.Context, tx *sql.Tx, failureKind string, failureMessage string, now time.Time) (string, error) {
	signature := triage.Signature(failureKind, failureMessage)
	_, err := tx.ExecContext(ctx, `
		INSERT INTO failure_signatures (signature, failure_kind, normalized_message, first_seen_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (signature) DO NOTHING`,
		signature, failureKind, triage.Normalize(failureMessage), now)
	if err != nil {
		return "", fmt.Errorf("record failure signature: %w", err)
	}
	return signature, nil
}

// completedRun is the part of a finished run that the verdict is made from.
type completedRun struct {
	status           string
	failureKind      string
	failureMessage   string
	failureSignature string
}

// completedRuns returns the job's runs that have a result, first run first.
func completedRuns(ctx context.Context, tx *sql.Tx, jobID int64) ([]completedRun, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT status, failure_kind, failure_message, failure_signature FROM attempts
		WHERE job_id = $1 AND outcome = 'completed'
		ORDER BY run`, jobID)
	if err != nil {
		return nil, fmt.Errorf("read runs of job %d: %w", jobID, err)
	}
	defer rows.Close()

	var runs []completedRun
	for rows.Next() {
		var run completedRun
		if err := rows.Scan(&run.status, &run.failureKind, &run.failureMessage, &run.failureSignature); err != nil {
			return nil, fmt.Errorf("read run of job %d: %w", jobID, err)
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read runs of job %d: %w", jobID, err)
	}
	return runs, nil
}

func outcomesOf(runs []completedRun) []flaky.Run {
	outcomes := make([]flaky.Run, 0, len(runs))
	for _, run := range runs {
		outcomes = append(outcomes, flaky.Run{Status: run.status, FailureKind: run.failureKind})
	}
	return outcomes
}

// requeueForRerun puts a job that failed back in the queue. It keeps its
// rank, so it is taken before jobs that were queued after it.
func requeueForRerun(ctx context.Context, tx *sql.Tx, jobID int64) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE jobs
		SET state = 'queued', lease_token = '', lease_expires_at = NULL, worker_id = '',
		    runs = runs + 1
		WHERE id = $1`, jobID)
	if err != nil {
		return fmt.Errorf("requeue job %d for a rerun: %w", jobID, err)
	}
	return nil
}

// finishJob gives a job its verdict. For a failing or flaky job the failure
// shown is that of the first failing run. A flaky job's cache key is
// quarantined.
func finishJob(ctx context.Context, tx *sql.Tx, jobID int64, job leasedJob, runs []completedRun, decision flaky.Decision, now time.Time) error {
	var deciding completedRun
	if decision.Deciding >= 0 {
		deciding = runs[decision.Deciding]
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE jobs
		SET state = 'done', lease_token = '', lease_expires_at = NULL,
		    status = $2, failure_kind = $3, failure_message = $4, failure_signature = $5,
		    finished_at = $6, runs = runs + 1
		WHERE id = $1`,
		jobID, decision.Verdict, deciding.failureKind, deciding.failureMessage, deciding.failureSignature, now)
	if err != nil {
		return fmt.Errorf("mark job %d done: %w", jobID, err)
	}

	if decision.Verdict == flaky.VerdictFlaky {
		reason := fmt.Sprintf("%s: job %d (%s seed %d) passed on some runs and failed on others",
			QuarantineFlaky, jobID, job.test, job.seed)
		return quarantineKeysOfJob(ctx, tx, jobID, reason, now)
	}
	return nil
}

// quarantineKeysOfJob quarantines every cache key that was computed for the
// job. The runs of one job normally share one key; they have several only if
// a source file changed between two runs.
//
// A flaky job's result cannot be trusted whichever way it came out, so
// whatever is stored under its key is withdrawn, and nothing is stored under
// it again. Without this, the pass of a flaky job would be served from the
// cache from then on and its flakiness would never be seen again.
func quarantineKeysOfJob(ctx context.Context, tx *sql.Tx, jobID int64, reason string, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT cache_key FROM attempts WHERE job_id = $1 AND cache_key <> ''`, jobID)
	if err != nil {
		return fmt.Errorf("read cache keys of job %d: %w", jobID, err)
	}
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return fmt.Errorf("read cache key of job %d: %w", jobID, err)
		}
		keys = append(keys, key)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("read cache keys of job %d: %w", jobID, err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read cache keys of job %d: %w", jobID, err)
	}

	for _, key := range keys {
		if err := quarantine(ctx, tx, key, reason, now); err != nil {
			return err
		}
	}
	return nil
}
