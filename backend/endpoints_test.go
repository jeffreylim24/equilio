package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jeffreylim24/equilio/backend/db"
)

// urlOfLength returns a valid URL that is n bytes long.
func urlOfLength(n int) string {
	const start = "https://example.com/"
	return start + strings.Repeat("a", n-len(start))
}

func TestCheckWebhookURL(t *testing.T) {
	// Each refused URL breaks one rule only, so that losing that rule shows.
	for _, tc := range []struct {
		url     string
		devMode bool
		ok      bool
	}{
		{url: "https://example.com/hook", ok: true},
		{url: "https://example.com:443/x?y=1", ok: true},
		{url: "https://8.8.8.8/", ok: true},
		{url: "https://[2606:4700:4700::1111]/", ok: true},
		// Where a name points is checked when connecting.
		{url: "https://localhost/", ok: true},
		{url: urlOfLength(2048), ok: true},

		{url: ""},
		{url: "example.com"},
		{url: "http://example.com"},
		{url: "ftp://example.com"},
		{url: "https://user:pw@example.com"},
		{url: "https://@example.com"},
		{url: "https://example.com:8443"},
		{url: "https://10.0.0.1/"},
		{url: "https://[::1]/"},
		{url: "https://[::ffff:127.0.0.1]/"},
		{url: "https://[2606:4700:4700::1111%25en0]/"},
		{url: "https://exämple.com"},
		{url: "https://ex%C3%A4mple.com"},
		{url: "https://example.com/ä"},
		{url: "https://exa mple.com"},
		{url: "https://example.com/?a b"},
		{url: "https://example.com/\x00"},
		{url: "https:///x"},
		{url: "https://:443/x"},
		{url: "https:example.com"},
		{url: urlOfLength(2049)},

		// Dev mode allows http, any port and private addresses.
		{url: "http://127.0.0.1:9000/", devMode: true, ok: true},
		{url: "https://10.0.0.1:8443/", devMode: true, ok: true},
		// And nothing else.
		{url: "ftp://x", devMode: true},
		{url: "http://user@127.0.0.1/", devMode: true},
		{url: "http://exämple.com", devMode: true},
		{url: "http:///x", devMode: true},
		{url: urlOfLength(2049), devMode: true},
	} {
		t.Run(fmt.Sprintf("dev=%t %.60q", tc.devMode, tc.url), func(t *testing.T) {
			err := checkWebhookURL(tc.url, tc.devMode)

			if tc.ok {
				if err != nil {
					t.Errorf("error = %v, want none", err)
				}
				return
			}
			var client *clientError
			if !errors.As(err, &client) || client.status != http.StatusBadRequest || client.msg == "" {
				t.Errorf("error = %#v, want a 400 with a message", err)
			}
		})
	}
}

// postEndpoint registers a URL on a server without dev mode. caller is the merchant's name, as
// given to createAccount.
func postEndpoint(caller, url string) *httptest.ResponseRecorder {
	return send(request{
		method: http.MethodPost,
		path:   "/webhook-endpoints",
		apiKey: caller + "-key",
		body:   fmt.Sprintf(`{"url": %q}`, url),
	})
}

// deleteEndpoint switches a URL off.
func deleteEndpoint(caller string, id int64) *httptest.ResponseRecorder {
	return send(request{method: http.MethodDelete, path: fmt.Sprintf("/webhook-endpoints/%d", id), apiKey: caller + "-key"})
}

// listEndpoints returns the caller's URLs as the API lists them.
func listEndpoints(t *testing.T, caller string) []db.ListActiveWebhookEndpointsRow {
	t.Helper()
	rec := send(request{method: http.MethodGet, path: "/webhook-endpoints", apiKey: caller + "-key"})
	checkStatus(t, rec, http.StatusOK)
	return decode[list[db.ListActiveWebhookEndpointsRow]](t, rec).Data
}

// checkListed checks which URLs the API lists for a merchant, in order.
func checkListed(t *testing.T, caller string, want ...string) {
	t.Helper()
	var got []string
	for _, endpoint := range listEndpoints(t, caller) {
		got = append(got, endpoint.Url)
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s's URLs = %q, want %q", caller, got, want)
	}
}

