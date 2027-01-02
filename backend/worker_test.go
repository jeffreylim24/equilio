package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jeffreylim24/equilio/backend/db"
)

// createDeliveries resets the database and relays one $5 deposit to Alice, who has the given
// URLs. That gives one pending delivery per URL, all for event 1.
func createDeliveries(t *testing.T, urls ...string) {
	t.Helper()
	resetDB(t)
	alice := createAccount(t, "Alice")
	for _, url := range urls {
		addEndpoint(t, alice, url)
	}
	seed(t, alice.ID, 500)
	relayOne(t, true)
}

// relayDeposits deposits to each account in turn and relays each event, so that earlier ones have
// older deliveries.
func relayDeposits(t *testing.T, accounts ...db.Account) {
	t.Helper()
	for _, account := range accounts {
		seed(t, account.ID, 100)
		relayOne(t, true)
	}
}

// claim claims the next delivery for 30 seconds and checks which one it got.
func claim(t *testing.T, q *db.Queries, wantID int64) db.ClaimNextDeliveryRow {
	t.Helper()
	delivery, err := q.ClaimNextDelivery(t.Context(), db.ClaimNextDeliveryParams{LeaseSeconds: 30})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if delivery.ID != wantID {
		t.Fatalf("claimed delivery %d, want %d", delivery.ID, wantID)
	}
	return delivery
}

// checkNothingToClaim checks that no delivery is free.
func checkNothingToClaim(t *testing.T) {
	t.Helper()
	delivery, err := db.New(testPool).ClaimNextDelivery(t.Context(), db.ClaimNextDeliveryParams{LeaseSeconds: 30})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("claimed delivery %d (error %v), want none to be free", delivery.ID, err)
	}
}

// expireLeases ends every lease now, as if its worker had crashed and the time had passed.
func expireLeases(t *testing.T) {
	t.Helper()
	exec(t, "UPDATE deliveries SET locked_until = now() - interval '1 second' WHERE status = 'processing'")
}

// makeDue ends the wait of every scheduled retry.
func makeDue(t *testing.T) {
	t.Helper()
	exec(t, "UPDATE deliveries SET next_attempt_at = now()")
}

func TestClaimNextDelivery_ReturnsWhatToSend(t *testing.T) {
	createDeliveries(t, "alice-shop")

	got := claim(t, db.New(testPool), 1)

	if got.Url != "alice-shop" || got.EventID != 1 || got.EventType != "deposit.created" {
		t.Errorf("claimed %+v, want event 1, deposit.created, to alice-shop", got)
	}
	if !got.LeaseID.Valid {
		t.Error("claim has no lease ID")
	}
}

// TestClaimNextDelivery_OnlyOnce checks that a delivery being sent, or already sent, isn't
// claimed again, even though no transaction is open while it is being sent.
func TestClaimNextDelivery_OnlyOnce(t *testing.T) {
	createDeliveries(t, "alice-books", "alice-shop")
	q := db.New(testPool)

	first := claim(t, q, 1)
	claim(t, q, 2)
	checkNothingToClaim(t)

	markDelivered(t, first, 1)
	expireLeases(t)
	claim(t, q, 2) // delivery 1 is finished, so only 2 comes back
}

// markDelivered finishes a claimed delivery and checks how many rows that changed.
func markDelivered(t *testing.T, delivery db.ClaimNextDeliveryRow, wantRows int64) {
	t.Helper()
	rows, err := db.New(testPool).MarkDelivered(t.Context(), db.MarkDeliveredParams{ID: delivery.ID, LeaseID: delivery.LeaseID})
	if err != nil {
		t.Fatalf("mark delivered: %v", err)
	}
	if rows != wantRows {
		t.Errorf("mark delivered changed %d rows, want %d", rows, wantRows)
	}
}

// TestClaimNextDelivery_SkipsLockedRow claims while another worker's claim isn't committed yet.
func TestClaimNextDelivery_SkipsLockedRow(t *testing.T) {
	createDeliveries(t, "alice-books", "alice-shop")
	other, err := testPool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer other.Rollback(context.Background())
	claim(t, db.New(other), 1)

	// Fail instead of hanging if the claim waits for the other worker.
	ctx, cancel := context.WithTimeout(t.Context(), loopPause)
	defer cancel()
	delivery, err := db.New(testPool).ClaimNextDelivery(ctx, db.ClaimNextDeliveryParams{LeaseSeconds: 30})
	if err != nil || delivery.ID != 2 {
		t.Errorf("claimed delivery %d (error %v), want 2", delivery.ID, err)
	}
}

// TestClaimNextDelivery_OneAtATimePerURL gives Bob and Alice two deliveries each. While Bob's first
// is being sent, his second must wait and Alice's must not, also once it is his turn again.
func TestClaimNextDelivery_OneAtATimePerURL(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	addEndpoint(t, bob, "bob-shop") // registered first, so his turn is first
	addEndpoint(t, alice, "alice-shop")
	relayDeposits(t, bob, bob, alice, alice) // deliveries 1 to 4
	q := db.New(testPool)

	first := claim(t, q, 1)
	markDelivered(t, claim(t, q, 3), 1)
	claim(t, q, 4)
	checkNothingToClaim(t)

	markDelivered(t, first, 1)
	claim(t, q, 2)
}

