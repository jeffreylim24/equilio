package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jeffreylim24/equilio/backend/db"
)

// shownDelivery is a delivery as the API shows it, with the keys written out by hand.
type shownDelivery struct {
	ID                int64      `json:"id"`
	EventID           int64      `json:"event_id"`
	EventType         string     `json:"event_type"`
	WebhookEndpointID int64      `json:"webhook_endpoint_id"`
	URL               string     `json:"url"`
	Status            string     `json:"status"`
	Attempts          int        `json:"attempts"`
	NextAttemptAt     *time.Time `json:"next_attempt_at"`
	CreatedAt         time.Time  `json:"created_at"`
}

// deliveryKeys are all the fields of a delivery in a list. The secret and the lease are not among them.
var deliveryKeys = []string{"id", "event_id", "event_type", "webhook_endpoint_id", "url", "status",
	"attempts", "next_attempt_at", "created_at"}

// getDeliveries sends GET /deliveries with query, such as "?limit=2". caller is the merchant's
// name, as given to createAccount.
func getDeliveries(caller, query string) *httptest.ResponseRecorder {
	return send(request{method: http.MethodGet, path: "/deliveries" + query, apiKey: caller + "-key"})
}

// getDelivery sends GET /deliveries/{id}.
func getDelivery(caller, id string) *httptest.ResponseRecorder {
	return send(request{method: http.MethodGet, path: "/deliveries/" + id, apiKey: caller + "-key"})
}

// checkDeliveryPage checks which deliveries a page has, in order, and whether it says there are more.
func checkDeliveryPage(t *testing.T, caller, query string, wantMore bool, want ...int64) {
	t.Helper()
	rec := getDeliveries(caller, query)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: status = %d, want 200 (body: %s)", query, rec.Code, rec.Body.String())
	}
	page := decode[struct {
		Data    []shownDelivery `json:"data"`
		HasMore bool            `json:"has_more"`
	}](t, rec)
	var got []int64
	for _, delivery := range page.Data {
		got = append(got, delivery.ID)
	}
	if !slices.Equal(got, want) || page.HasMore != wantMore {
		t.Errorf("%s: %s sees deliveries %v, has_more = %t, want %v and %t", query, caller, got, page.HasMore, want, wantMore)
	}
}

// createDeliveryOfEachStatus gives Alice two URLs, the second switched off, and Bob one. A deposit
// to Alice makes deliveries 1 and 2, and her transfer to Bob makes 3 and 4 for her and 5 for him.
func createDeliveryOfEachStatus(t *testing.T) {
	t.Helper()
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	addEndpoint(t, alice, "alice-books")
	addEndpoint(t, alice, "alice-shop")
	addEndpoint(t, bob, "bob-shop")
	relayDeposits(t, alice)
	checkStatus(t, postTransfer("Alice", alice.ID, bob.ID, 50), http.StatusCreated)
	relayOne(t, true)

	exec(t, "UPDATE deliveries SET status = 'delivered', attempts = 1 WHERE id = 1")
	exec(t, "UPDATE deliveries SET status = 'failed', attempts = 23 WHERE id = 2")
	leaseDelivery(t, 3)
	exec(t, "UPDATE webhook_endpoints SET disabled_at = now() WHERE id = 2")
}

// TestListDeliveries checks that a merchant sees every delivery to their own URLs, newest first,
// also those to a URL that is switched off. Of a transfer, each side sees only its own.
func TestListDeliveries(t *testing.T) {
	createDeliveryOfEachStatus(t)

	checkDeliveryPage(t, "Alice", "", false, 4, 3, 2, 1)
	checkDeliveryPage(t, "Bob", "", false, 5)

	checkDeliveryPage(t, "Alice", "?status=delivered", false, 1)
	checkDeliveryPage(t, "Alice", "?status=failed", false, 2)
	checkDeliveryPage(t, "Alice", "?status=processing", false, 3)
	checkDeliveryPage(t, "Alice", "?status=pending", false, 4)
	checkDeliveryPage(t, "Alice", "?status=canceled", false)
}

