package main

import (
	"context"
	"errors"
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
