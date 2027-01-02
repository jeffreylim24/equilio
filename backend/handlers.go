package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jeffreylim24/equilio/backend/db"
)

// Server holds the dependencies shared by the HTTP handlers.
type Server struct {
	queries *db.Queries
	pool    *pgxpool.Pool
	// devMode lets merchants register URLs that are http, on any port or on private addresses.
	devMode bool
	// limits is nil if clients may send as much as they like.
	limits *limits
	// databaseFull is set while the database is too big to take more. See checkDatabaseSize.
	databaseFull atomic.Bool
	// webhooksPaused is set while it is so big that webhooks have to wait too. After a restart they run
	// until the first check succeeds, which the room above webhookPauseBytes allows for.
	webhooksPaused atomic.Bool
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

// clientError is a request the client got wrong or sent too soon: the status to answer with, and a
// message that is safe to send back.
type clientError struct {
	status     int
	msg        string
	retryAfter time.Duration // when the same request may work; 0 if waiting won't help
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
		if client.retryAfter > 0 {
			w.Header().Set("Retry-After", strconv.FormatInt(wholeSeconds(client.retryAfter), 10))
		}
		sendError(w, client.status, client.msg)
	case errors.As(err, &notFound):
		sendError(w, http.StatusNotFound, notFound.Error())
	default:
		sendInternalError(w, label, err)
	}
}

// wholeSeconds rounds up, so that a client that waits this long has waited long enough.
func wholeSeconds(d time.Duration) int64 {
	return int64((d + time.Second - 1) / time.Second)
}

// healthTimeout is how long the database may take to answer a health check.
const healthTimeout = 2 * time.Second

// handleHealth handles GET /healthz, for the hosting platform, so it needs no API key. It returns
// 200 if the database answers.
//
// Errors:
//   - 503: the database doesn't answer within 2 seconds
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), healthTimeout)
	defer cancel()
	if err := s.pool.Ping(ctx); err != nil {
		log.Printf("health check: %v", err)
		sendError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	sendJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// list is the JSON body of the endpoints that return several things.
type list[T any] struct {
	Data    []T   `json:"data"`
	HasMore *bool `json:"has_more,omitempty"` // left out by the lists that aren't paged
}

// page is which part of a list a request asks for: at most limit rows, all with an ID below before.
type page struct {
	limit  int32
	before int64
}

const (
	defaultPageSize = 50  // a screen or two of history, when the caller doesn't say
	maxPageSize     = 100 // keeps one request from making the database and the answer do unbounded work
)

// parsePage reads the limit and before query parameters. Without before, the page starts at the
// newest row. A parameter that is present but empty is refused: taking an empty before as absent
// would hand the newest page again to a client that lost its cursor, which could loop forever.
// Its errors are all *clientError.
func parsePage(r *http.Request) (page, error) {
	p := page{limit: defaultPageSize, before: math.MaxInt64}
	query := r.URL.Query()
	if query.Has("limit") {
		limit, ok := parsePositive(query.Get("limit"))
		if !ok || limit > maxPageSize {
			return page{}, badRequest(fmt.Sprintf("limit must be from 1 to %d", maxPageSize))
		}
		p.limit = int32(limit)
	}
	if query.Has("before") {
		before, ok := parsePositive(query.Get("before"))
		if !ok {
			return page{}, badRequest("before must be a positive integer")
		}
		p.before = before
	}
	return p, nil
}

// newPagedList builds one page from rows, which the query fetched limit + 1 of: a row over the
// limit only says that there is more, and is left out.
func newPagedList[T any](rows []T, limit int32) list[T] {
	hasMore := len(rows) > int(limit)
	if hasMore {
		rows = rows[:limit]
	}
	return list[T]{Data: rows, HasMore: &hasMore}
}

// parsePositive reads a whole number above 0, and reports whether s was one.
func parsePositive(s string) (int64, bool) {
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n > 0
}

// parsePathID reads the {id} of the path. Its error is a *clientError.
func parsePathID(r *http.Request) (int64, error) {
	id, ok := parsePositive(r.PathValue("id"))
	if !ok {
		return 0, badRequest("invalid ID")
	}
	return id, nil
}

// decodeBody reads the JSON body into v. Its errors are all *clientError: 413 for a body over
// maxBodyBytes, and 400 for one that isn't a single JSON value
// or didn't arrive whole within readTimeout.
func decodeBody(r *http.Request, v any) error {
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(v); err != nil {
		return bodyError(err)
	}
	// Decode stops after the first value, so look for anything behind it.
	if _, err := decoder.Token(); err != io.EOF {
		return bodyError(err)
	}
	return nil
}

// bodyError returns the *clientError for a body that could not be read as one JSON value. err is
// nil if there was a second one.
func bodyError(err error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return &clientError{
			status: http.StatusRequestEntityTooLarge,
			msg:    fmt.Sprintf("body must be at most %d bytes", tooLarge.Limit),
		}
	}
	return badRequest("invalid JSON body")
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
