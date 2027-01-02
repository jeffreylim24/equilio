package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeffreylim24/equilio/backend/db"
	"golang.org/x/time/rate"
)

// limitsStart is when the tests that pass in the time begin.
var limitsStart = time.Date(2027, time.March, 1, 12, 0, 0, 0, time.UTC)

// countAllowed calls allow n times and returns how many calls passed.
func countAllowed(n int, allow func() (bool, time.Duration)) (passed int) {
	for range n {
		if ok, _ := allow(); ok {
			passed++
		}
	}
	return passed
}

func TestLimits(t *testing.T) {
	l := newLimits("")
	for _, tc := range []struct {
		name    string
		limiter *keyedLimiter
		burst   int
		refill  time.Duration // until one more may pass
	}{
		{"sign-ups per IP", l.signUpsPerIP, 5, 12 * time.Minute},
		{"requests per IP", l.requestsPerIP, 40, 50 * time.Millisecond},
		{"requests per merchant", l.requestsPerMerchant, 20, 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := func(key string, now time.Time) func() (bool, time.Duration) {
				return func() (bool, time.Duration) { return tc.limiter.allow(key, now) }
			}

			// Refused calls are in here too: they must not push the next success further away.
			if got := countAllowed(tc.burst+100, at("alice", limitsStart)); got != tc.burst {
				t.Errorf("%d passed at once, want %d", got, tc.burst)
			}
			if _, retryAfter := tc.limiter.allow("alice", limitsStart); retryAfter != tc.refill {
				t.Errorf("retryAfter = %v, want %v", retryAfter, tc.refill)
			}
			if got := countAllowed(tc.burst+1, at("bob", limitsStart)); got != tc.burst {
				t.Errorf("%d passed for another key, want %d", got, tc.burst)
			}

			if ok, _ := tc.limiter.allow("alice", limitsStart.Add(tc.refill-time.Millisecond)); ok {
				t.Error("passed before the wait was over")
			}
			if got := countAllowed(2, at("alice", limitsStart.Add(tc.refill))); got != 1 {
				t.Errorf("%d passed after waiting %v, want 1", got, tc.refill)
			}
		})
	}
}

// TestKeyedLimiter_DropsUnusedKeys checks that memory doesn't grow with every address ever seen, and
// that a key isn't dropped while it still has something to remember.
func TestKeyedLimiter_DropsUnusedKeys(t *testing.T) {
	limiter := newLimits("").signUpsPerIP
	limiter.allow("unused", limitsStart)
	aMinuteLater := limitsStart.Add(time.Minute)
	countAllowed(5, func() (bool, time.Duration) { return limiter.allow("used", aMinuteLater) })

	anHourLater := limitsStart.Add(time.Hour)
	limiter.allow("new", anHourLater)

	if _, found := limiter.keys["unused"]; found || len(limiter.keys) != 2 {
		t.Errorf("%d keys are kept (unused is one of them: %t), want 2 without it", len(limiter.keys), found)
	}
	// 59 minutes give back 4 of the 5 sign-ups, and most of the last.
	if got := countAllowed(5, func() (bool, time.Duration) { return limiter.allow("used", anHourLater) }); got != 4 {
		t.Errorf("%d passed 59 minutes after using all 5, want 4", got)
	}
}

