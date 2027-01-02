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
	// Transfers of up to half an account's starting balance, so accounts keep running low.
	chaosBalance     = 1_000_000 // the most that one deposit can bring in
	chaosMaxTransfer = chaosBalance / 2

	// One payment in 10 is a withdrawal. Nothing brings that money back, so the amounts are small: 30,000 of
	// them, twice what a run makes, would take out less than a third of it all.
	withdrawalOneIn    = 10
	chaosMaxWithdrawal = 200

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

// TestChaos keeps 20 clients paying at random through the public API while the server is killed three times,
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
	fundingID := resetDB(t)
	server.start(t)
	merchants := createChaosMerchants(t, server.baseURL)

	tr := startTraffic(t, server.baseURL, merchants, fundingID)
	runChaos(t, server, tr, merchants)
	notes := tr.finish(t)
	logTraffic(t, notes)
	waitUntilSettled(t, chaosSettleLimit, logProgress(t))

	checkNotesMatchTransfers(t, notes)
	checkDeposits(t)
	checkNotesMatchBalances(t, merchants, notes, fundingID)
	checkLedgerClean(t)
	checkWebhooks(t, merchants, notes)
	checkChaosHappened(t, merchants, notes)
}

// chaosMerchant is a merchant with one account and its own server for webhooks.
type chaosMerchant struct {
	accountID int64
	apiKey    string
	server    *fakeMerchant
}

// createChaosMerchants sets the merchants up through the API, each with a webhook URL and one deposit.
func createChaosMerchants(t *testing.T, baseURL string) []chaosMerchant {
	t.Helper()
	merchants := make([]chaosMerchant, chaosMerchants)
	for i := range merchants {
		m := chaosMerchant{server: startFakeMerchant(t)}
		name := fmt.Sprintf(`{"name": "Merchant-%d"}`, i)
		m.apiKey = create[struct {
			APIKey string `json:"api_key"`
		}](t, baseURL+"/merchants", "", "", name).APIKey
		m.accountID = create[db.Account](t, baseURL+"/accounts", m.apiKey, "", name).ID

		m.server.secret = create[struct {
			Secret string `json:"secret"`
		}](t, baseURL+"/webhook-endpoints", m.apiKey, "", fmt.Sprintf(`{"url": %q}`, m.server.url)).Secret
		// The express workers skip URLs registered in the last 10 minutes, which is longer than the traffic
		// lasts, so they would have nothing to do.
		makeProven(t, m.server.url)

		create[db.Transfer](t, baseURL+"/test/deposits", m.apiKey, "setup", testMoneyBody(m.accountID, chaosBalance))
		merchants[i] = m
	}
	return merchants
}

// create sends a POST that must be answered with a 201, and returns the answer's body.
func create[T any](t *testing.T, url, apiKey, idempotencyKey, body string) T {
	t.Helper()
	status, created, err := post[T](t.Context(), http.DefaultClient, url, apiKey, idempotencyKey, body)
	if err != nil || status != http.StatusCreated {
		t.Fatalf("POST %s: status %d, error %v, want 201", url, status, err)
	}
	return created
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
	kind             string      // "transfer" or "withdrawal"
	from, to, amount int64       // to is the funding account for a withdrawal
	paid             bool        // false if it was refused for lack of money
	transfer         db.Transfer // as the server described it, if paid
	retries          int
	paidUnheard      int           // times the answer was a 201 but got lost
	sentAt           time.Duration // when the answered request was sent, from the start of the traffic
	took             time.Duration // how long the answered request took
}

// matches reports whether transfer is the payment that the client asked for.
func (n note) matches(transfer db.Transfer) bool {
	return transfer.Type == n.kind && transfer.FromAccountID == n.from && transfer.ToAccountID == n.to && transfer.Amount == n.amount
}

// traffic is a group of clients making payments. Call finish to get their notes.
type traffic struct {
	merchants []chaosMerchant
	fundingID int64
	start     time.Time
	baseURL   atomic.Pointer[string] // changes when the server restarts

	clients sync.WaitGroup
	notes   [chaosClients][]note
	errs    [chaosClients]error
}