// TestListDeliveries_Fields checks every field of a delivery that has a next attempt and of one
// that hasn't, although its row still holds the time of an earlier one.
func TestListDeliveries_Fields(t *testing.T) {
	createDeliveryOfEachStatus(t)

	rec := getDeliveries("Alice", "")

	for _, object := range decode[struct{ Data []map[string]any }](t, rec).Data {
		checkKeys(t, object, deliveryKeys...)
	}
	shown := decode[struct{ Data []shownDelivery }](t, rec).Data
	if len(shown) != 4 {
		t.Fatalf("got %d deliveries, want 4", len(shown))
	}
	pending, failed := shown[0], shown[2]
	if pending.NextAttemptAt == nil || time.Since(*pending.NextAttemptAt).Abs() > time.Minute {
		t.Errorf("pending delivery's next_attempt_at = %v, want about now", pending.NextAttemptAt)
	}
	for _, delivery := range []*shownDelivery{&pending, &failed} {
		if age := time.Since(delivery.CreatedAt).Abs(); age > time.Minute {
			t.Errorf("delivery %d: created_at = %v, want about now", delivery.ID, delivery.CreatedAt)
		}
		delivery.CreatedAt = time.Time{}
	}
	pending.NextAttemptAt = nil
	wantPending := shownDelivery{ID: 4, EventID: 2, EventType: "transfer.created", WebhookEndpointID: 2,
		URL: "alice-shop", Status: "pending"}
	if pending != wantPending {
		t.Errorf("pending delivery = %+v, want %+v", pending, wantPending)
	}
	wantFailed := shownDelivery{ID: 2, EventID: 1, EventType: "deposit.created", WebhookEndpointID: 2,
		URL: "alice-shop", Status: "failed", Attempts: 23}
	if failed != wantFailed {
		t.Errorf("failed delivery = %+v, want %+v (next_attempt_at null)", failed, wantFailed)
	}
}

// TestListDeliveries_Pages walks Alice's deliveries, which alternate between two URLs, three at a
// time. One made between two pages must not shift what the next holds.
func TestListDeliveries_Pages(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	addEndpoint(t, alice, "alice-books")
	addEndpoint(t, alice, "alice-shop")
	relayDeposits(t, alice, alice, alice, alice) // deliveries 1 to 8
	exec(t, "UPDATE deliveries SET status = 'failed' WHERE id IN (1, 4, 5)")

	// Smaller than what each URL has, so both must give their newest and not just any.
	checkDeliveryPage(t, "Alice", "?limit=1", true, 8)

	checkDeliveryPage(t, "Alice", "?limit=3", true, 8, 7, 6)
	relayDeposits(t, alice) // deliveries 9 and 10
	checkDeliveryPage(t, "Alice", "?limit=3&before=6", true, 5, 4, 3)
	checkDeliveryPage(t, "Alice", "?limit=3&before=3", false, 2, 1)
	// A page that holds exactly what is left has nothing after it.
	checkDeliveryPage(t, "Alice", "?limit=3&before=4", false, 3, 2, 1)

	checkDeliveryPage(t, "Alice", "?status=failed&limit=2", true, 5, 4)
	checkDeliveryPage(t, "Alice", "?status=failed&limit=2&before=4", false, 1)
}

