package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jeffreylim24/equilio/backend/db"
)

const (
	// maxEndpointsPerMerchant bounds how many webhooks one payment can set off, and keeps the
	// unpaged list short.
	maxEndpointsPerMerchant = 3
	maxURLBytes             = 2048
)

// checkWebhookURL says, with a *clientError, why a URL can't receive webhooks. devMode allows
// http, any port and private addresses, for a server on this machine.
//
// A hostname that points to a private address passes: where a name points can change at any time,
// so the webhook client checks the address when it connects.
func checkWebhookURL(raw string, devMode bool) error {
	parsed, err := parseASCIIURL(raw)
	if err != nil {
		return err
	}
	if parsed.Scheme != "https" && (parsed.Scheme != "http" || !devMode) {
		return badRequest("url must start with https://")
	}
	if parsed.Hostname() == "" {
		return badRequest("url must have a host")
	}
	if parsed.User != nil {
		return badRequest("url must not contain a username or password")
	}
	if devMode {
		return nil
	}
	return checkPublicTarget(parsed)
}

// parseASCIIURL parses a URL of at most maxURLBytes ASCII characters, none a space. Its error is a
// *clientError.
func parseASCIIURL(raw string) (*url.URL, error) {
	if len(raw) > maxURLBytes {
		return nil, badRequest(fmt.Sprintf("url must be at most %d bytes", maxURLBytes))
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, badRequest("url is not a valid URL")
	}
	// The decoded host too: percent-encoding can hide other characters in it.
	if !isASCII(raw) || !isASCII(parsed.Host) {
		return nil, badRequest("url must contain only ASCII characters")
	}
	// Go sends a space in the query as it is, and the merchant's server answers 400.
	if strings.Contains(raw, " ") {
		return nil, badRequest("url must not contain a space")
	}
	return parsed, nil
}

// checkPublicTarget holds a URL to the port and addresses that are allowed outside dev mode.
func checkPublicTarget(target *url.URL) error {
	if port := target.Port(); port != "" && port != "443" {
		return badRequest("url must use port 443")
	}
	if addr, err := netip.ParseAddr(target.Hostname()); err == nil && !isPublic(addr) {
		return badRequest("url must not point to a private address")
	}
	return nil
}

// isASCII reports whether s has only ASCII characters.
func isASCII(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r > unicode.MaxASCII })
}

// newWebhookSecret returns a fresh signing secret. The prefix says what a leaked string is.
func newWebhookSecret() string {
	return "whsec_" + rand.Text() + rand.Text()
}

