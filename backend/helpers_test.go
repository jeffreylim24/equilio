package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jeffreylim24/equilio/backend/db"
)

// createMerchant inserts a merchant whose API key is apiKey and returns its ID.
func createMerchant(t *testing.T, name, apiKey string) (id int64) {
	t.Helper()
	err := testPool.QueryRow(t.Context(),
		"INSERT INTO merchants (name, api_key_hash) VALUES ($1, sha256($2)) RETURNING id",
		name, []byte(apiKey)).Scan(&id)
	if err != nil {
		t.Fatalf("create merchant %s: %v", name, err)
	}
	return id
}

// createAccount creates an account called name, owned by a new merchant of the same name
// whose API key is name + "-key".
func createAccount(t *testing.T, name string) db.Account {
	t.Helper()
	acc, err := db.New(testPool).CreateAccount(t.Context(), db.CreateAccountParams{
		Name:       name,
		MerchantID: createMerchant(t, name, name+"-key"),
	})
	if err != nil {
		t.Fatalf("create account %s: %v", name, err)
	}
	return acc
}

// seed gives an account money the way it really enters the system, so it has ledger entries.
func seed(t *testing.T, accountID, amount int64) {
	t.Helper()
	if _, err := commitDeposit(t, accountID, amount); err != nil {
		t.Fatalf("seed account %d: %v", accountID, err)
	}
}

// commitDeposit runs deposit for the account's own merchant in its own transaction and commits it.
func commitDeposit(t *testing.T, accountID, amount int64) (db.Transfer, error) {
	t.Helper()
	tx, err := testPool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(context.Background())
	q := db.New(tx)

	// A missing account has no owner to look up, and is for deposit to refuse.
	acc, err := q.GetAccountByID(t.Context(), accountID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("read account %d: %v", accountID, err)
	}
	transfer, err := deposit(t.Context(), q, acc.MerchantID.Int64, accountID, amount)
	if err != nil {
		return db.Transfer{}, err
	}
	return transfer, tx.Commit(t.Context())
}

// checkBalances compares stored balances with want, which maps account ID to balance.
func checkBalances(t *testing.T, want map[int64]int64) {
	t.Helper()
	for id, balance := range want {
		acc, err := db.New(testPool).GetAccountByID(t.Context(), id)
		if err != nil {
			t.Fatalf("read account %d: %v", id, err)
		}
		if acc.Balance != balance {
			t.Errorf("account %d (%s) balance = %d, want %d", id, acc.Name, acc.Balance, balance)
		}
	}
}

// checkTransfersFrom checks how many transfers an account has sent. Seeding doesn't count: a
// deposit is sent by the funding account.
func checkTransfersFrom(t *testing.T, accountID int64, want int) {
	t.Helper()
	var n int
	err := testPool.QueryRow(t.Context(), "SELECT count(*) FROM transfers WHERE from_account_id = $1", accountID).Scan(&n)
	if err != nil {
		t.Fatalf("count transfers from account %d: %v", accountID, err)
	}
	if n != want {
		t.Errorf("transfers from account %d = %d, want %d", accountID, n, want)
	}
}

// checkLedgerClean runs the reconciler and fails the test if it finds anything wrong.
func checkLedgerClean(t *testing.T) {
	t.Helper()
	report, err := reconcile(t.Context(), db.New(testPool))
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if !report.Clean() {
		t.Errorf("reconciler report = %+v, want clean", report)
	}
}

// exec runs a statement on the test DB and fails the test if it errors.
func exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := testPool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

// injectFault breaks the test database with one SQL statement, and repairs it with another when
// the test ends.
func injectFault(t *testing.T, breakSQL, repairSQL string) {
	t.Helper()
	exec(t, breakSQL)
	t.Cleanup(func() {
		// Not t.Context(): it is already canceled when cleanup runs.
		if _, err := testPool.Exec(context.Background(), repairSQL); err != nil {
			t.Errorf("repair with %q: %v", repairSQL, err)
		}
	})
}

// blockCredits makes the credit entry, the last ledger write of a transfer or deposit, fail.
// Everything before it, including the debit entry, still succeeds. Call it after seeding, because a deposit
// writes a credit too.
func blockCredits(t *testing.T) {
	t.Helper()
	// NOT VALID skips the entries that already exist.
	injectFault(t,
		"ALTER TABLE entries ADD CONSTRAINT test_block_credits CHECK (amount < 0) NOT VALID",
		"ALTER TABLE entries DROP CONSTRAINT test_block_credits")
}

