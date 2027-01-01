package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jeffreylim24/equilio/backend/db"
)

// deliveryStatuses are the values of ?status=, the same as the status_valid constraint allows.
var deliveryStatuses = []string{"pending", "processing", "delivered", "failed", "canceled"}

// parseStatusFilter reads the status query parameter, which is null if absent. One that is present
// but empty is refused, like an empty limit or before. Its error is a *clientError.
func parseStatusFilter(r *http.Request) (pgtype.Text, error) {
	query := r.URL.Query()
	if !query.Has("status") {
		return pgtype.Text{}, nil
	}
	status := query.Get("status")
	if !slices.Contains(deliveryStatuses, status) {
		return pgtype.Text{}, badRequest("status must be one of " + strings.Join(deliveryStatuses, ", "))
	}
	return pgtype.Text{String: status, Valid: true}, nil
}

// handleListDeliveries handles GET /deliveries. It returns 200 with {"data": [...], "has_more":
// bool}: the deliveries to the calling merchant's URLs, also those switched off, newest first.
// ?status= keeps only those with that status, ?limit= sets the page size, and ?before= takes a
// delivery ID and returns only older ones. next_attempt_at is null unless the status is pending.
//
// Errors:
//   - 400: unknown or empty status, limit is not from 1 to 100, or before is not a positive integer
//   - 401: missing or invalid API key
func (s *Server) handleListDeliveries(w http.ResponseWriter, r *http.Request, merchantID int64) {
	status, err := parseStatusFilter(r)
	if err != nil {
		sendFailure(w, "list deliveries", err)
		return
	}
	requested, err := parsePage(r)
	if err != nil {
		sendFailure(w, "list deliveries", err)
		return
	}

	deliveries, err := s.queries.ListDeliveries(r.Context(), db.ListDeliveriesParams{
		MerchantID: merchantID,
		Status:     status,
		Before:     requested.before,
		MaxRows:    requested.limit + 1, // see newPagedList
	})
	if err != nil {
		sendInternalError(w, "list deliveries", err)
		return
	}

	sendJSON(w, http.StatusOK, newPagedList(deliveries, requested.limit))
}

// findOwnDelivery reads a delivery for the merchant whose URL it goes to. An unknown delivery, or
// one to another merchant's URL, is a *clientError, even if the merchant was part of the transfer.
func findOwnDelivery(ctx context.Context, q *db.Queries, deliveryID, merchantID int64) (db.GetDeliveryRow, error) {
	delivery, err := q.GetDelivery(ctx, deliveryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.GetDeliveryRow{}, &clientError{status: http.StatusNotFound, msg: fmt.Sprintf("delivery %d not found", deliveryID)}
	}
	if err != nil {
		return db.GetDeliveryRow{}, fmt.Errorf("get delivery: %w", err)
	}
	if delivery.MerchantID != merchantID {
		return db.GetDeliveryRow{}, &clientError{status: http.StatusForbidden, msg: "delivery belongs to another merchant"}
	}
	return delivery, nil
}

// deliveryWithHistory is the JSON body of GET /deliveries/{id}: the fields a list shows, the event as
// the merchant receives it, and the attempts so far.
type deliveryWithHistory struct {
	db.ListDeliveriesRow
	Event          webhookBody                  `json:"event"`
	AttemptHistory []db.ListDeliveryAttemptsRow `json:"attempt_history"`
}

// newDeliveryWithHistory copies the fields one by one, so that what GetDelivery reads for our own
// use, like the merchant's ID, isn't shown.
func newDeliveryWithHistory(delivery db.GetDeliveryRow, attempts []db.ListDeliveryAttemptsRow) deliveryWithHistory {
	return deliveryWithHistory{
		ListDeliveriesRow: db.ListDeliveriesRow{
			ID:                delivery.ID,
			EventID:           delivery.EventID,
			EventType:         delivery.EventType,
			WebhookEndpointID: delivery.WebhookEndpointID,
			Url:               delivery.Url,
			Status:            delivery.Status,
			Attempts:          delivery.Attempts,
			NextAttemptAt:     delivery.NextAttemptAt,
			CreatedAt:         delivery.CreatedAt,
		},
		Event:          webhookBody{ID: delivery.EventID, Type: delivery.EventType, Data: delivery.Payload},
		AttemptHistory: attempts,
	}
}

// handleGetDelivery handles GET /deliveries/{id}. It returns 200 with the delivery, its event and
// its attempt_history, first attempt first. An attempt's http_status is null if there was no answer, or
// none that could be read, and its error is null if it succeeded. An attempt that a crash or a
// switched-off URL cut short is counted in attempts but not listed.
//
// Errors:
//   - 400: id is not a positive integer
//   - 401: missing or invalid API key
//   - 403: the delivery goes to another merchant's URL
//   - 404: unknown delivery
func (s *Server) handleGetDelivery(w http.ResponseWriter, r *http.Request, merchantID int64) {
	deliveryID, err := parsePathID(r)
	if err != nil {
		sendFailure(w, "get delivery", err)
		return
	}
	delivery, err := findOwnDelivery(r.Context(), s.queries, deliveryID, merchantID)
	if err != nil {
		sendFailure(w, "get delivery", err)
		return
	}
	// A worker can finish an attempt between the two reads. The history is then one ahead of the
	// status, which the next request puts right.
	attempts, err := s.queries.ListDeliveryAttempts(r.Context(), deliveryID)
	if err != nil {
		sendInternalError(w, "list delivery's attempts", err)
		return
	}

	sendJSON(w, http.StatusOK, newDeliveryWithHistory(delivery, attempts))
}
