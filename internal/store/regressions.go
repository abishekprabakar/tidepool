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
)

// CreateRegression stores a validated regression and one queued job for each
// (test, seed) pair. It returns the new regression's id.
func (s *Store) CreateRegression(ctx context.Context, spec *api.RegressionSpec, options SubmitOptions, now time.Time) (int64, error) {
	// A nil interface value is stored as NULL.
	var faults any
	if spec.Faults != nil {
		encoded, err := json.Marshal(spec.Faults)
		if err != nil {
			return 0, fmt.Errorf("encode fault settings: %w", err)
		}
		faults = string(encoded)
	}
	firstSeed := int64(spec.Seeds.First)
	lastSeed := firstSeed + int64(spec.Seeds.Count) - 1

	var regressionID int64
	err := s.inTransaction(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `
			INSERT INTO regressions (
				name, priority, cycle_budget, faults, job_count, submitted_at,
				no_cache, cache_audit_percent, max_reruns)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			RETURNING id`,
			spec.Name, spec.Priority, int64(spec.CycleBudget), faults, spec.JobCount(), now,
			spec.NoCache, spec.CacheAuditPercent, options.MaxReruns,
		).Scan(&regressionID)
		if err != nil {
			return fmt.Errorf("insert regression: %w", err)
		}

		// Jobs are numbered seed by seed, not test by test, so the queue
		// holds a mix of tests from the start. All jobs of a regression
		// have the same rank; among them the lower id goes first.
		_, err = tx.ExecContext(ctx, `
			INSERT INTO jobs (regression_id, test, seed, state, queued_at, rank_at)
			SELECT $1, listed.test, seed, 'queued', $2, $6
			FROM generate_series($3::bigint, $4::bigint) AS seed
			CROSS JOIN unnest($5::text[]) WITH ORDINALITY AS listed (test, position)
			ORDER BY seed, listed.position`,
			regressionID, now, firstSeed, lastSeed, spec.Tests,
			RankAt(spec.Priority, now, options.NightlyDelay),
		)
		if err != nil {
			return fmt.Errorf("insert jobs: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return regressionID, nil
}

// RegressionStatus returns the progress of a regression, or api.ErrNotFound.
func (s *Store) RegressionStatus(ctx context.Context, regressionID int64, now time.Time) (api.RegressionStatus, error) {
	status := api.RegressionStatus{ID: regressionID}
	err := s.db.QueryRowContext(ctx, `
		SELECT name, priority, submitted_at, job_count, no_cache, cache_audit_percent, max_reruns
		FROM regressions WHERE id = $1`,
		regressionID,
	).Scan(&status.Name, &status.Priority, &status.SubmittedAt, &status.Jobs,
		&status.NoCache, &status.CacheAuditPercent, &status.MaxReruns)
	if errors.Is(err, sql.ErrNoRows) {
		return api.RegressionStatus{}, fmt.Errorf("regression %d: %w", regressionID, api.ErrNotFound)
	}
	if err != nil {
		return api.RegressionStatus{}, fmt.Errorf("read regression: %w", err)
	}

	var lastFinished sql.NullTime
	err = s.db.QueryRowContext(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE state = 'queued'),
			COUNT(*) FILTER (WHERE state = 'leased'),
			COUNT(*) FILTER (WHERE state = 'done'),
			COUNT(*) FILTER (WHERE status = 'pass'),
			COUNT(*) FILTER (WHERE status = 'fail'),
			COUNT(*) FILTER (WHERE status = 'flaky'),
			COUNT(*) FILTER (WHERE status = 'error'),
			MAX(finished_at)
		FROM jobs
		WHERE regression_id = $1`,
		regressionID,
	).Scan(&status.Queued, &status.Leased, &status.Done,
		&status.Passed, &status.Failed, &status.Flaky, &status.Errors, &lastFinished)
	if err != nil {
		return api.RegressionStatus{}, fmt.Errorf("count jobs: %w", err)
	}

	// The cache counts are taken over the first run of each job, and only
	// if it has a result. So every job is counted once, an attempt that
	// asked the cache and then expired is not counted, and the reruns of a
	// failing job, which always bypass the cache, do not inflate the numbers.
	err = s.db.QueryRowContext(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE attempts.outcome = 'expired'),
			COUNT(*) FILTER (WHERE attempts.outcome = 'completed' AND attempts.run > 1),
			COALESCE(SUM(attempts.build_retries), 0),
			COUNT(*) FILTER (WHERE attempts.outcome = 'completed' AND attempts.run = 1 AND attempts.cache_outcome = 'hit'),
			COUNT(*) FILTER (WHERE attempts.outcome = 'completed' AND attempts.run = 1 AND attempts.cache_outcome = 'miss'),
			COUNT(*) FILTER (WHERE attempts.outcome = 'completed' AND attempts.run = 1 AND attempts.cache_outcome = 'audit'),
			COUNT(*) FILTER (WHERE attempts.outcome = 'completed' AND attempts.run = 1 AND attempts.cache_outcome = 'bypass'),
			COUNT(*) FILTER (WHERE attempts.cache_stored),
			COUNT(*) FILTER (WHERE attempts.audit_outcome = 'match'),
			COUNT(*) FILTER (WHERE attempts.audit_outcome = 'mismatch'),
			COUNT(*) FILTER (WHERE attempts.audit_outcome = 'inconclusive')
		FROM attempts
		JOIN jobs ON jobs.id = attempts.job_id
		WHERE jobs.regression_id = $1`,
		regressionID,
	).Scan(&status.ExpiredLeases, &status.Reruns, &status.BuildRetries,
		&status.CacheHits, &status.CacheMisses, &status.CacheAudited, &status.CacheBypassed,
		&status.CacheStored,
		&status.AuditMatched, &status.AuditMismatched, &status.AuditInconclusive)
	if err != nil {
		return api.RegressionStatus{}, fmt.Errorf("count attempts: %w", err)
	}

	status.Finished = status.Done == status.Jobs
	end := now
	if status.Finished && lastFinished.Valid {
		end = lastFinished.Time
	}
	status.ElapsedSeconds = end.Sub(status.SubmittedAt).Seconds()
	return status, nil
}

// jobSelect is the start of every job query. A job is joined with its first
// run, if that has a result, for the cache columns: the cache is only ever
// consulted for the first run of a job. scanJob reads the columns in this
// order.
const jobSelect = `
	SELECT jobs.id, jobs.regression_id, jobs.test, jobs.seed, jobs.state, jobs.attempts, jobs.runs, jobs.worker_id,
	       jobs.queued_at, jobs.finished_at, jobs.status, jobs.failure_kind, jobs.failure_message,
	       jobs.failure_signature,
	       COALESCE(first_run.cache_outcome, ''), COALESCE(first_run.audit_outcome, ''), COALESCE(first_run.audit_detail, ''),
	       COALESCE(EXTRACT(EPOCH FROM (first_run.leased_at - jobs.queued_at))::double precision, 0),
	       COALESCE(EXTRACT(EPOCH FROM (first_run.cache_checked_at - first_run.leased_at))::double precision, 0),
	       COALESCE(totals.simulation_seconds, 0),
	       COALESCE(totals.build_seconds, 0),
	       COALESCE(EXTRACT(EPOCH FROM (jobs.finished_at - jobs.queued_at))::double precision, 0)
	FROM jobs
	LEFT JOIN attempts AS first_run
	       ON first_run.job_id = jobs.id AND first_run.outcome = 'completed' AND first_run.run = 1
	LEFT JOIN LATERAL (
	       SELECT SUM(wall_seconds) AS simulation_seconds,
	              SUM(build_seconds + build_wait_seconds) AS build_seconds
	       FROM attempts
	       WHERE attempts.job_id = jobs.id AND attempts.outcome = 'completed'
	) AS totals ON TRUE
`

// rowScanner is the Scan method shared by *sql.Row and *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

func scanJob(row rowScanner) (api.Job, error) {
	var job api.Job
	var seed int64
	var finishedAt sql.NullTime
	err := row.Scan(&job.ID, &job.RegressionID, &job.Test, &seed, &job.State, &job.Attempts, &job.Runs, &job.WorkerID,
		&job.QueuedAt, &finishedAt, &job.Status, &job.FailureKind, &job.FailureMessage,
		&job.FailureSignature,
		&job.CacheOutcome, &job.AuditOutcome, &job.AuditDetail,
		&job.QueueWaitSeconds, &job.CacheLookupSeconds, &job.SimulationSeconds, &job.BuildSeconds,
		&job.TurnaroundSeconds)
	if err != nil {
		return api.Job{}, err
	}
	job.Seed = uint64(seed)
	if finishedAt.Valid {
		job.FinishedAt = &finishedAt.Time
	}
	return job, nil
}

// ListJobs returns the jobs of a regression in queue order.
func (s *Store) ListJobs(ctx context.Context, regressionID int64) ([]api.Job, error) {
	rows, err := s.db.QueryContext(ctx,
		jobSelect+"WHERE jobs.regression_id = $1 ORDER BY jobs.id", regressionID)
	if err != nil {
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	return collectJobs(rows)
}

// collectJobs reads every row of a job query and closes it.
func collectJobs(rows *sql.Rows) ([]api.Job, error) {
	defer rows.Close()
	jobs := []api.Job{}
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, fmt.Errorf("read job: %w", err)
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	return jobs, nil
}

// GetJob returns one job with all its attempts, or api.ErrNotFound.
func (s *Store) GetJob(ctx context.Context, jobID int64) (api.JobDetail, error) {
	row := s.db.QueryRowContext(ctx, jobSelect+"WHERE jobs.id = $1", jobID)
	job, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return api.JobDetail{}, fmt.Errorf("job %d: %w", jobID, api.ErrNotFound)
	}
	if err != nil {
		return api.JobDetail{}, fmt.Errorf("read job: %w", err)
	}

	attempts, err := s.queryAttempts(ctx, `WHERE attempts.job_id = $1 ORDER BY attempts.number`, jobID)
	if err != nil {
		return api.JobDetail{}, err
	}
	return api.JobDetail{Job: job, Attempts: attempts}, nil
}

// ListAttempts returns every attempt made on the jobs of a regression.
func (s *Store) ListAttempts(ctx context.Context, regressionID int64) ([]api.Attempt, error) {
	return s.queryAttempts(ctx, `
		JOIN jobs ON jobs.id = attempts.job_id
		WHERE jobs.regression_id = $1
		ORDER BY attempts.job_id, attempts.number`, regressionID)
}

// queryAttempts selects attempts. The caller supplies everything after the
// FROM clause; argument is its one parameter.
func (s *Store) queryAttempts(ctx context.Context, tail string, argument int64) ([]api.Attempt, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			attempts.job_id, attempts.number, attempts.run, attempts.worker_id, attempts.leased_at,
			attempts.ended_at, attempts.outcome, attempts.failure_signature,
			attempts.status, attempts.failure_kind, attempts.failure_message,
			attempts.exit_code, attempts.signal, attempts.cycles, attempts.wall_seconds,
			attempts.model_fingerprint, attempts.model_reused,
			attempts.build_seconds, attempts.build_wait_seconds, attempts.build_retries,
			attempts.fault_class, attempts.fault_kind, attempts.fault_fired, attempts.log_hash,
			attempts.cycle_budget, attempts.output_hash,
			attempts.cache_outcome, attempts.cache_key, attempts.cache_inputs, attempts.cache_stored,
			attempts.audit_outcome, attempts.audit_detail
		FROM attempts `+tail, argument)
	if err != nil {
		return nil, fmt.Errorf("list attempts: %w", err)
	}
	defer rows.Close()

	attempts := []api.Attempt{}
	for rows.Next() {
		var attempt api.Attempt
		var result api.JobResult
		var endedAt sql.NullTime
		var cycles, cycleBudget int64
		var cacheInputs []byte
		err := rows.Scan(
			&attempt.JobID, &attempt.Number, &attempt.Run, &attempt.WorkerID, &attempt.LeasedAt,
			&endedAt, &attempt.Outcome, &attempt.FailureSignature,
			&result.Status, &result.FailureKind, &result.FailureMessage,
			&result.ExitCode, &result.Signal, &cycles, &result.WallSeconds,
			&result.ModelFingerprint, &result.ModelReused,
			&result.BuildSeconds, &result.BuildWaitSeconds, &result.BuildRetries,
			&result.Fault.Class, &result.Fault.Kind, &result.Fault.Fired, &attempt.LogHash,
			&cycleBudget, &result.OutputHash,
			&attempt.CacheOutcome, &attempt.CacheKey, &cacheInputs, &attempt.CacheStored,
			&attempt.AuditOutcome, &attempt.AuditDetail)
		if err != nil {
			return nil, fmt.Errorf("read attempt: %w", err)
		}
		if endedAt.Valid {
			attempt.EndedAt = &endedAt.Time
		}
		if cacheInputs != nil {
			attempt.CacheInputs = &cachekey.Inputs{}
			if err := json.Unmarshal(cacheInputs, attempt.CacheInputs); err != nil {
				return nil, fmt.Errorf("decode cache key inputs: %w", err)
			}
		}
		// Only a completed attempt has a result; the columns of the others
		// hold defaults.
		if attempt.Outcome == api.AttemptCompleted {
			result.Cycles = uint64(cycles)
			result.CycleBudget = uint64(cycleBudget)
			attempt.Result = &result
		}
		attempts = append(attempts, attempt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list attempts: %w", err)
	}
	return attempts, nil
}

// CompletedLogHash returns the hash of a job's log, or api.ErrNotFound if
// the job does not exist or has no result yet.
//
// A job that was run again has one log per run. With run 0 the log returned
// is that of the run the job's verdict describes: the first failing run of a
// failed or flaky job, the erroring run of a job that ended in an error, and
// otherwise the first run. With another number it is the log of that run.
func (s *Store) CompletedLogHash(ctx context.Context, jobID int64, run int) (string, error) {
	var logHash string
	var err error
	if run == 0 {
		// The run the verdict describes is the first one whose failure
		// signature is the job's. For a job that passed both are empty, so
		// the first run matches.
		err = s.db.QueryRowContext(ctx, `
			SELECT attempts.log_hash FROM attempts
			JOIN jobs ON jobs.id = attempts.job_id
			WHERE attempts.job_id = $1 AND attempts.outcome = 'completed'
			ORDER BY (attempts.failure_signature = jobs.failure_signature) DESC, attempts.run
			LIMIT 1`, jobID,
		).Scan(&logHash)
	} else {
		err = s.db.QueryRowContext(ctx, `
			SELECT log_hash FROM attempts
			WHERE job_id = $1 AND outcome = 'completed' AND run = $2`, jobID, run,
		).Scan(&logHash)
	}
	if errors.Is(err, sql.ErrNoRows) || (err == nil && logHash == "") {
		return "", fmt.Errorf("log of job %d: %w", jobID, api.ErrNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("read log hash: %w", err)
	}
	return logHash, nil
}
