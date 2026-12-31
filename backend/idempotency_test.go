package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"log"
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

// TestIdempotency_KeyReusedForAnotherOperation reuses a deposit's key for a withdrawal with the same body.
// Replaying the deposit's response would tell the merchant that money had left when it had not.
func TestIdempotency_KeyReusedForAnotherOperation(t *testing.T) {
	resetDB(t)
	merchantID := createMerchant(t, "Alice", "Alice-key")
	body := map[string]int64{"account_id": 1, "amount": 500}

	tx, err := testPool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(context.Background())
	q := db.New(tx)
	if claimed, err := claimKey(t.Context(), q, merchantID, opDeposit, "k", body); !claimed || err != nil {
		t.Fatalf("claim for the deposit = %t, %v, want true and no error", claimed, err)
	}
	if err := saveResponse(t.Context(), q, merchantID, "k", http.StatusCreated, "the deposit"); err != nil {
		t.Fatalf("save response: %v", err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatalf("commit: %v", err)
	}

	q = db.New(testPool)
	if claimed, err := claimKey(t.Context(), q, merchantID, opWithdrawal, "k", body); claimed || err != nil {
		t.Fatalf("claim for the withdrawal = %t, %v, want false and no error", claimed, err)
	}
	rec := httptest.NewRecorder()
	replayResponse(rec, httptest.NewRequest(http.MethodPost, "/", nil), q, merchantID, opWithdrawal, "k", body)

	checkStatus(t, rec, http.StatusUnprocessableEntity)
	if got, want := errorMessage(t, rec), "idempotency key already used for a different request"; got != want {
		t.Errorf("error = %q, want %q", got, want)
	}
}

// TestCreateTransfer_SaveResponseFails makes saving the response, the last write before the
// commit, fail. A retry would find nothing to replay, so the money must not move.
func TestCreateTransfer_SaveResponseFails(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 100)
	injectFault(t,
		"ALTER TABLE idempotency_keys ADD CONSTRAINT test_block_response CHECK (response_status IS NULL)",
		"ALTER TABLE idempotency_keys DROP CONSTRAINT test_block_response")
	var logged bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(previous) })

	rec := postTransfer("Alice", alice.ID, bob.ID, 30)

	checkStatus(t, rec, http.StatusInternalServerError)
	checkBalances(t, map[int64]int64{alice.ID: 100, bob.ID: 0})
	checkLedgerClean(t)
	// Postgres refuses to commit after a failed statement anyway, so only the log shows whether
	// the failure was caught where it happened.
	if !strings.Contains(logged.String(), "save response") {
		t.Errorf("log = %q, want it to name the failed step, save response", logged.String())
	}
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
