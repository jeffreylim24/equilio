package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jeffreylim24/equilio/backend/db"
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

// TestReconcile_FindsPlantedDamage builds a clean ledger with two real transfers, plants one
// kind of damage per case with direct SQL, and checks that exactly the checks meant to catch
// it report it, with the right IDs and amounts.
func TestReconcile_FindsPlantedDamage(t *testing.T) {
	type ledger struct {
		alice, bob int64
		transfer   int64 // Alice -> Bob, 300
	}

	cases := []struct {
		name  string
		plant func(t *testing.T, l ledger) Report // plants damage, returns the expected report
	}{
		{"clean ledger", func(t *testing.T, l ledger) Report {
			return Report{}
		}},
		{"extra entry on a transfer", func(t *testing.T, l ledger) Report {
			// A third account: Alice and Bob already have an entry on this transfer, and the
			// unique (transfer_id, account_id) constraint refuses a second one.
			carol := createAccount(t, "Carol").ID
			exec(t, "INSERT INTO entries (transfer_id, account_id, amount) VALUES ($1, $2, 50)", l.transfer, carol)
			return Report{
				UnbalancedTransfers: []db.ListUnbalancedTransfersRow{{TransferID: l.transfer, Total: 50}},
				BalanceMismatches:   []db.ListBalanceMismatchesRow{{AccountID: carol, Balance: 0, EntriesTotal: 50}},
				LedgerTotal:         50,
			}
		}},
		{"balance edited directly", func(t *testing.T, l ledger) Report {
			exec(t, "UPDATE accounts SET balance = balance + 25 WHERE id = $1", l.alice)
			return Report{
				BalanceMismatches: []db.ListBalanceMismatchesRow{{AccountID: l.alice, Balance: 725, EntriesTotal: 700}},
			}
		}},
		{"transfer with no entries", func(t *testing.T, l ledger) Report {
			var ghost int64
			err := testPool.QueryRow(t.Context(),
				"INSERT INTO transfers (from_account_id, to_account_id, amount) VALUES ($1, $2, 99) RETURNING id",
				l.alice, l.bob).Scan(&ghost)
			if err != nil {
				t.Fatalf("insert ghost transfer: %v", err)
			}
			return Report{TransfersWithoutEntries: []int64{ghost}}
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &Server{queries: db.New(testPool), pool: testPool}
			fundingID := resetDB(t)

			alice := createAccount(t, "Alice")
			bob := createAccount(t, "Bob")
			if rec := postTransfer(t, srv, fundingID, alice.ID, 1000); rec.Code != http.StatusCreated {
				t.Fatalf("seed: status = %d, want %d (body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
			}
			rec := postTransfer(t, srv, alice.ID, bob.ID, 300)
			if rec.Code != http.StatusCreated {
				t.Fatalf("transfer: status = %d, want %d (body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
			}
			var transfer db.Transfer
			if err := json.NewDecoder(rec.Body).Decode(&transfer); err != nil {
				t.Fatalf("decode transfer: %v", err)
			}

			want := tc.plant(t, ledger{alice: alice.ID, bob: bob.ID, transfer: transfer.ID})

			got, err := reconcile(t.Context(), srv.queries)
			if err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			// slices.Equal treats nil and empty as equal, so "found nothing" compares cleanly.
			if !slices.Equal(got.UnbalancedTransfers, want.UnbalancedTransfers) {
				t.Errorf("unbalanced transfers = %+v, want %+v", got.UnbalancedTransfers, want.UnbalancedTransfers)
			}
			if !slices.Equal(got.BalanceMismatches, want.BalanceMismatches) {
				t.Errorf("balance mismatches = %+v, want %+v", got.BalanceMismatches, want.BalanceMismatches)
			}
			if !slices.Equal(got.TransfersWithoutEntries, want.TransfersWithoutEntries) {
				t.Errorf("transfers without entries = %v, want %v", got.TransfersWithoutEntries, want.TransfersWithoutEntries)
			}
			if got.LedgerTotal != want.LedgerTotal {
				t.Errorf("ledger total = %d, want %d", got.LedgerTotal, want.LedgerTotal)
			}
			if got.Clean() != want.Clean() {
				t.Errorf("Clean() = %v, want %v", got.Clean(), want.Clean())
			}
		})
	}
}

// exec runs a statement on the test DB and fails the test if it errors.
func exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := testPool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}
