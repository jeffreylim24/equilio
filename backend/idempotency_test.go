package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/jeffreylim24/equilio/backend/db"
)

// TestCreateTransfer_SameKeyConcurrent sends the same transfer 50 times at once with one
// idempotency key. The money must move once, and every response must describe that transfer.
func TestCreateTransfer_SameKeyConcurrent(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	resetDB(t)

	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 100)

	payload, err := json.Marshal(map[string]int64{
		"from_account_id": alice.ID,
		"to_account_id":   bob.ID,
		"amount":          10,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	key := rand.Text()
	codes := make([]int, 50)
	results := make([][]byte, 50)
	h := srv.routes()
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			req := httptest.NewRequest(http.MethodPost, "/transfers", bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer Alice-key")
			req.Header.Set("Idempotency-Key", key)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			codes[i] = rec.Code
			results[i] = rec.Body.Bytes()
		})
	}
	wg.Wait()

	statuses := map[int]int{}
	for _, c := range codes {
		statuses[c]++
	}
	if statuses[http.StatusCreated] != 50 {
		t.Errorf("statuses = %v, want 50 x 201", statuses)
	}

	// Compare IDs, not bytes: jsonb may reorder the fields of a stored response.
	ids := map[int64]int{}
	for i, body := range results {
		var transfer db.Transfer
		if err := json.Unmarshal(body, &transfer); err != nil {
			t.Fatalf("decode response %d (%s): %v", i, body, err)
		}
		ids[transfer.ID]++
	}
	if len(ids) != 1 || ids[0] != 0 {
		t.Errorf("responses per transfer ID = %v, want one non-zero ID for all 50", ids)
	}

	for _, c := range []struct {
		name string
		id   int64
		want int64
	}{
		{"Alice", alice.ID, 90},
		{"Bob", bob.ID, 10},
	} {
		acc, err := srv.queries.GetAccountByID(t.Context(), c.id)
		if err != nil {
			t.Fatalf("read %s account: %v", c.name, err)
		}
		if acc.Balance != c.want {
			t.Errorf("%s balance = %d, want %d", c.name, acc.Balance, c.want)
		}
	}

	// Only Alice's transfers: the seed is a transfer too.
	var n int64
	err = testPool.QueryRow(t.Context(), "SELECT count(*) FROM transfers WHERE from_account_id = $1", alice.ID).Scan(&n)
	if err != nil {
		t.Fatalf("count transfers: %v", err)
	}
	if n != 1 {
		t.Errorf("transfers from Alice = %d, want 1", n)
	}
}

// TestCreateTransfer_SameKeyDifferentBody reuses a key for a different amount. The second
// request must be refused with 422 and leave the first payment as it was.
func TestCreateTransfer_SameKeyDifferentBody(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	resetDB(t)

	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 100)

	key := rand.Text()
	if rec := postTransferWithKey(t, srv, "Alice", key, alice.ID, bob.ID, 10); rec.Code != http.StatusCreated {
		t.Fatalf("first request: status = %d, want 201, body %s", rec.Code, rec.Body)
	}
	if rec := postTransferWithKey(t, srv, "Alice", key, alice.ID, bob.ID, 50); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("second request: status = %d, want 422, body %s", rec.Code, rec.Body)
	}

	for _, c := range []struct {
		name string
		id   int64
		want int64
	}{
		{"Alice", alice.ID, 90},
		{"Bob", bob.ID, 10},
	} {
		acc, err := srv.queries.GetAccountByID(t.Context(), c.id)
		if err != nil {
			t.Fatalf("read %s account: %v", c.name, err)
		}
		if acc.Balance != c.want {
			t.Errorf("%s balance = %d, want %d", c.name, acc.Balance, c.want)
		}
	}

	var n int64
	err := testPool.QueryRow(t.Context(), "SELECT count(*) FROM transfers WHERE from_account_id = $1", alice.ID).Scan(&n)
	if err != nil {
		t.Fatalf("count transfers: %v", err)
	}
	if n != 1 {
		t.Errorf("transfers from Alice = %d, want 1", n)
	}
}

