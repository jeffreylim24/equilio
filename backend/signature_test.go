package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// checkSignature verifies an Equilio-Signature header the way a merchant would, without using
// our signing code. The time must be about now.
func checkSignature(t *testing.T, header, secret string, body []byte) {
	t.Helper()
	var sentAt int64
	var signature string
	if _, err := fmt.Sscanf(header, "t=%d,v1=%s", &sentAt, &signature); err != nil {
		t.Fatalf("parse signature header %q: %v", header, err)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(fmt.Sprint(sentAt) + "." + string(body)))
	if want := hex.EncodeToString(mac.Sum(nil)); signature != want {
		t.Errorf("signature = %s, want %s", signature, want)
	}
	if age := time.Since(time.Unix(sentAt, 0)); age < 0 || age > time.Minute {
		t.Errorf("signed %v ago, want just now", age)
	}
}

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
