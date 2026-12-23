package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jeffreylim24/equilio/backend/db"
)

// Server holds the dependencies shared by the HTTP handlers.
type Server struct {
	queries *db.Queries
	pool    *pgxpool.Pool
}

// sendJSON writes v as a JSON response with the given status code.
func sendJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json") // must come before WriteHeader
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		// The status is already sent, so all we can do is log.
		log.Printf("encode response: %v", err)
	}
}

// sendError writes {"error": msg} with the given status code.
func sendError(w http.ResponseWriter, status int, msg string) {
	sendJSON(w, status, map[string]string{"error": msg})
}

// sendInternalError logs err with a label saying where it happened and sends a
// generic 500. The real error never goes to the client: it can expose SQL details.
func sendInternalError(w http.ResponseWriter, label string, err error) {
	log.Printf("%s: %v", label, err)
	sendError(w, http.StatusInternalServerError, "internal error")
}

// handleCreateAccount handles POST /accounts. The body is {"name": "..."};
// it returns 201 with the new account, owned by the calling merchant. Balance
// always starts at 0: the API never creates money.
func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request, merchantID int64) {
	var req struct {
		Name string `json:"name"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	// The DB's name_not_blank CHECK is the real guarantee; this gives a clear 400.
	if strings.TrimSpace(req.Name) == "" {
		sendError(w, http.StatusBadRequest, "name must be non-empty")
		return
	}

	account, err := s.queries.CreateAccount(r.Context(), db.CreateAccountParams{
		Name:       req.Name,
		MerchantID: merchantID,
	})
	if err != nil {
		sendInternalError(w, "create account", err)
		return
	}

	sendJSON(w, http.StatusCreated, account)
}

// handleGetAccountByID handles GET /accounts/{id}. It returns 200 with the
// account, 400 if id is not a positive integer, or 404 if no account has it.
func (s *Server) handleGetAccountByID(w http.ResponseWriter, r *http.Request) {
	raw := r.PathValue("id")
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		sendError(w, http.StatusBadRequest, "invalid ID")
		return
	}

	account, err := s.queries.GetAccountByID(r.Context(), n)
	if errors.Is(err, pgx.ErrNoRows) {
		sendError(w, http.StatusNotFound, fmt.Sprintf("account %d not found", n))
		return
	}
	if err != nil {
		sendInternalError(w, "get account by ID", err)
		return
	}

	sendJSON(w, http.StatusOK, account)
}

// handleCreateTransfer handles POST /transfers: it moves amount cents between two
// accounts and returns 201 with the transfer. The body is
// {"from_account_id": 1, "to_account_id": 2, "amount": 500}.
//
// The Idempotency-Key header is required. A retry with the same key and body gets the
// original response without moving money again.
//
// Errors:
//   - 400: bad input or missing key
//   - 404: unknown account
//   - 409: insufficient balance
//   - 422: key already used with a different body
func (s *Server) handleCreateTransfer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		FromAccountID int64 `json:"from_account_id"`
		ToAccountID   int64 `json:"to_account_id"`
		Amount        int64 `json:"amount"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.FromAccountID <= 0 || req.ToAccountID <= 0 {
		sendError(w, http.StatusBadRequest, "invalid ID")
		return
	}
	if req.FromAccountID == req.ToAccountID {
		sendError(w, http.StatusBadRequest, "cannot transfer to the same account")
		return
	}
	if req.Amount <= 0 {
		sendError(w, http.StatusBadRequest, "invalid amount")
		return
	}

	idempotencyKey := r.Header.Get("Idempotency-Key")
	if idempotencyKey == "" {
		sendError(w, http.StatusBadRequest, "missing Idempotency-Key header")
		return
	}
	requestBodyJSON, err := json.Marshal(req)
	if err != nil {
		sendInternalError(w, "marshal request", err)
		return
	}

	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		sendInternalError(w, "begin", err)
		return
	}
	defer tx.Rollback(r.Context())
	qtx := s.queries.WithTx(tx)

	rowsAffected, err := qtx.ClaimIdempotencyKey(r.Context(), db.ClaimIdempotencyKeyParams{
		IdempotencyKey: idempotencyKey,
		RequestBody:    requestBodyJSON,
	})
	if err != nil {
		sendInternalError(w, "claim idempotency key", err)
		return
	}
	if rowsAffected == 0 {
		// Idempotency Key is already claimed
		storedResponse, err := qtx.GetStoredResponse(r.Context(), db.GetStoredResponseParams{
			RequestBody:    requestBodyJSON,
			IdempotencyKey: idempotencyKey,
		})
		if err != nil {
			sendInternalError(w, "get stored response", err)
			return
		}
		if !storedResponse.SameBody {
			sendError(w, http.StatusUnprocessableEntity, "different request body with same idempotency key")
			return
		}
		sendJSON(w, int(storedResponse.ResponseStatus.Int32), json.RawMessage(storedResponse.ResponseBody))
		return
	}

	// getAccountForUpdate sends the 404 or 500 itself, so on false the caller just returns.
	// Each read is checked before the next one runs: after a failed statement the
	// transaction is aborted and a second read would only report 25P02.
	getAccountForUpdate := func(id int64, side string) (db.Account, bool) {
		acc, err := qtx.GetAccountByIDForUpdate(r.Context(), id)
		if errors.Is(err, pgx.ErrNoRows) {
			sendError(w, http.StatusNotFound, fmt.Sprintf("%s account %d not found", side, id))
			return acc, false
		}
		if err != nil {
			sendInternalError(w, "get "+side+" account", err)
			return acc, false
		}
		return acc, true
	}

	// Both rows are locked so the balance check sees the committed balance, not a stale one.
	// Lower ID first: every transfer takes the locks in the same order, so opposite-direction
	// transfers can't deadlock.
	var fromAccount db.Account
	var ok bool
	if req.FromAccountID < req.ToAccountID {
		if fromAccount, ok = getAccountForUpdate(req.FromAccountID, "from"); !ok {
			return
		}
		if _, ok = getAccountForUpdate(req.ToAccountID, "to"); !ok {
			return
		}
	} else {
		if _, ok = getAccountForUpdate(req.ToAccountID, "to"); !ok {
			return
		}
		if fromAccount, ok = getAccountForUpdate(req.FromAccountID, "from"); !ok {
			return
		}
	}
	if !fromAccount.IsFunding && req.Amount > fromAccount.Balance {
		sendError(w, http.StatusConflict, "insufficient balance")
		return
	}

	_, err = qtx.DeductAccountBalance(r.Context(), db.DeductAccountBalanceParams{
		Amount: req.Amount,
		ID:     req.FromAccountID,
	})
	if err != nil {
		sendInternalError(w, "deduct balance", err)
		return
	}

	_, err = qtx.AddAccountBalance(r.Context(), db.AddAccountBalanceParams{
		Amount: req.Amount,
		ID:     req.ToAccountID,
	})
	if err != nil {
		sendInternalError(w, "add balance", err)
		return
	}

	transfer, err := qtx.CreateNewTransfer(r.Context(), db.CreateNewTransferParams{
		FromAccountID: req.FromAccountID,
		ToAccountID:   req.ToAccountID,
		Amount:        req.Amount,
	})
	if err != nil {
		sendInternalError(w, "create new transfer", err)
		return
	}

	_, err = qtx.CreateEntry(r.Context(), db.CreateEntryParams{
		TransferID: transfer.ID,
		AccountID:  transfer.FromAccountID,
		Amount:     -req.Amount,
	})
	if err != nil {
		sendInternalError(w, "create from entry", err)
		return
	}
	_, err = qtx.CreateEntry(r.Context(), db.CreateEntryParams{
		TransferID: transfer.ID,
		AccountID:  transfer.ToAccountID,
		Amount:     req.Amount,
	})
	if err != nil {
		sendInternalError(w, "create to entry", err)
		return
	}

	transferJSON, err := json.Marshal(transfer)
	if err != nil {
		sendInternalError(w, "marshal transfer", err)
		return
	}

	err = qtx.SetResponse(r.Context(), db.SetResponseParams{
		ResponseStatus: pgtype.Int4{Int32: http.StatusCreated, Valid: true},
		ResponseBody:   transferJSON,
		IdempotencyKey: idempotencyKey,
	})
	if err != nil {
		sendInternalError(w, "set response", err)
		return
	}

	if err := tx.Commit(r.Context()); err != nil {
		sendInternalError(w, "commit", err)
		return
	}
	sendJSON(w, http.StatusCreated, transfer)
}
