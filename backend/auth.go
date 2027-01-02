package main

import (
	"crypto/sha256"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jeffreylim24/equilio/backend/db"
)

// merchantHandler is an HTTP handler that also receives the ID of the merchant calling it.
type merchantHandler func(w http.ResponseWriter, r *http.Request, merchantID int64)

// requireMerchant wraps next so it only runs for requests with a valid API key, sent as
// "Authorization: Bearer <key>". A missing, malformed or unknown key gets a 401, and too many
// requests or writes by the merchant get a 429 with Retry-After.
func (s *Server) requireMerchant(next merchantHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		const unauthorized = "missing or invalid API key"

		key, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !found {
			sendError(w, http.StatusUnauthorized, unauthorized)
			return
		}

		merchantID, err := s.queries.GetMerchantIDByHash(r.Context(), hashAPIKey(key))
		if errors.Is(err, pgx.ErrNoRows) {
			sendError(w, http.StatusUnauthorized, unauthorized)
			return
		}
		if err != nil {
			// Not a 401: the key may be fine, we just couldn't check it.
			sendInternalError(w, "find merchant by API key", err)
			return
		}

		if err := s.limits.checkMerchant(merchantID, r.Method); err != nil {
			sendFailure(w, "limit merchant", err)
			return
		}
		next(w, r, merchantID)
	}
}

// hashAPIKey returns the form a key is stored and looked up in. The key itself is never stored.
func hashAPIKey(key string) []byte {
	hash := sha256.Sum256([]byte(key))
	return hash[:]
}

// isOwnedBy reports whether the merchant owns the account. The funding account has no owner:
// its MerchantID is not Valid, and its Int64 would read as 0.
func isOwnedBy(account db.Account, merchantID int64) bool {
	return account.MerchantID.Valid && account.MerchantID.Int64 == merchantID
}

// checkOwner refuses, with a *clientError, an account that the merchant doesn't own. The funding
// account has no owner, so it is always refused.
func checkOwner(account db.Account, merchantID int64) error {
	if !isOwnedBy(account, merchantID) {
		return &clientError{status: http.StatusForbidden, msg: "account belongs to another merchant"}
	}
	return nil
}
