package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jeffreylim24/equilio/backend/db"
)

// operation is the kind of money movement. It is saved on the transfer and on the idempotency
// key, and names the event.
type operation string

const (
	opTransfer   operation = "transfer"
	opDeposit    operation = "deposit"
	opWithdrawal operation = "withdrawal"
)

// accountNotFoundError says which side of a transfer names an account that doesn't exist.
type accountNotFoundError struct {
	side string // "from" or "to"
	id   int64
}

func (e *accountNotFoundError) Error() string {
	return fmt.Sprintf("%s account %d not found", e.side, e.id)
}

// lockAccounts locks both accounts of a transfer until q's transaction ends and returns them.
// A missing account gives an *accountNotFoundError.
func lockAccounts(ctx context.Context, q *db.Queries, fromID, toID int64) (from, to db.Account, err error) {
	lock := func(id int64, side string) (db.Account, error) {
		acc, err := q.GetAccountByIDForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return acc, &accountNotFoundError{side: side, id: id}
		}
		if err != nil {
			return acc, fmt.Errorf("lock %s account: %w", side, err)
		}
		return acc, nil
	}

	// Lower ID first: every transfer takes the locks in the same order, so opposite-direction
	// transfers can't deadlock. Each error is checked before the next read, because after a
	// failed statement the transaction is aborted and a second read would only report 25P02.
	if fromID < toID {
		if from, err = lock(fromID, "from"); err != nil {
			return from, to, err
		}
		to, err = lock(toID, "to")
		return from, to, err
	}
	if to, err = lock(toID, "to"); err != nil {
		return from, to, err
	}
	from, err = lock(fromID, "from")
	return from, to, err
}

// moveMoney updates both balances, records the transfer with its two ledger entries, and saves
// the event that merchants will be told about.
//
// q must be in a transaction that has locked both accounts, and the caller must already
// have checked that the from account may send this amount.
func moveMoney(ctx context.Context, q *db.Queries, op operation, fromID, toID, amount int64) (db.Transfer, error) {
	if _, err := q.DeductAccountBalance(ctx, db.DeductAccountBalanceParams{Amount: amount, ID: fromID}); err != nil {
		return db.Transfer{}, fmt.Errorf("deduct balance: %w", err)
	}
	if _, err := q.AddAccountBalance(ctx, db.AddAccountBalanceParams{Amount: amount, ID: toID}); err != nil {
		return db.Transfer{}, fmt.Errorf("add balance: %w", err)
	}

	transfer, err := q.CreateNewTransfer(ctx, db.CreateNewTransferParams{
		FromAccountID: fromID,
		ToAccountID:   toID,
		Amount:        amount,
		Type:          string(op),
	})
	if err != nil {
		return db.Transfer{}, fmt.Errorf("create transfer: %w", err)
	}

	if _, err := q.CreateEntry(ctx, db.CreateEntryParams{TransferID: transfer.ID, AccountID: fromID, Amount: -amount}); err != nil {
		return db.Transfer{}, fmt.Errorf("create from entry: %w", err)
	}
	if _, err := q.CreateEntry(ctx, db.CreateEntryParams{TransferID: transfer.ID, AccountID: toID, Amount: amount}); err != nil {
		return db.Transfer{}, fmt.Errorf("create to entry: %w", err)
	}

	if err := saveEvent(ctx, q, transfer); err != nil {
		return db.Transfer{}, err
	}
	return transfer, nil
}

// saveEvent saves the event for a transfer, named after its type, such as deposit.created. q must
// be in the transfer's transaction, so that both are saved or neither is.
func saveEvent(ctx context.Context, q *db.Queries, transfer db.Transfer) error {
	payload, err := json.Marshal(transfer)
	if err != nil {
		return fmt.Errorf("marshal transfer: %w", err)
	}
	err = q.CreateEvent(ctx, db.CreateEventParams{
		TransferID: transfer.ID,
		Type:       transfer.Type + ".created",
		Payload:    payload,
	})
	if err != nil {
		return fmt.Errorf("create event: %w", err)
	}
	return nil
}

// transferBetween moves amount cents from one account to another on behalf of the merchant, who
// must own the from account. It refuses with a *clientError or an *accountNotFoundError.
//
// q must be in a transaction, which the caller commits.
func transferBetween(ctx context.Context, q *db.Queries, merchantID, fromID, toID, amount int64) (db.Transfer, error) {
	// Locked so the balance check sees the committed balance, not a stale one.
	from, to, err := lockAccounts(ctx, q, fromID, toID)
	if err != nil {
		return db.Transfer{}, err
	}

	// Money must not leave the system as a payment.
	if to.IsFunding {
		return db.Transfer{}, &clientError{status: http.StatusForbidden, msg: "cannot transfer to the funding account"}
	}
	// Before the balance check, so a 409 can't be used to probe someone else's balance.
	if !isOwnedBy(from, merchantID) {
		return db.Transfer{}, &clientError{status: http.StatusForbidden, msg: "from account belongs to another merchant"}
	}
	if amount > from.Balance {
		return db.Transfer{}, &clientError{status: http.StatusConflict, msg: "insufficient balance"}
	}
	return moveMoney(ctx, q, opTransfer, fromID, toID, amount)
}

// checkTestAccount refuses, with a *clientError, to move simulated money in or out of an account
// that the merchant doesn't own. The funding account has no owner, so it is always refused.
func checkTestAccount(account db.Account, merchantID int64) error {
	if !isOwnedBy(account, merchantID) {
		return &clientError{status: http.StatusForbidden, msg: "account belongs to another merchant"}
	}
	return nil
}

// deposit brings amount cents into the system: a transfer from the funding account to
// accountID, which the merchant must own. It has no balance check, because the funding account
// may go negative. It refuses with a *clientError or an *accountNotFoundError.
//
// q must be in a transaction, which the caller commits. It creates money and is not idempotent
// by itself: calling it twice deposits twice.
func deposit(ctx context.Context, q *db.Queries, merchantID, accountID, amount int64) (db.Transfer, error) {
	fundingID, err := q.GetFundingAccountID(ctx)
	if err != nil {
		return db.Transfer{}, fmt.Errorf("get funding account: %w", err)
	}
	_, account, err := lockAccounts(ctx, q, fundingID, accountID)
	if err != nil {
		return db.Transfer{}, err
	}
	if err := checkTestAccount(account, merchantID); err != nil {
		return db.Transfer{}, err
	}
	return moveMoney(ctx, q, opDeposit, fundingID, accountID, amount)
}

// withdraw takes amount cents out of the system: a transfer from accountID, which the merchant
// must own, to the funding account. It refuses with a *clientError or an *accountNotFoundError.
//
// q must be in a transaction, which the caller commits. It is not idempotent by itself.
func withdraw(ctx context.Context, q *db.Queries, merchantID, accountID, amount int64) (db.Transfer, error) {
	fundingID, err := q.GetFundingAccountID(ctx)
	if err != nil {
		return db.Transfer{}, fmt.Errorf("get funding account: %w", err)
	}
	// Locked so the balance check sees the committed balance, not a stale one.
	account, _, err := lockAccounts(ctx, q, accountID, fundingID)
	if err != nil {
		return db.Transfer{}, err
	}
	// Before the balance check, so a 409 can't be used to probe someone else's balance.
	if err := checkTestAccount(account, merchantID); err != nil {
		return db.Transfer{}, err
	}
	if amount > account.Balance {
		return db.Transfer{}, &clientError{status: http.StatusConflict, msg: "insufficient balance"}
	}
	return moveMoney(ctx, q, opWithdrawal, accountID, fundingID, amount)
}
