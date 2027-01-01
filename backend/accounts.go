package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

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
//   - 400: malformed JSON, or a name that is blank, over 200 characters or contains a null character
//   - 401: missing or invalid API key
//   - 409: the merchant already has 100 accounts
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

// handleGetAccountByID handles GET /accounts/{id}. It returns 200 with the
// account to the merchant that owns it.
//
// Errors:
//   - 400: id is not a positive integer
//   - 401: missing or invalid API key
//   - 403: account belongs to another merchant
//   - 404: unknown account
func (s *Server) handleGetAccountByID(w http.ResponseWriter, r *http.Request, merchantID int64) {
	accountID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || accountID <= 0 {
		sendError(w, http.StatusBadRequest, "invalid ID")
		return
	}

	account, err := s.queries.GetAccountByID(r.Context(), accountID)
	if errors.Is(err, pgx.ErrNoRows) {
		sendError(w, http.StatusNotFound, fmt.Sprintf("account %d not found", accountID))
		return
	}
	if err != nil {
		sendInternalError(w, "get account by ID", err)
		return
	}
	if !isOwnedBy(account, merchantID) {
		sendError(w, http.StatusForbidden, "account belongs to another merchant")
		return
	}

	sendJSON(w, http.StatusOK, account)
}
