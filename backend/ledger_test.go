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

// TestNameLengthRule inserts with direct SQL, because the API refuses a long name before the
// database sees it. The names are two-byte characters: the limit counts characters.
func TestNameLengthRule(t *testing.T) {
	resetDB(t)
	aliceID := createMerchant(t, "Alice", "alice-key")

	for _, tc := range []struct {
		table, sql string
		args       []any // after the name
	}{
		{"merchants", "INSERT INTO merchants (name, api_key_hash) VALUES ($1, sha256($2))", []any{[]byte("long-name-key")}},
		{"accounts", "INSERT INTO accounts (name, merchant_id) VALUES ($1, $2)", []any{aliceID}},
	} {
		t.Run(tc.table, func(t *testing.T) {
			insert := func(characters int) error {
				args := append([]any{strings.Repeat("é", characters)}, tc.args...)
				_, err := testPool.Exec(t.Context(), tc.sql, args...)
				return err
			}

			// The constraint's name, so a refusal for another reason can't pass.
			var pgErr *pgconn.PgError
			if err := insert(201); !errors.As(err, &pgErr) {
				t.Fatalf("201 characters: want a Postgres error, got %v", err)
			}
			if pgErr.ConstraintName != "name_not_too_long" {
				t.Errorf("constraint = %q, want %q", pgErr.ConstraintName, "name_not_too_long")
			}
			if err := insert(200); err != nil {
				t.Errorf("200 characters: %v", err)
			}
		})
	}
}

// TestEvents_OnePerTransferAndType saves a second event for the same transfer. The two would
// have different IDs, so the merchant couldn't tell that they are the same payment.
func TestEvents_OnePerTransferAndType(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	seed(t, alice.ID, 500) // saves the first event

	_, err := testPool.Exec(t.Context(),
		"INSERT INTO events (transfer_id, type, payload) SELECT transfer_id, type, payload FROM events")

	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("want a Postgres error, got %v", err)
	}
	if pgErr.ConstraintName != "one_event_per_type" {
		t.Errorf("constraint = %q, want %q", pgErr.ConstraintName, "one_event_per_type")
	}
}

// TestOperationRules inserts an unknown kind of movement with direct SQL, because the Go code only
// has the three known ones.
func TestOperationRules(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")

	for _, tc := range []struct {
		constraint, sql string
		args            []any // after the kind
	}{
		{"type_known", "INSERT INTO transfers (type, from_account_id, to_account_id, amount) VALUES ($1, $2, $3, 10)",
			[]any{alice.ID, bob.ID}},
		{"operation_known", "INSERT INTO idempotency_keys (operation, merchant_id, idempotency_key, request_body) VALUES ($1, $2, 'k', '{}')",
			[]any{alice.MerchantID}},
	} {
		t.Run(tc.constraint, func(t *testing.T) {
			_, err := testPool.Exec(t.Context(), tc.sql, append([]any{"refund"}, tc.args...)...)

			// The constraint's name, so a refusal for another reason can't pass.
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) {
				t.Fatalf("want a Postgres error, got %v", err)
			}
			if pgErr.ConstraintName != tc.constraint {
				t.Errorf("constraint = %q, want %q", pgErr.ConstraintName, tc.constraint)
			}
		})
	}
}
