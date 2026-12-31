package main

import (
	"context"
	"fmt"
	"net/http"
	"unicode/utf8"

	"github.com/jeffreylim24/equilio/backend/db"
)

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
//   - 422: key already used for a different request
func (s *Server) handleCreateTransfer(w http.ResponseWriter, r *http.Request, merchantID int64) {
	req, err := parseTransferRequest(r)
	if err != nil {
		sendFailure(w, "create transfer", err)
		return
	}
	s.moveOnce(w, r, merchantID, opTransfer, req.IdempotencyKey, req,
		func(ctx context.Context, q *db.Queries) (db.Transfer, error) {
			return transferBetween(ctx, q, merchantID, req.FromAccountID, req.ToAccountID, req.Amount)
		})
}

// moveOnce runs move at most once per idempotency key, in one transaction with the key and the
// saved response, and answers 201 with the transfer. A used key is answered by replayResponse.
// An error from move is answered by sendFailure and leaves the key free.
func (s *Server) moveOnce(w http.ResponseWriter, r *http.Request, merchantID int64, op operation, key string, body any,
	move func(ctx context.Context, q *db.Queries) (db.Transfer, error),
) {
	label := "create " + string(op)
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		sendInternalError(w, "begin", err)
		return
	}
	defer tx.Rollback(r.Context())
	qtx := s.queries.WithTx(tx)

	claimed, err := claimKey(r.Context(), qtx, merchantID, op, key, body)
	if err != nil {
		sendInternalError(w, label, err)
		return
	}
	if !claimed {
		replayResponse(w, r, qtx, merchantID, op, key, body)
		return
	}

	transfer, err := move(r.Context(), qtx)
	if err != nil {
		sendFailure(w, label, err)
		return
	}
	if err := saveResponse(r.Context(), qtx, merchantID, key, http.StatusCreated, transfer); err != nil {
		sendInternalError(w, label, err)
		return
	}

	// Committed before responding, so a 201 always means the money moved.
	if err := tx.Commit(r.Context()); err != nil {
		sendInternalError(w, "commit", err)
		return
	}
	sendJSON(w, http.StatusCreated, transfer)
}
