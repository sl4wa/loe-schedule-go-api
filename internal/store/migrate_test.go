package store_test

import (
	"slices"
	"sync"
	"testing"

	"github.com/sl4wa/loe-schedule-go-api/internal/store/storetest"
)

func TestMigrate(t *testing.T) {
	st := storetest.Empty(t, "migrate_test")
	applied, err := st.Migrate(t.Context())
	if err != nil || !slices.Equal(applied, []int64{1}) {
		t.Fatalf("first migration = %v, %v", applied, err)
	}
	subscribe(t, st, 42)
	if got, err := st.Migrate(t.Context()); err != nil || len(got) != 0 {
		t.Fatalf("repeat migration = %v, %v", got, err)
	}
	mustUser(t, st, 42)
}

func TestMigrateExistingSchema(t *testing.T) {
	st := storetest.Empty(t, "migrate_test")
	storetest.Exec(t, st, `
        CREATE TABLE subscriptions (
            id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
            chat_id bigint UNIQUE NOT NULL,
            grp text,
            initialized boolean NOT NULL DEFAULT false,
            version integer NOT NULL DEFAULT 1,
            street_name text NOT NULL DEFAULT '',
            building text NOT NULL DEFAULT ''
        );
        INSERT INTO subscriptions (chat_id, street_name) VALUES (42, 'Old');
        CREATE TABLE schema_migrations (version text PRIMARY KEY);
        INSERT INTO schema_migrations VALUES ('0001'), ('0002')`)
	if _, err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	mustUser(t, st, 42)
	if storetest.Int(t, st, `SELECT count(*) FROM subscriptions WHERE street_name='Old'`) != 1 {
		t.Fatal("lost legacy data")
	}
}

func TestMigrationRollback(t *testing.T) {
	st := storetest.Empty(t, "migrate_test")
	storetest.Exec(t, st, `CREATE TABLE deliveries (id bigint)`)
	if _, err := st.Migrate(t.Context()); err == nil {
		t.Fatal("expected incompatible delivery schema to fail")
	}
	if storetest.Int(t, st, `SELECT (to_regclass('subscriptions') IS NOT NULL)::int`) != 0 {
		t.Fatal("partial migration")
	}
}

func TestMigrateConcurrently(t *testing.T) {
	st := storetest.Empty(t, "migrate_test")
	var wg sync.WaitGroup
	results := make([][]int64, 4)
	errs := make([]error, 4)
	for i := range 4 {
		wg.Go(func() { results[i], errs[i] = st.Migrate(t.Context()) })
	}
	wg.Wait()
	var total []int64
	for i := range 4 {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		total = append(total, results[i]...)
	}
	slices.Sort(total)
	if !slices.Equal(total, []int64{1}) {
		t.Errorf("applied in all = %v, want each migration once", total)
	}
}
