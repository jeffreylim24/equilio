package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jeffreylim24/equilio/backend/db"
)

// createMerchant inserts a merchant whose API key is apiKey and returns its ID.
func createMerchant(t *testing.T, name, apiKey string) (id int64) {
	t.Helper()
	err := testPool.QueryRow(t.Context(),
		"INSERT INTO merchants (name, api_key_hash) VALUES ($1, sha256($2)) RETURNING id",
		name, []byte(apiKey)).Scan(&id)
	if err != nil {
		t.Fatalf("create merchant %s: %v", name, err)
	}
	return id
}

func TestRequireMerchant(t *testing.T) {
	resetDB(t)
	srv := &Server{queries: db.New(testPool), pool: testPool}

	// Two merchants, so a lookup that always returns the first one fails the test.
	createMerchant(t, "Alice", "alice-key")
	bobID := createMerchant(t, "Bob", "bob-key")

	cases := []struct {
		name         string
		header       string // Authorization value; "" means the header is not sent
		lookupFails  bool
		wantStatus   int
		wantMerchant int64 // 0 means the handler must not run
	}{
		{name: "no header", wantStatus: http.StatusUnauthorized},
		{name: "wrong key", header: "Bearer wrong-key", wantStatus: http.StatusUnauthorized},
		{name: "valid key without Bearer", header: "bob-key", wantStatus: http.StatusUnauthorized},
		{name: "lookup fails", header: "Bearer bob-key", lookupFails: true, wantStatus: http.StatusInternalServerError},
		{name: "valid key", header: "Bearer bob-key", wantStatus: http.StatusOK, wantMerchant: bobID},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ran := false
			var gotMerchant int64
			h := srv.requireMerchant(func(w http.ResponseWriter, r *http.Request, merchantID int64) {
				ran = true
				gotMerchant = merchantID
				w.WriteHeader(http.StatusOK)
			})

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			if tc.lookupFails {
				// A cancelled context makes the query return an error.
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				req = req.WithContext(ctx)
			}
			rec := httptest.NewRecorder()
			h(rec, req)

			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if wantRan := tc.wantMerchant != 0; ran != wantRan {
				t.Errorf("handler ran = %t, want %t", ran, wantRan)
			}
			if gotMerchant != tc.wantMerchant {
				t.Errorf("merchant ID = %d, want %d", gotMerchant, tc.wantMerchant)
			}
		})
	}
}

func TestIsOwnedBy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		owner      pgtype.Int8
		merchantID int64
		want       bool
	}{
		{"owner", pgtype.Int8{Int64: 7, Valid: true}, 7, true},
		{"another merchant", pgtype.Int8{Int64: 7, Valid: true}, 8, false},
		// An empty owner reads as 0, so without the Valid check it would match merchant 0.
		{"no owner", pgtype.Int8{}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isOwnedBy(db.Account{MerchantID: tc.owner}, tc.merchantID); got != tc.want {
				t.Errorf("isOwnedBy = %t, want %t", got, tc.want)
			}
		})
	}
}
