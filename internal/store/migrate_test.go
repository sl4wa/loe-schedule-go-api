package store_test

import (
	"slices"
	"sync"
	"testing"

	"github.com/sl4wa/loe-schedule-go-api/internal/store"
	"github.com/sl4wa/loe-schedule-go-api/internal/store/storetest"
)

func migrations(t *testing.T) []store.Migration {
	t.Helper()
	ms, err := store.Migrations()
	if err != nil {
		t.Fatal(err)
	}
	return ms
}

func versions(t *testing.T, st *store.Store) []string {
	t.Helper()
	rows, err := st.Pool().Query(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var vs []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		vs = append(vs, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return vs
}

func tableExists(t *testing.T, st *store.Store, name string) bool {
	t.Helper()
	var ok bool
	if err := st.Pool().QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, name).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestMigrationFiles(t *testing.T) {
	ms := migrations(t)
	var got []string
	for _, m := range ms {
		got = append(got, m.Version)
		if m.SQL == "" {
			t.Errorf("%s is empty", m.Name)
		}
	}
	if !slices.Equal(got, []string{"0001", "0002"}) {
		t.Errorf("versions = %v, want 0001, 0002", got)
	}
}

func TestMigrate(t *testing.T) {
	ms := migrations(t)
	tests := []struct {
		name    string
		prepare func(t *testing.T, st *store.Store) // the schema before Migrate
		applied []string
	}{
		{name: "empty schema", applied: []string{"0001", "0002"}},
		{
			name: "up to date",
			prepare: func(t *testing.T, st *store.Store) {
				if _, err := st.Migrate(ctx); err != nil {
					t.Fatal(err)
				}
			},
			applied: nil,
		},
		{
			// A database the init script made from the old schema.sql: its
			// tables are there, but nothing is recorded.
			name: "baseline of an old schema",
			prepare: func(t *testing.T, st *store.Store) {
				storetest.Exec(t, st, ms[0].SQL)
			},
			applied: []string{"0002"},
		},
		{
			name: "one behind",
			prepare: func(t *testing.T, st *store.Store) {
				if _, err := st.Apply(ctx, ms[:1]); err != nil {
					t.Fatal(err)
				}
			},
			applied: []string{"0002"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := storetest.Empty(t, "migrate_test")
			if tt.prepare != nil {
				tt.prepare(t, st)
			}
			applied, err := st.Migrate(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(applied, tt.applied) {
				t.Errorf("applied = %v, want %v", applied, tt.applied)
			}
			if got := versions(t, st); !slices.Equal(got, []string{"0001", "0002"}) {
				t.Errorf("schema_migrations = %v, want 0001, 0002", got)
			}
			for _, table := range []string{"subscriptions", "deliveries", "idempotency_keys"} {
				if !tableExists(t, st, table) {
					t.Errorf("table %s is missing", table)
				}
			}
		})
	}
}

// A failing migration rolls back the whole run, the ones before it and the
// schema_migrations table included.
func TestMigrateFailureLeavesNothing(t *testing.T) {
	st := storetest.Empty(t, "migrate_test")
	broken := append(migrations(t)[:1], store.Migration{Version: "0099", Name: "0099_broken.sql", SQL: "SELECT * FROM missing"})
	if _, err := st.Apply(ctx, broken); err == nil {
		t.Fatal("Apply of a broken migration succeeded")
	}
	for _, table := range []string{"subscriptions", "schema_migrations"} {
		if tableExists(t, st, table) {
			t.Errorf("table %s was left behind", table)
		}
	}
}

// Two migrators at once: the advisory lock makes the second wait, and it
// then finds nothing to do.
func TestMigrateConcurrently(t *testing.T) {
	st := storetest.Empty(t, "migrate_test")
	var wg sync.WaitGroup
	results := make([][]string, 4)
	errs := make([]error, 4)
	for i := range 4 {
		wg.Go(func() { results[i], errs[i] = st.Migrate(ctx) })
	}
	wg.Wait()
	var total []string
	for i := range 4 {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		total = append(total, results[i]...)
	}
	slices.Sort(total)
	if !slices.Equal(total, []string{"0001", "0002"}) {
		t.Errorf("applied in all = %v, want each migration once", total)
	}
}
