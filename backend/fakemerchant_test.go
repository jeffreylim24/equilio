package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeffreylim24/equilio/backend/db"
)

// fakeMerchant is a merchant's server that receives webhooks the way a careful merchant should,
// and can be told to misbehave. Give its url to addEndpoint. If it is registered some other way, put the
// secret it got in secret before the first webhook.
type fakeMerchant struct {
	url    string
	secret string // that webhooks must be signed with

	down     atomic.Bool   // drop every connection without an answer
	failRate atomic.Uint32 // percentage of requests to answer with a 500
	hang     atomic.Bool   // never answer, and save nothing
	hanging  atomic.Int32  // requests waiting for an answer because of hang

	mu       sync.Mutex
	payments map[int64]db.Transfer // by event ID
	repeats  int                   // events received again after being saved
	slowest  time.Duration         // longest time from a payment being made to being saved here
}

// startFakeMerchant starts a merchant that behaves well until told otherwise.
func startFakeMerchant(t *testing.T) *fakeMerchant {
	t.Helper()
	m := &fakeMerchant{payments: map[int64]db.Transfer{}}
	m.url = startMerchant(t, m.receive)
	m.secret = webhookSecret(m.url)
	return m
}

// receive answers 200 once the event is saved, including when it already was. Any other answer
// makes the sender try again later: 401 for a bad signature, 400 for an old message, 500 for a
// failure of its own.
func (m *fakeMerchant) receive(w http.ResponseWriter, r *http.Request) {
	if m.down.Load() {
		panic(http.ErrAbortHandler) // net/http's way to drop the connection
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if m.hang.Load() {
		m.hanging.Add(1)
		defer m.hanging.Add(-1)
		<-r.Context().Done() // until the sender is gone
		return
	}
	switch err := verifyWebhook(m.secret, r.Header.Get("Equilio-Signature"), body, time.Now()); {
	case errors.Is(err, errOldWebhook):
		w.WriteHeader(http.StatusBadRequest)
		return
	case err != nil:
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var event struct {
		ID   int64       `json:"id"`
		Data db.Transfer `json:"data"`
	}
	if err := json.Unmarshal(body, &event); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// Half of the failures come after saving. The sender can't tell, so it sends the event again.
	fails := rand.Uint32N(100) < m.failRate.Load()
	failsAfterSaving := fails && rand.N(2) == 0
	if !fails || failsAfterSaving {
		m.save(event.ID, event.Data)
	}
	if fails {
		w.WriteHeader(http.StatusInternalServerError)
	}
}

// save records a payment unless its event was already saved. The lock covers both the check and
// the save, so two copies arriving together can't both count.
func (m *fakeMerchant) save(eventID int64, payment db.Transfer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, seen := m.payments[eventID]; seen {
		m.repeats++
		return
	}
	m.payments[eventID] = payment
	m.slowest = max(m.slowest, time.Since(payment.CreatedAt.Time))
}

// received returns how many different payments and how many repeats have arrived.
func (m *fakeMerchant) received() (payments, repeats int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.payments), m.repeats
}

var (
	errBadSignature = errors.New("signature does not match")
	errOldWebhook   = errors.New("sent too long ago")
)

// verifyWebhook checks an Equilio-Signature header as a merchant would, without using our signing
// code. The signature comes first: until it matches, the time can't be trusted either.
func verifyWebhook(secret, header string, body []byte, now time.Time) error {
	var sentAt int64
	var signature string
	if _, err := fmt.Sscanf(header, "t=%d,v1=%s", &sentAt, &signature); err != nil {
		return errBadSignature
	}
	got, err := hex.DecodeString(signature)
	if err != nil {
		return errBadSignature
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(fmt.Sprint(sentAt) + "." + string(body)))
	if !hmac.Equal(got, mac.Sum(nil)) { // takes equally long however much of a guess is right
		return errBadSignature
	}
	if now.Sub(time.Unix(sentAt, 0)).Abs() > 5*time.Minute {
		return errOldWebhook
	}
	return nil
}

// postWebhook sends a body and signature to a merchant and returns the status code, or 0 if there
// was no answer. It takes no *testing.T, so it is safe to call from any goroutine.
func postWebhook(url, signature, body string) int {
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return 0
	}
	req.Header.Set("Equilio-Signature", signature)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	res.Body.Close()
	return res.StatusCode
}

