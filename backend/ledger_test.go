package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestLedgerAppendOnly(t *testing.T) {
	cases := []struct {
		table string
		sql   string
	}{
		{"transfers", "UPDATE transfers SET amount = 1 WHERE id = 1"},
		{"transfers", "DELETE FROM transfers WHERE id = 1"},
		{"entries", "UPDATE entries SET amount = 1"},
		{"entries", "DELETE FROM entries"},
	}

	for _, tc := range cases {
		t.Run(tc.sql, func(t *testing.T) {
			resetDB(t)

			_, err := testPool.Exec(t.Context(), tc.sql)

			// The triggers fire per statement, so empty tables are enough. Checking the
			// code and table name means a typo or a missing table can't pass as a rejection.
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) {
				t.Fatalf("want a Postgres error, got %v", err)
			}
			if pgErr.Code != "P0001" {
				t.Errorf("SQLSTATE = %q, want %q (message: %q)", pgErr.Code, "P0001", pgErr.Message)
			}
			if !strings.Contains(pgErr.Message, tc.table) {
				t.Errorf("message = %q, want it to name %q", pgErr.Message, tc.table)
			}
		})
	}
}

// TestAccountOwnerRule inserts with direct SQL, because the API can't even attempt these rows.
func TestAccountOwnerRule(t *testing.T) {
	resetDB(t)
	aliceID := createMerchant(t, "Alice", "alice-key")

	cases := []struct {
		name       string
		isFunding  bool
		merchantID *int64 // nil means no owner
	}{
		{"normal account without an owner", false, nil},
		{"funding account with an owner", true, &aliceID},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := testPool.Exec(t.Context(),
				"INSERT INTO accounts (name, is_funding, merchant_id) VALUES ('X', $1, $2)", tc.isFunding, tc.merchantID)

			// The constraint's name, so a refusal for another reason can't pass.
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) {
				t.Fatalf("want a Postgres error, got %v", err)
			}
			if pgErr.ConstraintName != "owner_unless_funding" {
				t.Errorf("constraint = %q, want %q", pgErr.ConstraintName, "owner_unless_funding")
			}
		})
	}
}
