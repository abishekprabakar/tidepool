package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/abishekprabakar/tidepool/internal/api"
)

// FailureGroups returns the failures of a regression grouped by signature,
// the group with the most jobs first. Each group carries one example job,
// the one with the lowest id, whose log shows the failure.
func (s *Store) FailureGroups(ctx context.Context, regressionID int64) ([]api.FailureGroup, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT jobs.failure_signature,
		       failure_signatures.failure_kind,
		       failure_signatures.normalized_message,
		       COUNT(*),
		       COUNT(*) FILTER (WHERE jobs.status = 'fail'),
		       COUNT(*) FILTER (WHERE jobs.status = 'flaky'),
		       COUNT(*) FILTER (WHERE jobs.status = 'error'),
		       STRING_AGG(DISTINCT jobs.test, ',' ORDER BY jobs.test),
		       MIN(jobs.id)
		FROM jobs
		JOIN failure_signatures ON failure_signatures.signature = jobs.failure_signature
		WHERE jobs.regression_id = $1 AND jobs.state = 'done' AND jobs.failure_signature <> ''
		GROUP BY jobs.failure_signature, failure_signatures.failure_kind, failure_signatures.normalized_message
		ORDER BY COUNT(*) DESC, jobs.failure_signature`,
		regressionID)
	if err != nil {
		return nil, fmt.Errorf("group failures: %w", err)
	}
	defer rows.Close()

	groups := []api.FailureGroup{}
	for rows.Next() {
		var group api.FailureGroup
		var tests string
		err := rows.Scan(&group.Signature, &group.FailureKind, &group.NormalizedMessage,
			&group.Jobs, &group.Failed, &group.Flaky, &group.Errors, &tests, &group.ExampleJobID)
		if err != nil {
			return nil, fmt.Errorf("read failure group: %w", err)
		}
		group.Tests = strings.Split(tests, ",")
		groups = append(groups, group)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("group failures: %w", err)
	}

	// Fill in the example of each group. There are as many groups as there
	// are distinct failure causes, which is a small number.
	for index := range groups {
		group := &groups[index]
		var seed int64
		err := s.db.QueryRowContext(ctx, `
			SELECT test, seed, failure_message FROM jobs WHERE id = $1`, group.ExampleJobID,
		).Scan(&group.ExampleTest, &seed, &group.ExampleMessage)
		if err != nil {
			return nil, fmt.Errorf("read example job %d: %w", group.ExampleJobID, err)
		}
		group.ExampleSeed = uint64(seed)
	}
	return groups, nil
}

// TestStats returns, for every test, how its jobs ended and its flakiness
// rate. With regressionID 0 it covers every regression, otherwise only that
// one.
//
// The flakiness rate of a test is flaky runs divided by total runs. A run
// here is a job that was actually run and produced a verdict about the
// design: pass, fail or flaky. Jobs answered from the cache are left out,
// because nothing ran; counting them would make a flaky test look steadier
// the more often its lucky pass was reused. Errors are left out too, because
// an infrastructure problem says nothing about the test.
func (s *Store) TestStats(ctx context.Context, regressionID int64) ([]api.TestStats, error) {
	query := `
		SELECT test,
		       COUNT(*) FILTER (WHERE status IN ('pass', 'fail', 'flaky') AND NOT from_cache),
		       COUNT(*) FILTER (WHERE status = 'pass' AND NOT from_cache),
		       COUNT(*) FILTER (WHERE status = 'fail'),
		       COUNT(*) FILTER (WHERE status = 'flaky'),
		       COUNT(*) FILTER (WHERE status = 'error'),
		       COUNT(*) FILTER (WHERE from_cache)
		FROM jobs
		WHERE state = 'done'`
	var rows *sql.Rows
	var err error
	if regressionID == 0 {
		rows, err = s.db.QueryContext(ctx, query+` GROUP BY test ORDER BY test`)
	} else {
		rows, err = s.db.QueryContext(ctx, query+` AND regression_id = $1 GROUP BY test ORDER BY test`, regressionID)
	}
	if err != nil {
		return nil, fmt.Errorf("count jobs per test: %w", err)
	}
	defer rows.Close()

	stats := []api.TestStats{}
	for rows.Next() {
		var test api.TestStats
		err := rows.Scan(&test.Test, &test.Runs, &test.Passed, &test.Failed, &test.Flaky, &test.Errors, &test.CacheHits)
		if err != nil {
			return nil, fmt.Errorf("read test statistics: %w", err)
		}
		if test.Runs > 0 {
			test.FlakyRate = float64(test.Flaky) / float64(test.Runs)
		}
		stats = append(stats, test)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("count jobs per test: %w", err)
	}
	return stats, nil
}
