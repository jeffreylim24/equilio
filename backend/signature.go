package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"time"
)

// signatureHeader returns the Equilio-Signature header for a webhook, which proves to the
// merchant that we sent this exact body at this time: "t=<unix seconds>,v1=<signature>". The
// signature is the hex HMAC-SHA256 of "<unix seconds>.<body>", keyed with the endpoint's secret.
//
// The time is part of what is signed, so an old message can't be passed off as a new one.
func signatureHeader(secret string, sentAt time.Time, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%d.%s", sentAt.Unix(), body)
	return fmt.Sprintf("t=%d,v1=%x", sentAt.Unix(), mac.Sum(nil))
}
