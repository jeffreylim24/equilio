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
// account to the merchant that owns it.
//
// Errors:
//   - 400: id is not a positive integer
//   - 401: missing or invalid API key
//   - 403: account belongs to another merchant
//   - 404: unknown account
func (s *Server) handleGetAccountByID(w http.ResponseWriter, r *http.Request, merchantID int64) {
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
	if !account.MerchantID.Valid || account.MerchantID.Int64 != merchantID {
		sendError(w, http.StatusForbidden, "account belongs to another merchant")
		return
	}

	sendJSON(w, http.StatusOK, account)
}

// handleCreateTransfer handles POST /transfers: it moves amount cents between two
// accounts and returns 201 with the transfer. The body is
// {"from_account_id": 1, "to_account_id": 2, "amount": 500}.
//
// The Idempotency-Key header is required. A retry with the same key and body gets the
// original response without moving money again. Keys are per merchant, so two merchants can
// use the same one.
//
// Errors:
//   - 400: bad input or missing key
//   - 401: missing or invalid API key
//   - 403: from account belongs to another merchant
//   - 404: unknown account
//   - 409: insufficient balance
//   - 422: key already used with a different body
func (s *Server) handleCreateTransfer(w http.ResponseWriter, r *http.Request, merchantID int64) {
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
		MerchantID:     merchantID,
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
			MerchantID:     merchantID,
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

	// Locked so the balance check sees the committed balance, not a stale one.
	fromAccount, err := lockAccounts(r.Context(), qtx, req.FromAccountID, req.ToAccountID)
	var notFound *accountNotFoundError
	if errors.As(err, &notFound) {
		sendError(w, http.StatusNotFound, notFound.Error())
		return
	}
	if err != nil {
		sendInternalError(w, "lock accounts", err)
		return
	}

	// Before the balance check, so a 409 can't be used to probe someone else's balance.
	// Valid is false for the funding account, which has no owner; its Int64 would read as 0.
	if !fromAccount.MerchantID.Valid || fromAccount.MerchantID.Int64 != merchantID {
		sendError(w, http.StatusForbidden, "from account belongs to another merchant")
		return
	}
	if req.Amount > fromAccount.Balance {
		sendError(w, http.StatusConflict, "insufficient balance")
		return
	}

	transfer, err := moveMoney(r.Context(), qtx, req.FromAccountID, req.ToAccountID, req.Amount)
	if err != nil {
		sendInternalError(w, "move money", err)
		return
	}

	transferJSON, err := json.Marshal(transfer)
	if err != nil {
		sendInternalError(w, "marshal transfer", err)
		return
	}

	err = qtx.SetResponse(r.Context(), db.SetResponseParams{
		MerchantID:     merchantID,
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
