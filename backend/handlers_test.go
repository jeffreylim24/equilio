package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
	seed(t, alice.ID, 100)
	checkStatus(t, postTransferWithKey("Alice", "used-key", alice.ID, bob.ID, 10), http.StatusCreated)

	const (
		hideAccounts = "ALTER TABLE accounts RENAME TO accounts_hidden"
		showAccounts = "ALTER TABLE accounts_hidden RENAME TO accounts"
		hideResponse = "ALTER TABLE idempotency_keys RENAME COLUMN response_status TO status_hidden"
		showResponse = "ALTER TABLE idempotency_keys RENAME COLUMN status_hidden TO response_status"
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
