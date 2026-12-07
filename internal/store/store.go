// Package store keeps the coordinator's state in Postgres: regressions, jobs,
// leases and results.
//
// Every operation that changes a job is one transaction, and the lease
// operations take the current time as a parameter instead of reading the
// database clock. The coordinator's clock is then the only one that decides
// when a lease has expired, and tests can move time without sleeping.
package store

import (
	"context"
	"database/sql"
	"fmt"

	// Registers the "pgx" driver with database/sql.
	_ "github.com/jackc/pgx/v5/stdlib"
)

// maxOpenConnections bounds the connection pool. Each worker request uses one
// connection for a few milliseconds, so a small pool serves many workers.
const maxOpenConnections = 16

// Store is a connection pool with the coordinator's queries.
type Store struct {
	db *sql.DB
}

// Open connects to Postgres and checks that the connection works. The schema
// is not touched; call Migrate for that.
func Open(ctx context.Context, databaseURL string) (*Store, error) {
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(maxOpenConnections)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	return &Store{db: db}, nil
}

// Close releases the connection pool.
func (s *Store) Close() error {
	return s.db.Close()
}

// Ping checks that the database answers.
func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

// inTransaction runs work inside a transaction. It commits if work returns
// nil and rolls back otherwise.
func (s *Store) inTransaction(ctx context.Context, work func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	if err := work(tx); err != nil {
		// The rollback error is dropped: the transaction is abandoned
		// either way and the caller needs the original error.
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}