// TestClaimNextDelivery_AllAtOnce has ten workers claim at the same instant, with something due for
// ten URLs. Each must get a different URL: not an error, and not the answer that nothing is due.
func TestClaimNextDelivery_AllAtOnce(t *testing.T) {
	const urls, rounds = 10, 20
	for _, perURL := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d due per URL", perURL), func(t *testing.T) {
			resetDB(t)
			alice := createAccount(t, "Alice")
			for i := range urls {
				addEndpoint(t, alice, fmt.Sprintf("alice-%d", i))
			}
			relayDeposits(t, slices.Repeat([]db.Account{alice}, perURL)...)

			for range rounds {
				var errs [urls]error
				var wg sync.WaitGroup
				for i := range urls {
					wg.Go(func() {
						_, errs[i] = db.New(testPool).ClaimNextDelivery(t.Context(), db.ClaimNextDeliveryParams{LeaseSeconds: 30})
					})
				}
				wg.Wait()

				if err := errors.Join(errs[:]...); err != nil {
					t.Fatalf("claims failed: %v", err)
				}
				busy := queryInt(t, "SELECT count(DISTINCT webhook_endpoint_id) FROM deliveries WHERE status = 'processing'")
				if busy != urls {
					t.Fatalf("%d URLs are being sent to, want %d", busy, urls)
				}
				exec(t, "UPDATE deliveries SET status = 'pending'")
			}
		})
	}
}

// TestClaimNextDelivery_TakesTurns queues three deliveries for Bob ahead of Alice's only one. Hers
// must come right after his first.
func TestClaimNextDelivery_TakesTurns(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	addEndpoint(t, bob, "bob-shop")
	addEndpoint(t, alice, "alice-shop")
	relayDeposits(t, bob, bob, bob, alice) // deliveries 1 to 4

	for _, want := range []int64{1, 4, 2, 3} {
		markDelivered(t, claim(t, db.New(testPool), want), 1)
	}
}

// TestClaimNextDelivery_OldestFirst has Bob's first delivery back from a failed attempt, which
// stores it after his second. It turns off index scans, which would sort the two anyway.
func TestClaimNextDelivery_OldestFirst(t *testing.T) {
	resetDB(t)
	bob := createAccount(t, "Bob")
	addEndpoint(t, bob, "bob-shop")
	relayDeposits(t, bob, bob) // deliveries 1 and 2
	leaseDelivery(t, 1)
	exec(t, "UPDATE deliveries SET status = 'pending' WHERE id = 1")
	tx, err := testPool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(t.Context(), "SET LOCAL enable_indexscan = off"); err != nil {
		t.Fatalf("turn off index scans: %v", err)
	}

	claim(t, db.New(tx), 1)
}

// TestClaimNextDelivery_NewURLGoesLast registers Alice's URL when Bob's has already had a turn and
// is waiting for the next. If new URLs went first, a merchant could jump the queue again and again
// by replacing theirs.
func TestClaimNextDelivery_NewURLGoesLast(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	addEndpoint(t, bob, "bob-shop")
	relayDeposits(t, bob, bob) // deliveries 1 and 2
	q := db.New(testPool)
	markDelivered(t, claim(t, q, 1), 1)

	addEndpoint(t, alice, "alice-shop")
	relayDeposits(t, alice) // delivery 3

	claim(t, q, 2)
	claim(t, q, 3)
}

// TestClaimNextDelivery_CrashedSendComesFirst crashes while sending Bob's second delivery, with his
// first waiting. Claiming the first would break the rule of one send per URL, every time.
func TestClaimNextDelivery_CrashedSendComesFirst(t *testing.T) {
	resetDB(t)
	bob := createAccount(t, "Bob")
	addEndpoint(t, bob, "bob-shop")
	relayDeposits(t, bob, bob) // deliveries 1 and 2
	leaseDelivery(t, 2)
	expireLeases(t)

	claim(t, db.New(testPool), 2)
}

// claimAll claims as the workers of a lane do until nothing is left for them, and returns the URLs in
// the order they came.
func claimAll(t *testing.T, q *db.Queries, from lane) (urls []string) {
	t.Helper()
	for {
		delivery, err := q.ClaimNextDelivery(t.Context(), db.ClaimNextDeliveryParams{
			SkipNew:      from.skipNew,
			SkipSlow:     from.skipSlow,
			LeaseSeconds: 30,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return urls
		}
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		urls = append(urls, delivery.Url)
	}
}

// TestClaimNextDelivery_Lanes gives Alice a URL of each kind. The quickest comes last, so that a worker
// that should skip the others would take them first.
func TestClaimNextDelivery_Lanes(t *testing.T) {
	for _, tc := range []struct {
		name string
		from lane
		want []string
	}{
		{"express", expressLane, []string{"proven"}},
		{"newcomer", newcomerLane, []string{"new", "proven"}},
		{"any", anyLane, []string{"new and slow", "slow", "new", "proven"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			createDeliveries(t, "new and slow", "slow", "new", "proven")
			setSlowFor(t, "new and slow", time.Minute)
			setSlowFor(t, "slow", time.Minute)
			makeProven(t, "slow")
			makeProven(t, "proven")

			if got := claimAll(t, db.New(testPool), tc.from); !slices.Equal(got, tc.want) {
				t.Errorf("claimed %q, want %q", got, tc.want)
			}
		})
	}
}

// TestClaimNextDelivery_ExpressFrom uses one transaction, in which now() stands still, to claim a
// microsecond before a URL stops being slow or new, and exactly then.
func TestClaimNextDelivery_ExpressFrom(t *testing.T) {
	for _, tc := range []struct{ name, tooEarly, inTime string }{
		{"no longer slow", "slow_until = now() + interval '1 microsecond'", "slow_until = now()"},
		{"no longer new", "created_at = now() - interval '10 minutes' + interval '1 microsecond'", "created_at = now() - interval '10 minutes'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			createDeliveries(t, "alice-shop")
			makeProven(t, "alice-shop")
			tx, err := testPool.Begin(t.Context())
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			defer tx.Rollback(context.Background())
			claimAfter := func(change string) []string {
				if _, err := tx.Exec(t.Context(), "UPDATE webhook_endpoints SET "+change); err != nil {
					t.Fatalf("set %s: %v", change, err)
				}
				return claimAll(t, db.New(tx), expressLane)
			}

			if got := claimAfter(tc.tooEarly); got != nil {
				t.Errorf("claimed %q a microsecond early, want nothing", got)
			}
			if got := claimAfter(tc.inTime); !slices.Equal(got, []string{"alice-shop"}) {
				t.Errorf("claimed %q in time, want alice-shop", got)
			}
		})
	}
}