// failCommits makes every transaction that inserts into table fail at COMMIT, after all its
// statements have succeeded. With "entries", call it after seeding, because a deposit writes
// entries too.
func failCommits(t *testing.T, table string) {
	t.Helper()
	failCommitsAfter(t, "INSERT", table)
}

// failCommitsAfter is failCommits for another kind of write, such as "UPDATE".
func failCommitsAfter(t *testing.T, write, table string) {
	t.Helper()
	injectFault(t,
		`CREATE FUNCTION test_fail_commit() RETURNS trigger LANGUAGE plpgsql
		AS $$ BEGIN RAISE EXCEPTION 'commit blocked by test'; END $$`,
		"DROP FUNCTION test_fail_commit CASCADE") // CASCADE drops the trigger below too
	// INITIALLY DEFERRED moves the check from the write to the COMMIT.
	exec(t, `CREATE CONSTRAINT TRIGGER test_fail_commit AFTER `+write+` ON `+table+`
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION test_fail_commit()`)
}

// captureLog collects what is logged until the test ends. Read it only once nothing logs any more.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logged bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &logged
}

// request is one API call. An empty apiKey or idempotencyKey means that header is not sent.
type request struct {
	method, path   string
	apiKey         string
	idempotencyKey string
	body           string
	devMode        bool   // the server's DEV_MODE
	clientIP       string // sent in the header testIPHeader
}

// testIPHeader is the header that tests put a client's address in.
const testIPHeader = "Client-IP"

// send makes the API call through the real routes and returns the recorded response. It takes no
// *testing.T, so it is safe to call from any goroutine.
func send(r request) *httptest.ResponseRecorder {
	return sendTo(&Server{queries: db.New(testPool), pool: testPool, devMode: r.devMode}, r)
}

// sendTo is send to a server of the test's own, which has to set devMode itself.
func sendTo(srv *Server, r request) *httptest.ResponseRecorder {
	req := httptest.NewRequest(r.method, r.path, strings.NewReader(r.body))
	if r.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.apiKey)
	}
	if r.idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", r.idempotencyKey)
	}
	if r.clientIP != "" {
		req.Header.Set(testIPHeader, r.clientIP)
	}
	rec := httptest.NewRecorder()
	srv.routes().ServeHTTP(rec, req)
	return rec
}

// sendAtOnce runs send n times in parallel, passing 0 to n-1, and returns the responses in that
// order. send must not call t.Fatal, which only works on the test's own goroutine.
func sendAtOnce(n int, send func(i int) *httptest.ResponseRecorder) []*httptest.ResponseRecorder {
	recs := make([]*httptest.ResponseRecorder, n)
	var wg sync.WaitGroup
	for i := range n {
		// Each goroutine writes only its own slot, so no mutex is needed.
		wg.Go(func() { recs[i] = send(i) })
	}
	wg.Wait()
	return recs
}

// transferBody returns the JSON body of POST /transfers.
func transferBody(from, to, amount int64) string {
	return fmt.Sprintf(`{"from_account_id": %d, "to_account_id": %d, "amount": %d}`, from, to, amount)
}

// testMoneyBody returns the JSON body of POST /test/deposits and POST /test/withdrawals.
func testMoneyBody(accountID, amount int64) string {
	return fmt.Sprintf(`{"account_id": %d, "amount": %d}`, accountID, amount)
}

// postTransfer sends POST /transfers with a fresh idempotency key, so every call is a new payment.
// caller is the merchant's name, as given to createAccount.
func postTransfer(caller string, from, to, amount int64) *httptest.ResponseRecorder {
	return postTransferWithKey(caller, rand.Text(), from, to, amount)
}

// postTransferWithKey is postTransfer with a chosen idempotency key.
func postTransferWithKey(caller, key string, from, to, amount int64) *httptest.ResponseRecorder {
	return send(request{
		method:         http.MethodPost,
		path:           "/transfers",
		apiKey:         caller + "-key",
		idempotencyKey: key,
		body:           transferBody(from, to, amount),
	})
}