// startTraffic starts the clients. Each sends its next payment as soon as the last is answered.
func startTraffic(t *testing.T, baseURL string, merchants []chaosMerchant, fundingID int64) *traffic {
	t.Helper()
	tr := &traffic{merchants: merchants, fundingID: fundingID, start: time.Now()}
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
				n, err := tr.pay(ctx, httpClient)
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

// choosePayment picks a random merchant, and has it pay another one or withdraw some of its money.
func (tr *traffic) choosePayment() (n note, apiKey, path, body string) {
	pair := mathrand.Perm(len(tr.merchants))
	from, to := tr.merchants[pair[0]], tr.merchants[pair[1]]
	if mathrand.IntN(withdrawalOneIn) == 0 {
		n = note{kind: "withdrawal", from: from.accountID, to: tr.fundingID, amount: 1 + mathrand.Int64N(chaosMaxWithdrawal)}
		return n, from.apiKey, "/test/withdrawals", testMoneyBody(n.from, n.amount)
	}
	n = note{kind: "transfer", from: from.accountID, to: to.accountID, amount: 1 + mathrand.Int64N(chaosMaxTransfer)}
	return n, from.apiKey, "/transfers", transferBody(n.from, n.to, n.amount)
}

// pay makes one payment. It sends the same request with the same idempotency key until it hears a
// final answer: 201 (paid) or 409 (refused). An error means an answer that should never happen, or
// that the test has ended.
func (tr *traffic) pay(ctx context.Context, client *http.Client) (note, error) {
	n, apiKey, path, body := tr.choosePayment()
	key := rand.Text()

	for ; ; n.retries++ {
		if ctx.Err() != nil {
			return n, ctx.Err()
		}
		n.sentAt = time.Since(tr.start)
		status, transfer, err := post[db.Transfer](ctx, client, *tr.baseURL.Load()+path, apiKey, key, body)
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

// post sends a POST over the network and returns the body of a 201. The error covers every way of not
// getting a complete answer, including one cut off halfway.
func post[T any](ctx context.Context, client *http.Client, url, apiKey, idempotencyKey, body string) (status int, created T, err error) {
	req, err := newPostRequest(ctx, url, apiKey, idempotencyKey, body)
	if err != nil {
		return 0, created, err
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, created, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusCreated {
		err = json.NewDecoder(res.Body).Decode(&created)
	}
	return res.StatusCode, created, err
}

// readPayments returns every transfer that the clients made, by ID. Deposits aren't theirs: see
// checkDeposits.
func readPayments(t *testing.T) map[int64]db.Transfer {
	t.Helper()
	rows, err := testPool.Query(t.Context(), "SELECT * FROM transfers WHERE type <> 'deposit'")
	if err != nil {
		t.Fatalf("read transfers: %v", err)
	}
	transfers, err := pgx.CollectRows(rows, pgx.RowToStructByPos[db.Transfer])
	if err != nil {
		t.Fatalf("read transfers: %v", err)
	}
	payments := make(map[int64]db.Transfer, len(transfers))
	for _, transfer := range transfers {
		payments[transfer.ID] = transfer
	}
	return payments
}

// checkNotesMatchTransfers compares what the clients asked for and were told with the transfers that
// exist, in both directions. This is what finds a retry that paid twice: the reconciler and the merchants
// would see two good transfers.
func checkNotesMatchTransfers(t *testing.T, notes []note) {
	t.Helper()
	unclaimed := readPayments(t)
	total := len(unclaimed)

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
		case !n.matches(got) || !n.matches(n.transfer):
			wrong++
		}
	}
	t.Logf("payments: %d in the database, %d lost, %d wrong, %d that no client knows about; %d in the database are withdrawals",
		total, lost, wrong, len(unclaimed), queryInt(t, "SELECT count(*) FROM transfers WHERE type = 'withdrawal'"))
	if lost+wrong+len(unclaimed) > 0 {
		t.Error("the clients' notes and the payments don't match")
	}
}

// checkDeposits checks that nobody made a deposit but the setup, which made one for each merchant.
func checkDeposits(t *testing.T) {
	t.Helper()
	if deposits := queryInt(t, "SELECT count(*) FROM transfers WHERE type = 'deposit'"); deposits != chaosMerchants {
		t.Errorf("%d deposits were made, want the %d of the setup", deposits, chaosMerchants)
	}
}

// checkNotesMatchBalances works out from the clients' notes how much every account should hold.
func checkNotesMatchBalances(t *testing.T, merchants []chaosMerchant, notes []note, fundingID int64) {
	t.Helper()
	want := map[int64]int64{fundingID: -chaosMerchants * chaosBalance}
	for _, m := range merchants {
		want[m.accountID] = chaosBalance
	}
	for _, n := range notes {
		if n.paid {
			want[n.from] -= n.amount
			want[n.to] += n.amount
		}
	}
	t.Logf("money: %d cents deposited, %d left after the withdrawals", chaosMerchants*chaosBalance, -want[fundingID])
	checkBalances(t, want)
}

// checkWebhooks checks that every merchant saved each payment it was part of exactly once.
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
		want := expected[m.accountID] + 1 // the deposit of the setup
		checkMerchantHasAll(t, m.server, m.accountID, want)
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
	var refused, paidUnheard, withdrawnUnheard, repeats int
	for _, n := range notes {
		paidUnheard += n.paidUnheard
		if n.kind == "withdrawal" {
			withdrawnUnheard += n.paidUnheard
		}
		if !n.paid {
			refused++
		}
	}
	for _, m := range merchants {
		_, r := m.server.received()
		repeats += r
	}
	t.Logf("retries of a payment that had already been made: %d, of which %d withdrawals", paidUnheard, withdrawnUnheard)
	if refused == 0 || paidUnheard == withdrawnUnheard || withdrawnUnheard == 0 || repeats == 0 {
		t.Errorf("%d payments refused, %d made but not heard of (%d withdrawals), %d webhooks repeated: want some of each, and of both kinds",
			refused, paidUnheard, withdrawnUnheard, repeats)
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
		took := map[string][]time.Duration{} // by kind
		for _, n := range notes {
			// The last answers can come after the end; they belong to the last phase.
			if n.sentAt < phase.from || n.sentAt >= phase.to && phase.to != trafficStopsAt {
				continue
			}
			took[n.kind] = append(took[n.kind], n.took)
			retries += n.retries
			if n.paid {
				paid++
			} else {
				refused++
			}
		}
		t.Logf("%s: %d paid (%.0f per second), %d refused, %d retries, p95 %v for transfers and %v for withdrawals", phase.name,
			paid, float64(paid)/(phase.to-phase.from).Seconds(), refused, retries,
			p95(took["transfer"]).Round(100*time.Microsecond), p95(took["withdrawal"]).Round(100*time.Microsecond))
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