// registerEndpoint saves a URL with a new secret, unless the merchant already has it or has as
// many URLs as it may, which it reports as a *clientError.
func (s *Server) registerEndpoint(ctx context.Context, merchantID int64, webhookURL string) (db.CreateWebhookEndpointRow, error) {
	var none db.CreateWebhookEndpointRow
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return none, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)
	qtx := s.queries.WithTx(tx)

	// Without the lock, requests at the same time would all count the same URLs and all insert.
	if _, err := qtx.LockMerchant(ctx, merchantID); err != nil {
		return none, fmt.Errorf("lock merchant: %w", err)
	}
	// Its own statement: one that also took the lock would count from before it waited.
	count, err := qtx.CountActiveWebhookEndpoints(ctx, merchantID)
	if err != nil {
		return none, fmt.Errorf("count webhook URLs: %w", err)
	}
	if count >= maxEndpointsPerMerchant {
		return none, &clientError{
			status: http.StatusConflict,
			msg:    fmt.Sprintf("a merchant can have at most %d webhook URLs", maxEndpointsPerMerchant),
		}
	}
	endpoint, err := qtx.CreateWebhookEndpoint(ctx, db.CreateWebhookEndpointParams{
		MerchantID: merchantID,
		Url:        webhookURL,
		Secret:     newWebhookSecret(),
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "no_duplicate_active_url" {
		return none, &clientError{status: http.StatusConflict, msg: "this URL is already registered"}
	}
	if err != nil {
		return none, fmt.Errorf("insert webhook URL: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return none, fmt.Errorf("commit: %w", err)
	}
	return endpoint, nil
}

// checkOwnEndpoint refuses, with a *clientError, a webhook URL that is unknown or belongs to
// another merchant.
func checkOwnEndpoint(ctx context.Context, q *db.Queries, endpointID, merchantID int64) error {
	ownerID, err := q.GetWebhookEndpointOwner(ctx, endpointID)
	if errors.Is(err, pgx.ErrNoRows) {
		return &clientError{status: http.StatusNotFound, msg: fmt.Sprintf("webhook endpoint %d not found", endpointID)}
	}
	if err != nil {
		return fmt.Errorf("get webhook endpoint: %w", err)
	}
	if ownerID != merchantID {
		return &clientError{status: http.StatusForbidden, msg: "webhook endpoint belongs to another merchant"}
	}
	return nil
}

// disableEndpoint switches a URL off and cancels the deliveries it hasn't received yet.
func (s *Server) disableEndpoint(ctx context.Context, endpointID int64) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)
	qtx := s.queries.WithTx(tx)

	// The URL first. This waits for a relay that is making deliveries for it (see
	// CreateDeliveries), and the next statement, starting after that wait, sees them. The other way
	// round, the cancel would miss them.
	if err := qtx.DisableWebhookEndpoint(ctx, endpointID); err != nil {
		return fmt.Errorf("disable webhook endpoint: %w", err)
	}
	if err := qtx.CancelDeliveries(ctx, endpointID); err != nil {
		return fmt.Errorf("cancel deliveries: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// handleCreateEndpoint handles POST /webhook-endpoints. The body is {"url": "..."}; it returns 201
// with the new endpoint and the secret its webhooks are signed with. This is the only time the
// secret is shown.
//
// Errors:
//   - 400: malformed JSON, text after the JSON, or a URL that is over 2,048 bytes, not ASCII, with a
//     space, not https, without a host, with a username or password, on a port other than 443 or on a
//     private IP address (http, any port and private addresses are allowed in dev mode)
//   - 401: missing or invalid API key
//   - 409: the merchant already has this URL, or 3 URLs
//   - 413: body over 64 KB
func (s *Server) handleCreateEndpoint(w http.ResponseWriter, r *http.Request, merchantID int64) {
	var req struct {
		URL string `json:"url"`
	}
	if err := decodeBody(r, &req); err != nil {
		sendFailure(w, "create webhook endpoint", err)
		return
	}
	if err := checkWebhookURL(req.URL, s.devMode); err != nil {
		sendFailure(w, "create webhook endpoint", err)
		return
	}

	endpoint, err := s.registerEndpoint(r.Context(), merchantID, req.URL)
	if err != nil {
		sendFailure(w, "create webhook endpoint", err)
		return
	}

	sendJSON(w, http.StatusCreated, endpoint)
}

// handleListEndpoints handles GET /webhook-endpoints. It returns 200 with {"data": [...]}: the
// calling merchant's URLs that are not switched off, lowest ID first, without their secrets.
//
// Errors:
//   - 401: missing or invalid API key
func (s *Server) handleListEndpoints(w http.ResponseWriter, r *http.Request, merchantID int64) {
	endpoints, err := s.queries.ListActiveWebhookEndpoints(r.Context(), merchantID)
	if err != nil {
		sendInternalError(w, "list webhook endpoints", err)
		return
	}

	sendJSON(w, http.StatusOK, list[db.ListActiveWebhookEndpointsRow]{Data: endpoints})
}

// handleDisableEndpoint handles DELETE /webhook-endpoints/{id}. It switches the URL off, cancels
// what it hasn't received yet and returns 204, also if it already was off. A webhook being sent
// right then may still arrive.
//
// Errors:
//   - 400: id is not a positive integer
//   - 401: missing or invalid API key
//   - 403: the URL belongs to another merchant
//   - 404: unknown webhook endpoint
func (s *Server) handleDisableEndpoint(w http.ResponseWriter, r *http.Request, merchantID int64) {
	endpointID, err := parsePathID(r)
	if err != nil {
		sendFailure(w, "disable webhook endpoint", err)
		return
	}
	// Outside the transaction: a URL's owner never changes.
	if err := checkOwnEndpoint(r.Context(), s.queries, endpointID, merchantID); err != nil {
		sendFailure(w, "disable webhook endpoint", err)
		return
	}
	if err := s.disableEndpoint(r.Context(), endpointID); err != nil {
		sendFailure(w, "disable webhook endpoint", err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}