// TestLease_OldWorkerCantFinish lets a lease run out, as after a crash, and gives the delivery to
// a second worker. If the first one was only slow, it must not be able to change it any more.
func TestLease_OldWorkerCantFinish(t *testing.T) {
	createDeliveries(t, "alice-shop")
	q := db.New(testPool)

	oldClaim := claim(t, q, 1)
	expireLeases(t)
	newClaim := claim(t, q, 1)

	markDelivered(t, oldClaim, 0)
	for _, attempts := range []int32{1, maxAttempts} { // one schedules a retry, the other gives up
		oldClaim.Attempts = attempts
		rows, err := recordResult(t.Context(), testPool, oldClaim, http.StatusInternalServerError, errors.New("merchant failed"), 0)
		if rows != 0 || err != nil {
			t.Errorf("old worker's failure on attempt %d changed %d rows (error %v), want 0", attempts, rows, err)
		}
	}
	checkDeliveryStatus(t, "processing")
	checkNothingToClaim(t)

	if newClaim.Attempts != 2 {
		t.Errorf("attempts = %d, want 2: the one that crashed counts too", newClaim.Attempts)
	}
	markDelivered(t, newClaim, 1)
}

// TestRecordResult_OldWorkerWritesNoAttempt has a worker answer after its lease ran out and another
// claimed the delivery. Only the second one's attempt counts, so only that one may be kept. The old one
// was slow, which isn't kept either.
func TestRecordResult_OldWorkerWritesNoAttempt(t *testing.T) {
	createDeliveries(t, "alice-shop")
	q := db.New(testPool)
	oldClaim := claim(t, q, 1)
	expireLeases(t)
	newClaim := claim(t, q, 1)
	setSlowFor(t, "alice-shop", 5*time.Minute)

	for _, tc := range []struct {
		status  int
		sendErr error
	}{
		{http.StatusOK, nil},
		{http.StatusInternalServerError, errors.New("merchant failed")},
	} {
		rows, err := recordResult(t.Context(), testPool, oldClaim, tc.status, tc.sendErr, slowSend)
		if rows != 0 || err != nil {
			t.Errorf("old worker's %d changed %d rows (error %v), want 0", tc.status, rows, err)
		}
	}
	checkAttempts(t)
	checkSlowFor(t, 5*time.Minute)

	rows, err := recordResult(t.Context(), testPool, newClaim, http.StatusOK, nil, 0)
	if rows != 1 || err != nil {
		t.Errorf("new worker's result changed %d rows (error %v), want 1", rows, err)
	}
	checkAttempts(t, "2 200 null")
}

// TestRecordResult_Atomic makes each of the three writes of a slow send fail at COMMIT in turn. The
// others must not stay behind: a delivery without its attempt, an attempt that is made again under the
// same number, or a URL that counts as slow for a send that was never recorded.
func TestRecordResult_Atomic(t *testing.T) {
	for _, tc := range []struct{ write, table string }{
		{"INSERT", "delivery_attempts"},
		{"UPDATE", "deliveries"},
		{"UPDATE", "webhook_endpoints"},
	} {
		t.Run(tc.table, func(t *testing.T) {
			createDeliveries(t, "alice-shop")
			delivery := claim(t, db.New(testPool), 1)
			setSlowFor(t, "alice-shop", 5*time.Minute)
			failCommitsAfter(t, tc.write, tc.table)

			if _, err := recordResult(t.Context(), testPool, delivery, http.StatusOK, nil, slowSend); err == nil {
				t.Error("recordResult succeeded, want an error")
			}

			checkDeliveryStatus(t, "processing")
			checkAttempts(t)
			checkSlowFor(t, 5*time.Minute)
		})
	}
}

// slowSend is a send just long enough to make its URL count as slow.
const slowSend = time.Second + time.Nanosecond

// setSlowFor makes a URL count as slow for d from now. With 0 it isn't slow.
func setSlowFor(t *testing.T, url string, d time.Duration) {
	t.Helper()
	exec(t, "UPDATE webhook_endpoints SET slow_until = now() + make_interval(secs => $2) WHERE url = $1", url, d.Seconds())
}

// checkSlowFor checks that the URL with ID 1 counts as slow for d from now, less the few seconds that
// the test has taken.
func checkSlowFor(t *testing.T, d time.Duration) {
	t.Helper()
	got := queryInt(t, "SELECT ceil(extract(epoch FROM slow_until - now()))::int FROM webhook_endpoints WHERE id = 1")
	if want := int(d.Seconds()); got > want || got < want-10 {
		t.Errorf("URL counts as slow for %d more seconds, want about %d", got, want)
	}
}

