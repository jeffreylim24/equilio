package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5"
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

	if _, err := commitDeposit(t, alice.ID, 500); err != nil {
		t.Fatalf("deposit: %v", err)
	}

	checkBalances(t, map[int64]int64{fundingID: -500, alice.ID: 500})
	checkLedgerClean(t)
}

func TestDeposit_AccountNotFound(t *testing.T) {
	fundingID := resetDB(t)

	_, err := commitDeposit(t, fundingID+1, 500)

	var notFound *accountNotFoundError
	if !errors.As(err, &notFound) {
		t.Fatalf("error = %v, want an accountNotFoundError", err)
	}
	checkBalances(t, map[int64]int64{fundingID: 0})
}

// TestDeposit_RollsBackWhenLastEntryFails fails a deposit at its last ledger write. Both balance
// updates, the transfer row and the debit entry have run by then, and none of them may stick.
func TestDeposit_RollsBackWhenLastEntryFails(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	blockCredits(t)

	if _, err := commitDeposit(t, alice.ID, 500); err == nil {
		t.Error("deposit returned no error, want the failed entry")
	}
	checkBalances(t, map[int64]int64{fundingID: 0, alice.ID: 0})
	// The balances can't show a leftover transfer row or debit entry; the reconciler can.
	checkLedgerClean(t)
}

// TestDeposit_NotOwner has Mallory deposit into accounts they don't own. The funding account has
// no owner, so it is one of them.
func TestDeposit_NotOwner(t *testing.T) {
	for _, target := range []string{"Alice", "funding"} {
		t.Run("into "+target, func(t *testing.T) {
			fundingID := resetDB(t)
			alice := createAccount(t, "Alice")
			mallory := createAccount(t, "Mallory")
			accountID := alice.ID
			if target == "funding" {
				accountID = fundingID
			}

			_, err := deposit(t.Context(), db.New(testPool), mallory.MerchantID.Int64, accountID, 500)

			var client *clientError
			if !errors.As(err, &client) || client.status != http.StatusForbidden {
				t.Errorf("error = %v, want a clientError with status 403", err)
			}
			checkBalances(t, map[int64]int64{fundingID: 0, alice.ID: 0})
			checkLedgerClean(t)
		})
	}
}

// TestMoveMoney_SavesType checks that both the transfer and its event say what kind of movement
// it was.
func TestMoveMoney_SavesType(t *testing.T) {
	for _, tc := range []struct {
		op        operation
		wantType  string
		wantEvent string
	}{
		{opTransfer, "transfer", "transfer.created"},
		{opDeposit, "deposit", "deposit.created"},
		{opWithdrawal, "withdrawal", "withdrawal.created"},
	} {
		t.Run(tc.wantType, func(t *testing.T) {
			resetDB(t)
			alice := createAccount(t, "Alice")
			bob := createAccount(t, "Bob")
			seed(t, alice.ID, 500)
			tx, err := testPool.Begin(t.Context())
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			defer tx.Rollback(context.Background())

			transfer, err := moveMoney(t.Context(), db.New(tx), tc.op, alice.ID, bob.ID, 200)
			if err != nil {
				t.Fatalf("moveMoney: %v", err)
			}
			if err := tx.Commit(t.Context()); err != nil {
				t.Fatalf("commit: %v", err)
			}

			var saved, event string
			err = testPool.QueryRow(t.Context(), `
				SELECT transfers.type, events.type
				FROM transfers JOIN events ON events.transfer_id = transfers.id
				WHERE transfers.id = $1`, transfer.ID).Scan(&saved, &event)
			if err != nil {
				t.Fatalf("read types: %v", err)
			}
			if saved != tc.wantType || event != tc.wantEvent {
				t.Errorf("transfer type %q with event %q, want %q with %q", saved, event, tc.wantType, tc.wantEvent)
			}
		})
	}
}

// checkEvent checks that a transfer saved exactly one event: of the wanted type, not handled by
// the relay yet, with the transfer itself as the payload.
func checkEvent(t *testing.T, wantType string, transferID, from, to, amount int64) {
	t.Helper()
	rows, err := testPool.Query(t.Context(), "SELECT * FROM events WHERE transfer_id = $1", transferID)
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	events, err := pgx.CollectRows(rows, pgx.RowToStructByPos[db.Event])
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("transfer %d has %d events, want 1", transferID, len(events))
	}

	event := events[0]
	if event.Type != wantType+".created" {
		t.Errorf("event type = %q, want %q", event.Type, wantType+".created")
	}
	if event.ProcessedAt.Valid {
		t.Error("new event is already marked as processed")
	}
	var payload db.Transfer
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if payload.ID != transferID || payload.FromAccountID != from || payload.ToAccountID != to || payload.Amount != amount {
		t.Errorf("payload = %+v, want transfer %d of %d from %d to %d", payload, transferID, amount, from, to)
	}
	// The payload is all the merchant gets, so it has to say what happened too.
	if payload.Type != wantType {
		t.Errorf("payload type = %q, want %q", payload.Type, wantType)
	}
}

// TestMoveMoney_SavesEvent checks both ways money moves: a deposit and a merchant's transfer.
func TestMoveMoney_SavesEvent(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")

	topUp, err := commitDeposit(t, bob.ID, 500)
	if err != nil {
		t.Fatalf("deposit: %v", err)
	}
	checkEvent(t, "deposit", topUp.ID, fundingID, bob.ID, 500)

	rec := postTransfer("Bob", bob.ID, alice.ID, 200)
	checkStatus(t, rec, http.StatusCreated)
	checkEvent(t, "transfer", decode[db.Transfer](t, rec).ID, bob.ID, alice.ID, 200)
}

// TestMoveMoney_NoEventNoMoney makes saving the event fail. The money must not move either, or
// it would have moved with nothing left to tell the merchant.
func TestMoveMoney_NoEventNoMoney(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, bob.ID, 500)
	// NOT VALID skips the event that seeding saved.
	injectFault(t,
		"ALTER TABLE events ADD CONSTRAINT test_block_events CHECK (false) NOT VALID",
		"ALTER TABLE events DROP CONSTRAINT test_block_events")

	checkStatus(t, postTransfer("Bob", bob.ID, alice.ID, 200), http.StatusInternalServerError)
	if _, err := commitDeposit(t, alice.ID, 200); err == nil {
		t.Error("deposit returned no error, want the failed event")
	}

	checkBalances(t, map[int64]int64{fundingID: -500, alice.ID: 0, bob.ID: 500})
	checkLedgerClean(t)
}
