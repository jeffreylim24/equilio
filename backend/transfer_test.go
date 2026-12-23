package main

import (
	"errors"
	"testing"

	"github.com/jeffreylim24/equilio/backend/db"
)

// TestLockAccounts_ReturnsBothAccounts asks in both directions, because the accounts are locked
// lowest ID first and must still come back as from and to.
func TestLockAccounts_ReturnsBothAccounts(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")

	for _, want := range []struct{ from, to db.Account }{{alice, bob}, {bob, alice}} {
		from, to, err := lockAccounts(t.Context(), db.New(testPool), want.from.ID, want.to.ID)
		if err != nil {
			t.Fatalf("lock %s and %s: %v", want.from.Name, want.to.Name, err)
		}
		if from != want.from || to != want.to {
			t.Errorf("got from %s to %s, want from %s to %s", from.Name, to.Name, want.from.Name, want.to.Name)
		}
	}
}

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

// TestDeposit_RollsBackWhenLastEntryFails fails a deposit at its last write. Both balance
// updates, the transfer row and the debit entry have run by then, and none of them may stick.
func TestDeposit_RollsBackWhenLastEntryFails(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	blockCredits(t)

	if _, err := deposit(t.Context(), testPool, alice.ID, 500); err == nil {
		t.Error("deposit returned no error, want the failed entry")
	}
	checkBalances(t, map[int64]int64{fundingID: 0, alice.ID: 0})
	// The balances can't show a leftover transfer row or debit entry; the reconciler can.
	checkLedgerClean(t)
}

// TestDeposit_CommitFails checks that a deposit whose COMMIT fails returns an error, so the
// caller can't take it for money that arrived.
func TestDeposit_CommitFails(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	failCommits(t)

	if _, err := deposit(t.Context(), testPool, alice.ID, 500); err == nil {
		t.Error("deposit returned no error, want the commit failure")
	}
	checkBalances(t, map[int64]int64{fundingID: 0, alice.ID: 0})
	checkLedgerClean(t)
}
