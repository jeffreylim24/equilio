package main

import (
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/jeffreylim24/equilio/backend/db"
)

// payAliceDuringOutage starts the relay and the workers, takes Alice's server down, and has Bob
// pay her 1 cent as many times as asked, pausing after each one.
func payAliceDuringOutage(t *testing.T, payments int, pauseAfterEach time.Duration) (alice db.Account, m *fakeMerchant) {
	t.Helper()
	resetDB(t)
	alice = createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	m = startFakeMerchant(t)
	addEndpoint(t, alice, m.url)
	seed(t, bob.ID, int64(payments))
	startLoop(t, runTestRelay)
	startLoop(t, runTestWorkers)

	m.down.Store(true)
	for range payments {
		checkStatus(t, postTransfer("Bob", bob.ID, alice.ID, 1), http.StatusCreated)
		time.Sleep(pauseAfterEach)
	}
	return alice, m
}

// countUnfinished counts the events and deliveries that something still has to happen to. It is one
// query, because an event that the relay handles between two queries could be missed by both.
const countUnfinished = `SELECT
	(SELECT count(*) FROM events WHERE processed_at IS NULL) +
	(SELECT count(*) FROM deliveries WHERE status IN ('pending', 'processing'))`

// waitUntilSettled calls whileWaiting repeatedly until every delivery is delivered or given up on.
func waitUntilSettled(t *testing.T, limit time.Duration, whileWaiting func()) {
	t.Helper()
	for deadline := time.Now().Add(limit); ; time.Sleep(50 * time.Millisecond) {
		unfinished := queryInt(t, countUnfinished)
		if unfinished == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d events or deliveries unfinished after %v", unfinished, limit)
		}
		whileWaiting()
	}
}

// TestOutage takes Alice's server down until every delivery has failed three times, as many as
// fit in 60 seconds, and then has it fail 30% of the time. It skips the waits between attempts;
// TestOutage_RealTime doesn't.
func TestOutage(t *testing.T) {
	const payments = 100
	alice, m := payAliceDuringOutage(t, payments, 0)
	waitFor(t, countUnprocessed, 0)
	const triedLessThan3 = "status = 'processing' OR (status = 'pending' AND attempts < 3)"
	for deadline := time.Now().Add(15 * time.Second); queryInt(t, "SELECT count(*) FROM deliveries WHERE "+triedLessThan3) > 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("deliveries were not tried three times within 15 seconds")
		}
		exec(t, "UPDATE deliveries SET next_attempt_at = now() WHERE status = 'pending' AND attempts < 3")
	}
	if saved, _ := m.received(); saved != 0 {
		t.Fatalf("merchant saved %d payments while it was down", saved)
	}

	m.failRate.Store(30)
	m.down.Store(false)
	waitUntilSettled(t, 20*time.Second, func() {
		exec(t, "UPDATE deliveries SET next_attempt_at = now() WHERE status = 'pending'")
	})

	checkMerchantHasAll(t, m, alice.ID, payments)
	checkLedgerClean(t)
	// About 15 of the 100 fail after saving, so the merchant must have been sent repeats.
	if _, repeats := m.received(); repeats == 0 {
		t.Error("merchant received no repeats, so this didn't test ignoring them")
	}
}

// TestOutage_RealTime takes Alice's server down for 60 real seconds while Bob keeps paying, and
// then has it fail 30% of the time. Nothing is skipped, so it takes several minutes:
//
//	SLOW_TESTS=1 go test -count=1 -timeout 60m -v -run TestOutage_RealTime .
func TestOutage_RealTime(t *testing.T) {
	if os.Getenv("SLOW_TESTS") == "" {
		t.Skip("takes several minutes; set SLOW_TESTS=1 to run it")
	}
	const payments = 20
	start := time.Now()
	alice, m := payAliceDuringOutage(t, payments, time.Minute/payments)
	if saved, _ := m.received(); saved != 0 {
		t.Fatalf("merchant saved %d payments while it was down", saved)
	}

	m.failRate.Store(30)
	m.down.Store(false)
	t.Logf("%v: merchant is back, failing 30%% of requests", time.Since(start).Round(time.Second))
	saved := 0
	waitUntilSettled(t, 55*time.Minute, func() {
		if n, _ := m.received(); n != saved {
			saved = n
			t.Logf("%v: merchant has %d of %d payments", time.Since(start).Round(time.Second), saved, payments)
		}
	})

	checkMerchantHasAll(t, m, alice.ID, payments)
	checkLedgerClean(t)
	_, repeats := m.received()
	t.Logf("%v: all delivered in %d attempts, with %d repeats ignored", time.Since(start).Round(time.Second),
		queryInt(t, "SELECT sum(attempts) FROM deliveries"), repeats)
}