// TestListDeliveries_Empty checks that no deliveries is an empty array, not null.
func TestListDeliveries_Empty(t *testing.T) {
	resetDB(t)
	createAccount(t, "Alice")

	rec := getDeliveries("Alice", "")

	checkStatus(t, rec, http.StatusOK)
	if got, want := strings.TrimSpace(rec.Body.String()), `{"data":[],"has_more":false}`; got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// checkRefused checks the status and the message of an error response.
func checkRefused(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantError string) {
	t.Helper()
	checkStatus(t, rec, wantStatus)
	if got := errorMessage(t, rec); got != wantError {
		t.Errorf("error = %q, want %q", got, wantError)
	}
}

func TestListDeliveries_Refused(t *testing.T) {
	resetDB(t)
	createAccount(t, "Alice")
	const badStatus = "status must be one of pending, processing, delivered, failed, canceled"

	for _, tc := range []struct {
		name, caller, query string
		wantStatus          int
		wantError           string
	}{
		{"unknown status", "Alice", "?status=nope", http.StatusBadRequest, badStatus},
		{"empty status", "Alice", "?status=", http.StatusBadRequest, badStatus},
		{"bad limit", "Alice", "?limit=101", http.StatusBadRequest, "limit must be from 1 to 100"},
		{"bad before", "Alice", "?before=0", http.StatusBadRequest, "before must be a positive integer"},
		{"no key", "", "", http.StatusUnauthorized, "missing or invalid API key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkRefused(t, getDeliveries(tc.caller, tc.query), tc.wantStatus, tc.wantError)
		})
	}
}

// shownAttempt is one attempt as the API shows it, with the keys written out by hand.
type shownAttempt struct {
	Attempt    int       `json:"attempt"`
	FinishedAt time.Time `json:"finished_at"`
	HTTPStatus *int      `json:"http_status"`
	Error      *string   `json:"error"`
}

// String writes an attempt as "attempt status error", with "null" for what is missing.
func (a shownAttempt) String() string {
	status, reason := "null", "null"
	if a.HTTPStatus != nil {
		status = fmt.Sprint(*a.HTTPStatus)
	}
	if a.Error != nil {
		reason = *a.Error
	}
	return fmt.Sprintf("%d %s %s", a.Attempt, status, reason)
}

// TestGetDelivery has Alice's server answer 500, then drop the connection, then accept. She must see
// all three attempts, and the event exactly as her server received it.
func TestGetDelivery(t *testing.T) {
	var requests int
	var received []byte
	url := startMerchant(t, func(w http.ResponseWriter, r *http.Request) {
		received, _ = io.ReadAll(r.Body)
		requests++
		switch requests {
		case 1:
			w.WriteHeader(http.StatusInternalServerError)
		case 2:
			panic(http.ErrAbortHandler)
		}
	})
	createDeliveries(t, url)
	for range 3 {
		makeDue(t)
		deliverNext(t.Context(), testPool, testClient(), anyLane)
	}

	rec := getDelivery("Alice", "1")

	checkStatus(t, rec, http.StatusOK)
	checkKeys(t, decode[map[string]any](t, rec), append([]string{"event", "attempt_history"}, deliveryKeys...)...)
	got := decode[struct {
		shownDelivery
		Event          json.RawMessage `json:"event"`
		AttemptHistory []shownAttempt  `json:"attempt_history"`
	}](t, rec)
	if got.CreatedAt.IsZero() {
		t.Error("created_at is missing")
	}
	got.CreatedAt = time.Time{}
	want := shownDelivery{ID: 1, EventID: 1, EventType: "deposit.created", WebhookEndpointID: 1, URL: url, Status: "delivered", Attempts: 3}
	if got.shownDelivery != want {
		t.Errorf("delivery = %+v, want %+v", got.shownDelivery, want)
	}
	if len(received) == 0 || string(got.Event) != string(received) {
		t.Errorf("event = %s, want what the merchant received: %s", got.Event, received)
	}
	if attempts, want := fmt.Sprint(got.AttemptHistory), "[1 500 bad status 2 null connection failed 3 200 null]"; attempts != want {
		t.Errorf("attempt_history = %s, want %s", attempts, want)
	}
	for _, attempt := range got.AttemptHistory {
		if time.Since(attempt.FinishedAt).Abs() > time.Minute {
			t.Errorf("attempt %d: finished_at = %v, want about now", attempt.Attempt, attempt.FinishedAt)
		}
	}
}

// TestGetDelivery_NotSentYet checks that no attempts is an empty array, not null.
func TestGetDelivery_NotSentYet(t *testing.T) {
	createDeliveries(t, "alice-shop")

	rec := getDelivery("Alice", "1")

	checkStatus(t, rec, http.StatusOK)
	if body := rec.Body.String(); !strings.Contains(body, `"attempt_history":[]`) {
		t.Errorf("body = %s, want an empty attempt_history", body)
	}
}

