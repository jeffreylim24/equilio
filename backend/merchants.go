package main

import (
	"crypto/rand"
	"net/http"

	"github.com/jeffreylim24/equilio/backend/db"
)

// newAPIKey returns a fresh secret key. The prefix says what a leaked string is.
func newAPIKey() string {
	return "eq_test_" + rand.Text()
}

// handleCreateMerchant handles POST /merchants, the sign-up, so it needs no API key. The body is
// {"name": "..."}; it returns 201 with the merchant and its API key. This is the only time the key
// is shown: only its hash is stored.
//
// Errors:
//   - 400: malformed JSON, text after the JSON, or a name that is blank, over 200 characters or contains a null character
//   - 413: body over 64 KB
func (s *Server) handleCreateMerchant(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if err := decodeBody(r, &req); err != nil {
		sendFailure(w, "create merchant", err)
		return
	}
	if err := checkName(req.Name); err != nil {
		sendFailure(w, "create merchant", err)
		return
	}

	key := newAPIKey()
	merchant, err := s.queries.CreateMerchant(r.Context(), db.CreateMerchantParams{
		Name:       req.Name,
		ApiKeyHash: hashAPIKey(key),
	})
	if err != nil {
		sendInternalError(w, "create merchant", err)
		return
	}

	sendJSON(w, http.StatusCreated, struct {
		db.CreateMerchantRow
		APIKey string `json:"api_key"`
	}{merchant, key})
}
