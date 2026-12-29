package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jeffreylim24/equilio/backend/db"
)

// createDeliveries resets the database and relays one $5 deposit to Alice, who has the given
// URLs. That gives one pending delivery per URL, all for event 1.
func createDeliveries(t *testing.T, urls ...string) {
	t.Helper()
	resetDB(t)
	alice := createAccount(t, "Alice")
	for _, url := range urls {
		addEndpoint(t, alice, url)
	}
	seed(t, alice.ID, 500)
	relayOne(t, true)
}

// claim claims the next delivery for 30 seconds and checks which one it got.
func claim(t *testing.T, q *db.Queries, wantID int64) db.ClaimNextDeliveryRow {
	t.Helper()
	delivery, err := q.ClaimNextDelivery(t.Context(), 30)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if delivery.ID != wantID {
		t.Fatalf("claimed delivery %d, want %d", delivery.ID, wantID)
	}
	return delivery
}

// checkNothingToClaim checks that no delivery is free.
func checkNothingToClaim(t *testing.T) {
	t.Helper()
	delivery, err := db.New(testPool).ClaimNextDelivery(t.Context(), 30)
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("claimed delivery %d (error %v), want none to be free", delivery.ID, err)
	}
}

// expireLeases ends every lease now, as if its worker had crashed and the time had passed.
func expireLeases(t *testing.T) {
	t.Helper()
	exec(t, "UPDATE deliveries SET locked_until = now() - interval '1 second' WHERE status = 'processing'")
}

func TestClaimNextDelivery_ReturnsWhatToSend(t *testing.T) {
	createDeliveries(t, "alice-shop")

	got := claim(t, db.New(testPool), 1)

	if got.Url != "alice-shop" || got.EventID != 1 || got.EventType != "transfer.created" {
		t.Errorf("claimed %+v, want event 1, transfer.created, to alice-shop", got)
	}
	if !got.LeaseID.Valid {
		t.Error("claim has no lease ID")
	}
}

// TestClaimNextDelivery_OnlyOnce checks that a delivery being sent, or already sent, isn't
// claimed again, even though no transaction is open while it is being sent.
func TestClaimNextDelivery_OnlyOnce(t *testing.T) {
	createDeliveries(t, "alice-books", "alice-shop")
	q := db.New(testPool)

	first := claim(t, q, 1)
	claim(t, q, 2)
	checkNothingToClaim(t)

	markDelivered(t, first, 1)
	expireLeases(t)
	claim(t, q, 2) // delivery 1 is finished, so only 2 comes back
}

// markDelivered finishes a claimed delivery and checks how many rows that changed.
func markDelivered(t *testing.T, delivery db.ClaimNextDeliveryRow, wantRows int64) {
	t.Helper()
	rows, err := db.New(testPool).MarkDelivered(t.Context(), db.MarkDeliveredParams{ID: delivery.ID, LeaseID: delivery.LeaseID})
	if err != nil {
		t.Fatalf("mark delivered: %v", err)
	}
	if rows != wantRows {
		t.Errorf("mark delivered changed %d rows, want %d", rows, wantRows)
	}
}

// TestClaimNextDelivery_SkipsLockedRow claims while another worker's claim isn't committed yet.
func TestClaimNextDelivery_SkipsLockedRow(t *testing.T) {
	createDeliveries(t, "alice-books", "alice-shop")
	other, err := testPool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer other.Rollback(context.Background())
	claim(t, db.New(other), 1)

	// Fail instead of hanging if the claim waits for the other worker.
	ctx, cancel := context.WithTimeout(t.Context(), loopPause)
	defer cancel()
	delivery, err := db.New(testPool).ClaimNextDelivery(ctx, 30)
	if err != nil || delivery.ID != 2 {
		t.Errorf("claimed delivery %d (error %v), want 2", delivery.ID, err)
	}
}

// TestClaimNextDelivery_OneAtATimePerURL gives Bob two deliveries and Alice one. While Bob's first
// is being sent, his second must wait and Alice's must not.
func TestClaimNextDelivery_OneAtATimePerURL(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	addEndpoint(t, alice, "alice-shop")
	addEndpoint(t, bob, "bob-shop")
	seed(t, bob.ID, 100)   // delivery 1
	seed(t, bob.ID, 100)   // delivery 2
	seed(t, alice.ID, 100) // delivery 3
	for range 3 {
		relayOne(t, true)
	}
	q := db.New(testPool)

	first := claim(t, q, 1)
	claim(t, q, 3)
	checkNothingToClaim(t)

	markDelivered(t, first, 1)
	claim(t, q, 2)
}

// TestLease_OldWorkerCantFinish lets a lease run out, as after a crash, and gives the delivery to
// a second worker. If the first one was only slow, it must not be able to change it any more.
func TestLease_OldWorkerCantFinish(t *testing.T) {
	createDeliveries(t, "alice-shop")
	q := db.New(testPool)

	oldClaim := claim(t, q, 1)
	expireLeases(t)
	newClaim := claim(t, q, 1)

	markDelivered(t, oldClaim, 0)
	checkNothingToClaim(t)
	markDelivered(t, newClaim, 1)
}

// TestDeliveries_ProcessingNeedsLease uses direct SQL, because the claim always sets a lease.
func TestDeliveries_ProcessingNeedsLease(t *testing.T) {
	createDeliveries(t, "alice-shop")

	_, err := testPool.Exec(t.Context(), "UPDATE deliveries SET status = 'processing'")

	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.ConstraintName != "processing_has_lease" {
		t.Errorf("error = %v, want processing_has_lease to refuse it", err)
	}
}

// startMerchant runs a merchant's server that answers every request with handler.
func startMerchant(t *testing.T, handler http.HandlerFunc) (url string) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv.URL
}

