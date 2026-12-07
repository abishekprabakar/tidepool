package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/harness"
)

// newLeaseToken returns 128 random bits in hex. A token names one lease; a
// worker cannot guess or reuse another lease's token.
func newLeaseToken() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate lease token: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// ClaimJob leases the oldest queued job to a worker until now+leaseDuration.
// It returns nil, with no error, when the queue is empty.
//
// SKIP LOCKED lets several workers claim at the same moment: each takes a
// different row instead of waiting for the others or taking the same one.
func (s *Store) ClaimJob(ctx context.Context, workerID string, now time.Time, leaseDuration time.Duration) (*api.Lease, error) {
	token, err := newLeaseToken()
	if err != nil {
		return nil, err
	}

	var lease *api.Lease
	err = s.inTransaction(ctx, func(tx *sql.Tx) error {
		claimed := api.Lease{Token: token}
		var seed int64
		err := tx.QueryRowContext(ctx, `
			UPDATE jobs
			SET state = 'leased', lease_token = $1, worker_id = $2,
			    lease_expires_at = $3, attempts = attempts + 1
			WHERE id = (
				SELECT id FROM jobs
				WHERE state = 'queued'
				ORDER BY id
				LIMIT 1
				FOR UPDATE SKIP LOCKED
			)
			RETURNING id, regression_id, test, seed, attempts`,
			token, workerID, now.Add(leaseDuration),
		).Scan(&claimed.JobID, &claimed.RegressionID, &claimed.Test, &seed, &claimed.Attempt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // the queue is empty
		}
		if err != nil {
			return fmt.Errorf("claim job: %w", err)
		}
		claimed.Seed = uint64(seed)

		_, err = tx.ExecContext(ctx, `
			INSERT INTO attempts (job_id, number, worker_id, lease_token, leased_at, outcome)
			VALUES ($1, $2, $3, $4, $5, 'running')`,
			claimed.JobID, claimed.Attempt, workerID, token, now)
		if err != nil {
			return fmt.Errorf("record attempt: %w", err)
		}

		var cycleBudget int64
		var faults []byte
		err = tx.QueryRowContext(ctx, `
			SELECT cycle_budget, faults, no_cache FROM regressions WHERE id = $1`, claimed.RegressionID,
		).Scan(&cycleBudget, &faults, &claimed.NoCache)
		if err != nil {
			return fmt.Errorf("read regression settings: %w", err)
		}
		claimed.CycleBudget = uint64(cycleBudget)
		if faults != nil {
			claimed.Faults = &harness.FaultConfig{}
			if err := json.Unmarshal(faults, claimed.Faults); err != nil {
				return fmt.Errorf("decode fault settings: %w", err)
			}
		}

		lease = &claimed
		return nil
	})
	if err != nil {
		return nil, err
	}
	return lease, nil
}

// Heartbeat extends a lease to now+leaseDuration. It returns api.ErrLeaseLost
// if the token is not the job's current lease.
func (s *Store) Heartbeat(ctx context.Context, jobID int64, token string, now time.Time, leaseDuration time.Duration) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE jobs SET lease_expires_at = $3
		WHERE id = $1 AND state = 'leased' AND lease_token = $2`,
		jobID, token, now.Add(leaseDuration))
	if err != nil {
		return fmt.Errorf("extend lease: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("extend lease: %w", err)
	}
	if updated == 0 {
		return api.ErrLeaseLost
	}
	return nil
}

// CompleteJob records the result of a leased job and marks the job done.
//
// The UPDATE only matches while the token is the job's current lease, so of
// all the workers that ever ran the job, exactly one can have its result
// accepted. A worker whose lease expired gets api.ErrLeaseLost and its result
// is not stored. Reporting the same result twice (a retry after a lost reply)
// succeeds without changing anything.
//
// The returned Completion says what the result meant for the cache.
func (s *Store) CompleteJob(ctx context.Context, jobID int64, token string, result api.JobResult, logHash string, now time.Time) (Completion, error) {
	var completion Completion
	err := s.inTransaction(ctx, func(tx *sql.Tx) error {
		updateResult, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET state = 'done', lease_token = '', lease_expires_at = NULL,
			    status = $3, failure_kind = $4, failure_message = $5, finished_at = $6
			WHERE id = $1 AND state = 'leased' AND lease_token = $2`,
			jobID, token, result.Status, result.FailureKind, result.FailureMessage, now)
		if err != nil {
			return fmt.Errorf("mark job done: %w", err)
		}
		updated, err := updateResult.RowsAffected()
		if err != nil {
			return fmt.Errorf("mark job done: %w", err)
		}
		if updated == 0 {
			return explainRejectedResult(ctx, tx, jobID, token)
		}

		// What the cache said when the worker asked about this attempt
		// decides what happens to the result now.
		var checkedOutcome, cacheKey string
		var cacheInputs []byte
		err = tx.QueryRowContext(ctx, `
			SELECT cache_outcome, cache_key, cache_inputs FROM attempts
			WHERE job_id = $1 AND lease_token = $2 AND outcome = 'running'`, jobID, token,
		).Scan(&checkedOutcome, &cacheKey, &cacheInputs)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("job %d is leased but has no running attempt for its lease", jobID)
		}
		if err != nil {
			return fmt.Errorf("read attempt: %w", err)
		}
		completion, err = settleCache(ctx, tx, jobID, checkedOutcome, cacheKey, cacheInputs, result, logHash, now)
		if err != nil {
			return err
		}

		updateResult, err = tx.ExecContext(ctx, `
			UPDATE attempts
			SET outcome = 'completed', ended_at = $3,
			    status = $4, failure_kind = $5, failure_message = $6,
			    exit_code = $7, signal = $8, cycles = $9, wall_seconds = $10,
			    model_fingerprint = $11, model_reused = $12,
			    build_seconds = $13, build_wait_seconds = $14, build_retries = $15,
			    fault_class = $16, fault_kind = $17, fault_fired = $18, log_hash = $19,
			    cycle_budget = $20, output_hash = $21,
			    cache_outcome = $22, cache_stored = $23, audit_outcome = $24, audit_detail = $25
			WHERE job_id = $1 AND lease_token = $2 AND outcome = 'running'`,
			jobID, token, now,
			result.Status, result.FailureKind, result.FailureMessage,
			result.ExitCode, result.Signal, int64(result.Cycles), result.WallSeconds,
			result.ModelFingerprint, result.ModelReused,
			result.BuildSeconds, result.BuildWaitSeconds, result.BuildRetries,
			result.Fault.Class, result.Fault.Kind, result.Fault.Fired, logHash,
			int64(result.CycleBudget), result.OutputHash,
			completion.CacheOutcome, completion.CacheStored, completion.AuditOutcome, completion.AuditDetail)
		if err != nil {
			return fmt.Errorf("store result: %w", err)
		}
		return expectOneRow(updateResult, fmt.Sprintf("job %d is leased but has no running attempt for its lease", jobID))
	})
	if err != nil {
		return Completion{}, err
	}
	return completion, nil
}

