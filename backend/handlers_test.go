package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jeffreylim24/equilio/backend/db"
)

// TestSendJSON reads the header as the client received it: one set after WriteHeader would
// show up in rec.Header() but never be sent.
func TestSendJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	sendJSON(rec, http.StatusCreated, map[string]int{"id": 1})

	if rec.Code != http.StatusCreated {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusCreated)
	}
	if got := rec.Result().Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want %q", got, "application/json")
	}
	if got, want := strings.TrimSpace(rec.Body.String()), `{"id":1}`; got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// TestDatabaseFailure_Is500 breaks the query each endpoint depends on, after the API key check.
// The merchant did nothing wrong, so the answer must be a 500 and not a 4xx, and it must not
// show the database's error.
func TestDatabaseFailure_Is500(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	addEndpoint(t, alice, "alice-shop")
	seed(t, alice.ID, 100)
	relayOne(t, true) // delivery 1
	checkStatus(t, postTransferWithKey("Alice", "used-key", alice.ID, bob.ID, 10), http.StatusCreated)

	const (
		hideAccounts = "ALTER TABLE accounts RENAME TO accounts_hidden"
		showAccounts = "ALTER TABLE accounts_hidden RENAME TO accounts"
		hideResponse = "ALTER TABLE idempotency_keys RENAME COLUMN response_status TO status_hidden"
		showResponse = "ALTER TABLE idempotency_keys RENAME COLUMN status_hidden TO response_status"

		hideEntries   = "ALTER TABLE entries RENAME TO entries_hidden"
		showEntries   = "ALTER TABLE entries_hidden RENAME TO entries"
		hideTransfers = "ALTER TABLE transfers RENAME TO transfers_hidden"
		showTransfers = "ALTER TABLE transfers_hidden RENAME TO transfers"

		hideDeliveries = "ALTER TABLE deliveries RENAME TO deliveries_hidden"
		showDeliveries = "ALTER TABLE deliveries_hidden RENAME TO deliveries"
		hideAttempts   = "ALTER TABLE delivery_attempts RENAME TO attempts_hidden"
		showAttempts   = "ALTER TABLE attempts_hidden RENAME TO delivery_attempts"
	)

	for _, tc := range []struct {
		name                string
		breakSQL, repairSQL string
		send                func() *httptest.ResponseRecorder
	}{
		{"create account", hideAccounts, showAccounts, func() *httptest.ResponseRecorder {
			return send(request{method: http.MethodPost, path: "/accounts", apiKey: "Alice-key", body: `{"name": "Savings"}`})
		}},
		{"read account", hideAccounts, showAccounts, func() *httptest.ResponseRecorder {
			return send(request{method: http.MethodGet, path: fmt.Sprintf("/accounts/%d", alice.ID), apiKey: "Alice-key"})
		}},
		{"list accounts", hideAccounts, showAccounts, func() *httptest.ResponseRecorder {
			return send(request{method: http.MethodGet, path: "/accounts", apiKey: "Alice-key"})
		}},
		{"list entries", hideEntries, showEntries, func() *httptest.ResponseRecorder {
			return getEntries("Alice", alice.ID, "")
		}},
		{"read transfer", hideTransfers, showTransfers, func() *httptest.ResponseRecorder {
			return getTransfer("Alice", "2")
		}},
		{"read transfer's accounts", hideAccounts, showAccounts, func() *httptest.ResponseRecorder {
			return getTransfer("Alice", "2")
		}},
		{"read transfer's entries", hideEntries, showEntries, func() *httptest.ResponseRecorder {
			return getTransfer("Alice", "2")
		}},
		{"list deliveries", hideDeliveries, showDeliveries, func() *httptest.ResponseRecorder {
			return getDeliveries("Alice", "")
		}},
		{"read delivery", hideDeliveries, showDeliveries, func() *httptest.ResponseRecorder {
			return getDelivery("Alice", "1")
		}},
		{"read delivery's attempts", hideAttempts, showAttempts, func() *httptest.ResponseRecorder {
			return getDelivery("Alice", "1")
		}},
		{"lock accounts", hideAccounts, showAccounts, func() *httptest.ResponseRecorder {
			return postTransfer("Alice", alice.ID, bob.ID, 10)
		}},
		// Claiming the key still works; only reading the saved response fails.
		{"replay response", hideResponse, showResponse, func() *httptest.ResponseRecorder {
			return postTransferWithKey("Alice", "used-key", alice.ID, bob.ID, 10)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			injectFault(t, tc.breakSQL, tc.repairSQL)

			rec := tc.send()

			checkStatus(t, rec, http.StatusInternalServerError)
			// The exact body, because anything more could be the database's error.
			if got, want := strings.TrimSpace(rec.Body.String()), `{"error":"internal error"}`; got != want {
				t.Errorf("body = %s, want %s", got, want)
			}
		})
	}
}

