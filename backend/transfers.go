package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jeffreylim24/equilio/backend/db"
)

// maxIdempotencyKeyBytes leaves plenty of room for a UUID or an order number, and keeps the key
// well under the size Postgres can index (about 2,700 bytes).
const maxIdempotencyKeyBytes = 255

// maxTestAmount is the most one simulated deposit or withdrawal can move, in cents (10,000 SGD).
//
// The funding account's balance is minus the sum of all merchants' money, so it is the first to
// reach the limit of a BIGINT, about 9.2 * 10^18. Without a maximum, one huge deposit could use up
// that room and block deposits for everyone. With this one it takes over 9 trillion deposits. The
// exact figure is a choice: plenty for trying things out.
const maxTestAmount = 1_000_000

// transferRequest is the validated input of POST /transfers.
type transferRequest struct {
	FromAccountID  int64  `json:"from_account_id"`
	ToAccountID    int64  `json:"to_account_id"`
	Amount         int64  `json:"amount"`
	IdempotencyKey string `json:"-"` // from the header, so not part of the body
}

// testMoneyRequest is the validated input of POST /test/deposits and POST /test/withdrawals.
type testMoneyRequest struct {
	AccountID      int64  `json:"account_id"`
	Amount         int64  `json:"amount"`
	IdempotencyKey string `json:"-"`
}

// parseIdempotencyKey reads and validates the Idempotency-Key header. Its errors are all
// *clientError.
func parseIdempotencyKey(r *http.Request) (string, error) {
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		return "", badRequest("missing Idempotency-Key header")
	}
	if len(key) > maxIdempotencyKeyBytes {
		return "", badRequest(fmt.Sprintf("Idempotency-Key must be at most %d bytes", maxIdempotencyKeyBytes))
	}
	// Unlike JSON text, a header can hold any bytes, and Postgres only stores valid UTF-8.
	if !utf8.ValidString(key) {
		return "", badRequest("Idempotency-Key must be valid UTF-8")
	}
	return key, nil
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

	key, err := parseIdempotencyKey(r)
	req.IdempotencyKey = key
	return req, err
}