// TestGetDelivery_AttemptsInOrder stores the second attempt first, so the table's order is wrong. It
// drops the primary key for a moment, because reading through its index would sort them anyway.
func TestGetDelivery_AttemptsInOrder(t *testing.T) {
	createDeliveries(t, "alice-shop")
	injectFault(t,
		"ALTER TABLE delivery_attempts DROP CONSTRAINT delivery_attempts_pkey",
		"ALTER TABLE delivery_attempts ADD CONSTRAINT delivery_attempts_pkey PRIMARY KEY (delivery_id, attempt)")
	exec(t, "INSERT INTO delivery_attempts (delivery_id, attempt, http_status) VALUES (1, 2, 200)")
	exec(t, "INSERT INTO delivery_attempts (delivery_id, attempt, error) VALUES (1, 1, 'timeout')")

	rec := getDelivery("Alice", "1")

	got := decode[struct {
		AttemptHistory []shownAttempt `json:"attempt_history"`
	}](t, rec)
	if attempts, want := fmt.Sprint(got.AttemptHistory), "[1 null timeout 2 200 null]"; attempts != want {
		t.Errorf("attempt_history = %s, want %s", attempts, want)
	}
}

// TestGetDelivery_Refused has Bob ask for the delivery of his own payment to Alice. It went to her
// URL, so it isn't his.
func TestGetDelivery_Refused(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, bob.ID, 100)
	relayOne(t, true)
	addEndpoint(t, alice, "alice-shop")
	checkStatus(t, postTransfer("Bob", bob.ID, alice.ID, 50), http.StatusCreated)
	relayOne(t, true)
	checkStatus(t, getDelivery("Alice", "1"), http.StatusOK)

	for _, tc := range []struct {
		name, caller, id string
		wantStatus       int
		wantError        string
	}{
		{"another merchant", "Bob", "1", http.StatusForbidden, "delivery belongs to another merchant"},
		{"unknown delivery", "Bob", "999", http.StatusNotFound, "delivery 999 not found"},
		{"not a number", "Alice", "abc", http.StatusBadRequest, "invalid ID"},
		{"no key", "", "1", http.StatusUnauthorized, "missing or invalid API key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkRefused(t, getDelivery(tc.caller, tc.id), tc.wantStatus, tc.wantError)
		})
	}
}

// postResend sends POST /deliveries/{id}/resend.
func postResend(caller, id string) *httptest.ResponseRecorder {
	return send(request{method: http.MethodPost, path: "/deliveries/" + id + "/resend", apiKey: caller + "-key"})
}

// deliveryRow returns every column of delivery 1, to check that nothing about it changed.
func deliveryRow(t *testing.T) (row string) {
	t.Helper()
	if err := testPool.QueryRow(t.Context(), "SELECT deliveries::text FROM deliveries WHERE id = 1").Scan(&row); err != nil {
		t.Fatalf("read delivery: %v", err)
	}
	return row
}

// The messages of a 409, which say why a delivery can't be resent.
const (
	urlIsOff         = "the delivery's webhook URL is switched off"
	alreadyDelivered = "the delivery has already been delivered"
	beingSent        = "the delivery is being sent right now"
)