// registerURL registers a URL, which must succeed, and returns the answer.
func registerURL(t *testing.T, caller, url string) db.CreateWebhookEndpointRow {
	t.Helper()
	rec := postEndpoint(caller, url)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register %s: status = %d (body: %s)", url, rec.Code, rec.Body.String())
	}
	return decode[db.CreateWebhookEndpointRow](t, rec)
}

// checkKeys checks which fields a JSON object has.
func checkKeys(t *testing.T, object map[string]any, want ...string) {
	t.Helper()
	got := slices.Sorted(maps.Keys(object))
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("fields = %q, want %q", got, want)
	}
}

// TestRegisterEndpoint registers a server on this machine, and checks that the secret in the
// answer is the one its webhooks are signed with.
func TestRegisterEndpoint(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	var signature string
	var body []byte
	url := startMerchant(t, func(_ http.ResponseWriter, r *http.Request) {
		signature = r.Header.Get("Equilio-Signature")
		body, _ = io.ReadAll(r.Body)
	})

	rec := send(request{
		method:  http.MethodPost,
		path:    "/webhook-endpoints",
		apiKey:  "Alice-key",
		body:    fmt.Sprintf(`{"url": %q}`, url),
		devMode: true,
	})

	checkStatus(t, rec, http.StatusCreated)
	checkKeys(t, decode[map[string]any](t, rec), "id", "url", "secret", "created_at")
	created := decode[db.CreateWebhookEndpointRow](t, rec)
	if created.ID <= 0 || created.Url != url || !created.CreatedAt.Valid {
		t.Errorf("created = %+v, want an ID, %s and a time", created, url)
	}
	// Two random texts of 26 characters each.
	if !strings.HasPrefix(created.Secret, "whsec_") || len(created.Secret) != 58 {
		t.Errorf("secret = %q, want whsec_ and 52 more characters", created.Secret)
	}

	seed(t, alice.ID, 500)
	relayOne(t, true)
	if _, err := deliverNext(t.Context(), testPool, testClient(), anyLane); err != nil {
		t.Fatalf("deliverNext: %v", err)
	}
	if err := verifyWebhook(created.Secret, signature, body, time.Now()); err != nil {
		t.Errorf("verify signature %q with the returned secret: %v", signature, err)
	}
}

// TestRegisterEndpoint_Refused sends requests that must get a 400 and leave nothing behind.
func TestRegisterEndpoint_Refused(t *testing.T) {
	resetDB(t)
	createMerchant(t, "Alice", "Alice-key")

	for _, body := range []string{
		`{`,
		`{}`,
		`{"url": ""}`,
		`{"url": "http://example.com/hook"}`,
		`{"url": "https://10.0.0.1/hook"}`,
		`{"url": "https://example.com/\u0000"}`,
	} {
		t.Run(body, func(t *testing.T) {
			rec := send(request{method: http.MethodPost, path: "/webhook-endpoints", apiKey: "Alice-key", body: body})
			checkStatus(t, rec, http.StatusBadRequest)
			errorMessage(t, rec)
		})
	}
	if n := queryInt(t, "SELECT count(*) FROM webhook_endpoints"); n != 0 {
		t.Errorf("webhook URLs = %d, want 0", n)
	}
}