func TestDailyCounter(t *testing.T) {
	const alice, bob = 1, 2
	counter := newDailyCounter()
	// Already March 2 in Singapore, but March 1 in UTC.
	evening := time.Date(2027, time.March, 2, 7, 30, 0, 0, time.FixedZone("SGT", 8*60*60))
	count := func(merchantID int64, now time.Time) int {
		return countAllowed(1100, func() (bool, time.Duration) { return counter.allow(merchantID, now) })
	}

	if got := count(alice, evening); got != 1000 {
		t.Errorf("%d passed in a day, want 1000", got)
	}
	if ok, retryAfter := counter.allow(alice, evening); ok || retryAfter != 30*time.Minute {
		t.Errorf("allow = %t, %v, want a refusal until midnight, in 30m", ok, retryAfter)
	}
	if got := count(bob, evening); got != 1000 {
		t.Errorf("%d passed for another merchant, want 1000", got)
	}

	if ok, _ := counter.allow(alice, evening.Add(30*time.Minute-time.Nanosecond)); ok {
		t.Error("passed just before midnight")
	}
	midnight := evening.Add(30 * time.Minute)
	if got := count(alice, midnight); got != 1000 {
		t.Errorf("%d passed the next day, want 1000", got)
	}
	if len(counter.writes) != 1 {
		t.Errorf("%d merchants are kept, want only the one of the new day", len(counter.writes))
	}
	// A request that read the clock just before midnight can arrive after one of the new day.
	if ok, _ := counter.allow(alice, midnight.Add(-time.Nanosecond)); ok {
		t.Error("a late request of the day before started the count again")
	}
}

// TestLimits_AtOnce sends many requests at the same moment. Without a lock, two of them could take
// the same place.
func TestLimits_AtOnce(t *testing.T) {
	l := newLimits("")
	for _, tc := range []struct {
		name  string
		allow func(i int) (bool, time.Duration)
		want  int64
	}{
		{"rate", func(i int) (bool, time.Duration) {
			return l.requestsPerIP.allow(strconv.Itoa(i%2), limitsStart)
		}, 2 * 40},
		{"daily", func(i int) (bool, time.Duration) {
			return l.writesPerMerchant.allow(int64(i%2), limitsStart)
		}, 2 * 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var passed atomic.Int64
			var wg sync.WaitGroup
			for i := range 2200 {
				wg.Go(func() {
					if ok, _ := tc.allow(i); ok {
						passed.Add(1)
					}
				})
			}
			wg.Wait()
			if got := passed.Load(); got != tc.want {
				t.Errorf("%d passed, want %d", got, tc.want)
			}
		})
	}
}

func TestClientIP(t *testing.T) {
	const header = "Fly-Client-IP"
	for _, tc := range []struct {
		name             string
		configured       string // CLIENT_IP_HEADER
		sent, remoteAddr string
		want             string
	}{
		{"header not trusted", "", "203.0.113.9", "192.0.2.1:5000", "192.0.2.1"},
		{"header trusted", header, "203.0.113.9", "192.0.2.1:5000", "203.0.113.9"},
		{"header missing", header, "", "192.0.2.1:5000", "192.0.2.1"},
		{"header not an address", header, "unknown", "192.0.2.1:5000", "192.0.2.1"},
		{"IPv4 written as IPv6", header, "::ffff:203.0.113.9", "192.0.2.1:5000", "203.0.113.9"},
		{"IPv6", header, "2001:db8:1:2::1", "192.0.2.1:5000", "2001:db8:1:2::"},
		{"IPv6 in the same /64", header, "2001:db8:1:2:ffff::9", "192.0.2.1:5000", "2001:db8:1:2::"},
		{"IPv6 in the next /64", header, "2001:db8:1:3::1", "192.0.2.1:5000", "2001:db8:1:3::"},
		{"IPv6 connection", "", "", "[2001:db8:1:2::1]:5000", "2001:db8:1:2::"},
		{"connection without an IP address", "", "", "@", "@"},
		{"IPv6 connection with a zone", "", "", "[fe80::1%eth0]:5000", "fe80::"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tc.remoteAddr
			if tc.sent != "" {
				r.Header.Set(header, tc.sent)
			}
			if got := newLimits(tc.configured).clientIP(r); got != tc.want {
				t.Errorf("clientIP = %q, want %q", got, tc.want)
			}
		})
	}
}

// limitedServer returns a server with low limits that give nothing back during a test. It reads the
// client's address from testIPHeader.
func limitedServer(requestsPerIP, signUpsPerIP, requestsPerMerchant int) *Server {
	l := newLimits(testIPHeader)
	hourly := rate.Every(time.Hour)
	l.requestsPerIP = newKeyedLimiter(hourly, requestsPerIP)
	l.signUpsPerIP = newKeyedLimiter(hourly, signUpsPerIP)
	l.requestsPerMerchant = newKeyedLimiter(hourly, requestsPerMerchant)
	return &Server{queries: db.New(testPool), pool: testPool, limits: l}
}

