package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	mathrand "math/rand/v2"
	"net/http"
	"os"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jeffreylim24/equilio/backend/db"
)

const (
	chaosMerchants = 10
	chaosClients   = 20
	// Payments of up to half an account's starting balance, so accounts keep running low.
	chaosBalance   = 1000
	chaosMaxAmount = 500

	// When things happen, counted from the start of the traffic.
	merchantsDownAt  = 30 * time.Second
	merchantsBackAt  = 90 * time.Second // but failing 30% of requests
	trafficStopsAt   = 150 * time.Second
	chaosSettleLimit = 10 * time.Minute

	// Once things start to break, clients lose 1 answer in 100. A kill alone hardly ever lands
	// between saving a payment and answering, which is when a retry could pay twice.
	answersLostFrom = merchantsDownAt
	answerLostOneIn = 100
)

// serverKillsAt has two kills while the merchants are down, and one while some sends succeed: only
// then can a crash leave a webhook that arrived but isn't recorded as delivered.
var serverKillsAt = []time.Duration{45 * time.Second, 65 * time.Second, 110 * time.Second}

// TestChaos keeps 20 clients paying each other at random while the server is killed three times
// every merchant goes down and then fails 30% of requests, and clients lose some of the answers.
// Afterwards it compares what the clients were told, what the database holds and what the merchants
// saved, and logs the numbers:
//
//	CHAOS=1 go test -count=1 -timeout 20m -v -run TestChaos .
func TestChaos(t *testing.T) {
	if os.Getenv("CHAOS") == "" {
		t.Skip("takes several minutes; set CHAOS=1 to run it")
	}
	server := buildServer(t)
	resetDB(t)
	merchants := createChaosMerchants(t)
	server.start(t)

	tr := startTraffic(t, server.baseURL, merchants)
	runChaos(t, server, tr, merchants)
	notes := tr.finish(t)
	logTraffic(t, notes)
	waitUntilSettled(t, chaosSettleLimit, logProgress(t))

	checkNotesMatchTransfers(t, notes)
	checkLedgerClean(t)
	checkWebhooks(t, merchants, notes)
	checkChaosHappened(t, merchants, notes)
}

// chaosMerchant is a merchant with one account and its own server for webhooks.
type chaosMerchant struct {
	account db.Account
	server  *fakeMerchant
}

func createChaosMerchants(t *testing.T) []chaosMerchant {
	t.Helper()
	merchants := make([]chaosMerchant, chaosMerchants)
	for i := range merchants {
		account := createAccount(t, fmt.Sprintf("Merchant-%d", i))
		server := startFakeMerchant(t)
		addEndpoint(t, account, server.url)
		seed(t, account.ID, chaosBalance)
		merchants[i] = chaosMerchant{account, server}
	}
	return merchants
}

// runChaos follows the timeline until the traffic should stop, and leaves everything healthy.
func runChaos(t *testing.T, server *serverProcess, tr *traffic, merchants []chaosMerchant) {
	t.Helper()
	type step struct {
		at   time.Duration
		what string
		do   func()
	}
	setMerchants := func(down bool, failRate uint32) func() {
		return func() {
			for _, m := range merchants {
				m.server.failRate.Store(failRate)
				m.server.down.Store(down)
			}
		}
	}
	steps := []step{
		{merchantsDownAt, "merchants go down", setMerchants(true, 0)},
		{merchantsBackAt, "merchants are back, failing 30% of requests", setMerchants(false, 30)},
		{trafficStopsAt, "traffic stops, merchants are healthy", setMerchants(false, 0)},
	}
	for _, at := range serverKillsAt {
		steps = append(steps, step{at, "kill -9 and restart the server", func() {
			server.kill(t)
			server.start(t)
			baseURL := server.baseURL // a copy, because start changes the original while clients read
			tr.baseURL.Store(&baseURL)
		}})
	}
	slices.SortFunc(steps, func(a, b step) int { return int(a.at - b.at) })

	for _, s := range steps {
		time.Sleep(time.Until(tr.start.Add(s.at)))
		t.Logf("%v: %s", s.at, s.what)
		s.do()
	}
}

// note is what a client writes down about one payment once it has a final answer.
type note struct {
	from, to, amount int64
	paid             bool        // false if it was refused for lack of money
	transfer         db.Transfer // as the server described it, if paid
	retries          int
	paidUnheard      int           // times the answer was a 201 but got lost
	sentAt           time.Duration // when the answered request was sent, from the start of the traffic
	took             time.Duration // how long the answered request took
}