// checkDeliveryStatus checks the status of delivery 1.
func checkDeliveryStatus(t *testing.T, want string) {
	t.Helper()
	var got string
	if err := testPool.QueryRow(t.Context(), "SELECT status FROM deliveries WHERE id = 1").Scan(&got); err != nil {
		t.Fatalf("read delivery: %v", err)
	}
	if got != want {
		t.Errorf("delivery status = %q, want %q", got, want)
	}
}

func TestDeliverNext_SendsEvent(t *testing.T) {
	var method, contentType, signature string
	var body []byte
	var openConns int32
	url := startMerchant(t, func(w http.ResponseWriter, r *http.Request) {
		method, contentType = r.Method, r.Header.Get("Content-Type")
		signature = r.Header.Get("Equilio-Signature")
		body, _ = io.ReadAll(r.Body)
		openConns = testPool.Stat().AcquiredConns()
		w.WriteHeader(http.StatusNoContent) // any 2xx counts, not only 200
	})
	createDeliveries(t, url)

	found, err := deliverNext(t.Context(), testPool, newWebhookClient())
	if !found || err != nil {
		t.Fatalf("deliverNext = %t, %v, want true and no error", found, err)
	}

	if method != "POST" || contentType != "application/json" {
		t.Errorf("got %s with content type %q, want POST with application/json", method, contentType)
	}
	var got struct {
		ID   int64
		Type string
		Data db.Transfer
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode body: %v (body: %s)", err, body)
	}
	if got.ID != 1 || got.Type != "transfer.created" || got.Data.ID != 1 || got.Data.Amount != 500 {
		t.Errorf("body = %s, want event 1, transfer.created, transfer 1 of 500", body)
	}
	checkSignature(t, signature, webhookSecret(url), body)
	if openConns != 0 {
		t.Errorf("%d database connections in use while waiting for the merchant, want 0", openConns)
	}
	checkDeliveryStatus(t, "delivered")

	if found, err := deliverNext(t.Context(), testPool, newWebhookClient()); found || err != nil {
		t.Errorf("second deliverNext = %t, %v, want nothing left to send", found, err)
	}
}

// TestDeliverNext_NotDelivered checks every way a merchant can fail to accept a delivery. It must
// not count as delivered, and must be free again once the lease runs out.
func TestDeliverNext_NotDelivered(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"server error", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusInternalServerError) }},
		{"redirect to a page that works", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/works" {
				http.Redirect(w, r, "/works", http.StatusFound)
			}
		}},
		{"connection dropped", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }},
		{"no answer in time", func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body) // the server only notices the client giving up once this is read
			<-r.Context().Done()
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			createDeliveries(t, startMerchant(t, tc.handler))
			client := newWebhookClient()
			client.Timeout = 200 * time.Millisecond // the real one would make this test slow

			found, err := deliverNext(t.Context(), testPool, client)
			if !found || err == nil {
				t.Errorf("deliverNext = %t, %v, want true and an error", found, err)
			}

			checkDeliveryStatus(t, "processing")
			expireLeases(t)
			claim(t, db.New(testPool), 1)
		})
	}
}

// TestDeliverNext_MarkFails breaks the database after the merchant has answered 200. We can't
// record that, so the delivery must be sent again: twice is safe, never is not.
func TestDeliverNext_MarkFails(t *testing.T) {
	var received atomic.Int32
	createDeliveries(t, startMerchant(t, func(http.ResponseWriter, *http.Request) { received.Add(1) }))

	t.Run("fault", func(t *testing.T) { // its own subtest, so the fault is repaired when it ends
		injectFault(t,
			"ALTER TABLE deliveries ADD CONSTRAINT test_block_mark CHECK (status <> 'delivered')",
			"ALTER TABLE deliveries DROP CONSTRAINT test_block_mark")
		if found, err := deliverNext(t.Context(), testPool, newWebhookClient()); found || err == nil {
			t.Errorf("deliverNext = %t, %v, want false and an error", found, err)
		}
		checkDeliveryStatus(t, "processing")
	})

	expireLeases(t)
	if _, err := deliverNext(t.Context(), testPool, newWebhookClient()); err != nil {
		t.Errorf("deliverNext after the repair: %v", err)
	}
	checkDeliveryStatus(t, "delivered")
	if n := received.Load(); n != 2 {
		t.Errorf("merchant received the event %d times, want 2", n)
	}
}

// TestWebhookClient_GivesUpBeforeLeaseEnds: a Timeout of 0 would mean waiting forever.
func TestWebhookClient_GivesUpBeforeLeaseEnds(t *testing.T) {
	if timeout := newWebhookClient().Timeout; timeout <= 0 || timeout >= leaseDuration {
		t.Errorf("client timeout = %v, want more than 0 and less than the lease of %v", timeout, leaseDuration)
	}
}

// TestRunWorkers_SlowMerchant queues more deliveries for Bob than there are workers, all ahead of
// Alice's, while Bob's server doesn't answer. Alice must still get hers.
func TestRunWorkers_SlowMerchant(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	bobAnswers := make(chan struct{})
	addEndpoint(t, bob, startMerchant(t, func(http.ResponseWriter, *http.Request) { <-bobAnswers }))
	addEndpoint(t, alice, startMerchant(t, func(http.ResponseWriter, *http.Request) {}))
	for range workerCount + 2 {
		seed(t, bob.ID, 100)
		relayOne(t, true)
	}
	seed(t, alice.ID, 100)
	relayOne(t, true)

	startLoop(t, runWorkers)
	// Runs before startLoop's cleanup and closing Bob's server, which both wait for his answers.
	t.Cleanup(func() { close(bobAnswers) })

	waitFor(t, "SELECT count(*) FROM deliveries WHERE status = 'delivered'", 1) // Alice's
}
