package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
)

// ListRegressions returns the most recently submitted regressions, newest
// first, at most limit of them.
func (s *Store) ListRegressions(ctx context.Context, limit int, now time.Time) ([]api.RegressionStatus, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM regressions ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list regressions: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read regression id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("list regressions: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list regressions: %w", err)
	}

	// One status per regression. The list is short (a page of the
	// dashboard), so a few small queries per regression are fine.
	statuses := make([]api.RegressionStatus, 0, len(ids))
	for _, id := range ids {
		status, err := s.RegressionStatus(ctx, id, now)
		if err != nil {
			return nil, err
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}

// JobFilter selects jobs of a regression for a page of the dashboard. Empty
// fields do not filter.
type JobFilter struct {
	// Status is a verdict: pass, fail, flaky or error.
	Status string
	// State is queued or leased, for jobs without a verdict.
	State string
	// Signature is a failure signature.
	Signature string
	// Test is a test name.
	Test string
}

// ListJobsPage returns one page of a regression's jobs that match the
// filter, in queue order, and the number of jobs that match in all.
func (s *Store) ListJobsPage(ctx context.Context, regressionID int64, filter JobFilter, limit int, offset int) ([]api.Job, int, error) {
	// The conditions are fixed text; only the values are parameters.
	conditions := "WHERE jobs.regression_id = $1"
	arguments := []any{regressionID}
	addCondition := func(column string, value string) {
		if value == "" {
			return
		}
		arguments = append(arguments, value)
		conditions += fmt.Sprintf(" AND %s = $%d", column, len(arguments))
	}
	addCondition("jobs.status", filter.Status)
	addCondition("jobs.state", filter.State)
	addCondition("jobs.failure_signature", filter.Signature)
	addCondition("jobs.test", filter.Test)

	var total int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs "+conditions, arguments...).Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("count jobs: %w", err)
	}

	arguments = append(arguments, limit, offset)
	page := fmt.Sprintf(" ORDER BY jobs.id LIMIT $%d OFFSET $%d", len(arguments)-1, len(arguments))
	rows, err := s.db.QueryContext(ctx, jobSelect+conditions+page, arguments...)
	if err != nil {
		return nil, 0, fmt.Errorf("list jobs: %w", err)
	}
	jobs, err := collectJobs(rows)
	if err != nil {
		return nil, 0, err
	}
	return jobs, total, nil
}