// traffic is a group of clients paying each other. Call finish to get their notes.
type traffic struct {
	start   time.Time
	baseURL atomic.Pointer[string] // changes when the server restarts
	clients sync.WaitGroup
	notes   [chaosClients][]note
	errs    [chaosClients]error
}

// startTraffic starts the clients. Each sends its next payment as soon as the last is answered.
func startTraffic(t *testing.T, baseURL string, merchants []chaosMerchant) *traffic {
	t.Helper()
	tr := &traffic{start: time.Now()}
	tr.baseURL.Store(&baseURL)
	httpClient := &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{MaxIdleConnsPerHost: chaosClients},
	}
	// If the test fails early, its context ends the clients before the cleanup waits for them.
	ctx := t.Context()
	t.Cleanup(tr.clients.Wait)
	for i := range chaosClients {
		tr.clients.Go(func() {
			// No new payments after the end, but the last one still gets its answer: it may
			// have been made, and then somebody has to know about it.
			for time.Since(tr.start) < trafficStopsAt {
				n, err := tr.pay(ctx, httpClient, merchants)
				if err != nil {
					tr.errs[i] = err
					return
				}
				tr.notes[i] = append(tr.notes[i], n)
			}
		})
	}
	return tr
}

// finish waits until every client has an answer for its last payment and returns all the notes.
func (tr *traffic) finish(t *testing.T) []note {
	t.Helper()
	tr.clients.Wait()
	for i, err := range tr.errs {
		if err != nil {
			t.Fatalf("client %d: %v", i, err)
		}
	}
	return slices.Concat(tr.notes[:]...)
}

// pay makes one payment between two random merchants. It sends the same idempotency key until it
// hears a final answer: 201 (paid) or 409 (refused). An error means an answer that should never
// happen, or that the test has ended.
func (tr *traffic) pay(ctx context.Context, client *http.Client, merchants []chaosMerchant) (note, error) {
	pair := mathrand.Perm(len(merchants))
	from, to := merchants[pair[0]].account, merchants[pair[1]].account
	n := note{from: from.ID, to: to.ID, amount: 1 + mathrand.Int64N(chaosMaxAmount)}
	key := rand.Text()

	for ; ; n.retries++ {
		if ctx.Err() != nil {
			return n, ctx.Err()
		}
		n.sentAt = time.Since(tr.start)
		status, transfer, err := postTransferTo(ctx, client, *tr.baseURL.Load(), from.Name, key, transferBody(n.from, n.to, n.amount))
		n.took = time.Since(tr.start) - n.sentAt
		heard := err == nil
		if heard && n.sentAt >= answersLostFrom && mathrand.IntN(answerLostOneIn) == 0 {
			heard = false
			if status == http.StatusCreated {
				n.paidUnheard++
			}
		}
		switch {
		case !heard || status == http.StatusInternalServerError:
			// A dead server refuses at once, so without a pause this would be a busy loop.
			pause(ctx, 100*time.Millisecond)
		case status == http.StatusCreated:
			n.paid, n.transfer = true, transfer
			return n, nil
		case status == http.StatusConflict:
			return n, nil
		default:
			return n, fmt.Errorf("payment %+v: unexpected status %d", n, status)
		}
	}
}