// TestResend resends deliveries that wait an hour for their next attempt, or would if they hadn't
// failed for good. Each must go out at once, and count on from the attempts it already had.
func TestResend(t *testing.T) {
	accept := func(http.ResponseWriter, *http.Request) {}
	for _, tc := range []struct {
		name         string
		status       string
		attempts     int
		merchant     http.HandlerFunc
		wantStatus   string // after the next send
		wantAttempts string // recorded by it
	}{
		{"failed, and the merchant is still down", "failed", 23, answer500, "failed", "24 500 bad status"},
		{"failed, and the merchant is back", "failed", 23, accept, "delivered", "24 200 null"},
		{"waiting, and the merchant is still down", "pending", 2, answer500, "pending", "3 500 bad status"},
		{"waiting, and the merchant is back", "pending", 2, accept, "delivered", "3 200 null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := startMerchant(t, tc.merchant)
			createDeliveries(t, url)
			exec(t, "UPDATE deliveries SET status = $1, attempts = $2, next_attempt_at = now() + interval '1 hour'",
				tc.status, tc.attempts)

			rec := postResend("Alice", "1")

			checkStatus(t, rec, http.StatusAccepted)
			checkKeys(t, decode[map[string]any](t, rec), deliveryKeys...)
			got := decode[shownDelivery](t, rec)
			if got.NextAttemptAt == nil || time.Since(*got.NextAttemptAt).Abs() > time.Minute {
				t.Errorf("next_attempt_at = %v, want about now", got.NextAttemptAt)
			}
			if got.CreatedAt.IsZero() {
				t.Error("created_at is missing")
			}
			got.NextAttemptAt, got.CreatedAt = nil, time.Time{}
			want := shownDelivery{ID: 1, EventID: 1, EventType: "deposit.created", WebhookEndpointID: 1, URL: url,
				Status: "pending", Attempts: tc.attempts}
			if got != want {
				t.Errorf("delivery = %+v, want %+v", got, want)
			}

			deliverNext(t.Context(), testPool, testClient(), anyLane)
			checkDeliveryStatus(t, tc.wantStatus)
			checkAttempts(t, tc.wantAttempts)
			checkNothingToClaim(t) // one more try, not a new series
		})
	}
}

// TestResend_Refused checks who can't resend what, and that a refusal changes nothing.
func TestResend_Refused(t *testing.T) {
	setStatus := func(status string) func(*testing.T) {
		return func(t *testing.T) { exec(t, "UPDATE deliveries SET status = $1", status) }
	}
	switchOff := func(t *testing.T) { checkStatus(t, deleteEndpoint("Alice", 1), http.StatusNoContent) }

	for _, tc := range []struct {
		name       string
		prepare    func(t *testing.T)
		caller, id string
		wantStatus int
		wantError  string
	}{
		{"being sent", func(t *testing.T) { leaseDelivery(t, 1) }, "Alice", "1", http.StatusConflict, beingSent},
		{"delivered", setStatus("delivered"), "Alice", "1", http.StatusConflict, alreadyDelivered},
		{"canceled", func(t *testing.T) {
			switchOff(t)
			checkDeliveryStatus(t, "canceled")
		}, "Alice", "1", http.StatusConflict, urlIsOff},
		{"failed, and the URL is off", func(t *testing.T) {
			setStatus("failed")(t)
			switchOff(t)
			checkDeliveryStatus(t, "failed")
		}, "Alice", "1", http.StatusConflict, urlIsOff},
		{"another merchant", setStatus("failed"), "Bob", "1", http.StatusForbidden, "delivery belongs to another merchant"},
		{"unknown delivery", setStatus("failed"), "Alice", "999", http.StatusNotFound, "delivery 999 not found"},
		{"not a number", setStatus("failed"), "Alice", "abc", http.StatusBadRequest, "invalid ID"},
		{"no key", setStatus("failed"), "", "1", http.StatusUnauthorized, "missing or invalid API key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			createDeliveries(t, "alice-shop")
			createAccount(t, "Bob")
			tc.prepare(t)
			before := deliveryRow(t)

			checkRefused(t, postResend(tc.caller, tc.id), tc.wantStatus, tc.wantError)

			if after := deliveryRow(t); after != before {
				t.Errorf("delivery changed from %s to %s", before, after)
			}
		})
	}
}

