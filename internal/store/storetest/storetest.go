// Package storetest isolates each test package in its own PostgreSQL schema.
// Tests sharing a schema must run sequentially.
package storetest

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sl4wa/loe-schedule-go-api/internal/store"
)

var shared *store.Store

// Main prepares a fresh schema when TEST_DATABASE_URL is set.
func Main(m *testing.M, schema string) int {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		return m.Run()
	}
	st, err := open(context.Background(), url, schema)
	if err != nil {
		fmt.Fprintln(os.Stderr, "storetest:", err)
		return 1
	}
	defer st.Close()
	shared = st
	return m.Run()
}

// open returns a store on a fresh schema with the migrations applied.
func open(ctx context.Context, url, schema string) (*store.Store, error) {
	st, err := openEmpty(ctx, url, schema)
	if err != nil {
		return nil, err
	}
	if _, err := st.Migrate(ctx); err != nil {
		st.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return st, nil
}

// openEmpty returns a store on a fresh, empty schema.
func openEmpty(ctx context.Context, url, schema string) (*store.Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse TEST_DATABASE_URL: %w", err)
	}
	// Tests truncate every table: never let them near a working database.
	if db := cfg.ConnConfig.Database; !strings.HasSuffix(db, "_test") {
		return nil, fmt.Errorf("TEST_DATABASE_URL names database %q; refusing to run tests on a database whose name does not end in _test", db)
	}

	conn, err := pgx.ConnectConfig(ctx, cfg.ConnConfig.Copy())
	if err != nil {
		return nil, fmt.Errorf("connect to test database: %w", err)
	}
	defer conn.Close(ctx)
	ident := pgx.Identifier{schema}.Sanitize()
	if _, err := conn.Exec(ctx, "DROP SCHEMA IF EXISTS "+ident+" CASCADE; CREATE SCHEMA "+ident); err != nil {
		return nil, fmt.Errorf("create schema %s: %w", schema, err)
	}

	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	cfg.MaxConns = 20
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect to test database: %w", err)
	}
	return store.New(pool), nil
}

const truncate = `TRUNCATE subscriptions, photos, deliveries, schedule_days, schedule_etag, bot_offset
RESTART IDENTITY CASCADE`

// Store returns the package's test store with every table empty, or skips
// the test when TEST_DATABASE_URL is not set.
func Store(t testing.TB) *store.Store {
	t.Helper()
	if shared == nil {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	if _, err := shared.Pool().Exec(t.Context(), truncate); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	return shared
}

// Empty creates a separate schema for migration tests.
func Empty(t testing.TB, schema string) *store.Store {
	t.Helper()
	if shared == nil {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	st, err := openEmpty(t.Context(), os.Getenv("TEST_DATABASE_URL"), schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return st
}

// Exec runs a statement on the test database, failing the test on error.
func Exec(t testing.TB, st *store.Store, sql string, args ...any) {
	t.Helper()
	if _, err := st.Pool().Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// Int runs a query that returns one integer.
func Int(t testing.TB, st *store.Store, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := st.Pool().QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}
