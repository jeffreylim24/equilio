package main

import (
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jeffreylim24/equilio/backend/db"
)

// TestCreateTransfer_SameKeyConcurrent sends the same transfer 50 times at once with one
// idempotency key. The money must move once, and every response must describe that transfer.
func TestCreateTransfer_SameKeyConcurrent(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 100)

	key := rand.Text()
	recs := sendAtOnce(50, func(int) *httptest.ResponseRecorder {
		return postTransferWithKey("Alice", key, alice.ID, bob.ID, 10)
	})

	if got := countStatuses(recs); got[http.StatusCreated] != 50 {
		t.Errorf("statuses = %v, want 50 x 201", got)
	}
	// Compare IDs, not bytes: jsonb may reorder the fields of a stored response.
	ids := map[int64]int{}
	for _, rec := range recs {
		ids[decode[db.Transfer](t, rec).ID]++
	}
	if len(ids) != 1 || ids[0] != 0 {
		t.Errorf("responses per transfer ID = %v, want one non-zero ID for all 50", ids)
	}
	checkBalances(t, map[int64]int64{alice.ID: 90, bob.ID: 10})
	checkTransfersFrom(t, alice.ID, 1)
}

// TestCreateTransfer_SameKeyDifferentBody reuses a key for a different amount. The second
// request must be refused with 422 and leave the first payment as it was.
func TestCreateTransfer_SameKeyDifferentBody(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 100)

	key := rand.Text()
	checkStatus(t, postTransferWithKey("Alice", key, alice.ID, bob.ID, 10), http.StatusCreated)
	checkStatus(t, postTransferWithKey("Alice", key, alice.ID, bob.ID, 50), http.StatusUnprocessableEntity)

	checkBalances(t, map[int64]int64{alice.ID: 90, bob.ID: 10})
	checkTransfersFrom(t, alice.ID, 1)
}

// TestCreateTransfer_SameKeyDifferentMerchants has Alice and Bob both use the key "order-1".
// Both must pay, and each one's retry must get their own transfer back.
func TestCreateTransfer_SameKeyDifferentMerchants(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	shop := createAccount(t, "Shop")
	seed(t, alice.ID, 100)
	seed(t, bob.ID, 100)

	pay := func(caller string, from, amount int64) db.Transfer {
		t.Helper()
		rec := postTransferWithKey(caller, "order-1", from, shop.ID, amount)
		checkStatus(t, rec, http.StatusCreated)
		return decode[db.Transfer](t, rec)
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
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")

	key := rand.Text()
	checkStatus(t, postTransferWithKey("Alice", key, alice.ID, bob.ID, 10), http.StatusConflict)
	seed(t, alice.ID, 100)
	checkStatus(t, postTransferWithKey("Alice", key, alice.ID, bob.ID, 10), http.StatusCreated)

	checkBalances(t, map[int64]int64{alice.ID: 90, bob.ID: 10})
	checkTransfersFrom(t, alice.ID, 1)
}

// TestCreateTransfer_MissingKey sends a valid transfer without the Idempotency-Key header.
// Alice can afford it, so only the missing key can stop it.
func TestCreateTransfer_MissingKey(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 100)

	rec := send(request{
		method: http.MethodPost,
		path:   "/transfers",
		apiKey: "Alice-key",
		body:   transferBody(alice.ID, bob.ID, 10),
	})

	checkStatus(t, rec, http.StatusBadRequest)
	checkTransfersFrom(t, alice.ID, 0)
}

// TestCreateTransfer_KeyFormat sends a payment Alice can afford, so only the key can stop it.
func TestCreateTransfer_KeyFormat(t *testing.T) {
	for _, tc := range []struct {
		name       string
		key        string
		wantStatus int
		wantSent   int
	}{
		{"longest allowed", strings.Repeat("k", 255), http.StatusCreated, 1},
		{"one byte too long", strings.Repeat("k", 256), http.StatusBadRequest, 0},
		{"not valid UTF-8", "order-\xff", http.StatusBadRequest, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetDB(t)
			alice := createAccount(t, "Alice")
			bob := createAccount(t, "Bob")
			seed(t, alice.ID, 100)

			rec := postTransferWithKey("Alice", tc.key, alice.ID, bob.ID, 10)

			checkStatus(t, rec, tc.wantStatus)
			checkTransfersFrom(t, alice.ID, tc.wantSent)
		})
	}
}
