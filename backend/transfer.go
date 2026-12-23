package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jeffreylim24/equilio/backend/db"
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

// moveMoney updates both balances and records the transfer with its two ledger entries.
// q must be in a transaction that has locked both accounts, and the caller must already
// have checked that the from account may send this amount.
func moveMoney(ctx context.Context, q *db.Queries, fromID, toID, amount int64) (db.Transfer, error) {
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
	return transfer, nil
}

// deposit brings amount cents into the system: a transfer from the funding account to
// accountID. It has no balance check, because the funding account may go negative.
//
// It must never be reachable by merchants, since it creates money. It is not idempotent:
// calling it twice deposits twice.
func deposit(ctx context.Context, pool *pgxpool.Pool, accountID, amount int64) (db.Transfer, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return db.Transfer{}, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)

	fundingID, err := q.GetFundingAccountID(ctx)
	if err != nil {
		return db.Transfer{}, fmt.Errorf("get funding account: %w", err)
	}
	if _, _, err := lockAccounts(ctx, q, fundingID, accountID); err != nil {
		return db.Transfer{}, err
	}
	transfer, err := moveMoney(ctx, q, fundingID, accountID, amount)
	if err != nil {
		return db.Transfer{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return db.Transfer{}, fmt.Errorf("commit: %w", err)
	}
	return transfer, nil
}
