package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"unicode/utf8"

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

// list is the JSON body of the endpoints that return several things.
type list[T any] struct {
	Data    []T   `json:"data"`
	HasMore *bool `json:"has_more,omitempty"` // left out by the lists that aren't paged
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
