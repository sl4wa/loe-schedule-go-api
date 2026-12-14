package store

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Migration is one schema change: migrations/0002_idempotency_keys.sql is
// version "0002".
type Migration struct {
	Version string
	Name    string // the file name
	SQL     string
}

// Migrations returns the embedded migrations in version order.
func Migrations() ([]Migration, error) {
	names, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	ms := make([]Migration, 0, len(names))
	for _, name := range names {
		data, err := migrationFiles.ReadFile(name)
		if err != nil {
			return nil, err
		}
		base := path.Base(name)
		version, _, ok := strings.Cut(base, "_")
		if !ok {
			return nil, fmt.Errorf("migration %s: name must be <version>_<what>.sql", base)
		}
		ms = append(ms, Migration{Version: version, Name: base, SQL: string(data)})
	}
	return ms, nil
}

// Migrate brings the schema up to date with the embedded migrations and
// returns the versions it applied.
func (s *Store) Migrate(ctx context.Context) ([]string, error) {
	ms, err := Migrations()
	if err != nil {
		return nil, fmt.Errorf("read migrations: %w", err)
	}
	return s.Apply(ctx, ms)
}

const createMigrationsTable = `
CREATE TABLE IF NOT EXISTS schema_migrations (
    version    text PRIMARY KEY,
    applied_at timestamptz NOT NULL DEFAULT now()
)`

// baselineVersion is the schema the init script used to create before
// there were migrations: such a database has its tables but no
// schema_migrations rows.
const baselineVersion = "0001"

// Apply runs the migrations in ms not yet recorded in schema_migrations,
// in order, and returns their versions. It is all or nothing: the whole run
// is one transaction, so a failing migration leaves the schema as it was.
// A transaction-level advisory lock makes a second migrator wait for the
// first and then find nothing left to do.
func (s *Store) Apply(ctx context.Context, ms []Migration) (applied []string, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('loe-schedule migrations'))`); err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		if _, err := tx.Exec(ctx, createMigrationsTable); err != nil {
			return fmt.Errorf("create schema_migrations: %w", err)
		}
		rows, err := tx.Query(ctx, `SELECT version FROM schema_migrations`)
		if err != nil {
			return fmt.Errorf("read schema_migrations: %w", err)
		}
		done, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return fmt.Errorf("read schema_migrations: %w", err)
		}

		if len(done) == 0 {
			var old bool
			if err := tx.QueryRow(ctx, `SELECT to_regclass('subscriptions') IS NOT NULL`).Scan(&old); err != nil {
				return fmt.Errorf("check for a schema without migrations: %w", err)
			}
			if old {
				if err := record(ctx, tx, baselineVersion); err != nil {
					return err
				}
				done = append(done, baselineVersion)
			}
		}

		applied = nil
		for _, m := range ms {
			if slices.Contains(done, m.Version) {
				continue
			}
			// Without arguments Exec uses the simple protocol, which runs
			// every statement of the file.
			if _, err := tx.Exec(ctx, m.SQL); err != nil {
				return fmt.Errorf("migration %s: %w", m.Name, err)
			}
			if err := record(ctx, tx, m.Version); err != nil {
				return err
			}
			applied = append(applied, m.Version)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return applied, nil
}

func record(ctx context.Context, tx pgx.Tx, version string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, version); err != nil {
		return fmt.Errorf("record migration %s: %w", version, err)
	}
	return nil
}