// TestRecordResult_SlowURL records sends to a URL that counts as slow for 5 more minutes. Only one that
// took over a second starts the 10 minutes again, and a quick one must not end them early: a URL that
// hangs every other time would then keep coming back to the lanes that skip slow ones.
func TestRecordResult_SlowURL(t *testing.T) {
	failed := errors.New("merchant failed")
	for _, tc := range []struct {
		name    string
		status  int
		sendErr error
		took    time.Duration
		want    time.Duration
	}{
		{"slow success", http.StatusOK, nil, slowSend, 10 * time.Minute},
		{"slow failure", http.StatusInternalServerError, failed, slowSend, 10 * time.Minute},
		{"success in exactly a second", http.StatusOK, nil, time.Second, 5 * time.Minute},
		{"failure in exactly a second", http.StatusInternalServerError, failed, time.Second, 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			createDeliveries(t, "alice-shop", "alice-books")
			delivery := claim(t, db.New(testPool), 1)
			setSlowFor(t, "alice-shop", 5*time.Minute)
			setSlowFor(t, "alice-books", 0)

			rows, err := recordResult(t.Context(), testPool, delivery, tc.status, tc.sendErr, tc.took)
			if rows != 1 || err != nil {
				t.Errorf("recordResult = %d, %v, want 1 and no error", rows, err)
			}

			checkSlowFor(t, tc.want)
			if n := queryInt(t, "SELECT count(*) FROM webhook_endpoints WHERE slow_until > now()"); n != 1 {
				t.Errorf("%d URLs count as slow, want only alice-shop", n)
			}
		})
	}
}

// TestRecordResult_DuringDisable records a slow send while its URL is being switched off, which has
// locked the URL but not its deliveries yet. Recording must wait for the URL before it locks the
// delivery, or each would hold what the other needs.
func TestRecordResult_DuringDisable(t *testing.T) {
	createDeliveries(t, "alice-shop")
	delivery := claim(t, db.New(testPool), 1)
	setSlowFor(t, "alice-shop", 5*time.Minute)
	disabling, err := testPool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer disabling.Rollback(context.Background())
	if err := db.New(disabling).DisableWebhookEndpoint(t.Context(), 1); err != nil {
		t.Fatalf("disable: %v", err)
	}

	type result struct {
		rows int64
		err  error
	}
	recorded := make(chan result, 1)
	go func() {
		rows, err := recordResult(t.Context(), testPool, delivery, http.StatusOK, nil, slowSend)
		recorded <- result{rows, err}
	}()
	waitFor(t, waitingOnLock("UPDATE webhook_endpoints"), 1)
	if err := db.New(disabling).CancelDeliveries(t.Context(), 1); err != nil {
		t.Fatalf("cancel deliveries: %v", err)
	}
	if err := disabling.Commit(t.Context()); err != nil {
		t.Fatalf("commit: %v", err)
	}

	if got := <-recorded; got.rows != 0 || got.err != nil {
		t.Errorf("recordResult = %d, %v, want 0 and no error", got.rows, got.err)
	}
	checkDeliveryStatus(t, "canceled")
	checkAttempts(t)
	checkSlowFor(t, 5*time.Minute)
}

// TestDeliveries_ProcessingNeedsLease uses direct SQL, because the claim always sets a lease.
func TestDeliveries_ProcessingNeedsLease(t *testing.T) {
	createDeliveries(t, "alice-shop")

	_, err := testPool.Exec(t.Context(), "UPDATE deliveries SET status = 'processing'")

	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.ConstraintName != "processing_has_lease" {
		t.Errorf("error = %v, want processing_has_lease to refuse it", err)
	}
}

// startMerchant runs a merchant's server that answers every request with handler.
func startMerchant(t *testing.T, handler http.HandlerFunc) (url string) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv.URL
}

// checkDeliveryStatus checks the status of delivery 1.
func checkDeliveryStatus(t *testing.T, want string) {
	t.Helper()
	var got string
	if err := testPool.QueryRow(t.Context(), "SELECT status FROM deliveries WHERE id = 1").Scan(&got); err != nil {
		t.Fatalf("read delivery: %v", err)
	}
	if got != want {
		t.Errorf("delivery status = %q, want %q", got, want)
	}
}

func TestDeliverNext_SendsEvent(t *testing.T) {
	var method, contentType, signature string
	var body []byte
	var openConns int32
	url := startMerchant(t, func(w http.ResponseWriter, r *http.Request) {
		method, contentType = r.Method, r.Header.Get("Content-Type")
		signature = r.Header.Get("Equilio-Signature")
		body, _ = io.ReadAll(r.Body)
		openConns = testPool.Stat().AcquiredConns()
		w.WriteHeader(http.StatusNoContent) // any 2xx counts, not only 200
	})
	createDeliveries(t, url)

	found, err := deliverNext(t.Context(), testPool, testClient(), anyLane)
	if !found || err != nil {
		t.Fatalf("deliverNext = %t, %v, want true and no error", found, err)
	}

	if method != "POST" || contentType != "application/json" {
		t.Errorf("got %s with content type %q, want POST with application/json", method, contentType)
	}
	var got struct {
		ID   int64
		Type string
		Data db.Transfer
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode body: %v (body: %s)", err, body)
	}
	if got.ID != 1 || got.Type != "deposit.created" || got.Data.ID != 1 || got.Data.Amount != 500 {
		t.Errorf("body = %s, want event 1, deposit.created, transfer 1 of 500", body)
	}
	if err := verifyWebhook(webhookSecret(url), signature, body, time.Now()); err != nil {
		t.Errorf("verify signature %q: %v", signature, err)
	}
	if openConns != 0 {
		t.Errorf("%d database connections in use while waiting for the merchant, want 0", openConns)
	}
	checkDeliveryStatus(t, "delivered")

	if found, err := deliverNext(t.Context(), testPool, testClient(), anyLane); found || err != nil {
		t.Errorf("second deliverNext = %t, %v, want nothing left to send", found, err)
	}
}

