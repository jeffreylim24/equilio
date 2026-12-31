package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jeffreylim24/equilio/backend/db"
)

// claimKey reserves the merchant's idempotency key for this request. It returns false if the
// key was already used, in which case the caller should answer with replayResponse.
//
// q must be in the same transaction as the work the key protects, so a failure frees the key.
// A concurrent duplicate waits here until that transaction ends.
func claimKey(ctx context.Context, q *db.Queries, merchantID int64, op operation, key string, body any) (bool, error) {
	bodyJSON, err := json.Marshal(body)
	if err != nil {
		return false, fmt.Errorf("marshal request: %w", err)
	}
	rowsAffected, err := q.ClaimIdempotencyKey(ctx, db.ClaimIdempotencyKeyParams{
		MerchantID:     merchantID,
		IdempotencyKey: key,
		Operation:      string(op),
		RequestBody:    bodyJSON,
	})
	if err != nil {
		return false, fmt.Errorf("claim idempotency key: %w", err)
	}
	return rowsAffected == 1, nil
}

// replayResponse answers a request whose key was already used: with the saved response if the
// operation and body are the same as the first time, or with a 422 if either isn't.
func replayResponse(w http.ResponseWriter, r *http.Request, q *db.Queries, merchantID int64, op operation, key string, body any) {
	bodyJSON, err := json.Marshal(body)
	if err != nil {
		sendInternalError(w, "marshal request", err)
		return
	}
	stored, err := q.GetStoredResponse(r.Context(), db.GetStoredResponseParams{
		MerchantID:     merchantID,
		RequestBody:    bodyJSON,
		Operation:      string(op),
		IdempotencyKey: key,
	})
	if err != nil {
		sendInternalError(w, "get stored response", err)
		return
	}
	if !stored.SameRequest {
		sendError(w, http.StatusUnprocessableEntity, "idempotency key already used for a different request")
		return
	}
	sendJSON(w, int(stored.ResponseStatus.Int32), json.RawMessage(stored.ResponseBody))
}

// saveResponse stores the response with its key, for replayResponse to send to later retries.
func saveResponse(ctx context.Context, q *db.Queries, merchantID int64, key string, status int, response any) error {
	responseJSON, err := json.Marshal(response)
	if err != nil {
		return fmt.Errorf("marshal response: %w", err)
	}
	err = q.SetResponse(ctx, db.SetResponseParams{
		MerchantID:     merchantID,
		ResponseStatus: pgtype.Int4{Int32: int32(status), Valid: true},
		ResponseBody:   responseJSON,
		IdempotencyKey: key,
	})
	if err != nil {
		return fmt.Errorf("save response: %w", err)
	}
	return nil
}
