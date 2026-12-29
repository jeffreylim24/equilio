package main

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jeffreylim24/equilio/backend/db"
)

// createDeliveries resets the database and relays n deposits to Alice, which gives deliveries 1
// to n, all pending and all to the URL "alice-shop".
func createDeliveries(t *testing.T, n int) {
	t.Helper()
	resetDB(t)
	alice := createAccount(t, "Alice")
	addEndpoint(t, alice, "alice-shop")
	for range n {
		seed(t, alice.ID, 500)
		relayOne(t, true)
	}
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
	createDeliveries(t, 1)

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
	createDeliveries(t, 2)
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
	createDeliveries(t, 2)
	other, err := testPool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer other.Rollback(context.Background())
	claim(t, db.New(other), 1)

	// Fail instead of hanging if the claim waits for the other worker.
	ctx, cancel := context.WithTimeout(t.Context(), relayPause)
	defer cancel()
	delivery, err := db.New(testPool).ClaimNextDelivery(ctx, 30)
	if err != nil || delivery.ID != 2 {
		t.Errorf("claimed delivery %d (error %v), want 2", delivery.ID, err)
	}
}

// TestLease_OldWorkerCantFinish lets a lease run out, as after a crash, and gives the delivery to
// a second worker. If the first one was only slow, it must not be able to change it any more.
func TestLease_OldWorkerCantFinish(t *testing.T) {
	createDeliveries(t, 1)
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
	createDeliveries(t, 1)

	_, err := testPool.Exec(t.Context(), "UPDATE deliveries SET status = 'processing'")

	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.ConstraintName != "processing_has_lease" {
		t.Errorf("error = %v, want processing_has_lease to refuse it", err)
	}
}