// TestDeliverNext_NotDelivered checks every way a merchant can fail to accept a delivery. It must
// not count as delivered, must wait before the next try, and must be free again after that.
func TestDeliverNext_NotDelivered(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"server error", answer500},
		{"redirect to a page that works", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/works" {
				http.Redirect(w, r, "/works", http.StatusFound)
			}
		}},
		{"connection dropped", dropConnection},
		{"no answer in time", neverAnswer},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			createDeliveries(t, startMerchant(t, tc.handler))
			client := testClient()
			client.Timeout = 200 * time.Millisecond // the real one would make this test slow

			found, err := deliverNext(t.Context(), testPool, client, anyLane)
			if !found || err == nil {
				t.Errorf("deliverNext = %t, %v, want true and an error", found, err)
			}

			checkDeliveryStatus(t, "pending")
			checkNothingToClaim(t)
			makeDue(t)
			claim(t, db.New(testPool), 1)
		})
	}
}

// checkAttempts checks the recorded attempts of delivery 1, in order. Each is written as
// "attempt status error", with "null" for what is missing.
func checkAttempts(t *testing.T, want ...string) {
	t.Helper()
	rows, err := testPool.Query(t.Context(), `
		SELECT concat_ws(' ', attempt, coalesce(http_status::text, 'null'), coalesce(error, 'null'))
		FROM delivery_attempts WHERE delivery_id = 1 ORDER BY attempt`)
	if err != nil {
		t.Fatalf("read attempts: %v", err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("read attempts: %v", err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("recorded attempts = %q, want %q", got, want)
	}
}

// TestDeliverNext_RecordsAttempt checks what is kept of each way a send can end. The reasons are
// fixed texts, because the real error can name an address on our own network.
func TestDeliverNext_RecordsAttempt(t *testing.T) {
	answer := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
	}
	hurried := testClient()
	hurried.Timeout = 200 * time.Millisecond // the real one would make this test slow

	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		client  *http.Client
		want    string
	}{
		{"accepted", answer(http.StatusNoContent), testClient(), "1 204 null"},
		{"server error", answer500, testClient(), "1 500 bad status"},
		{"redirect", answer(http.StatusFound), testClient(), "1 302 bad status"},
		{"redirect that can't be parsed", redirectBadly, testClient(), "1 null bad status"},
		{"connection dropped", dropConnection, testClient(), "1 null connection failed"},
		{"no answer in time", neverAnswer, hurried, "1 null timeout"},
		{"private address", answer(http.StatusOK), newWebhookClient(false), "1 null address not allowed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			createDeliveries(t, startMerchant(t, tc.handler))

			if found, _ := deliverNext(t.Context(), testPool, tc.client, anyLane); !found {
				t.Error("deliverNext found nothing to send")
			}

			checkAttempts(t, tc.want)
		})
	}
}

// TestDeliverNext_LimitsHeaders has merchants answer 200 with few or too many bytes of headers. Go's own
// limit is 10 MB, which takes over 150 MB of memory to read: enough to crash the server.
func TestDeliverNext_LimitsHeaders(t *testing.T) {
	headers := func(size int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Filler", strings.Repeat("x", size)) }
	}
	for _, tc := range []struct {
		name                    string
		handler                 http.HandlerFunc
		wantStatus, wantAttempt string
	}{
		{"just under 16 KB", headers(16_000), "delivered", "1 200 null"},
		{"just over 16 KB", headers(16_384), "pending", "1 null connection failed"},
		{"20 early answers of 1 KB", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Filler", strings.Repeat("x", 1000))
			for range 20 {
				w.WriteHeader(http.StatusEarlyHints)
			}
			w.Header().Del("Filler")
		}, "pending", "1 null connection failed"},
	} {
		httpURL := startMerchant(t, tc.handler)
		httpsURL, httpsClient := startHTTPSMerchant(t, tc.handler)
		for _, merchant := range []struct {
			scheme, url string
			client      *http.Client
		}{{"http", httpURL, testClient()}, {"https", httpsURL, httpsClient}} {
			t.Run(tc.name+" over "+merchant.scheme, func(t *testing.T) {
				createDeliveries(t, merchant.url)

				if found, _ := deliverNext(t.Context(), testPool, merchant.client, anyLane); !found {
					t.Error("deliverNext found nothing to send")
				}

				checkDeliveryStatus(t, tc.wantStatus)
				checkAttempts(t, tc.wantAttempt)
				checkNothingToClaim(t) // a retry has to wait
				if tc.wantStatus == "pending" {
					makeDue(t)
					claim(t, db.New(testPool), 1)
				}
			})
		}
	}
}

// TestDeliverNext_EndlessBody has a merchant answer 200 with a body that never ends. Only the status
// counts, so the worker must not wait for the rest.
func TestDeliverNext_EndlessBody(t *testing.T) {
	createDeliveries(t, startMerchant(t, func(w http.ResponseWriter, _ *http.Request) {
		for chunk := make([]byte, 64<<10); ; {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))

	start := time.Now()
	if found, err := deliverNext(t.Context(), testPool, testClient(), anyLane); !found || err != nil {
		t.Errorf("deliverNext = %t, %v, want true and no error", found, err)
	}

	if took := time.Since(start); took > time.Second {
		t.Errorf("took %v, want it not to read the body", took)
	}
	checkDeliveryStatus(t, "delivered")
}

// TestWorkerLog_MerchantsText has merchants put a fake alarm in every text of theirs that an error can
// repeat. Each failure must be one short line in the log, and the alarm can't begin one.
func TestWorkerLog_MerchantsText(t *testing.T) {
	const alarm = "\n2027/01/01 00:00:00 LEDGER PROBLEM: fake"
	badCertificate, strict := startMerchantNamed(t, "shop.example"+alarm)

	for _, tc := range []struct {
		name   string
		url    string
		client *http.Client
		want   string
	}{
		{"status text", startMerchant(t, answerRaw(t, "HTTP/1.1 500 LEDGER PROBLEM: fake\r\nContent-Length: 0\r\n\r\n")),
			testClient(), "merchant answered 500\n"},
		{"not HTTP", startMerchant(t, answerRaw(t, strings.Repeat("\x00", 10_000)+"\r\n\r\n")), testClient(), "malformed HTTP"},
		{"certificate", badCertificate, strict, "certificate is valid for"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			createDeliveries(t, tc.url)
			logged := captureLog(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			runLoop(ctx, "worker", neverPaused, func(context.Context) (bool, error) {
				defer cancel() // once is enough
				return deliverNext(t.Context(), testPool, tc.client, anyLane)
			})

			got := logged.String()
			if !strings.Contains(got, tc.want) {
				t.Errorf("log = %.300q, want it to say %q", got, tc.want)
			}
			if lines := strings.Count(got, "\n"); lines != 1 || len(got) > 1000 {
				t.Errorf("log has %d lines and %d bytes, want 1 line of at most 1,000: %.300q", lines, len(got), got)
			}
		})
	}
}

// startMerchantNamed runs an HTTPS server whose certificate, signed by nobody, is for name. It returns a
// URL with another name, and a webhook client that checks certificates in Go, as on Linux, and not with
// the help of macOS.
func startMerchantNamed(t *testing.T, name string) (url string, client *http.Client) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{name}, NotAfter: time.Now().Add(time.Hour)}
	certificate, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{certificate}, PrivateKey: key}}}
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // it would log that the client hung up
	srv.StartTLS()
	t.Cleanup(srv.Close)

	client = testClient()
	trustOnly(client, x509.NewCertPool())
	return strings.Replace(srv.URL, "127.0.0.1", "localhost", 1), client
}