// TestCannotResend checks the message for each status that can be read after the update skipped a
// delivery. A worker may have finished in between, so pending and failed are possible too.
func TestCannotResend(t *testing.T) {
	for _, tc := range []struct{ status, want string }{
		{"processing", "the delivery is being sent right now"},
		{"pending", "the delivery is being sent right now"},
		{"failed", "the delivery is being sent right now"},
		{"delivered", "the delivery has already been delivered"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			var refused *clientError
			if err := cannotResend(tc.status); !errors.As(err, &refused) {
				t.Fatalf("error = %v, want a *clientError", err)
			}
			if refused.status != http.StatusConflict || refused.msg != tc.want {
				t.Errorf("got %d %q, want 409 %q", refused.status, refused.msg, tc.want)
			}
		})
	}
}

// TestResend_AgainstWorker resends a delivery while a worker sends it, and has a second worker look
// for it right after. Two outcomes are allowed: the resend is first (202) and one of the workers
// then sends it, or a worker is first and the resend is refused, because the delivery is being sent
// or has arrived. Either way the merchant gets it once.
func TestResend_AgainstWorker(t *testing.T) {
	var inProgress, requests atomic.Int32
	url := startMerchant(t, func(http.ResponseWriter, *http.Request) {
		if inProgress.Add(1) > 1 {
			t.Error("the merchant is handling two requests at the same time")
		}
		requests.Add(1)
		time.Sleep(10 * time.Millisecond) // long enough for the second worker to get here, if it can
		inProgress.Add(-1)
	})

	for round := range 20 {
		createDeliveries(t, url)
		requests.Store(0)

		var resent *httptest.ResponseRecorder
		var wg sync.WaitGroup
		wg.Go(func() {
			// The resend reads a few things before it takes its lock. Starting a little later each
			// round lets both of them be first at times.
			time.Sleep(time.Duration(round) * 200 * time.Microsecond)
			deliverNext(t.Context(), testPool, testClient(), anyLane)
		})
		wg.Go(func() {
			resent = postResend("Alice", "1")
			deliverNext(t.Context(), testPool, testClient(), anyLane)
		})
		wg.Wait()

		if resent.Code != http.StatusAccepted {
			checkStatus(t, resent, http.StatusConflict)
			if msg := errorMessage(t, resent); msg != beingSent && msg != alreadyDelivered {
				t.Errorf("round %d: error = %q, want %q or %q", round, msg, beingSent, alreadyDelivered)
			}
		}
		makeDue(t)
		deliverNext(t.Context(), testPool, testClient(), anyLane)
		checkDeliveryStatus(t, "delivered")
		if n := requests.Load(); n != 1 {
			t.Errorf("round %d: the merchant got %d requests, want 1", round, n)
		}
	}
}

// TestResend_ClickedTwice resends a failed delivery 10 times at once. All are accepted, but
// together they are worth one send.
func TestResend_ClickedTwice(t *testing.T) {
	createDeliveries(t, startMerchant(t, answer500))
	exec(t, "UPDATE deliveries SET status = 'failed', attempts = 23")

	recs := sendAtOnce(10, func(int) *httptest.ResponseRecorder { return postResend("Alice", "1") })

	if got := countStatuses(recs); got[http.StatusAccepted] != 10 {
		t.Errorf("statuses = %v, want 10 times 202", got)
	}
	deliverNext(t.Context(), testPool, testClient(), anyLane)
	checkDeliveryStatus(t, "failed")
	checkAttempts(t, "24 500 bad status")
	checkNothingToClaim(t)
}

// TestResend_AgainstDisable resends a failed delivery while its URL is being switched off. It may be
// resent first and then canceled, or refused and stay failed, but never wait to be sent to a URL
// that is off.
func TestResend_AgainstDisable(t *testing.T) {
	for range 20 {
		createDeliveries(t, "alice-shop")
		exec(t, "UPDATE deliveries SET status = 'failed'")

		var resent, disabled *httptest.ResponseRecorder
		var wg sync.WaitGroup
		wg.Go(func() { resent = postResend("Alice", "1") })
		wg.Go(func() { disabled = deleteEndpoint("Alice", 1) })
		wg.Wait()

		checkStatus(t, disabled, http.StatusNoContent)
		if resent.Code == http.StatusAccepted {
			checkDeliveryStatus(t, "canceled")
		} else {
			checkRefused(t, resent, http.StatusConflict, urlIsOff)
			checkDeliveryStatus(t, "failed")
		}
	}
}

