package main

import (
	"errors"
	"testing"
)

// TestDeposit checks that a deposit is a normal ledger transfer: the funding account goes
// negative by the same amount and the reconciler finds nothing wrong.
func TestDeposit(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")

	if _, err := deposit(t.Context(), testPool, alice.ID, 500); err != nil {
		t.Fatalf("deposit: %v", err)
	}

	checkBalances(t, map[int64]int64{fundingID: -500, alice.ID: 500})
	checkLedgerClean(t)
}

func TestDeposit_AccountNotFound(t *testing.T) {
	fundingID := resetDB(t)

	_, err := deposit(t.Context(), testPool, fundingID+1, 500)

	var notFound *accountNotFoundError
	if !errors.As(err, &notFound) {
		t.Fatalf("error = %v, want an accountNotFoundError", err)
	}
	checkBalances(t, map[int64]int64{fundingID: 0})
}