// parseTestMoneyRequest reads and validates the body and the Idempotency-Key header. Its errors
// are all *clientError.
func parseTestMoneyRequest(r *http.Request) (testMoneyRequest, error) {
	var req testMoneyRequest
	if err := decodeBody(r, &req); err != nil {
		return req, err
	}
	if req.AccountID <= 0 {
		return req, badRequest("invalid ID")
	}
	if req.Amount <= 0 || req.Amount > maxTestAmount {
		return req, badRequest(fmt.Sprintf("amount must be from 1 to %d cents", maxTestAmount))
	}
	key, err := parseIdempotencyKey(r)
	req.IdempotencyKey = key
	return req, err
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
//   - 400: bad input (also text after the JSON), or a key that is missing, too long or not valid UTF-8
//   - 401: missing or invalid API key
//   - 403: from account belongs to another merchant, or to account is the funding account
//   - 404: unknown account
//   - 409: insufficient balance
//   - 413: body over 64 KB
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

// handleCreateTestDeposit handles POST /test/deposits: it puts amount cents of simulated money
// into one of the merchant's accounts and returns 201 with the transfer from the funding account.
// The body is {"account_id": 2, "amount": 500}.
//
// The Idempotency-Key header works as it does for POST /transfers.
//
// Errors:
//   - 400: bad input (also text after the JSON), an amount over maxTestAmount, or a key that is missing, too long or not valid UTF-8
//   - 401: missing or invalid API key
//   - 403: account belongs to another merchant, or is the funding account
//   - 404: unknown account
//   - 413: body over 64 KB
//   - 422: key already used for a different request
func (s *Server) handleCreateTestDeposit(w http.ResponseWriter, r *http.Request, merchantID int64) {
	s.createTestMoney(w, r, merchantID, opDeposit, deposit)
}

// handleCreateTestWithdrawal handles POST /test/withdrawals: it takes amount cents of simulated
// money out of one of the merchant's accounts and returns 201 with the transfer to the funding
// account. The body is {"account_id": 2, "amount": 500}.
//
// The Idempotency-Key header works as it does for POST /transfers.
//
// Errors:
//   - 400: bad input (also text after the JSON), an amount over maxTestAmount, or a key that is missing, too long or not valid UTF-8
//   - 401: missing or invalid API key
//   - 403: account belongs to another merchant, or is the funding account
//   - 404: unknown account
//   - 409: insufficient balance
//   - 413: body over 64 KB
//   - 422: key already used for a different request
func (s *Server) handleCreateTestWithdrawal(w http.ResponseWriter, r *http.Request, merchantID int64) {
	s.createTestMoney(w, r, merchantID, opWithdrawal, withdraw)
}

// createTestMoney answers a request for either test endpoint, which differ only in the operation
// and in the function that moves the money.
func (s *Server) createTestMoney(w http.ResponseWriter, r *http.Request, merchantID int64, op operation,
	move func(ctx context.Context, q *db.Queries, merchantID, accountID, amount int64) (db.Transfer, error),
) {
	req, err := parseTestMoneyRequest(r)
	if err != nil {
		sendFailure(w, "create "+string(op), err)
		return
	}
	s.moveOnce(w, r, merchantID, op, req.IdempotencyKey, req,
		func(ctx context.Context, q *db.Queries) (db.Transfer, error) {
			return move(ctx, q, merchantID, req.AccountID, req.Amount)
		})
}

// transferWithEntries is the JSON body of GET /transfers/{id}: the transfer's own fields, and the
// two ledger entries it wrote.
type transferWithEntries struct {
	db.Transfer
	Entries []db.ListEntriesByTransferRow `json:"entries"`
}

// findOwnTransfer reads a transfer for a merchant that owns one of its two accounts. An unknown
// transfer, or one between other merchants' accounts, is a *clientError.
func findOwnTransfer(ctx context.Context, q *db.Queries, transferID, merchantID int64) (db.Transfer, error) {
	transfer, err := q.GetTransferByID(ctx, transferID)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Transfer{}, &clientError{status: http.StatusNotFound, msg: fmt.Sprintf("transfer %d not found", transferID)}
	}
	if err != nil {
		return db.Transfer{}, fmt.Errorf("get transfer: %w", err)
	}

	for _, accountID := range []int64{transfer.FromAccountID, transfer.ToAccountID} {
		account, err := q.GetAccountByID(ctx, accountID)
		if err != nil {
			return db.Transfer{}, fmt.Errorf("get account: %w", err)
		}
		if isOwnedBy(account, merchantID) {
			return transfer, nil
		}
	}
	return db.Transfer{}, &clientError{status: http.StatusForbidden, msg: "transfer belongs to another merchant"}
}

// handleGetTransfer handles GET /transfers/{id}. It returns 200 with the transfer and its ledger
// entries, the sending side first, to the merchant on either side.
//
// Errors:
//   - 400: id is not a positive integer
//   - 401: missing or invalid API key
//   - 403: both accounts belong to other merchants (or are the funding account)
//   - 404: unknown transfer
func (s *Server) handleGetTransfer(w http.ResponseWriter, r *http.Request, merchantID int64) {
	transferID, err := parsePathID(r)
	if err != nil {
		sendFailure(w, "get transfer", err)
		return
	}
	transfer, err := findOwnTransfer(r.Context(), s.queries, transferID, merchantID)
	if err != nil {
		sendFailure(w, "get transfer", err)
		return
	}
	entries, err := s.queries.ListEntriesByTransfer(r.Context(), transferID)
	if err != nil {
		sendInternalError(w, "list transfer's entries", err)
		return
	}

	sendJSON(w, http.StatusOK, transferWithEntries{Transfer: transfer, Entries: entries})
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