// RegressionMetrics returns where the time of a regression went, or
// api.ErrNotFound. Jobs whose first run has no result yet are not counted.
func (s *Store) RegressionMetrics(ctx context.Context, regressionID int64) (api.RegressionMetrics, error) {
	metrics := api.RegressionMetrics{RegressionID: regressionID}
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM regressions WHERE id = $1)`, regressionID).Scan(&exists)
	if err != nil {
		return api.RegressionMetrics{}, fmt.Errorf("read regression: %w", err)
	}
	if !exists {
		return api.RegressionMetrics{}, fmt.Errorf("regression %d: %w", regressionID, api.ErrNotFound)
	}

	// One row per job, then the median, the 95th percentile, the maximum and
	// the sum of each timing. An aggregate skips NULLs, so a job without a
	// cache lookup, or one that is not finished, simply does not count
	// towards that timing. A job answered from the cache has no simulation
	// time; it is left out of the simulation numbers so that they describe
	// the jobs that ran.
	err = s.db.QueryRowContext(ctx, `
		WITH per_job AS (
			SELECT
				EXTRACT(EPOCH FROM (first_run.leased_at - jobs.queued_at))::double precision AS queue_wait,
				EXTRACT(EPOCH FROM (first_run.cache_checked_at - first_run.leased_at))::double precision AS cache_lookup,
				CASE WHEN jobs.from_cache THEN NULL ELSE totals.simulation_seconds END AS simulation,
				EXTRACT(EPOCH FROM (jobs.finished_at - jobs.queued_at))::double precision AS turnaround
			FROM jobs
			JOIN attempts AS first_run
			  ON first_run.job_id = jobs.id AND first_run.outcome = 'completed' AND first_run.run = 1
			LEFT JOIN LATERAL (
				SELECT SUM(wall_seconds) AS simulation_seconds
				FROM attempts
				WHERE attempts.job_id = jobs.id AND attempts.outcome = 'completed'
			) AS totals ON TRUE
			WHERE jobs.regression_id = $1
		)
		SELECT
			COUNT(*),
			COALESCE(percentile_cont(0.5)  WITHIN GROUP (ORDER BY queue_wait), 0),
			COALESCE(percentile_cont(0.95) WITHIN GROUP (ORDER BY queue_wait), 0),
			COALESCE(MAX(queue_wait), 0), COALESCE(SUM(queue_wait), 0),
			COALESCE(percentile_cont(0.5)  WITHIN GROUP (ORDER BY cache_lookup), 0),
			COALESCE(percentile_cont(0.95) WITHIN GROUP (ORDER BY cache_lookup), 0),
			COALESCE(MAX(cache_lookup), 0), COALESCE(SUM(cache_lookup), 0),
			COALESCE(percentile_cont(0.5)  WITHIN GROUP (ORDER BY simulation), 0),
			COALESCE(percentile_cont(0.95) WITHIN GROUP (ORDER BY simulation), 0),
			COALESCE(MAX(simulation), 0), COALESCE(SUM(simulation), 0),
			COALESCE(percentile_cont(0.5)  WITHIN GROUP (ORDER BY turnaround), 0),
			COALESCE(percentile_cont(0.95) WITHIN GROUP (ORDER BY turnaround), 0),
			COALESCE(MAX(turnaround), 0), COALESCE(SUM(turnaround), 0)
		FROM per_job`,
		regressionID,
	).Scan(&metrics.Jobs,
		&metrics.QueueWait.Median, &metrics.QueueWait.P95, &metrics.QueueWait.Max, &metrics.QueueWait.Total,
		&metrics.CacheLookup.Median, &metrics.CacheLookup.P95, &metrics.CacheLookup.Max, &metrics.CacheLookup.Total,
		&metrics.Simulation.Median, &metrics.Simulation.P95, &metrics.Simulation.Max, &metrics.Simulation.Total,
		&metrics.Turnaround.Median, &metrics.Turnaround.P95, &metrics.Turnaround.Max, &metrics.Turnaround.Total)
	if err != nil {
		return api.RegressionMetrics{}, fmt.Errorf("compute job timings: %w", err)
	}

	err = s.db.QueryRowContext(ctx, `
		SELECT
			COUNT(DISTINCT attempts.worker_id),
			COALESCE(SUM(attempts.build_seconds), 0),
			COALESCE(SUM(attempts.build_wait_seconds), 0)
		FROM attempts
		JOIN jobs ON jobs.id = attempts.job_id
		WHERE jobs.regression_id = $1 AND attempts.outcome = 'completed'`,
		regressionID,
	).Scan(&metrics.Workers, &metrics.BuildSecondsTotal, &metrics.BuildWaitSecondsTotal)
	if err != nil {
		return api.RegressionMetrics{}, fmt.Errorf("compute build totals: %w", err)
	}
	return metrics, nil
}

// Counters are totals over everything the coordinator has ever recorded.
// They back the /metrics endpoint.
type Counters struct {
	JobsByState       map[string]int // queued, leased, done
	JobsByVerdict     map[string]int // pass, fail, flaky, error
	CacheOutcomes     map[string]int // hit, miss, audit, bypass; per job, by its first run
	AuditOutcomes     map[string]int // match, mismatch, inconclusive
	Regressions       int
	ExpiredLeases     int
	Reruns            int
	BuildRetries      int
	CacheEntries      map[string]int // valid, quarantined
	SimulationSeconds float64        // simulator run time, summed over every run
}

// Counters reads the totals. Each is one grouped count over an indexed or
// small table.
func (s *Store) Counters(ctx context.Context) (Counters, error) {
	counters := Counters{}
	var err error
	if counters.JobsByState, err = s.countBy(ctx, `SELECT state, COUNT(*) FROM jobs GROUP BY state`); err != nil {
		return Counters{}, err
	}
	if counters.JobsByVerdict, err = s.countBy(ctx, `SELECT status, COUNT(*) FROM jobs WHERE state = 'done' GROUP BY status`); err != nil {
		return Counters{}, err
	}
	if counters.CacheOutcomes, err = s.countBy(ctx, `
		SELECT cache_outcome, COUNT(*) FROM attempts
		WHERE outcome = 'completed' AND run = 1 AND cache_outcome <> ''
		GROUP BY cache_outcome`); err != nil {
		return Counters{}, err
	}
	if counters.AuditOutcomes, err = s.countBy(ctx, `
		SELECT audit_outcome, COUNT(*) FROM attempts WHERE audit_outcome <> '' GROUP BY audit_outcome`); err != nil {
		return Counters{}, err
	}
	if counters.CacheEntries, err = s.countBy(ctx, `SELECT state, COUNT(*) FROM cache_entries GROUP BY state`); err != nil {
		return Counters{}, err
	}

	err = s.db.QueryRowContext(ctx, `
		SELECT
			(SELECT COUNT(*) FROM regressions),
			COUNT(*) FILTER (WHERE outcome = 'expired'),
			COUNT(*) FILTER (WHERE outcome = 'completed' AND run > 1),
			COALESCE(SUM(build_retries), 0),
			COALESCE(SUM(wall_seconds), 0)
		FROM attempts`,
	).Scan(&counters.Regressions, &counters.ExpiredLeases, &counters.Reruns, &counters.BuildRetries, &counters.SimulationSeconds)
	if err != nil {
		return Counters{}, fmt.Errorf("count attempts: %w", err)
	}
	return counters, nil
}

// countBy runs a query that returns (label, count) rows and collects them
// into a map.
func (s *Store) countBy(ctx context.Context, query string) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("count: %w", err)
	}
	defer rows.Close()
	return collectCounts(rows)
}

func collectCounts(rows *sql.Rows) (map[string]int, error) {
	counts := make(map[string]int)
	for rows.Next() {
		var label string
		var count int
		if err := rows.Scan(&label, &count); err != nil {
			return nil, fmt.Errorf("read count: %w", err)
		}
		counts[label] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("count: %w", err)
	}
	return counts, nil
}