// postTransferTo sends POST /transfers over the network. The error covers every way of not getting
// a complete answer, including one cut off halfway.
func postTransferTo(ctx context.Context, client *http.Client, baseURL, caller, key, body string) (status int, transfer db.Transfer, err error) {
	req, err := newTransferRequest(ctx, baseURL, caller, key, body)
	if err != nil {
		return 0, transfer, err
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, transfer, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusCreated {
		err = json.NewDecoder(res.Body).Decode(&transfer)
	}
	return res.StatusCode, transfer, err
}

// checkNotesMatchTransfers compares what the clients were told with the transfers that exist, in
// both directions. This is what finds a retry that paid twice: the reconciler and the merchants
// would see two good transfers.
func checkNotesMatchTransfers(t *testing.T, notes []note) {
	t.Helper()
	rows, err := testPool.Query(t.Context(), `
		SELECT transfers.* FROM transfers JOIN accounts ON accounts.id = from_account_id
		WHERE NOT accounts.is_funding`)
	if err != nil {
		t.Fatalf("read transfers: %v", err)
	}
	transfers, err := pgx.CollectRows(rows, pgx.RowToStructByPos[db.Transfer])
	if err != nil {
		t.Fatalf("read transfers: %v", err)
	}
	unclaimed := make(map[int64]db.Transfer, len(transfers))
	for _, transfer := range transfers {
		unclaimed[transfer.ID] = transfer
	}

	var lost, wrong int
	for _, n := range notes {
		if !n.paid {
			continue
		}
		got, ok := unclaimed[n.transfer.ID]
		delete(unclaimed, n.transfer.ID) // so that a second payment can't claim the same transfer
		switch {
		case !ok:
			lost++
		case got.FromAccountID != n.from || got.ToAccountID != n.to || got.Amount != n.amount:
			wrong++
		}
	}
	t.Logf("transfers: %d in the database, %d lost, %d wrong, %d that no client knows about", len(transfers), lost, wrong, len(unclaimed))
	if lost+wrong+len(unclaimed) > 0 {
		t.Error("the clients' notes and the transfers don't match")
	}
}

// checkWebhooks checks that every merchant saved each transfer it was part of exactly once.
func checkWebhooks(t *testing.T, merchants []chaosMerchant, notes []note) {
	t.Helper()
	expected := map[int64]int{} // by account ID
	for _, n := range notes {
		if n.paid {
			expected[n.from]++
			expected[n.to]++
		}
	}

	var wanted, saved, repeated int
	var slowest time.Duration
	for _, m := range merchants {
		want := expected[m.account.ID] + 1 // the deposit that seeded the account
		checkMerchantHasAll(t, m.server, m.account.ID, want)
		payments, repeats := m.server.received()
		wanted, saved, repeated = wanted+want, saved+payments, repeated+repeats
		slowest = max(slowest, m.server.slowest)
	}
	t.Logf("webhooks: %d expected, %d saved by merchants, %d repeats ignored, slowest %v after the payment",
		wanted, saved, repeated, slowest.Round(100*time.Millisecond))
	if failed := queryInt(t, "SELECT count(*) FROM deliveries WHERE status = 'failed'"); failed > 0 {
		t.Errorf("%d deliveries were given up on", failed)
	}
}

// checkChaosHappened fails a run that was too quiet to prove anything.
func checkChaosHappened(t *testing.T, merchants []chaosMerchant, notes []note) {
	t.Helper()
	var refused, paidUnheard, repeats int
	for _, n := range notes {
		paidUnheard += n.paidUnheard
		if !n.paid {
			refused++
		}
	}
	for _, m := range merchants {
		_, r := m.server.received()
		repeats += r
	}
	t.Logf("retries of a payment that had already been made: %d", paidUnheard)
	if refused == 0 || paidUnheard == 0 || repeats == 0 {
		t.Errorf("%d payments refused, %d made but not heard of, %d webhooks repeated: want some of each", refused, paidUnheard, repeats)
	}
}

// logTraffic logs the speed twice: before anything broke, and from then on. Requests without an
// answer are left out, because a dead server refuses them faster than a live one could answer.
func logTraffic(t *testing.T, notes []note) {
	t.Helper()
	t.Logf("machine: %s/%s, %d CPUs, %d clients, %d server kills", runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), chaosClients, len(serverKillsAt))
	for _, phase := range []struct {
		name     string
		from, to time.Duration
	}{
		{"calm", 0, merchantsDownAt},
		{"chaos", merchantsDownAt, trafficStopsAt},
	} {
		var paid, refused, retries int
		var took []time.Duration
		for _, n := range notes {
			// The last answers can come after the end; they belong to the last phase.
			if n.sentAt < phase.from || n.sentAt >= phase.to && phase.to != trafficStopsAt {
				continue
			}
			took = append(took, n.took)
			retries += n.retries
			if n.paid {
				paid++
			} else {
				refused++
			}
		}
		t.Logf("%s: %d paid (%.0f per second), %d refused, %d retries, p95 %v", phase.name,
			paid, float64(paid)/(phase.to-phase.from).Seconds(), refused, retries, p95(took).Round(100*time.Microsecond))
	}
}

// p95 returns the time that 95% of the requests stayed within.
func p95(took []time.Duration) time.Duration {
	if len(took) == 0 {
		return 0
	}
	slices.Sort(took)
	return took[(len(took)*95+99)/100-1]
}

// logProgress returns a function that waits a second, and every 10 seconds logs what is left.
func logProgress(t *testing.T) func() {
	start, calls := time.Now(), 0
	return func() {
		if calls%10 == 0 {
			t.Logf("%v after the traffic: %d events and deliveries unfinished", time.Since(start).Round(time.Second), queryInt(t, countUnfinished))
		}
		calls++
		time.Sleep(time.Second)
	}
}
