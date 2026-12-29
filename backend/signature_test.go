package main

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestSignatureHeader compares with a value made by another program:
//
//	printf '1798502400.{"id":1}' | openssl dgst -sha256 -hmac 'whsec_0123456789abcdef0123456789abcdef'
func TestSignatureHeader(t *testing.T) {
	got := signatureHeader("whsec_0123456789abcdef0123456789abcdef", time.Unix(1798502400, 0), []byte(`{"id":1}`))

	want := "t=1798502400,v1=48b1e36821e66301a99a8be8c94457ee4e627dfeb3f5336dfa96928ae631db05"
	if got != want {
		t.Errorf("signature header = %q, want %q", got, want)
	}
}

// TestWebhookEndpoints_SecretTooShort uses direct SQL, because no API creates endpoints yet.
func TestWebhookEndpoints_SecretTooShort(t *testing.T) {
	resetDB(t)
	aliceID := createMerchant(t, "Alice", "alice-key")

	_, err := testPool.Exec(t.Context(),
		"INSERT INTO webhook_endpoints (merchant_id, url, secret) VALUES ($1, 'alice-shop', '')", aliceID)

	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.ConstraintName != "secret_long_enough" {
		t.Errorf("error = %v, want secret_long_enough to refuse it", err)
	}
}