// TestDeliverNext_RecordsUnusableURL has a URL that no request can be made for, so nobody answered.
// Registering refuses such a URL, so the test adds it directly.
func TestDeliverNext_RecordsUnusableURL(t *testing.T) {
	createDeliveries(t, "http://127.0.0.1/\x7f")

	if found, err := deliverNext(t.Context(), testPool, testClient(), anyLane); !found || err == nil {
		t.Errorf("deliverNext = %t, %v, want true and an error", found, err)
	}

	checkAttempts(t, "1 null connection failed")
}

// TestDeliverNext_ClaimFails breaks the database before anything is sent. The worker must report that
// it found nothing, or it would try again without a pause for as long as the database is down.
func TestDeliverNext_ClaimFails(t *testing.T) {
	var received atomic.Int32
	createDeliveries(t, startMerchant(t, func(http.ResponseWriter, *http.Request) { received.Add(1) }))
	injectFault(t,
		"ALTER TABLE deliveries ADD CONSTRAINT test_block_claim CHECK (status <> 'processing')",
		"ALTER TABLE deliveries DROP CONSTRAINT test_block_claim")

	if found, err := deliverNext(t.Context(), testPool, testClient(), anyLane); found || err == nil {
		t.Errorf("deliverNext = %t, %v, want false and an error", found, err)
	}

	checkDeliveryStatus(t, "pending")
	if n := received.Load(); n != 0 {
		t.Errorf("merchant received %d requests, want 0", n)
	}
}

// TestDeliverNext_MarkFails breaks the database after the merchant has answered 200. We can't
// record that, so the delivery must be sent again: twice is safe, never is not.
func TestDeliverNext_MarkFails(t *testing.T) {
	var received atomic.Int32
	createDeliveries(t, startMerchant(t, func(http.ResponseWriter, *http.Request) { received.Add(1) }))

	t.Run("fault", func(t *testing.T) { // its own subtest, so the fault is repaired when it ends
		injectFault(t,
			"ALTER TABLE deliveries ADD CONSTRAINT test_block_mark CHECK (status <> 'delivered')",
			"ALTER TABLE deliveries DROP CONSTRAINT test_block_mark")
		if found, err := deliverNext(t.Context(), testPool, testClient(), anyLane); found || err == nil {
			t.Errorf("deliverNext = %t, %v, want false and an error", found, err)
		}
		checkDeliveryStatus(t, "processing")
	})

	expireLeases(t)
	if _, err := deliverNext(t.Context(), testPool, testClient(), anyLane); err != nil {
		t.Errorf("deliverNext after the repair: %v", err)
	}
	checkDeliveryStatus(t, "delivered")
	if n := received.Load(); n != 2 {
		t.Errorf("merchant received the event %d times, want 2", n)
	}
}

// TestDeliverNext_ScheduleFails breaks the database after the merchant has failed. The retry can't
// be scheduled, so the lease has to bring the delivery back.
func TestDeliverNext_ScheduleFails(t *testing.T) {
	createDeliveries(t, startMerchant(t, answer500))

	t.Run("fault", func(t *testing.T) { // its own subtest, so the fault is repaired when it ends
		injectFault(t,
			"ALTER TABLE deliveries ADD CONSTRAINT test_block_retry CHECK (status <> 'pending') NOT VALID",
			"ALTER TABLE deliveries DROP CONSTRAINT test_block_retry")
		if found, err := deliverNext(t.Context(), testPool, testClient(), anyLane); found || err == nil {
			t.Errorf("deliverNext = %t, %v, want false and an error", found, err)
		}
	})

	checkDeliveryStatus(t, "processing")
	expireLeases(t)
	claim(t, db.New(testPool), 1)
}

// answer500 is a merchant whose server always fails.
func answer500(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }

// dropConnection is a merchant whose server closes the connection without an answer.
func dropConnection(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

// neverAnswer is a merchant whose server keeps the sender waiting until it gives up.
func neverAnswer(_ http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, r.Body) // the server only notices the client giving up once this is read
	<-r.Context().Done()
}

// redirectBadly is a merchant whose server answers with a redirect to a URL that can't be parsed,
// for which Go reports an error and no status.
func redirectBadly(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Location", "/path-secret%zz?key=query-secret")
	w.WriteHeader(http.StatusFound)
}

