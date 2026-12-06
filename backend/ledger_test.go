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