func TestListEndpoints(t *testing.T) {
	resetDB(t)
	aliceID := createMerchant(t, "Alice", "Alice-key")
	createMerchant(t, "Bob", "Bob-key")

	rec := send(request{method: http.MethodGet, path: "/webhook-endpoints", apiKey: "Alice-key"})
	checkStatus(t, rec, http.StatusOK)
	if got, want := rec.Body.String(), `{"data":[]}`+"\n"; got != want {
		t.Errorf("body with no URLs = %q, want %q", got, want)
	}

	// The higher ID is stored first, so only sorting can put them in order.
	exec(t, `INSERT INTO webhook_endpoints (id, merchant_id, url, secret) OVERRIDING SYSTEM VALUE
		VALUES (1000, $1, 'https://example.com/later', $2)`, aliceID, webhookSecret("later"))
	registerURL(t, "Alice", "https://example.com/first")
	registerURL(t, "Bob", "https://example.com/bob")

	checkListed(t, "Alice", "https://example.com/first", "https://example.com/later")
	checkListed(t, "Bob", "https://example.com/bob")
	rec = send(request{method: http.MethodGet, path: "/webhook-endpoints", apiKey: "Alice-key"})
	answer := decode[map[string]any](t, rec)
	checkKeys(t, answer, "data") // not paged
	for _, endpoint := range answer["data"].([]any) {
		checkKeys(t, endpoint.(map[string]any), "id", "url", "created_at")
	}
}

func TestRegisterEndpoint_Limits(t *testing.T) {
	resetDB(t)
	createMerchant(t, "Alice", "Alice-key")
	createMerchant(t, "Bob", "Bob-key")
	registerURL(t, "Alice", "https://example.com/1")

	duplicate := postEndpoint("Alice", "https://example.com/1")
	checkStatus(t, duplicate, http.StatusConflict)
	registerURL(t, "Bob", "https://example.com/1") // another merchant may have the same URL
	registerURL(t, "Alice", "https://example.com/2")

	recs := sendAtOnce(50, func(i int) *httptest.ResponseRecorder {
		return postEndpoint("Alice", fmt.Sprintf("https://example.com/at-once-%d", i))
	})

	counts := countStatuses(recs)
	if counts[http.StatusCreated] != 1 || counts[http.StatusConflict] != 49 {
		t.Errorf("statuses = %v, want 1 of 201 and 49 of 409", counts)
	}
	if n := len(listEndpoints(t, "Alice")); n != 3 {
		t.Errorf("Alice has %d URLs, want 3", n)
	}
	full := postEndpoint("Alice", "https://example.com/4")
	checkStatus(t, full, http.StatusConflict)
	if got := errorMessage(t, full); got != "a merchant can have at most 3 webhook URLs" {
		t.Errorf("error at the limit = %q", got)
	}
	if got := errorMessage(t, duplicate); got != "this URL is already registered" {
		t.Errorf("error for a duplicate = %q", got)
	}
}

// TestRegisterEndpoint_CommitFails fails the commit: nothing may be left, and the same URL can be
// registered once the database works again.
func TestRegisterEndpoint_CommitFails(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	seed(t, alice.ID, 500)

	t.Run("fault", func(t *testing.T) { // its own subtest, so the fault is repaired when it ends
		failCommits(t, "webhook_endpoints")
		checkStatus(t, postEndpoint("Alice", "https://example.com/hook"), http.StatusInternalServerError)
		checkListed(t, "Alice")
		checkBalances(t, map[int64]int64{alice.ID: 500})
		checkLedgerClean(t)
	})

	registerURL(t, "Alice", "https://example.com/hook")
}

// TestEndpoints_NoAPIKey checks that the routes are behind the API key check.
func TestEndpoints_NoAPIKey(t *testing.T) {
	resetDB(t)
	for _, r := range []request{
		{method: http.MethodPost, path: "/webhook-endpoints", body: `{"url": "https://example.com/hook"}`},
		{method: http.MethodGet, path: "/webhook-endpoints"},
		{method: http.MethodDelete, path: "/webhook-endpoints/1"},
	} {
		t.Run(r.method, func(t *testing.T) {
			checkStatus(t, send(r), http.StatusUnauthorized)
		})
	}
}

const disabledAt = "SELECT (extract(epoch FROM disabled_at) * 1000000)::bigint FROM webhook_endpoints WHERE id = 1"