// TestParsePage checks both sides of each bound, and the values used when none are given.
func TestParsePage(t *testing.T) {
	const newest = 9223372036854775807 // the largest ID there can be

	for _, tc := range []struct {
		query     string
		want      page
		wantError string
	}{
		{query: "", want: page{limit: 50, before: newest}},
		{query: "limit=1", want: page{limit: 1, before: newest}},
		{query: "limit=100", want: page{limit: 100, before: newest}},
		{query: "limit=", wantError: "limit must be from 1 to 100"},
		{query: "limit=0", wantError: "limit must be from 1 to 100"},
		{query: "limit=101", wantError: "limit must be from 1 to 100"},
		// Would read as 1 if it were cut to 32 bits before the check.
		{query: "limit=4294967297", wantError: "limit must be from 1 to 100"},
		{query: "limit=abc", wantError: "limit must be from 1 to 100"},
		{query: "before=1", want: page{limit: 50, before: 1}},
		{query: "limit=2&before=7", want: page{limit: 2, before: 7}},
		{query: "before=", wantError: "before must be a positive integer"},
		{query: "before=0", wantError: "before must be a positive integer"},
		{query: "before=-1", wantError: "before must be a positive integer"},
		{query: "before=abc", wantError: "before must be a positive integer"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			got, err := parsePage(httptest.NewRequest(http.MethodGet, "/?"+tc.query, nil))

			if tc.wantError == "" {
				if err != nil || got != tc.want {
					t.Errorf("parsePage = %+v, %v, want %+v", got, err, tc.want)
				}
				return
			}
			var client *clientError
			if !errors.As(err, &client) || client.status != http.StatusBadRequest || client.msg != tc.wantError {
				t.Errorf("error = %v, want a 400 saying %q", err, tc.wantError)
			}
		})
	}
}

// TestDecodeBody_Limits sends bodies through the real routes, where the size limit is set. 65,536
// bytes is 64 KB.
func TestDecodeBody_Limits(t *testing.T) {
	resetDB(t)
	createMerchant(t, "Alice", "Alice-key")
	spaces := func(n int) string { return strings.Repeat(" ", n) }
	const body = `{"name":"a"}` // 12 bytes

	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"largest, spaces inside", `{` + spaces(65_536-12) + `"name":"a"}`, http.StatusCreated},
		{"too large, spaces inside", `{` + spaces(65_537-12) + `"name":"a"}`, http.StatusRequestEntityTooLarge},
		{"largest, spaces after", body + spaces(65_536-12), http.StatusCreated},
		{"too large, spaces after", body + spaces(65_537-12), http.StatusRequestEntityTooLarge},
		{"spaces and a newline after", body + "  \n", http.StatusCreated},
		{"text after", body + " x", http.StatusBadRequest},
		{"second object after", body + "{}", http.StatusBadRequest},
		{"bracket after", body + "]", http.StatusBadRequest},
		{"cut short", `{"name":"a"`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := send(request{method: http.MethodPost, path: "/accounts", apiKey: "Alice-key", body: tc.body})
			checkStatus(t, rec, tc.status)
		})
	}

	for _, path := range []string{"/merchants", "/accounts", "/webhook-endpoints", "/transfers", "/test/deposits", "/test/withdrawals"} {
		t.Run("too large for "+path, func(t *testing.T) {
			rec := send(request{method: http.MethodPost, path: path, apiKey: "Alice-key", idempotencyKey: "k", body: spaces(65_537)})
			checkStatus(t, rec, http.StatusRequestEntityTooLarge)
			if got, want := errorMessage(t, rec), "body must be at most 65536 bytes"; got != want {
				t.Errorf("error = %q, want %q", got, want)
			}
		})
	}
}

// getHealth sends GET /healthz, without a key, to a server that uses pool.
func getHealth(t *testing.T, pool *pgxpool.Pool) *httptest.ResponseRecorder {
	t.Helper()
	// Longer than the handler's own timeout, so that a handler without one fails instead of hanging.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	srv := &Server{queries: db.New(pool), pool: pool}
	rec := httptest.NewRecorder()
	srv.routes().ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/healthz", nil))
	return rec
}

// checkUnavailable checks for the exact 503, because anything more could be the database's error.
func checkUnavailable(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	checkStatus(t, rec, http.StatusServiceUnavailable)
	if got, want := strings.TrimSpace(rec.Body.String()), `{"error":"database unavailable"}`; got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestHealthz(t *testing.T) {
	rec := getHealth(t, testPool)
	checkStatus(t, rec, http.StatusOK)
	if got, want := strings.TrimSpace(rec.Body.String()), `{"status":"ok"}`; got != want {
		t.Errorf("body = %s, want %s", got, want)
	}

	closed := newSmallPool(t)
	closed.Close()
	checkUnavailable(t, getHealth(t, closed))
}

// TestHealthz_DatabaseHangs uses up the pool, so that the ping waits like it does for a database
// that doesn't answer.
func TestHealthz_DatabaseHangs(t *testing.T) {
	pool := newSmallPool(t)
	conn, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()

	start := time.Now()
	rec := getHealth(t, pool)

	checkUnavailable(t, rec)
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("answered after %v, want about 2 s", took)
	}
}

// newSmallPool returns a pool of one connection to the test database.
func newSmallPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	cfg := testPool.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}