// TestDeliverNext_ErrorHidesURL fails deliveries to a URL with a secret in its path and one in its
// query, as some platforms give out. The error is logged, so it must say what went wrong without
// either.
func TestDeliverNext_ErrorHidesURL(t *testing.T) {
	dropped := startMerchant(t, dropConnection)
	silent := startMerchant(t, neverAnswer)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close() // nothing listens there any more
	badRedirect := startMerchant(t, redirectBadly)
	hurried := testClient()
	hurried.Timeout = 200 * time.Millisecond // the real one would make this test slow

	cases := []struct {
		name   string
		url    string
		client *http.Client
		want   string
		wantIs error // nil if the cause has no value to match
	}{
		{"connection dropped", dropped, testClient(), "EOF", io.EOF},
		{"connection refused", closed.URL, testClient(), "connection refused", syscall.ECONNREFUSED},
		{"no answer in time", silent, hurried, "Client.Timeout exceeded", context.DeadlineExceeded},
		{"private address", dropped, newWebhookClient(false), "address is not public", errPrivateAddress},
		{"URL that can't be parsed", dropped + "/\x7f", testClient(), "invalid control character", nil},
		{"redirect that can't be parsed", badRedirect, testClient(), "redirect that can't be parsed", nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			createDeliveries(t, tc.url+"/path-secret?key=query-secret")

			_, err := deliverNext(t.Context(), testPool, tc.client, anyLane)

			if err == nil {
				t.Fatal("deliverNext succeeded, want an error")
			}
			if msg := err.Error(); strings.Contains(msg, "path-secret") || strings.Contains(msg, "query-secret") {
				t.Errorf("error shows the URL's secrets: %s", msg)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to say %q", err, tc.want)
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Errorf("error = %v, want it to wrap %v", err, tc.wantIs)
			}
		})
	}
}

// TestDeliverNext_MeasuresSend checks that the time a send takes reaches recordResult, by sending to a
// URL that doesn't answer and to one that fails at once.
func TestDeliverNext_MeasuresSend(t *testing.T) {
	impatient := testClient()
	impatient.Timeout = 1100 * time.Millisecond // just over what counts as slow

	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		want    time.Duration
	}{
		{"no answer in time", neverAnswer, 10 * time.Minute},
		{"quick failure", answer500, 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := startMerchant(t, tc.handler)
			createDeliveries(t, url)
			setSlowFor(t, url, 5*time.Minute)

			if found, err := deliverNext(t.Context(), testPool, impatient, anyLane); !found || err == nil {
				t.Errorf("deliverNext = %t, %v, want true and an error", found, err)
			}

			checkSlowFor(t, tc.want)
		})
	}
}

// TestDeliverNext_NewURLHangsOnce sends to a new URL that doesn't answer. That marks it, so its next
// delivery is left to the workers that take any URL.
func TestDeliverNext_NewURLHangsOnce(t *testing.T) {
	resetDB(t)
	bob := createAccount(t, "Bob")
	url := startMerchant(t, neverAnswer)
	addEndpoint(t, bob, url)
	relayDeposits(t, bob, bob)
	impatient := testClient()
	impatient.Timeout = 1100 * time.Millisecond // just over what counts as slow

	if found, err := deliverNext(t.Context(), testPool, impatient, newcomerLane); !found || err == nil {
		t.Errorf("deliverNext = %t, %v, want true and an error", found, err)
	}

	q := db.New(testPool)
	if got := claimAll(t, q, newcomerLane); got != nil {
		t.Errorf("newcomer workers claimed %q again, want nothing", got)
	}
	claim(t, q, 2)
}

func TestRetryWait(t *testing.T) {
	want := map[int32]time.Duration{
		1:  10 * time.Second,
		2:  20 * time.Second,
		3:  40 * time.Second,
		12: 20480 * time.Second, // 5 h 41 min, the last one under the limit
		13: 6 * time.Hour,
		14: 6 * time.Hour,
	}
	for attempt, wait := range want {
		if got := retryWait(attempt); got != wait {
			t.Errorf("wait after attempt %d = %v, want %v", attempt, got, wait)
		}
	}
}

// TestDeliverNext_SpreadsRetries fails the third attempt of ten deliveries. Each must wait 40
// seconds plus up to half of that again, and they must not all come back together.
func TestDeliverNext_SpreadsRetries(t *testing.T) {
	platform := startMerchant(t, answer500)
	var urls []string
	for i := range 10 {
		urls = append(urls, fmt.Sprintf("%s/shop-%d", platform, i))
	}
	createDeliveries(t, urls...)
	exec(t, "UPDATE deliveries SET attempts = 2")

	for range urls {
		deliverNext(t.Context(), testPool, testClient(), anyLane)
	}

	shortest := queryInt(t, "SELECT ceil(extract(epoch FROM min(next_attempt_at) - now()))::int FROM deliveries")
	longest := queryInt(t, "SELECT ceil(extract(epoch FROM max(next_attempt_at) - now()))::int FROM deliveries")
	if shortest < 35 || longest > 60 { // a little time has passed since they were scheduled
		t.Errorf("retries due in %d to %d seconds, want 40 to 60", shortest, longest)
	}
	if longest-shortest < 2 {
		t.Errorf("retries due in %d to %d seconds, want them spread out", shortest, longest)
	}
}

// TestDeliverNext_GivesUp fails attempts 22 and 23. Only the last one may give up, and after that
// the delivery must never be sent again by itself.
func TestDeliverNext_GivesUp(t *testing.T) {
	createDeliveries(t, startMerchant(t, answer500))
	exec(t, "UPDATE deliveries SET attempts = 21")

	deliverNext(t.Context(), testPool, testClient(), anyLane)
	checkDeliveryStatus(t, "pending")

	makeDue(t)
	deliverNext(t.Context(), testPool, testClient(), anyLane)
	checkDeliveryStatus(t, "failed")

	makeDue(t)
	exec(t, "UPDATE deliveries SET locked_until = now() - interval '1 second'")
	checkNothingToClaim(t)
}

