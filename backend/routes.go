package main

import "net/http"

// maxBodyBytes is plenty: the longest field is a webhook URL, of at most 2,048 bytes.
const maxBodyBytes = 64 << 10

// routes returns the HTTP handler with every endpoint registered. main serves it, and
// tests call it too, so they go through the same method and path matching as production.
func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("POST /merchants", s.limitSignUps(s.handleCreateMerchant)) // sign-up: the caller has no key yet
	mux.HandleFunc("POST /accounts", s.requireMerchant(s.handleCreateAccount))
	mux.HandleFunc("GET /accounts", s.requireMerchant(s.handleListAccounts))
	mux.HandleFunc("GET /accounts/{id}", s.requireMerchant(s.handleGetAccountByID))
	mux.HandleFunc("GET /accounts/{id}/entries", s.requireMerchant(s.handleListEntries))
	mux.HandleFunc("POST /webhook-endpoints", s.requireMerchant(s.handleCreateEndpoint))
	mux.HandleFunc("GET /webhook-endpoints", s.requireMerchant(s.handleListEndpoints))
	mux.HandleFunc("DELETE /webhook-endpoints/{id}", s.requireMerchant(s.handleDisableEndpoint))
	mux.HandleFunc("GET /deliveries", s.requireMerchant(s.handleListDeliveries))
	mux.HandleFunc("GET /deliveries/{id}", s.requireMerchant(s.handleGetDelivery))
	mux.HandleFunc("POST /deliveries/{id}/resend", s.requireMerchant(s.handleResendDelivery))
	mux.HandleFunc("GET /transfers/{id}", s.requireMerchant(s.handleGetTransfer))
	mux.HandleFunc("POST /transfers", s.requireMerchant(s.handleCreateTransfer))
	// "test" because the money is simulated: no bank is involved.
	mux.HandleFunc("POST /test/deposits", s.requireMerchant(s.handleCreateTestDeposit))
	mux.HandleFunc("POST /test/withdrawals", s.requireMerchant(s.handleCreateTestWithdrawal))
	// Around all of them, so that a new endpoint can't forget the limits.
	return http.MaxBytesHandler(s.limitRequests(mux), maxBodyBytes)
}