// explainRejectedResult decides what to tell a worker whose result did not
// match the job's current lease.
func explainRejectedResult(ctx context.Context, tx *sql.Tx, jobID int64, token string) error {
	var outcome string
	err := tx.QueryRowContext(ctx, `
		SELECT outcome FROM attempts WHERE job_id = $1 AND lease_token = $2`, jobID, token,
	).Scan(&outcome)
	if errors.Is(err, sql.ErrNoRows) {
		return api.ErrLeaseLost
	}
	if err != nil {
		return fmt.Errorf("look up attempt: %w", err)
	}
	if outcome == api.AttemptCompleted {
		return nil // this exact result is already stored
	}
	return api.ErrLeaseLost
}

// ExpiredLease describes a lease that ExpireLeases ended.
type ExpiredLease struct {
	JobID    int64
	WorkerID string
	Attempt  int
	// Abandoned is true when this was the job's last allowed attempt: the
	// job was marked done with an error instead of being requeued.
	Abandoned bool
}

// ExpireLeases ends every lease whose expiry time is before now. The job goes
// back in the queue, where any worker can take it. A job whose lease has
// expired maxAttempts times is given up instead, with an error result, so
// that a job which takes down every worker that touches it cannot circulate
// forever.
//
// This runs in one transaction, and it locks the job rows the same way
// CompleteJob does. A result that arrives while a lease is being expired is
// therefore either stored first, and the lease is left alone, or rejected.
func (s *Store) ExpireLeases(ctx context.Context, now time.Time, maxAttempts int) ([]ExpiredLease, error) {
	var expired []ExpiredLease
	err := s.inTransaction(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, worker_id, attempts FROM jobs
			WHERE state = 'leased' AND lease_expires_at < $1
			ORDER BY id
			FOR UPDATE SKIP LOCKED`, now)
		if err != nil {
			return fmt.Errorf("find expired leases: %w", err)
		}
		for rows.Next() {
			var lease ExpiredLease
			if err := rows.Scan(&lease.JobID, &lease.WorkerID, &lease.Attempt); err != nil {
				rows.Close()
				return fmt.Errorf("read expired lease: %w", err)
			}
			lease.Abandoned = lease.Attempt >= maxAttempts
			expired = append(expired, lease)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("find expired leases: %w", err)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("find expired leases: %w", err)
		}

		for _, lease := range expired {
			if err := expireLease(ctx, tx, lease, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return expired, nil
}

func expireLease(ctx context.Context, tx *sql.Tx, lease ExpiredLease, now time.Time) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE attempts SET outcome = 'expired', ended_at = $2
		WHERE job_id = $1 AND outcome = 'running'`, lease.JobID, now)
	if err != nil {
		return fmt.Errorf("expire attempt of job %d: %w", lease.JobID, err)
	}

	if lease.Abandoned {
		message := fmt.Sprintf("%%Error: [coordinator] no result after %d attempts; every worker that took the job stopped responding, the last one was %s",
			lease.Attempt, lease.WorkerID)
		_, err = tx.ExecContext(ctx, `
			UPDATE jobs
			SET state = 'done', lease_token = '', lease_expires_at = NULL,
			    status = 'error', failure_kind = $2, failure_message = $3, finished_at = $4
			WHERE id = $1`, lease.JobID, api.FailureWorkerLost, message, now)
		if err != nil {
			return fmt.Errorf("give up job %d: %w", lease.JobID, err)
		}
		return nil
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE jobs
		SET state = 'queued', lease_token = '', lease_expires_at = NULL, worker_id = ''
		WHERE id = $1`, lease.JobID)
	if err != nil {
		return fmt.Errorf("requeue job %d: %w", lease.JobID, err)
	}
	return nil
}
