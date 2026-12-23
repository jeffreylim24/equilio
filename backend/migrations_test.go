package main

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestMigrations_CreateFundingAccount runs the migrations in an empty schema, because
// resetDB replaces the funding account they create in the shared one.
func TestMigrations_CreateFundingAccount(t *testing.T) {
	const schema = "fresh_migrations"
	exec(t, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	exec(t, "CREATE SCHEMA "+schema)
	t.Cleanup(func() {
		// Not t.Context(): it is already cancelled when cleanups run.
		if _, err := testPool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop schema: %v", err)
		}
	})

	config, err := pgxpool.ParseConfig(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	if err := migrate(t.Context(), pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	var n int64
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM accounts WHERE is_funding").Scan(&n); err != nil {
		t.Fatalf("count funding accounts: %v", err)
	}
	if n != 1 {
		t.Errorf("funding accounts = %d, want 1", n)
	}
}
