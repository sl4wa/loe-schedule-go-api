package main

import (
	"context"
	"log/slog"
)

// Only the migrate command changes the schema.
func runMigrate(ctx context.Context, log *slog.Logger) error {
	st, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	applied, err := st.Migrate(ctx)
	if err != nil {
		return err
	}
	if len(applied) == 0 {
		log.Info("schema is up to date")
		return nil
	}
	log.Info("applied migrations", "versions", applied)
	return nil
}