// postTest sends POST path, one of the two test money endpoints, for one account. caller is the
// merchant's name, as given to createAccount.
func postTest(caller, path, key string, accountID, amount int64) *httptest.ResponseRecorder {
	return send(request{
		method:         http.MethodPost,
		path:           path,
		apiKey:         caller + "-key",
		idempotencyKey: key,
		body:           testMoneyBody(accountID, amount),
	})
}

// newPostRequest builds a POST for a server on the network. An empty apiKey or idempotencyKey means that
// header is not sent.
func newPostRequest(ctx context.Context, url, apiKey, idempotencyKey, body string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	return req, nil
}

// checkStatus compares the response's status code with want.
func checkStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Errorf("status = %d, want %d (body: %s)", rec.Code, want, rec.Body.String())
	}
}

// countStatuses returns how many responses have each status code.
func countStatuses(recs []*httptest.ResponseRecorder) map[int]int {
	counts := map[int]int{}
	for _, rec := range recs {
		counts[rec.Code]++
	}
	return counts
}

// decode reads the response's JSON body as a T.
func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode body: %v (body: %s)", err, rec.Body.String())
	}
	return v
}

// errorMessage returns the text of an error response and fails the test if there is none.
func errorMessage(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	msg := decode[map[string]string](t, rec)["error"]
	if msg == "" {
		t.Errorf("no error message in body %s", rec.Body.String())
	}
	return msg
}

// webhookSecret returns the signing secret that addEndpoint gives a URL. Every URL has its own.
func webhookSecret(url string) string {
	return "whsec_only-for-tests-and-long-enough-" + url
}

// addEndpoint registers a webhook URL for the merchant that owns acc.
func addEndpoint(t *testing.T, acc db.Account, url string) {
	t.Helper()
	exec(t, "INSERT INTO webhook_endpoints (merchant_id, url, secret) VALUES ($1, $2, $3)",
		acc.MerchantID, url, webhookSecret(url))
}

// makeProven makes a URL look registered 10 minutes ago, so that it isn't new any more.
func makeProven(t *testing.T, url string) {
	t.Helper()
	exec(t, "UPDATE webhook_endpoints SET created_at = now() - interval '10 minutes' WHERE url = $1", url)
}

// relayOne runs relayNextEvent and checks whether it found an event.
func relayOne(t *testing.T, wantHandled bool) {
	t.Helper()
	// The timeout turns waiting for another relay's lock into a failure instead of a hang.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	handled, err := relayNextEvent(ctx, testPool)
	if err != nil {
		t.Fatalf("relayNextEvent: %v", err)
	}
	if handled != wantHandled {
		t.Fatalf("relayNextEvent handled an event = %t, want %t", handled, wantHandled)
	}
}

// testClient returns a webhook client in dev mode, because the tests' servers are on this machine.
func testClient() *http.Client { return newWebhookClient(true) }

// neverPaused is for a relay or workers that always go on.
func neverPaused() bool { return false }

// runTestRelay is runRelay without pauses, in the form startLoop takes.
func runTestRelay(ctx context.Context, pool *pgxpool.Pool) { runRelay(ctx, pool, neverPaused) }

// runTestWorkers is runWorkers with testClient and without pauses, in the form startLoop takes.
func runTestWorkers(ctx context.Context, pool *pgxpool.Pool) {
	runWorkers(ctx, pool, testClient(), neverPaused)
}

// startLoop runs a background loop (such as runTestRelay) until the test ends, and checks that
// it stops when told to.
func startLoop(t *testing.T, run func(context.Context, *pgxpool.Pool)) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		run(ctx, testPool)
		close(stopped)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
		case <-time.After(loopPause / 2): // less than a pause, so it can't just be sleeping it off
			t.Error("loop did not stop when its context was canceled")
		}
	})
}

// queryInt runs a query that returns a single number.
func queryInt(t *testing.T, sql string) (n int) {
	t.Helper()
	if err := testPool.QueryRow(t.Context(), sql).Scan(&n); err != nil {
		t.Fatalf("query %q: %v", sql, err)
	}
	return n
}

// waitFor runs a query until it returns want, and fails the test if that takes over 5 seconds.
func waitFor(t *testing.T, sql string, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := queryInt(t, sql)
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%q = %d after 5 seconds, want %d", sql, got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
