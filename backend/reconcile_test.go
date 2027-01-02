package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jeffreylim24/equilio/backend/db"
)

// failingDB is a real database connection on which one sqlc query always fails. Use it for
// queries that a fault in the schema can't fail one at a time.
type failingDB struct {
	db.DBTX
	query string // the query's name in queries/, e.g. "GetLedgerTotal"
}

// contextFor returns an already canceled context for the failing query, and ctx for the rest.
func (f failingDB) contextFor(ctx context.Context, sql string) context.Context {
	// sqlc starts every query with its name: "-- name: GetLedgerTotal :one".
	if !strings.HasPrefix(sql, "-- name: "+f.query+" ") {
		return ctx
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	return canceled
}

func (f failingDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return f.DBTX.Exec(f.contextFor(ctx, sql), sql, args...)
}

func (f failingDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return f.DBTX.Query(f.contextFor(ctx, sql), sql, args...)
}

func (f failingDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return f.DBTX.QueryRow(f.contextFor(ctx, sql), sql, args...)
}

// TestReport_Clean gives each case a single finding, so every check must count on its own.
func TestReport_Clean(t *testing.T) {
	cases := []struct {
		name   string
		report Report
		want   bool
	}{
		{"nothing found", Report{}, true},
		{"unbalanced transfer", Report{UnbalancedTransfers: []db.ListUnbalancedTransfersRow{{TransferID: 1, Total: 50}}}, false},
		{"balance mismatch", Report{BalanceMismatches: []db.ListBalanceMismatchesRow{{AccountID: 1, Balance: 25}}}, false},
		{"transfer without entries", Report{TransfersWithoutEntries: []int64{1}}, false},
		{"positive total", Report{LedgerTotal: 1}, false},
		{"negative total", Report{LedgerTotal: -1}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.report.Clean(); got != tc.want {
				t.Errorf("Clean() = %t, want %t", got, tc.want)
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
				"INSERT INTO transfers (from_account_id, to_account_id, amount, type) VALUES ($1, $2, 99, 'transfer') RETURNING id",
				l.alice, l.bob).Scan(&ghost)
			if err != nil {
				t.Fatalf("insert ghost transfer: %v", err)
			}
			return Report{TransfersWithoutEntries: []int64{ghost}}
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetDB(t)

			alice := createAccount(t, "Alice")
			bob := createAccount(t, "Bob")
			seed(t, alice.ID, 1000)
			rec := postTransfer("Alice", alice.ID, bob.ID, 300)
			checkStatus(t, rec, http.StatusCreated)
			transfer := decode[db.Transfer](t, rec)

			want := tc.plant(t, ledger{alice: alice.ID, bob: bob.ID, transfer: transfer.ID})

			got, err := reconcile(t.Context(), db.New(testPool))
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
		})
	}
}

// TestReconcile_QueryFails checks that a check which couldn't run is an error. Otherwise it
// would look like a check that found nothing.
func TestReconcile_QueryFails(t *testing.T) {
	resetDB(t)

	for _, query := range []string{
		"ListUnbalancedTransfers",
		"ListBalanceMismatches",
		"ListTransfersWithoutEntries",
		"GetLedgerTotal",
	} {
		t.Run(query, func(t *testing.T) {
			_, err := reconcile(t.Context(), db.New(failingDB{DBTX: testPool, query: query}))
			if !errors.Is(err, context.Canceled) {
				t.Errorf("error = %v, want the failed query's error", err)
			}
		})
	}
}

// TestLogReconciliation checks that the log tells three results apart: a clean ledger, a wrong one,
// and a check that couldn't run.
func TestLogReconciliation(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	seed(t, alice.ID, 100)
	check := func(t *testing.T, q *db.Queries, want string) {
		t.Helper()
		logged := captureLog(t)
		logReconciliation(t.Context(), q)
		// Without the date and time in front.
		if got := strings.TrimSpace(logged.String()); !strings.HasSuffix(got, " "+want) {
			t.Errorf("log = %q, want %q", got, want)
		}
	}

	t.Run("clean", func(t *testing.T) {
		check(t, db.New(testPool), "ledger clean")
	})
	t.Run("check fails", func(t *testing.T) {
		check(t, db.New(failingDB{DBTX: testPool, query: "GetLedgerTotal"}),
			"ledger not checked: get ledger total: context canceled")
	})
	t.Run("damaged", func(t *testing.T) {
		exec(t, "UPDATE accounts SET balance = 125 WHERE id = $1", alice.ID)
		check(t, db.New(testPool), fmt.Sprintf(`LEDGER PROBLEM: {"unbalanced_transfers":[],`+
			`"balance_mismatches":[{"account_id":%d,"balance":125,"entries_total":100}],`+
			`"transfers_without_entries":[],"ledger_total":0}`, alice.ID))
	})
}