// checkTooMany checks that the response is a 429 that says what there was too much of, and when to
// come back.
func checkTooMany(t *testing.T, rec *httptest.ResponseRecorder, wantMessage string) {
	t.Helper()
	checkStatus(t, rec, http.StatusTooManyRequests)
	if got := errorMessage(t, rec); got != wantMessage {
		t.Errorf("error = %q, want %q", got, wantMessage)
	}
	if seconds, err := strconv.Atoi(rec.Header().Get("Retry-After")); err != nil || seconds < 1 {
		t.Errorf("Retry-After = %q, want at least 1", rec.Header().Get("Retry-After"))
	}
}

const (
	tooManyFromIP       = "too many requests from your address"
	tooManySignUps      = "too many sign-ups from your address"
	tooManyFromMerchant = "too many requests from this merchant"
	tooManyWrites       = "at most 1000 POST and DELETE requests a day"
)

// The addresses of three clients.
const ip1, ip2, ip3 = "203.0.113.1", "203.0.113.2", "203.0.113.3"

func signUpFrom(clientIP string) request {
	return request{method: http.MethodPost, path: "/merchants", body: `{"name": "Carol"}`, clientIP: clientIP}
}

func listAccountsFrom(clientIP, apiKey string) request {
	return request{method: http.MethodGet, path: "/accounts", apiKey: apiKey, clientIP: clientIP}
}

// TestRateLimited_Response goes through the routes, to check what each limit counts by.
func TestRateLimited_Response(t *testing.T) {
	resetDB(t)
	createMerchant(t, "Alice", "Alice-key")
	createMerchant(t, "Bob", "Bob-key")

	t.Run("per IP", func(t *testing.T) {
		srv := limitedServer(2, 9, 9)
		unknownPath := request{method: http.MethodGet, path: "/unknown", clientIP: ip1}
		checkStatus(t, sendTo(srv, unknownPath), http.StatusNotFound)
		checkStatus(t, sendTo(srv, listAccountsFrom(ip1, "Alice-key")), http.StatusOK)

		checkTooMany(t, sendTo(srv, unknownPath), tooManyFromIP)
		checkTooMany(t, sendTo(srv, listAccountsFrom(ip1, "Bob-key")), tooManyFromIP)
		checkStatus(t, sendTo(srv, listAccountsFrom(ip2, "Alice-key")), http.StatusOK)
		checkStatus(t, sendTo(srv, request{method: http.MethodGet, path: "/healthz", clientIP: ip1}), http.StatusOK)
	})

	t.Run("sign-ups", func(t *testing.T) {
		srv := limitedServer(9, 1, 9)
		checkStatus(t, sendTo(srv, signUpFrom(ip1)), http.StatusCreated)

		checkTooMany(t, sendTo(srv, signUpFrom(ip1)), tooManySignUps)
		checkStatus(t, sendTo(srv, signUpFrom(ip2)), http.StatusCreated)
		checkStatus(t, sendTo(srv, listAccountsFrom(ip1, "Alice-key")), http.StatusOK)
	})

	t.Run("per merchant", func(t *testing.T) {
		srv := limitedServer(9, 9, 2)
		checkStatus(t, sendTo(srv, listAccountsFrom(ip1, "Alice-key")), http.StatusOK)
		checkStatus(t, sendTo(srv, listAccountsFrom(ip2, "Alice-key")), http.StatusOK)

		checkTooMany(t, sendTo(srv, listAccountsFrom(ip3, "Alice-key")), tooManyFromMerchant)
		checkStatus(t, sendTo(srv, listAccountsFrom(ip1, "Bob-key")), http.StatusOK)
	})

	t.Run("healthz never", func(t *testing.T) {
		srv := limitedServer(1, 1, 1)
		for range 3 {
			checkStatus(t, sendTo(srv, request{method: http.MethodGet, path: "/healthz", clientIP: ip1}), http.StatusOK)
		}
		// Nor does it use up the limit for other requests.
		checkStatus(t, sendTo(srv, listAccountsFrom(ip1, "Alice-key")), http.StatusOK)
	})
}