// TestDeliverNext_RejectedMessageStepsAside: Bob's server refuses his first event every time. His
// second one must still arrive.
func TestDeliverNext_RejectedMessageStepsAside(t *testing.T) {
	resetDB(t)
	bob := createAccount(t, "Bob")
	addEndpoint(t, bob, startMerchant(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct{ ID int64 }
		if json.NewDecoder(r.Body).Decode(&body); body.ID == 1 {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	for range 2 {
		seed(t, bob.ID, 100)
		relayOne(t, true)
	}

	for range 2 {
		deliverNext(t.Context(), testPool, testClient(), anyLane)
	}

	checkDeliveryStatus(t, "pending")
	if n := queryInt(t, "SELECT count(*) FROM deliveries WHERE id = 2 AND status = 'delivered'"); n != 1 {
		t.Error("delivery 2 was not delivered, want it to go ahead of the rejected one")
	}
}

// TestRunWorkers_SlowMerchant queues more deliveries for Bob than there are workers, all ahead of
// Alice's, while Bob's server doesn't answer. Alice must still get hers.
func TestRunWorkers_SlowMerchant(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	bobAnswers := make(chan struct{})
	addEndpoint(t, bob, startMerchant(t, func(http.ResponseWriter, *http.Request) { <-bobAnswers }))
	addEndpoint(t, alice, startMerchant(t, func(http.ResponseWriter, *http.Request) {}))
	for range workerCount + 2 {
		seed(t, bob.ID, 100)
		relayOne(t, true)
	}
	seed(t, alice.ID, 100)
	relayOne(t, true)

	startLoop(t, runTestWorkers)
	// Runs before startLoop's cleanup and closing Bob's server, which both wait for his answers.
	t.Cleanup(func() { close(bobAnswers) })

	waitFor(t, "SELECT count(*) FROM deliveries WHERE status = 'delivered'", 1) // Alice's
}

// TestRunWorkers_ManySlowURLs has more URLs that never answer than there are workers, each with a
// backlog older than Alice's delivery. A send of 200 ms doesn't count as slow, so they share their lanes
// with Alice, whose URL is new too, and only the turns help her. Hers must get through before the backlog
// is cleared, which would take over 7 seconds (360 sends, at most 10 at a time), longer than waitFor
// allows.
func TestRunWorkers_ManySlowURLs(t *testing.T) {
	resetDB(t)
	slow := startFakeMerchant(t)
	slow.hang.Store(true)
	for i := range 4 {
		account := createAccount(t, fmt.Sprintf("Slow-%d", i))
		for j := range 3 {
			addEndpoint(t, account, fmt.Sprintf("%s/%d/%d", slow.url, i, j))
		}
		relayDeposits(t, slices.Repeat([]db.Account{account}, 30)...)
	}
	alice := createAccount(t, "Alice")
	healthy := startFakeMerchant(t)
	addEndpoint(t, alice, healthy.url)
	relayDeposits(t, alice)

	startLoop(t, func(ctx context.Context, pool *pgxpool.Pool) {
		client := testClient()
		client.Timeout = 200 * time.Millisecond // the real one would make this test slow
		runWorkers(ctx, pool, client, neverPaused)
	})

	waitFor(t, "SELECT count(*) FROM deliveries WHERE status = 'delivered'", 1) // Alice's
}

// TestRunWorkers_Lanes has more URLs that never answer than there are workers, each with a backlog, and
// every send to them takes the real 10 seconds. All of Alice's webhooks must arrive within waitFor's 5
// seconds: with only turns, she gets one per round. The silent URLs must keep the workers that may take
// them busy, and no others. In the last case that is all ten: until a URL has hung once, nobody knows.
func TestRunWorkers_Lanes(t *testing.T) {
	markSlow := func(t *testing.T, url string) {
		makeProven(t, url) // or express workers would already skip it for being new
		setSlowFor(t, url, time.Minute)
	}
	leaveNew := func(*testing.T, string) {}
	for _, tc := range []struct {
		name              string
		prepareSilent     func(t *testing.T, url string)
		prepareAlice      func(t *testing.T, url string)
		webhooks, silents int // for Alice, and being sent to silent URLs
	}{
		{"proven URL, silent ones marked slow", markSlow, makeProven, 50, 3},
		{"new URL, silent ones marked slow", markSlow, leaveNew, 20, 3},
		{"proven URL, silent ones new", leaveNew, makeProven, 50, 6},
		{"nothing for Alice, silent ones proven", makeProven, makeProven, 0, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetDB(t)
			silent := startFakeMerchant(t)
			silent.hang.Store(true)
			for i := range 4 {
				account := createAccount(t, fmt.Sprintf("Silent-%d", i))
				for j := range 3 {
					url := fmt.Sprintf("%s/%d/%d", silent.url, i, j)
					addEndpoint(t, account, url)
					tc.prepareSilent(t, url)
				}
				relayDeposits(t, slices.Repeat([]db.Account{account}, 3)...)
			}
			alice := createAccount(t, "Alice")
			healthy := startFakeMerchant(t)
			addEndpoint(t, alice, healthy.url)
			tc.prepareAlice(t, healthy.url)
			relayDeposits(t, slices.Repeat([]db.Account{alice}, tc.webhooks)...)

			startLoop(t, runTestWorkers)

			waitFor(t, "SELECT count(*) FROM deliveries WHERE status = 'delivered'", tc.webhooks)
			waitFor(t, "SELECT count(*) FROM deliveries WHERE status = 'processing'", tc.silents)
		})
	}
}
