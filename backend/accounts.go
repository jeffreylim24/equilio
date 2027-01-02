package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jeffreylim24/equilio/backend/db"
)

// maxAccountsPerMerchant keeps one sign-up from filling the database, and the unpaged account
// list short.
const maxAccountsPerMerchant = 100

// openAccount creates an account unless the merchant already has as many as it may, which it
// reports as a *clientError.
func (s *Server) openAccount(ctx context.Context, merchantID int64, name string) (db.Account, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return db.Account{}, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)
	qtx := s.queries.WithTx(tx)

	// Without the lock, requests at the same time would all count the same accounts and all insert.
	if _, err := qtx.LockMerchant(ctx, merchantID); err != nil {
		return db.Account{}, fmt.Errorf("lock merchant: %w", err)
	}
	// Its own statement: one that also took the lock would count from before it waited.
	count, err := qtx.CountAccounts(ctx, merchantID)
	if err != nil {
		return db.Account{}, fmt.Errorf("count accounts: %w", err)
	}
	if count >= maxAccountsPerMerchant {
		return db.Account{}, &clientError{
			status: http.StatusConflict,
			msg:    fmt.Sprintf("a merchant can have at most %d accounts", maxAccountsPerMerchant),
		}
	}
	account, err := qtx.CreateAccount(ctx, db.CreateAccountParams{Name: name, MerchantID: merchantID})
	if err != nil {
		return db.Account{}, fmt.Errorf("insert account: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return db.Account{}, fmt.Errorf("commit: %w", err)
	}
	return account, nil
}

// handleCreateAccount handles POST /accounts. The body is {"name": "..."};
// it returns 201 with the new account, owned by the calling merchant. Balance
// always starts at 0: money comes in only through a deposit or a transfer.
//
// Errors:
//   - 400: malformed JSON, text after the JSON, or a name that is blank, over 200 characters or contains a null character
//   - 401: missing or invalid API key
//   - 409: the merchant already has 100 accounts
//   - 413: body over 64 KB
func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request, merchantID int64) {
	var req struct {
		Name string `json:"name"`
	}

	if err := decodeBody(r, &req); err != nil {
		sendFailure(w, "create account", err)
		return
	}
	if err := checkName(req.Name); err != nil {
		sendFailure(w, "create account", err)
		return
	}

	account, err := s.openAccount(r.Context(), merchantID, req.Name)
	if err != nil {
		sendFailure(w, "create account", err)
		return
	}

	sendJSON(w, http.StatusCreated, account)
}

// handleListAccounts handles GET /accounts. It returns 200 with {"data": [...]}: every account
// of the calling merchant, lowest ID first.
//
// Errors:
//   - 401: missing or invalid API key
func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request, merchantID int64) {
	accounts, err := s.queries.ListAccountsByMerchant(r.Context(), merchantID)
	if err != nil {
		sendInternalError(w, "list accounts", err)
		return
	}

	sendJSON(w, http.StatusOK, list[db.Account]{Data: accounts})
}

// findOwnAccount reads an account for the merchant that owns it. An unknown account, or one that
// isn't theirs, is a *clientError. The funding account has no owner, so it is nobody's to read.
func findOwnAccount(ctx context.Context, q *db.Queries, accountID, merchantID int64) (db.Account, error) {
	account, err := q.GetAccountByID(ctx, accountID)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Account{}, &clientError{status: http.StatusNotFound, msg: fmt.Sprintf("account %d not found", accountID)}
	}
	if err != nil {
		return db.Account{}, fmt.Errorf("get account: %w", err)
	}
	if err := checkOwner(account, merchantID); err != nil {
		return db.Account{}, err
	}
	return account, nil
}

// handleGetAccountByID handles GET /accounts/{id}. It returns 200 with the
// account to the merchant that owns it.
//
// Errors:
//   - 400: id is not a positive integer
//   - 401: missing or invalid API key
//   - 403: account belongs to another merchant
//   - 404: unknown account
func (s *Server) handleGetAccountByID(w http.ResponseWriter, r *http.Request, merchantID int64) {
	accountID, err := parsePathID(r)
	if err != nil {
		sendFailure(w, "get account", err)
		return
	}
	account, err := findOwnAccount(r.Context(), s.queries, accountID, merchantID)
	if err != nil {
		sendFailure(w, "get account", err)
		return
	}

	sendJSON(w, http.StatusOK, account)
}

// handleListEntries handles GET /accounts/{id}/entries. It returns 200 with
// {"data": [...], "has_more": bool}: the account's ledger entries, newest first, each with the
// type of its transfer and the account on the other side. ?limit= sets the page size, and
// ?before= takes an entry ID and returns only older entries.
//
// Errors:
//   - 400: id is not a positive integer, limit is not from 1 to 100, or before is not a positive integer
//   - 401: missing or invalid API key
//   - 403: account belongs to another merchant
//   - 404: unknown account
func (s *Server) handleListEntries(w http.ResponseWriter, r *http.Request, merchantID int64) {
	accountID, err := parsePathID(r)
	if err != nil {
		sendFailure(w, "list entries", err)
		return
	}
	requested, err := parsePage(r)
	if err != nil {
		sendFailure(w, "list entries", err)
		return
	}
	if _, err := findOwnAccount(r.Context(), s.queries, accountID, merchantID); err != nil {
		sendFailure(w, "list entries", err)
		return
	}

	entries, err := s.queries.ListEntriesByAccount(r.Context(), db.ListEntriesByAccountParams{
		AccountID: accountID,
		Before:    requested.before,
		MaxRows:   requested.limit + 1, // see newPagedList
	})
	if err != nil {
		sendInternalError(w, "list entries", err)
		return
	}

	sendJSON(w, http.StatusOK, newPagedList(entries, requested.limit))
}