// TestSendFailure_RetryAfter checks the rounding: a client that waits exactly this long must get through.
func TestSendFailure_RetryAfter(t *testing.T) {
	for _, tc := range []struct {
		wait time.Duration
		want string
	}{
		{0, ""},
		{time.Nanosecond, "1"},
		{time.Second, "1"},
		{time.Second + time.Nanosecond, "2"},
		{12 * time.Minute, "720"},
	} {
		rec := httptest.NewRecorder()
		sendFailure(rec, "test", &clientError{status: http.StatusTooManyRequests, msg: "slow down", retryAfter: tc.wait})
		if got := rec.Result().Header.Get("Retry-After"); got != tc.want {
			t.Errorf("Retry-After for %v = %q, want %q", tc.wait, got, tc.want)
		}
	}
}

// writesLeft uses up what a merchant may still write today and returns how much that was.
func writesLeft(srv *Server, merchantID int64) int {
	return countAllowed(1100, func() (bool, time.Duration) {
		return srv.limits.writesPerMerchant.allow(merchantID, time.Now())
	})
}

// signUpsLeft is writesLeft for the sign-ups of an address.
func signUpsLeft(srv *Server, clientIP string) int {
	return countAllowed(100, func() (bool, time.Duration) { return srv.limits.signUpsPerIP.allow(clientIP, time.Now()) })
}

func TestDailyLimit_CountsWritesOnly(t *testing.T) {
	resetDB(t)
	aliceID := createMerchant(t, "Alice", "Alice-key")
	createMerchant(t, "Bob", "Bob-key")
	srv := limitedServer(99, 99, 99)
	post := request{method: http.MethodPost, path: "/accounts", apiKey: "Alice-key", body: `{"name": "Savings"}`}
	invalidPost := request{method: http.MethodPost, path: "/accounts", apiKey: "Alice-key", body: `{}`}
	remove := request{method: http.MethodDelete, path: "/webhook-endpoints/1", apiKey: "Alice-key"}
	get := listAccountsFrom(ip1, "Alice-key")

	checkStatus(t, sendTo(srv, get), http.StatusOK)
	checkStatus(t, sendTo(srv, post), http.StatusCreated)
	checkStatus(t, sendTo(srv, invalidPost), http.StatusBadRequest)
	checkStatus(t, sendTo(srv, remove), http.StatusNotFound)
	if got := writesLeft(srv, aliceID); got != 997 {
		t.Errorf("%d writes left after two POSTs, a DELETE and a GET, want 997", got)
	}

	checkTooMany(t, sendTo(srv, post), tooManyWrites)
	checkTooMany(t, sendTo(srv, remove), tooManyWrites)
	checkStatus(t, sendTo(srv, get), http.StatusOK)
	post.apiKey = "Bob-key"
	checkStatus(t, sendTo(srv, post), http.StatusCreated)
}

// TestLimits_RefusedOnce checks that a request refused by one limit doesn't use up a later one.
func TestLimits_RefusedOnce(t *testing.T) {
	resetDB(t)
	aliceID := createMerchant(t, "Alice", "Alice-key")
	post := request{method: http.MethodPost, path: "/accounts", apiKey: "Alice-key", body: `{"name": "Savings"}`, clientIP: ip1}

	t.Run("database full, then IP", func(t *testing.T) {
		srv := limitedServer(1, 9, 9)
		srv.databaseFull.Store(true)
		for range 3 {
			checkStatus(t, sendTo(srv, post), http.StatusServiceUnavailable)
		}
		checkStatus(t, sendTo(srv, listAccountsFrom(ip1, "Alice-key")), http.StatusOK)
	})

	t.Run("IP, then sign-ups", func(t *testing.T) {
		srv := limitedServer(1, 9, 9)
		checkStatus(t, sendTo(srv, signUpFrom(ip1)), http.StatusCreated)
		checkTooMany(t, sendTo(srv, signUpFrom(ip1)), tooManyFromIP)
		if got := signUpsLeft(srv, ip1); got != 8 {
			t.Errorf("%d sign-ups left, want 8", got)
		}
	})

	t.Run("merchant, then daily", func(t *testing.T) {
		srv := limitedServer(9, 9, 1)
		checkStatus(t, sendTo(srv, post), http.StatusCreated)
		checkTooMany(t, sendTo(srv, post), tooManyFromMerchant)
		if got := writesLeft(srv, aliceID); got != 999 {
			t.Errorf("%d writes left, want 999", got)
		}
	})
}

