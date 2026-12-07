// Package storetest gives tests a Store on a real Postgres database.
//
// The queue and lease rules are SQL, so they are tested against Postgres and
// not against a stand-in. Tests that use this package are skipped when the
// environment variable TIDEPOOL_TEST_DATABASE_URL is not set.
package storetest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"testing"
	"time"

	// Registers the "pgx" driver with database/sql.
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/abishekprabakar/tidepool/internal/store"
)

// EnvDatabaseURL names the environment variable that points the tests at a
// Postgres database, for example
// postgres://tidepool:tidepool@localhost:55432/tidepool_test.
const EnvDatabaseURL = "TIDEPOOL_TEST_DATABASE_URL"

// Open returns a migrated Store on a new, empty schema, so tests do not see
// each other's rows and can run in parallel. The schema is dropped when the
// test ends.
func Open(t *testing.T) *store.Store {
	t.Helper()
	testStore, _ := OpenWithDB(t)
	return testStore
}

// OpenWithDB is Open plus a plain database handle on the same schema, for
// tests that need to look at or change rows directly.
func OpenWithDB(t *testing.T) (*store.Store, *sql.DB) {
	t.Helper()
	baseURL := os.Getenv(EnvDatabaseURL)
	if baseURL == "" {
		t.Skipf("%s is not set; skipping a test that needs Postgres", EnvDatabaseURL)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var random [6]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatalf("generate schema name: %v", err)
	}
	schema := "test_" + hex.EncodeToString(random[:])

	admin, err := sql.Open("pgx", baseURL)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatalf("create schema in the test database (%s): %v", EnvDatabaseURL, err)
	}
	t.Cleanup(func() {
		// Runs last, after the handles below are closed.
		_, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})

	// Every connection opened with this URL works inside the new schema.
	parsed, err := url.Parse(baseURL)
	if err != nil {
		t.Fatalf("parse %s: %v", EnvDatabaseURL, err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	schemaURL := parsed.String()

	testStore, err := store.Open(ctx, schemaURL)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { testStore.Close() })
	if err := testStore.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	db, err := sql.Open("pgx", schemaURL)
	if err != nil {
		t.Fatalf("open database handle: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return testStore, db
}