// TestResend_DisableInBetween stops one of the two halfway and starts the other, in both orders. The
// second must wait for the first, and then see what it did.
func TestResend_DisableInBetween(t *testing.T) {
	// The transaction is for whatever has to hold up the first of the two.
	setup := func(t *testing.T) pgx.Tx {
		t.Helper()
		createDeliveries(t, "alice-shop")
		exec(t, "UPDATE deliveries SET status = 'failed'")
		tx, err := testPool.Begin(t.Context())
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		t.Cleanup(func() { tx.Rollback(context.Background()) }) // does nothing after a commit
		return tx
	}

	t.Run("the resend is first", func(t *testing.T) {
		blocker := setup(t)
		// Stops the resend at its UPDATE, when it has already checked that the URL is on.
		if _, err := blocker.Exec(t.Context(), "SELECT 1 FROM deliveries WHERE id = 1 FOR UPDATE"); err != nil {
			t.Fatalf("lock delivery: %v", err)
		}
		resent := make(chan *httptest.ResponseRecorder, 1)
		go func() { resent <- postResend("Alice", "1") }()
		waitFor(t, waitingOnLock("UPDATE deliveries"), 1)

		disabled := make(chan *httptest.ResponseRecorder, 1)
		go func() { disabled <- deleteEndpoint("Alice", 1) }()
		waitFor(t, waitingOnLock("UPDATE webhook_endpoints"), 1)
		if err := blocker.Commit(t.Context()); err != nil {
			t.Fatalf("commit: %v", err)
		}

		checkStatus(t, <-resent, http.StatusAccepted)
		checkStatus(t, <-disabled, http.StatusNoContent)
		checkDeliveryStatus(t, "canceled")
	})

	t.Run("switching off is first", func(t *testing.T) {
		disabling := setup(t)
		if err := db.New(disabling).DisableWebhookEndpoint(t.Context(), 1); err != nil {
			t.Fatalf("disable: %v", err)
		}
		resent := make(chan *httptest.ResponseRecorder, 1)
		go func() { resent <- postResend("Alice", "1") }()
		waitFor(t, waitingOnLock("FOR SHARE"), 1)
		if err := disabling.Commit(t.Context()); err != nil {
			t.Fatalf("commit: %v", err)
		}

		checkRefused(t, <-resent, http.StatusConflict, urlIsOff)
		checkDeliveryStatus(t, "failed")
	})
}

// TestResend_Fails breaks each write of a resend, and the read of its URL. The delivery must stay as it was.
func TestResend_Fails(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault func(t *testing.T)
	}{
		{"reading the URL fails", func(t *testing.T) {
			injectFault(t,
				"ALTER TABLE webhook_endpoints RENAME COLUMN disabled_at TO disabled_hidden",
				"ALTER TABLE webhook_endpoints RENAME COLUMN disabled_hidden TO disabled_at")
		}},
		{"the update fails", func(t *testing.T) {
			injectFault(t,
				"ALTER TABLE deliveries ADD CONSTRAINT test_block_resend CHECK (status <> 'pending')",
				"ALTER TABLE deliveries DROP CONSTRAINT test_block_resend")
		}},
		{"commit fails", func(t *testing.T) { failCommitsAfter(t, "UPDATE", "deliveries") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			createDeliveries(t, "alice-shop") // a deposit of 500 to Alice's account, number 2
			exec(t, "UPDATE deliveries SET status = 'failed', attempts = 23")
			before := deliveryRow(t)
			tc.fault(t)

			checkRefused(t, postResend("Alice", "1"), http.StatusInternalServerError, "internal error")

			if after := deliveryRow(t); after != before {
				t.Errorf("delivery changed from %s to %s", before, after)
			}
			checkBalances(t, map[int64]int64{2: 500})
			checkLedgerClean(t)
		})
	}
}