// fakeDatabaseSize returns the URL of the test database with a pg_database_size that always answers
// bytes. It works by putting a schema of our own in front of Postgres's.
func fakeDatabaseSize(t *testing.T, bytes int64) (databaseURL string) {
	t.Helper()
	injectFault(t, fmt.Sprintf(`CREATE SCHEMA test_fake_size;
		CREATE FUNCTION test_fake_size.pg_database_size(name) RETURNS bigint LANGUAGE sql AS 'SELECT %d::bigint'`, bytes),
		"DROP SCHEMA test_fake_size CASCADE")

	dbURL, err := url.Parse(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	query := dbURL.Query()
	// No spaces: Encode writes them as +, which pgx doesn't turn back.
	query.Set("search_path", "test_fake_size,pg_catalog,public")
	dbURL.RawQuery = query.Encode()
	return dbURL.String()
}

// TestCheckDatabaseSize walks one server through every result of a check, at a size of 1,000 bytes.
func TestCheckDatabaseSize(t *testing.T) {
	if maxDatabaseBytes != 4_294_967_296 || webhookPauseBytes != 4_831_838_208 || databaseSizeInterval != time.Minute {
		t.Errorf("limits = %d and %d, checked every %v, want 4 GB and 4.5 GB every minute",
			int64(maxDatabaseBytes), int64(webhookPauseBytes), databaseSizeInterval)
	}
	pool, err := openPool(t.Context(), fakeDatabaseSize(t, 1000))
	if err != nil {
		t.Fatalf("openPool: %v", err)
	}
	defer pool.Close()
	working := db.New(pool)
	failing := db.New(failingDB{DBTX: pool, query: "GetDatabaseSize"})
	const notChecked = "database size not checked: context canceled"

	srv := &Server{}
	for _, step := range []struct {
		name                 string
		queries              *db.Queries
		fullAt, pauseAt      int64
		wantFull, wantPaused bool
		wantLog              []string // the end of each line
	}{
		{"one byte below the first limit", working, 1001, 2000, false, false, nil},
		{"check fails while not full", failing, 1000, 1000, false, false, []string{notChecked}},
		{"at the first limit", working, 1000, 1001, true, false, []string{"DATABASE FULL, refusing every POST: 1000 bytes, limit 1000"}},
		{"still between the limits", working, 999, 1001, true, false, nil},
		{"check fails between the limits", failing, 1001, 1000, true, false, []string{notChecked}},
		{"at the second limit", working, 900, 1000, true, true, []string{"WEBHOOKS PAUSED: 1000 bytes, limit 1000"}},
		{"still above both", working, 900, 999, true, true, nil},
		{"check fails above both", failing, 1001, 1001, true, true, []string{notChecked}},
		{"room for webhooks again", working, 900, 1001, true, false, []string{"webhooks go on: 1000 bytes, limit 1001"}},
		{"room for everything again", working, 1001, 2000, false, false, []string{"database no longer full: 1000 bytes, limit 1001"}},
		{"above both at once", working, 900, 1000, true, true,
			[]string{"DATABASE FULL, refusing every POST: 1000 bytes, limit 900", "WEBHOOKS PAUSED: 1000 bytes, limit 1000"}},
		{"wiped", working, 1001, 2000, false, false,
			[]string{"database no longer full: 1000 bytes, limit 1001", "webhooks go on: 1000 bytes, limit 2000"}},
	} {
		logged := captureLog(t)
		srv.queries = step.queries
		checkDatabaseSize(t.Context(), srv, step.fullAt, step.pauseAt)

		if full, paused := srv.databaseFull.Load(), srv.webhooksPaused.Load(); full != step.wantFull || paused != step.wantPaused {
			t.Errorf("%s: full = %t, paused = %t, want %t and %t", step.name, full, paused, step.wantFull, step.wantPaused)
		}
		got := slices.Collect(strings.Lines(logged.String()))
		if !slices.EqualFunc(got, step.wantLog, func(line, end string) bool { return strings.HasSuffix(line, end+"\n") }) {
			t.Errorf("%s: log = %q, want %q", step.name, got, step.wantLog)
		}
	}
}

// TestCheckDatabaseSize_Hangs has a database that takes 20 seconds to answer. The check must give up
// and keep the last answer, or it would never run again.
func TestCheckDatabaseSize_Hangs(t *testing.T) {
	pool, err := openPool(t.Context(), fakeDatabaseSize(t, 1000))
	if err != nil {
		t.Fatalf("openPool: %v", err)
	}
	defer pool.Close()
	exec(t, `CREATE OR REPLACE FUNCTION test_fake_size.pg_database_size(name) RETURNS bigint LANGUAGE sql
		AS 'SELECT 1000::bigint FROM pg_sleep(20)'`)
	srv := &Server{queries: db.New(pool)}
	srv.databaseFull.Store(true)
	srv.webhooksPaused.Store(true)
	logged := captureLog(t)

	start := time.Now()
	checkDatabaseSize(t.Context(), srv, 1001, 1001)

	if took := time.Since(start); took < 4*time.Second || took > 8*time.Second {
		t.Errorf("returned after %v, want about 5 s", took)
	}
	if !srv.databaseFull.Load() || !srv.webhooksPaused.Load() {
		t.Error("full or paused = false, want the last answers, both true")
	}
	if got := logged.String(); !strings.Contains(got, "database size not checked: ") {
		t.Errorf("log = %q, want it to say that the size was not checked", got)
	}
}

func TestDatabaseFull(t *testing.T) {
	webhookURL := startMerchant(t, func(http.ResponseWriter, *http.Request) {})
	resetDB(t)
	alice := createAccount(t, "Alice")
	addEndpoint(t, alice, webhookURL)
	seed(t, alice.ID, 500)
	srv := &Server{queries: db.New(testPool), pool: testPool}
	call := func(method, path, body string) *httptest.ResponseRecorder {
		return sendTo(srv, request{method: method, path: path, apiKey: "Alice-key", idempotencyKey: "key-1", body: body})
	}

	checkDatabaseSize(t.Context(), srv, 1, 1<<40)

	for _, path := range []string{"/merchants", "/accounts", "/webhook-endpoints", "/deliveries/1/resend", "/transfers",
		"/test/deposits", "/test/withdrawals", "/unknown"} {
		rec := call(http.MethodPost, path, `{"name": "Savings"}`)
		checkStatus(t, rec, http.StatusServiceUnavailable)
		if got, want := errorMessage(t, rec), "the database is full: nothing can be added until it is wiped"; got != want {
			t.Errorf("error = %q, want %q", got, want)
		}
	}
	checkStatus(t, call(http.MethodGet, "/accounts", ""), http.StatusOK)
	checkStatus(t, call(http.MethodGet, "/healthz", ""), http.StatusOK)
	relayOne(t, true)
	if _, err := deliverNext(t.Context(), testPool, testClient(), anyLane); err != nil {
		t.Fatalf("deliverNext: %v", err)
	}
	checkDeliveryStatus(t, "delivered")
	checkStatus(t, call(http.MethodDelete, "/webhook-endpoints/1", ""), http.StatusNoContent)

	checkDatabaseSize(t.Context(), srv, 1<<40, 1<<40)
	checkStatus(t, call(http.MethodPost, "/accounts", `{"name": "Savings"}`), http.StatusCreated)
}
