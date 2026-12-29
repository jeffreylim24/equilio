package main

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jeffreylim24/equilio/backend/db"
)

// addEndpoint registers a webhook URL for the merchant that owns acc.
func addEndpoint(t *testing.T, acc db.Account, url string) {
	t.Helper()
	exec(t, "INSERT INTO webhook_endpoints (merchant_id, url) VALUES ($1, $2)", acc.MerchantID, url)
}

// relayOne runs relayNextEvent and checks whether it found an event.
func relayOne(t *testing.T, wantHandled bool) {
	t.Helper()
	// The timeout turns waiting for another relay's lock into a failure instead of a hang.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	handled, err := relayNextEvent(ctx, testPool)
	if err != nil {
		t.Fatalf("relayNextEvent: %v", err)
	}
	if handled != wantHandled {
		t.Fatalf("relayNextEvent handled an event = %t, want %t", handled, wantHandled)
	}
}

// checkDeliveries checks which URLs an event has pending deliveries for. want must be sorted.
func checkDeliveries(t *testing.T, eventID int64, want ...string) {
	t.Helper()
	rows, err := testPool.Query(t.Context(), `
		SELECT url FROM deliveries JOIN webhook_endpoints ON webhook_endpoints.id = webhook_endpoint_id
		WHERE event_id = $1 AND status = 'pending' ORDER BY url`, eventID)
	if err != nil {
		t.Fatalf("read deliveries: %v", err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("read deliveries: %v", err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("event %d deliveries = %q, want %q", eventID, got, want)
	}
}

// TestRelayNextEvent_WhoIsTold relays one event of each kind, oldest first. Carol takes part in
// none of them, so she must never be told.
func TestRelayNextEvent_WhoIsTold(t *testing.T) {
	resetDB(t)
	till := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	carol := createAccount(t, "Carol")
	savings, err := db.New(testPool).CreateAccount(t.Context(), db.CreateAccountParams{
		Name:       "Alice's savings",
		MerchantID: till.MerchantID.Int64,
	})
	if err != nil {
		t.Fatalf("create second account: %v", err)
	}
	addEndpoint(t, till, "alice-books")
	addEndpoint(t, till, "alice-shop")
	addEndpoint(t, bob, "bob-shop")
	addEndpoint(t, carol, "carol-shop")

	seed(t, bob.ID, 500)                            // event 1
	postTransfer("Bob", bob.ID, till.ID, 200)       // event 2
	postTransfer("Alice", till.ID, savings.ID, 100) // event 3
	for range 3 {
		relayOne(t, true)
	}
	relayOne(t, false)

	checkDeliveries(t, 1, "bob-shop")
	checkDeliveries(t, 2, "alice-books", "alice-shop", "bob-shop")
	checkDeliveries(t, 3, "alice-books", "alice-shop") // once each, not once per account
}

// TestRelayNextEvent_SkipsLockedEvent holds event 1 the way a second relay would. This relay must
// take event 2 instead: not event 1 again, and not wait for it.
func TestRelayNextEvent_SkipsLockedEvent(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	addEndpoint(t, alice, "alice-shop")
	seed(t, alice.ID, 100)
	seed(t, alice.ID, 200)

	other, err := testPool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer other.Rollback(context.Background())
	event, err := db.New(other).LockNextUnprocessedEvent(t.Context())
	if err != nil || event.ID != 1 {
		t.Fatalf("other relay locked event %d (error %v), want event 1", event.ID, err)
	}

	relayOne(t, true)
	checkDeliveries(t, 1)
	checkDeliveries(t, 2, "alice-shop")

	// The other relay gives up, as it would in a crash. Its event must not be lost.
	if err := other.Rollback(t.Context()); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	relayOne(t, true)
	checkDeliveries(t, 1, "alice-shop")
}

// TestRelayNextEvent_FailureKeepsEvent fails the relay after it has created the deliveries. They
// must be undone and the event kept, so that the next try handles it from the start.
func TestRelayNextEvent_FailureKeepsEvent(t *testing.T) {
	cases := []struct {
		name  string
		fault func(t *testing.T)
	}{
		{"marking the event fails", func(t *testing.T) {
			injectFault(t,
				"ALTER TABLE events ADD CONSTRAINT test_block_mark CHECK (processed_at IS NULL)",
				"ALTER TABLE events DROP CONSTRAINT test_block_mark")
		}},
		{"commit fails", func(t *testing.T) { failCommits(t, "deliveries") }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetDB(t)
			alice := createAccount(t, "Alice")
			addEndpoint(t, alice, "alice-shop")
			seed(t, alice.ID, 100)

			t.Run("fault", func(t *testing.T) { // its own subtest, so the fault is repaired when it ends
				tc.fault(t)
				if handled, err := relayNextEvent(t.Context(), testPool); err == nil || handled {
					t.Errorf("relayNextEvent = %t, %v, want false and an error", handled, err)
				}
				checkDeliveries(t, 1)
			})

			relayOne(t, true)
			checkDeliveries(t, 1, "alice-shop")
		})
	}
}