// TestCreateTransfer_SameKeyDifferentMerchants has Alice and Bob both use the key "order-1".
// Both must pay, and each one's retry must get their own transfer back.
func TestCreateTransfer_SameKeyDifferentMerchants(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	shop := createAccount(t, "Shop")
	seed(t, alice.ID, 100)
	seed(t, bob.ID, 100)

	pay := func(caller string, from, amount int64) db.Transfer {
		t.Helper()
		rec := postTransferWithKey(t, srv, caller, "order-1", from, shop.ID, amount)
		if rec.Code != http.StatusCreated {
			t.Fatalf("%s: status = %d, want %d (body: %s)", caller, rec.Code, http.StatusCreated, rec.Body.String())
		}
		var transfer db.Transfer
		if err := json.NewDecoder(rec.Body).Decode(&transfer); err != nil {
			t.Fatalf("%s: decode transfer: %v", caller, err)
		}
		return transfer
	}

	alicePaid := pay("Alice", alice.ID, 10)
	bobPaid := pay("Bob", bob.ID, 30)

	// Both retries come after both payments, so mixed-up saved responses would show.
	if got := pay("Alice", alice.ID, 10); got.ID != alicePaid.ID {
		t.Errorf("Alice's retry returned transfer %d, want %d", got.ID, alicePaid.ID)
	}
	if got := pay("Bob", bob.ID, 30); got.ID != bobPaid.ID {
		t.Errorf("Bob's retry returned transfer %d, want %d", got.ID, bobPaid.ID)
	}
	checkBalances(t, map[int64]int64{fundingID: -200, alice.ID: 90, bob.ID: 70, shop.ID: 40})
}

// TestCreateTransfer_FailedTransferFreesKey retries a refused transfer with the same key after
// a top-up. The refusal must not use up the key, so the retry goes through as a new attempt.
func TestCreateTransfer_FailedTransferFreesKey(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	resetDB(t)

	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")

	key := rand.Text()
	if rec := postTransferWithKey(t, srv, "Alice", key, alice.ID, bob.ID, 10); rec.Code != http.StatusConflict {
		t.Fatalf("before top-up: status = %d, want 409, body %s", rec.Code, rec.Body)
	}
	seed(t, alice.ID, 100)
	if rec := postTransferWithKey(t, srv, "Alice", key, alice.ID, bob.ID, 10); rec.Code != http.StatusCreated {
		t.Errorf("after top-up: status = %d, want 201, body %s", rec.Code, rec.Body)
	}

	for _, c := range []struct {
		name string
		id   int64
		want int64
	}{
		{"Alice", alice.ID, 90},
		{"Bob", bob.ID, 10},
	} {
		acc, err := srv.queries.GetAccountByID(t.Context(), c.id)
		if err != nil {
			t.Fatalf("read %s account: %v", c.name, err)
		}
		if acc.Balance != c.want {
			t.Errorf("%s balance = %d, want %d", c.name, acc.Balance, c.want)
		}
	}

	var n int64
	err := testPool.QueryRow(t.Context(), "SELECT count(*) FROM transfers WHERE from_account_id = $1", alice.ID).Scan(&n)
	if err != nil {
		t.Fatalf("count transfers: %v", err)
	}
	if n != 1 {
		t.Errorf("transfers from Alice = %d, want 1", n)
	}
}

// TestCreateTransfer_MissingKey sends a valid transfer without the Idempotency-Key header.
// Alice can afford it, so only the missing key can stop it.
func TestCreateTransfer_MissingKey(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	resetDB(t)

	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 100)

	payload, err := json.Marshal(map[string]int64{
		"from_account_id": alice.ID,
		"to_account_id":   bob.ID,
		"amount":          10,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/transfers", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer Alice-key")
	rec := httptest.NewRecorder()
	srv.routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400, body %s", rec.Code, rec.Body)
	}

	var n int64
	err = testPool.QueryRow(t.Context(), "SELECT count(*) FROM transfers WHERE from_account_id = $1", alice.ID).Scan(&n)
	if err != nil {
		t.Fatalf("count transfers: %v", err)
	}
	if n != 0 {
		t.Errorf("transfers from Alice = %d, want 0", n)
	}
}