func TestDisableEndpoint(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	createAccount(t, "Bob")
	first := registerURL(t, "Alice", "https://example.com/1")
	registerURL(t, "Alice", "https://example.com/2")
	registerURL(t, "Alice", "https://example.com/3")

	rec := deleteEndpoint("Alice", first.ID)
	checkStatus(t, rec, http.StatusNoContent)
	if rec.Body.Len() != 0 {
		t.Errorf("body = %q, want none", rec.Body.String())
	}
	when := queryInt(t, disabledAt)
	checkStatus(t, deleteEndpoint("Alice", first.ID), http.StatusNoContent)
	if again := queryInt(t, disabledAt); again != when {
		t.Errorf("switching off again moved disabled_at from %d to %d", when, again)
	}
	checkListed(t, "Alice", "https://example.com/2", "https://example.com/3")

	seed(t, alice.ID, 500)
	relayOne(t, true)
	checkDeliveries(t, 1, "https://example.com/2", "https://example.com/3")

	// The limit counts only active URLs, and the old URL is free again.
	again := registerURL(t, "Alice", "https://example.com/1")
	if again.ID == first.ID || again.Secret == first.Secret {
		t.Errorf("registered again as %d with secret %q, want a new URL and secret", again.ID, again.Secret)
	}
}

func TestDisableEndpoint_Refused(t *testing.T) {
	resetDB(t)
	createMerchant(t, "Alice", "Alice-key")
	createMerchant(t, "Bob", "Bob-key")
	endpoint := registerURL(t, "Alice", "https://example.com/hook")

	checkStatus(t, deleteEndpoint("Bob", endpoint.ID), http.StatusForbidden)
	checkStatus(t, deleteEndpoint("Alice", 999), http.StatusNotFound)
	rec := send(request{method: http.MethodDelete, path: "/webhook-endpoints/abc", apiKey: "Alice-key"})
	checkStatus(t, rec, http.StatusBadRequest)
	checkListed(t, "Alice", "https://example.com/hook")
}

