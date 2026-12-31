package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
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

// clientError is a request the client got wrong: the status to answer with, and a message that
// is safe to send back.
type clientError struct {
	status int
	msg    string
}

func (e *clientError) Error() string {
	return e.msg
}

// badRequest returns the *clientError of a 400.
func badRequest(msg string) error {
	return &clientError{status: http.StatusBadRequest, msg: msg}
}

// sendFailure answers a request that failed with err: a *clientError with its own status, a
// missing account with a 404, and anything else as an internal error logged under label.
func sendFailure(w http.ResponseWriter, label string, err error) {
	var client *clientError
	var notFound *accountNotFoundError
	switch {
	case errors.As(err, &client):
		sendError(w, client.status, client.msg)
	case errors.As(err, &notFound):
		sendError(w, http.StatusNotFound, notFound.Error())
	default:
		sendInternalError(w, label, err)
	}
}

// decodeBody reads the JSON body into v.
func decodeBody(r *http.Request, v any) error {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		return badRequest("invalid JSON body")
	}
	return nil
}

// maxNameChars counts characters, not bytes, like the CHECK constraints on the name columns.
const maxNameChars = 200

// checkName validates the name of a merchant or an account.
func checkName(name string) error {
	// The DB's CHECKs are the real guarantee for blank and long names; these give a clear 400.
	if strings.TrimSpace(name) == "" {
		return badRequest("name must be non-empty")
	}
	if utf8.RuneCountInString(name) > maxNameChars {
		return badRequest(fmt.Sprintf("name must be at most %d characters", maxNameChars))
	}
	// Valid in JSON, but Postgres can't store it in text.
	if strings.ContainsRune(name, 0) {
		return badRequest("name must not contain a null character")
	}
	return nil
}

// handleCreateAccount handles POST /accounts. The body is {"name": "..."};
// it returns 201 with the new account, owned by the calling merchant. Balance
// always starts at 0: the API never creates money.
//
// Errors:
//   - 400: malformed JSON, or a name that is blank, over 200 characters or contains a null character
//   - 401: missing or invalid API key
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

// maxIdempotencyKeyBytes leaves plenty of room for a UUID or an order number, and keeps the key
// well under the size Postgres can index (about 2,700 bytes).
const maxIdempotencyKeyBytes = 255

// transferRequest is the validated input of POST /transfers.
type transferRequest struct {
	FromAccountID  int64  `json:"from_account_id"`
	ToAccountID    int64  `json:"to_account_id"`
	Amount         int64  `json:"amount"`
	IdempotencyKey string `json:"-"` // from the header, so not part of the body
}

// parseTransferRequest reads and validates the body and the Idempotency-Key header. Its
// errors are all *clientError.
func parseTransferRequest(r *http.Request) (transferRequest, error) {
	var req transferRequest
	if err := decodeBody(r, &req); err != nil {
		return req, err
	}
	if req.FromAccountID <= 0 || req.ToAccountID <= 0 {
		return req, badRequest("invalid ID")
	}
	if req.FromAccountID == req.ToAccountID {
		return req, badRequest("cannot transfer to the same account")
	}
	if req.Amount <= 0 {
		return req, badRequest("invalid amount")
	}

	req.IdempotencyKey = r.Header.Get("Idempotency-Key")
	if req.IdempotencyKey == "" {
		return req, badRequest("missing Idempotency-Key header")
	}
	if len(req.IdempotencyKey) > maxIdempotencyKeyBytes {
		return req, badRequest(fmt.Sprintf("Idempotency-Key must be at most %d bytes", maxIdempotencyKeyBytes))
	}
	// Unlike JSON text, a header can hold any bytes, and Postgres only stores valid UTF-8.
	if !utf8.ValidString(req.IdempotencyKey) {
		return req, badRequest("Idempotency-Key must be valid UTF-8")
	}
	return req, nil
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
//   - 400: bad input, or a key that is missing, too long or not valid UTF-8
//   - 401: missing or invalid API key
//   - 403: from account belongs to another merchant, or to account is the funding account
//   - 404: unknown account
//   - 409: insufficient balance
//   - 422: key already used with a different body
func (s *Server) handleCreateTransfer(w http.ResponseWriter, r *http.Request, merchantID int64) {
	req, err := parseTransferRequest(r)
	if err != nil {
		sendFailure(w, "create transfer", err)
		return
	}

	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		sendInternalError(w, "begin", err)
		return
	}
	defer tx.Rollback(r.Context())
	qtx := s.queries.WithTx(tx)

	claimed, err := claimKey(r.Context(), qtx, merchantID, req.IdempotencyKey, req)
	if err != nil {
		sendInternalError(w, "create transfer", err)
		return
	}
	if !claimed {
		replayResponse(w, r, qtx, merchantID, req.IdempotencyKey, req)
		return
	}

	// Locked so the balance check sees the committed balance, not a stale one.
	fromAccount, toAccount, err := lockAccounts(r.Context(), qtx, req.FromAccountID, req.ToAccountID)
	if err != nil {
		sendFailure(w, "create transfer", err)
		return
	}

	// Money leaves the system only on purpose, the way deposit brings it in.
	if toAccount.IsFunding {
		sendError(w, http.StatusForbidden, "cannot transfer to the funding account")
		return
	}
	// Before the balance check, so a 409 can't be used to probe someone else's balance.
	if !isOwnedBy(fromAccount, merchantID) {
		sendError(w, http.StatusForbidden, "from account belongs to another merchant")
		return
	}
	if req.Amount > fromAccount.Balance {
		sendError(w, http.StatusConflict, "insufficient balance")
		return
	}

	transfer, err := moveMoney(r.Context(), qtx, req.FromAccountID, req.ToAccountID, req.Amount)
	if err != nil {
		sendInternalError(w, "create transfer", err)
		return
	}
	if err := saveResponse(r.Context(), qtx, merchantID, req.IdempotencyKey, http.StatusCreated, transfer); err != nil {
		sendInternalError(w, "create transfer", err)
		return
	}

	// Committed before responding, so a 201 always means the money moved.
	if err := tx.Commit(r.Context()); err != nil {
		sendInternalError(w, "commit", err)
		return
	}
	sendJSON(w, http.StatusCreated, transfer)
}
