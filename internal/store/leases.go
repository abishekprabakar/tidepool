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

// ClaimJob leases the queued job that is first in line to a worker, until
// now+leaseDuration. It returns nil, with no error, when the queue is empty.
//
// First in line is the job with the earliest rank_at; see RankAt for how
// priority and waiting time go into it. A job that is back in the queue,
// after an expired lease or for a rerun, keeps its rank and so its place.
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
		var runsDone int
		err := tx.QueryRowContext(ctx, `
			UPDATE jobs
			SET state = 'leased', lease_token = $1, worker_id = $2,
			    lease_expires_at = $3, attempts = attempts + 1
			WHERE id = (
				SELECT id FROM jobs
				WHERE state = 'queued'
				ORDER BY rank_at, id
				LIMIT 1
				FOR UPDATE SKIP LOCKED
			)
			RETURNING id, regression_id, test, seed, attempts, runs`,
			token, workerID, now.Add(leaseDuration),
		).Scan(&claimed.JobID, &claimed.RegressionID, &claimed.Test, &seed, &claimed.Attempt, &runsDone)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // the queue is empty
		}
		if err != nil {
			return fmt.Errorf("claim job: %w", err)
		}
		claimed.Seed = uint64(seed)
		claimed.Run = runsDone + 1

		_, err = tx.ExecContext(ctx, `
			INSERT INTO attempts (job_id, number, run, worker_id, lease_token, leased_at, outcome)
			VALUES ($1, $2, $3, $4, $5, $6, 'running')`,
			claimed.JobID, claimed.Attempt, claimed.Run, workerID, token, now)
		if err != nil {
			return fmt.Errorf("record attempt: %w", err)
		}

		var cycleBudget int64
		var faults []byte
		err = tx.QueryRowContext(ctx, `
			SELECT cycle_budget, faults FROM regressions WHERE id = $1`, claimed.RegressionID,
		).Scan(&cycleBudget, &faults)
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

// CompleteJob records the result of one run of a leased job.
//
// The job's row is locked only if the token is the job's current lease, so
// of all the workers that ever held a lease for this run, exactly one can
// have its result accepted. A worker whose lease expired gets
// api.ErrLeaseLost and its result is not stored. Reporting the same result
// twice (a retry after a lost reply) succeeds without changing anything.
//
// What happens to the job then depends on the result: a job that failed may
// go back in the queue to be run again, otherwise it gets its verdict. The
// returned Completion says which, and what the result meant for the cache.
func (s *Store) CompleteJob(ctx context.Context, jobID int64, token string, result api.JobResult, logHash string, now time.Time) (Completion, error) {
	var completion Completion
	err := s.inTransaction(ctx, func(tx *sql.Tx) error {
		job, err := lockLeasedJob(ctx, tx, jobID, token)
		if errors.Is(err, sql.ErrNoRows) {
			return explainRejectedResult(ctx, tx, jobID, token)
		}
		if err != nil {
			return err
		}
		completion, err = recordRun(ctx, tx, jobID, token, job, result, logHash, now)
		return err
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
	// Expired is how many leases of the job have expired, this one included.
	Expired int
	// Abandoned is true when this was the last expiry the job is allowed:
	// the job was marked done with an error instead of being requeued.
	Abandoned bool
}

// ExpireLeases ends every lease whose expiry time is before now. The job goes
// back in the queue, where any worker can take it. A job whose leases have
// expired maxExpired times is given up instead, with an error result, so that
// a job which takes down every worker that touches it cannot circulate
// forever. Leases that ended with a result do not count towards the limit; a
// job that is rerun because it failed uses several leases legitimately.
//
// This runs in one transaction, and it locks the job rows the same way
// CompleteJob does. A result that arrives while a lease is being expired is
// therefore either stored first, and the lease is left alone, or rejected.
func (s *Store) ExpireLeases(ctx context.Context, now time.Time, maxExpired int) ([]ExpiredLease, error) {
	var expired []ExpiredLease
	err := s.inTransaction(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, worker_id, attempts, expired_leases FROM jobs
			WHERE state = 'leased' AND lease_expires_at < $1
			ORDER BY id
			FOR UPDATE SKIP LOCKED`, now)
		if err != nil {
			return fmt.Errorf("find expired leases: %w", err)
		}
		for rows.Next() {
			var lease ExpiredLease
			var expiredBefore int
			if err := rows.Scan(&lease.JobID, &lease.WorkerID, &lease.Attempt, &expiredBefore); err != nil {
				rows.Close()
				return fmt.Errorf("read expired lease: %w", err)
			}
			lease.Expired = expiredBefore + 1
			lease.Abandoned = lease.Expired >= maxExpired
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
		message := fmt.Sprintf("%%Error: [coordinator] no result after %d expired leases; every worker that took the job stopped responding, the last one was %s",
			lease.Expired, lease.WorkerID)
		signature, err := recordSignature(ctx, tx, api.FailureWorkerLost, message, now)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE jobs
			SET state = 'done', lease_token = '', lease_expires_at = NULL,
			    expired_leases = expired_leases + 1,
			    status = 'error', failure_kind = $2, failure_message = $3, failure_signature = $4,
			    finished_at = $5
			WHERE id = $1`, lease.JobID, api.FailureWorkerLost, message, signature, now)
		if err != nil {
			return fmt.Errorf("give up job %d: %w", lease.JobID, err)
		}
		return nil
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE jobs
		SET state = 'queued', lease_token = '', lease_expires_at = NULL, worker_id = '',
		    expired_leases = expired_leases + 1
		WHERE id = $1`, lease.JobID)
	if err != nil {
		return fmt.Errorf("requeue job %d: %w", lease.JobID, err)
	}
	return nil
}