// checkStatuses checks the status of every delivery, lowest ID first.
func checkStatuses(t *testing.T, want ...string) {
	t.Helper()
	rows, err := testPool.Query(t.Context(), "SELECT status FROM deliveries ORDER BY id")
	if err != nil {
		t.Fatalf("read deliveries: %v", err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("read deliveries: %v", err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("delivery statuses = %q, want %q", got, want)
	}
}

// leaseDelivery makes a delivery look like a worker is sending it.
func leaseDelivery(t *testing.T, id int64) {
	t.Helper()
	exec(t, `UPDATE deliveries SET status = 'processing', lease_id = gen_random_uuid(),
		locked_until = now() + interval '30 seconds' WHERE id = $1`, id)
}

func TestDisableEndpoint_CancelsUnfinished(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	addEndpoint(t, alice, "alice-shop")
	for range 4 {
		seed(t, alice.ID, 100)
		relayOne(t, true)
	}
	leaseDelivery(t, 2)
	exec(t, "UPDATE deliveries SET status = 'delivered' WHERE id = 3")
	exec(t, "UPDATE deliveries SET status = 'failed' WHERE id = 4")
	// A second URL, whose delivery must be left alone.
	addEndpoint(t, alice, "alice-books")
	seed(t, alice.ID, 100)
	relayOne(t, true) // deliveries 5 and 6, for alice-shop and alice-books

	checkStatus(t, deleteEndpoint("Alice", 1), http.StatusNoContent)

	checkStatuses(t, "canceled", "canceled", "delivered", "failed", "canceled", "pending")
	leased := "SELECT count(*) FROM deliveries WHERE lease_id IS NOT NULL OR locked_until IS NOT NULL"
	if n := queryInt(t, leased); n != 0 {
		t.Errorf("%d deliveries still have a lease, want 0", n)
	}
}

// TestDisableEndpoint_DuringSend switches a URL off while a webhook is being sent to it. Whatever
// the merchant then answers, the delivery stays canceled.
func TestDisableEndpoint_DuringSend(t *testing.T) {
	for _, answer := range []int{http.StatusOK, http.StatusInternalServerError} {
		t.Run(fmt.Sprint(answer), func(t *testing.T) {
			createDeliveries(t, startMerchant(t, func(w http.ResponseWriter, _ *http.Request) {
				checkStatus(t, deleteEndpoint("Alice", 1), http.StatusNoContent)
				w.WriteHeader(answer)
			}))

			found, err := deliverNext(t.Context(), testPool, testClient(), anyLane)
			if !found || (err == nil) != (answer == http.StatusOK) {
				t.Errorf("deliverNext = %t, %v", found, err)
			}

			checkStatuses(t, "canceled")
			checkAttempts(t)
			makeDue(t)
			expireLeases(t)
			checkNothingToClaim(t)
		})
	}
}

// waitingOnLock counts the statements of this database that contain text and are waiting for a lock.
func waitingOnLock(text string) string {
	return `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
		AND wait_event_type = 'Lock' AND query LIKE '%` + text + `%'`
}

// TestDisableEndpoint_DuringRelay switches a URL off while the relay is making a delivery for it,
// in both orders. Neither may leave a delivery that a worker would send.
func TestDisableEndpoint_DuringRelay(t *testing.T) {
	// Event 1 is not relayed yet, and Alice has the URLs 1 and 2.
	setup := func(t *testing.T) pgx.Tx {
		t.Helper()
		resetDB(t)
		alice := createAccount(t, "Alice")
		addEndpoint(t, alice, "alice-books")
		addEndpoint(t, alice, "alice-shop")
		seed(t, alice.ID, 100)
		tx, err := testPool.Begin(t.Context())
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		t.Cleanup(func() { tx.Rollback(context.Background()) }) // does nothing after a commit
		return tx
	}

	t.Run("the relay is first", func(t *testing.T) {
		relay := setup(t)
		if err := db.New(relay).CreateDeliveries(t.Context(), 1); err != nil {
			t.Fatalf("create deliveries: %v", err)
		}

		answered := make(chan *httptest.ResponseRecorder, 1)
		go func() { answered <- deleteEndpoint("Alice", 1) }()
		waitFor(t, waitingOnLock("UPDATE webhook_endpoints"), 1)
		if err := relay.Commit(t.Context()); err != nil {
			t.Fatalf("commit: %v", err)
		}

		checkStatus(t, <-answered, http.StatusNoContent)
		checkStatuses(t, "canceled", "pending")
	})

	t.Run("switching off is first", func(t *testing.T) {
		disabling := setup(t)
		if err := db.New(disabling).DisableWebhookEndpoint(t.Context(), 1); err != nil {
			t.Fatalf("disable: %v", err)
		}

		relayed := make(chan error, 1)
		go func() {
			_, err := relayNextEvent(t.Context(), testPool)
			relayed <- err
		}()
		waitFor(t, waitingOnLock("INSERT INTO deliveries"), 1)
		if err := disabling.Commit(t.Context()); err != nil {
			t.Fatalf("commit: %v", err)
		}

		if err := <-relayed; err != nil {
			t.Fatalf("relayNextEvent: %v", err)
		}
		checkDeliveries(t, 1, "alice-shop")
		if n := queryInt(t, "SELECT count(*) FROM deliveries"); n != 1 {
			t.Errorf("deliveries = %d, want 1", n)
		}
	})
}

// TestDisableEndpoint_Fails breaks switching off. The URL must stay active with its deliveries as
// they were, never one without the other.
func TestDisableEndpoint_Fails(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault func(t *testing.T)
	}{
		{"canceling fails", func(t *testing.T) {
			injectFault(t,
				"ALTER TABLE deliveries ADD CONSTRAINT test_block_cancel CHECK (status <> 'canceled')",
				"ALTER TABLE deliveries DROP CONSTRAINT test_block_cancel")
		}},
		{"commit fails", func(t *testing.T) { failCommitsAfter(t, "UPDATE", "webhook_endpoints") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetDB(t)
			alice := createAccount(t, "Alice")
			addEndpoint(t, alice, "alice-shop")
			seed(t, alice.ID, 500)
			relayOne(t, true)
			tc.fault(t)

			checkStatus(t, deleteEndpoint("Alice", 1), http.StatusInternalServerError)

			checkListed(t, "Alice", "alice-shop")
			checkStatuses(t, "pending")
			checkBalances(t, map[int64]int64{alice.ID: 500})
			checkLedgerClean(t)
		})
	}
}