// TestFakeMerchant_Rejects checks that the merchant refuses forged and old messages. If it
// accepted anything, the tests that use it would prove nothing about our signatures.
func TestFakeMerchant_Rejects(t *testing.T) {
	const body = `{"id":1,"type":"transfer.created","data":{"id":1,"amount":500}}`
	now := time.Now()
	m := startFakeMerchant(t)
	secret := m.secret
	old := signatureHeader(secret, now.Add(-6*time.Minute), []byte(body))
	_, oldSignature, _ := strings.Cut(old, ",")

	cases := []struct {
		name, signature, body string
		want                  int
	}{
		{"no signature", "", body, 401},
		{"another merchant's secret", signatureHeader(webhookSecret("bob"), now, []byte(body)), body, 401},
		{"changed body", signatureHeader(secret, now, []byte(body)), `{"id":1,"type":"transfer.created","data":{"id":1,"amount":50000}}`, 401},
		{"old message", old, body, 400},
		{"old message with a new time", fmt.Sprintf("t=%d,%s", now.Unix(), oldSignature), body, 401},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := postWebhook(m.url, tc.signature, tc.body); got != tc.want {
				t.Errorf("status = %d, want %d", got, tc.want)
			}
		})
	}
	if payments, _ := m.received(); payments != 0 {
		t.Errorf("merchant saved %d payments, want 0", payments)
	}
}

// TestFakeMerchant_CountsOnce sends the same event 20 times at once. Every copy gets a 200, so
// that the sender stops, but the payment counts once.
func TestFakeMerchant_CountsOnce(t *testing.T) {
	const body = `{"id":1,"type":"transfer.created","data":{"id":1,"amount":500}}`
	m := startFakeMerchant(t)
	signature := signatureHeader(m.secret, time.Now(), []byte(body))

	statuses := make([]int, 20)
	var wg sync.WaitGroup
	for i := range statuses {
		wg.Go(func() { statuses[i] = postWebhook(m.url, signature, body) })
	}
	wg.Wait()

	for _, status := range statuses {
		if status != http.StatusOK {
			t.Errorf("status = %d, want 200", status)
		}
	}
	if payments, repeats := m.received(); payments != 1 || repeats != 19 {
		t.Errorf("merchant saved %d payments and %d repeats, want 1 and 19", payments, repeats)
	}
}

// TestFakeMerchant_Misbehaves runs our worker against a merchant that is down, then failing, then
// well again. The event must arrive in the end, and count once.
func TestFakeMerchant_Misbehaves(t *testing.T) {
	m := startFakeMerchant(t)
	createDeliveries(t, m.url)

	m.down.Store(true)
	if _, err := deliverNext(t.Context(), testPool, testClient(), anyLane); err == nil {
		t.Error("delivery to a merchant that is down succeeded")
	}
	m.down.Store(false)
	m.failRate.Store(100)
	makeDue(t)
	if _, err := deliverNext(t.Context(), testPool, testClient(), anyLane); err == nil {
		t.Error("delivery to a merchant that always fails succeeded")
	}
	m.failRate.Store(0)
	makeDue(t)
	if _, err := deliverNext(t.Context(), testPool, testClient(), anyLane); err != nil {
		t.Errorf("delivery to a healthy merchant: %v", err)
	}

	checkDeliveryStatus(t, "delivered")
	if payments, _ := m.received(); payments != 1 {
		t.Errorf("merchant saved %d payments, want 1", payments)
	}
}
