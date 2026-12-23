package main

import (
	"crypto/sha256"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
)

// merchantHandler is an HTTP handler that also receives the ID of the merchant calling it.
type merchantHandler func(w http.ResponseWriter, r *http.Request, merchantID int64)

// requireMerchant wraps next so it only runs for requests with a valid API key, sent as
// "Authorization: Bearer <key>". A missing, malformed or unknown key gets a 401.
func (s *Server) requireMerchant(next merchantHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		const unauthorized = "missing or invalid API key"

		key, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !found {
			sendError(w, http.StatusUnauthorized, unauthorized)
			return
		}

		hash := sha256.Sum256([]byte(key))
		merchantID, err := s.queries.GetMerchantIDByHash(r.Context(), hash[:])
		if errors.Is(err, pgx.ErrNoRows) {
			sendError(w, http.StatusUnauthorized, unauthorized)
			return
		}
		if err != nil {
			// Not a 401: the key may be fine, we just couldn't check it.
			sendInternalError(w, "find merchant by API key", err)
			return
		}

		next(w, r, merchantID)
	}
}
