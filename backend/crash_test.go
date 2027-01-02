package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jeffreylim24/equilio/backend/db"
)

// serverProcess is the real server, running as its own program so that it can be killed.
type serverProcess struct {
	binary  string
	baseURL string
	cmd     *osexec.Cmd
	log     safeBuffer

	devMode        string // the server's DEV_MODE
	clientIPHeader string // the server's CLIENT_IP_HEADER
}

// safeBuffer is a bytes.Buffer that can be read while the server is still writing to it.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *safeBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

// serverAppName marks the server's connections, so the tests can tell them from their own.
const serverAppName = "equilio-crash-test"

// isServer picks out those connections in pg_stat_activity, which lists every database.
const isServer = "application_name = '" + serverAppName + "' AND datname = current_database()"

// buildServer compiles the server. Call start to run it. It runs in dev mode, because the tests'
// merchants are on this machine.
func buildServer(t *testing.T) *serverProcess {
	t.Helper()
	s := &serverProcess{binary: filepath.Join(t.TempDir(), "server"), devMode: "true"}
	if out, err := osexec.Command("go", "build", "-o", s.binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build server: %v\n%s", err, out)
	}
	return s
}

// start runs the server on the test database and waits until it accepts connections. The server
// is killed when the test ends, if it is still running.
func (s *serverProcess) start(t *testing.T) {
	t.Helper()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("find a free port: %v", err)
	}
	addr := free.Addr().String()
	free.Close()

	dbURL, err := url.Parse(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	query := dbURL.Query()
	query.Set("application_name", serverAppName)
	dbURL.RawQuery = query.Encode()

	_, port, _ := net.SplitHostPort(addr)
	s.baseURL = "http://" + addr
	s.log.Reset()
	s.cmd = osexec.Command(s.binary)
	s.cmd.Env = append(os.Environ(), "DATABASE_URL="+dbURL.String(), "PORT="+port,
		"DEV_MODE="+s.devMode, "CLIENT_IP_HEADER="+s.clientIPHeader) // set even when empty, to override ours
	s.cmd.Stdout, s.cmd.Stderr = &s.log, &s.log
	if err := s.cmd.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	cmd := s.cmd
	t.Cleanup(func() {
		cmd.Process.Kill() // does nothing if the test already killed it
		cmd.Wait()
	})

	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if conn, err := net.Dial("tcp", addr); err == nil {
			conn.Close()
			return
		}
	}
	t.Fatalf("server did not start:\n%s", s.log.String())
}

// kill ends the server with SIGKILL, the signal of kill -9: it gets no chance to finish anything.
func (s *serverProcess) kill(t *testing.T) {
	t.Helper()
	if err := s.cmd.Process.Kill(); err != nil {
		t.Fatalf("kill server: %v", err)
	}
	s.cmd.Wait()
}

// signal sends the server a signal that it can react to.
func (s *serverProcess) signal(t *testing.T, sig os.Signal) {
	t.Helper()
	if err := s.cmd.Process.Signal(sig); err != nil {
		t.Fatalf("send %v: %v", sig, err)
	}
}

// waitUntilClosed waits until the server refuses new connections.
func (s *serverProcess) waitUntilClosed(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		conn, err := net.Dial("tcp", s.addr())
		if err != nil {
			return
		}
		conn.Close()
	}
	t.Fatal("server still accepts connections after 5 seconds")
}

// waitForExit waits until the server has ended by itself and returns how it ended.
func (s *serverProcess) waitForExit(t *testing.T, limit time.Duration) *os.ProcessState {
	t.Helper()
	ended := make(chan struct{})
	go func() { s.cmd.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(limit):
		s.cmd.Process.Kill()
		<-ended
		t.Fatalf("server was still running after %v:\n%s", limit, s.log.String())
	}
	return s.cmd.ProcessState
}

func (s *serverProcess) addr() string { return strings.TrimPrefix(s.baseURL, "http://") }

// letLeasesRunOut stands in for the 30 seconds after a crash. It first waits until Postgres has
// ended the dead server's last statements, because one of those could still claim a delivery.
func letLeasesRunOut(t *testing.T) {
	t.Helper()
	waitFor(t, "SELECT count(*) FROM pg_stat_activity WHERE "+isServer, 0)
	expireLeases(t)
}

// checkMerchantHasAll waits until the merchant has saved as many payments as there are transfers
// to or from its account, and then compares them one by one. It starts from the transfers and not the
// events, so that a transfer without an event is found too.
func checkMerchantHasAll(t *testing.T, m *fakeMerchant, accountID int64, wantTransfers int) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if n, _ := m.received(); n >= wantTransfers {
			break
		}
	}

	type row struct {
		db.Transfer
		EventID pgtype.Int8
	}
	rows, err := testPool.Query(t.Context(), `
		SELECT transfers.id, from_account_id, to_account_id, amount, transfers.type, transfers.created_at, events.id
		FROM transfers LEFT JOIN events ON events.transfer_id = transfers.id
		WHERE $1 IN (from_account_id, to_account_id)`, accountID)
	if err != nil {
		t.Fatalf("read transfers: %v", err)
	}
	transfers, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x row, err error) {
		err = r.Scan(&x.ID, &x.FromAccountID, &x.ToAccountID, &x.Amount, &x.Type, &x.CreatedAt, &x.EventID)
		return x, err
	})
	if err != nil {
		t.Fatalf("read transfers: %v", err)
	}
	if len(transfers) != wantTransfers {
		t.Errorf("%d transfers were made, want %d", len(transfers), wantTransfers)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.payments) != len(transfers) {
		t.Errorf("merchant saved %d payments, want %d", len(m.payments), len(transfers))
	}
	for _, want := range transfers {
		if !want.EventID.Valid {
			t.Errorf("transfer %d has no event", want.ID)
			continue
		}
		got, ok := m.payments[want.EventID.Int64]
		if !ok {
			t.Errorf("merchant never heard about transfer %d", want.ID)
			continue
		}
		if got.ID != want.ID || got.FromAccountID != want.FromAccountID || got.ToAccountID != want.ToAccountID || got.Amount != want.Amount || got.Type != want.Type {
			t.Errorf("merchant saved %+v, want %+v", got, want.Transfer)
		}
	}
}

// TestServer_RefusesPrivateMerchant runs the real server without dev mode, as production does. It
// must not send to a merchant on this machine.
func TestServer_RefusesPrivateMerchant(t *testing.T) {
	server := buildServer(t)
	server.devMode = ""
	var received atomic.Int32
	createDeliveries(t, startMerchant(t, func(http.ResponseWriter, *http.Request) { received.Add(1) }))

	server.start(t)
	// Back to pending after one attempt, so the worker has tried and failed.
	waitFor(t, "SELECT count(*) FROM deliveries WHERE status = 'pending' AND attempts = 1", 1)

	if n := received.Load(); n != 0 {
		t.Errorf("merchant on this machine received %d requests, want 0", n)
	}
}

// TestServer_RegisterFollowsDevMode registers URLs on the real server. Only in dev mode may it
// take one that is http, or on a private address.
func TestServer_RegisterFollowsDevMode(t *testing.T) {
	server := buildServer(t)

	register := func(t *testing.T, webhookURL string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.baseURL+"/webhook-endpoints",
			strings.NewReader(fmt.Sprintf(`{"url": %q}`, webhookURL)))
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer Alice-key")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("register %s: %v", webhookURL, err)
		}
		res.Body.Close()
		return res.StatusCode
	}

	for _, tc := range []struct {
		devMode string
		status  int
	}{
		{"", http.StatusBadRequest},
		{"true", http.StatusCreated},
	} {
		t.Run("DEV_MODE="+tc.devMode, func(t *testing.T) {
			resetDB(t)
			createMerchant(t, "Alice", "Alice-key")
			server.devMode = tc.devMode
			server.start(t)

			for _, webhookURL := range []string{"http://example.com/hook", "https://10.0.0.1/hook"} {
				if got := register(t, webhookURL); got != tc.status {
					t.Errorf("registering %s: status = %d, want %d", webhookURL, got, tc.status)
				}
			}
		})
	}
}

// TestServer_Wiring checks what only main connects: the health check, the ledger check and the
// server's timeouts.
func TestServer_Wiring(t *testing.T) {
	resetDB(t)
	server := buildServer(t)
	server.start(t)

	conn, err := net.Dial("tcp", server.addr())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close()
	start := time.Now()
	// No blank line, so the headers never end.
	if _, err := io.WriteString(conn, "GET /healthz HTTP/1.1\r\nHost: equilio\r\n"); err != nil {
		t.Fatalf("send half a request: %v", err)
	}

	res, err := http.Get(server.baseURL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("GET /healthz: status = %d, want 200", res.StatusCode)
	}

	// Between the 5 s for headers and the 10 s for a whole request.
	conn.SetReadDeadline(start.Add(8 * time.Second))
	if _, err := io.ReadAll(conn); err != nil {
		t.Errorf("wait for the server to hang up: %v", err)
	}
	if took := time.Since(start); took < 4*time.Second {
		t.Errorf("server hung up after %v, want about 5 s", took)
	}

	// It has had those 5 seconds to check the ledger.
	if got := server.log.String(); !strings.Contains(got, "ledger clean") {
		t.Errorf("log = %q, want it to say ledger clean", got)
	}
}

// signUp signs a merchant up on the real server, with clientIP in testIPHeader, and returns the status.
func (s *serverProcess) signUp(t *testing.T, clientIP string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.baseURL+"/merchants", strings.NewReader(`{"name": "Alice"}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set(testIPHeader, clientIP)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("sign up: %v", err)
	}
	res.Body.Close()
	return res.StatusCode
}

// TestServer_Limits signs up six times on the real server, and then once from another address.
func TestServer_Limits(t *testing.T) {
	server := buildServer(t)
	for _, tc := range []struct {
		name                    string
		devMode, clientIPHeader string
		sixth, otherAddress     int
	}{
		{"header not trusted", "", "", http.StatusTooManyRequests, http.StatusTooManyRequests},
		{"header trusted", "", testIPHeader, http.StatusTooManyRequests, http.StatusCreated},
		{"dev mode", "true", testIPHeader, http.StatusCreated, http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetDB(t)
			server.devMode, server.clientIPHeader = tc.devMode, tc.clientIPHeader
			server.start(t)

			for i := range 5 {
				if got := server.signUp(t, "203.0.113.1"); got != http.StatusCreated {
					t.Fatalf("sign-up %d: status = %d, want 201", i+1, got)
				}
			}
			if got := server.signUp(t, "203.0.113.1"); got != tc.sixth {
				t.Errorf("sign-up 6: status = %d, want %d", got, tc.sixth)
			}
			if got := server.signUp(t, "203.0.113.2"); got != tc.otherAddress {
				t.Errorf("sign-up from another address: status = %d, want %d", got, tc.otherAddress)
			}
		})
	}
}

// TestServer_DatabaseFull starts the real server on a database that says it holds exactly 4 GB, and then
// 4.5 GB. Both refuse sign-ups, and only the second pauses webhooks. It runs in dev mode, where the size is
// checked too.
func TestServer_DatabaseFull(t *testing.T) {
	server := buildServer(t)
	waitForServer := func(t *testing.T, what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("not within 5 seconds: %s\n%s", what, server.log.String())
			}
		}
	}
	start := func(t *testing.T, size int64) (alice db.Account) {
		resetDB(t)
		alice = createAccount(t, "Alice")
		addEndpoint(t, alice, startMerchant(t, func(http.ResponseWriter, *http.Request) {}))
		t.Setenv("TEST_DATABASE_URL", fakeDatabaseSize(t, size))
		server.start(t)
		// The first check runs beside the first requests.
		waitForServer(t, "sign-ups refused", func() bool { return server.signUp(t, "203.0.113.1") == http.StatusServiceUnavailable })
		return alice
	}

	t.Run("4 GB", func(t *testing.T) {
		alice := start(t, 4_294_967_296)
		seed(t, alice.ID, 100)
		waitFor(t, countDelivered, 1)
	})

	t.Run("4.5 GB", func(t *testing.T) {
		alice := start(t, 4_831_838_208)
		waitForServer(t, "webhooks paused", func() bool { return strings.Contains(server.log.String(), "WEBHOOKS PAUSED") })
		relayDeposits(t, alice)
		seed(t, alice.ID, 100)

		time.Sleep(loopPause * 3 / 2) // a loop that isn't paused looks once per loopPause
		if unprocessed, delivered := queryInt(t, countUnprocessed), queryInt(t, countDelivered); unprocessed != 1 || delivered != 0 {
			t.Errorf("%d events to relay and %d webhooks delivered, want 1 and 0", unprocessed, delivered)
		}
	})
}

// openTransfer is a transfer that the server can't finish until release is called.
type openTransfer struct {
	alice, bob db.Account
	release    func()
	status     chan int // gets the status of the answer, or 0 if there was none
}

// startOpenTransfer starts the server and sends it a transfer of 200 of Alice's 500 to Bob, which
// waits for a lock on Alice's account.
func startOpenTransfer(t *testing.T, server *serverProcess) openTransfer {
	t.Helper()
	resetDB(t)
	tr := openTransfer{alice: createAccount(t, "Alice"), bob: createAccount(t, "Bob"), status: make(chan int, 1)}
	seed(t, tr.alice.ID, 500)
	server.start(t)

	blocker, err := testPool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	tr.release = func() { blocker.Rollback(context.Background()) } // does nothing the second time
	t.Cleanup(tr.release)
	if _, err := blocker.Exec(t.Context(), "SELECT 1 FROM accounts WHERE id = $1 FOR UPDATE", tr.alice.ID); err != nil {
		t.Fatalf("lock account: %v", err)
	}

	req, err := newPostRequest(t.Context(), server.baseURL+"/transfers", "Alice-key", "k", transferBody(tr.alice.ID, tr.bob.ID, 200))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	go func() {
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			tr.status <- 0
			return
		}
		res.Body.Close()
		tr.status <- res.StatusCode
	}()
	waitFor(t, "SELECT count(*) FROM pg_stat_activity WHERE "+isServer+" AND wait_event_type = 'Lock'", 1)
	return tr
}

// TestShutdown_FinishesRequests stops the server politely in the middle of a transfer. Alice must
// still get her answer.
func TestShutdown_FinishesRequests(t *testing.T) {
	server := buildServer(t)
	for _, sig := range []os.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			tr := startOpenTransfer(t, server)

			server.signal(t, sig)
			// Released any earlier, the transfer could finish before the shutdown began.
			server.waitUntilClosed(t)
			tr.release()

			if got := <-tr.status; got != http.StatusCreated {
				t.Errorf("transfer: status = %d, want 201 (0 means no answer)", got)
			}
			if state := server.waitForExit(t, 5*time.Second); state.ExitCode() != 0 {
				t.Errorf("server ended with %v, want exit code 0:\n%s", state, server.log.String())
			}
			checkBalances(t, map[int64]int64{tr.alice.ID: 300, tr.bob.ID: 200})
			checkLedgerClean(t)
		})
	}
}

// TestShutdown_SecondSignal checks that someone who presses Ctrl+C again doesn't have to wait for
// the open requests.
func TestShutdown_SecondSignal(t *testing.T) {
	server := buildServer(t)
	tr := startOpenTransfer(t, server)
	server.signal(t, syscall.SIGINT)
	server.waitUntilClosed(t)

	server.signal(t, syscall.SIGINT)

	state := server.waitForExit(t, 5*time.Second)
	if status := state.Sys().(syscall.WaitStatus); status.Signal() != syscall.SIGINT {
		t.Errorf("server ended with %v, want it ended by the signal", state)
	}
	tr.release()
	waitFor(t, "SELECT count(*) FROM pg_stat_activity WHERE "+isServer, 0)
	checkBalances(t, map[int64]int64{tr.alice.ID: 500, tr.bob.ID: 0})
	checkLedgerClean(t)
}

// TestShutdown_GivesUp has a request that never finishes. The server must exit anyway, after 35
// seconds:
//
//	SLOW_TESTS=1 go test -count=1 -v -run TestShutdown_GivesUp .
func TestShutdown_GivesUp(t *testing.T) {
	if os.Getenv("SLOW_TESTS") == "" {
		t.Skip("takes 35 seconds; set SLOW_TESTS=1 to run it")
	}
	server := buildServer(t)
	tr := startOpenTransfer(t, server)
	start := time.Now()
	server.signal(t, syscall.SIGTERM)

	state := server.waitForExit(t, 40*time.Second)

	if state.ExitCode() != 0 {
		t.Errorf("server ended with %v, want exit code 0", state)
	}
	if took := time.Since(start); took < 34*time.Second {
		t.Errorf("server gave up after %v, want 35 s", took)
	}
	if got := server.log.String(); !strings.Contains(got, "requests still open") {
		t.Errorf("log = %q, want it to say that requests were still open", got)
	}
	tr.release()
	waitFor(t, "SELECT count(*) FROM pg_stat_activity WHERE "+isServer, 0)
	checkBalances(t, map[int64]int64{tr.alice.ID: 500, tr.bob.ID: 0})
	checkLedgerClean(t)
}

// TestKillServer kills the real server with kill -9 at the worst moments, starts it again, and
// checks that Alice heard about every payment exactly once.
func TestKillServer(t *testing.T) {
	server := buildServer(t)

	setup := func(t *testing.T) (alice, bob db.Account, m *fakeMerchant) {
		resetDB(t)
		alice = createAccount(t, "Alice")
		bob = createAccount(t, "Bob")
		m = startFakeMerchant(t)
		addEndpoint(t, alice, m.url)
		return alice, bob, m
	}

	t.Run("while the relay is inside its transaction", func(t *testing.T) {
		alice, _, m := setup(t)
		seed(t, alice.ID, 500)

		// The relay locks each URL before adding its delivery, which waits for this lock. So it
		// stops halfway, after locking the event.
		blocker, err := testPool.Begin(t.Context())
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer blocker.Rollback(context.Background())
		if _, err := blocker.Exec(t.Context(), "SELECT 1 FROM webhook_endpoints FOR UPDATE"); err != nil {
			t.Fatalf("lock endpoint: %v", err)
		}
		server.start(t)
		waitFor(t, `SELECT count(*) FROM pg_stat_activity WHERE `+isServer+`
			AND wait_event_type = 'Lock' AND query LIKE '%INSERT INTO deliveries%'`, 1)

		server.kill(t)
		if err := blocker.Rollback(t.Context()); err != nil {
			t.Fatalf("release endpoint: %v", err)
		}
		letLeasesRunOut(t)
		if n := queryInt(t, countUnprocessed); n != 1 {
			t.Errorf("%d events unprocessed after the crash, want 1", n)
		}

		server.start(t)
		checkMerchantHasAll(t, m, alice.ID, 1)
	})

	t.Run("while a worker is sending", func(t *testing.T) {
		alice, _, m := setup(t)
		seed(t, alice.ID, 500)
		m.hang.Store(true)
		server.start(t)
		for deadline := time.Now().Add(5 * time.Second); m.hanging.Load() == 0; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("no webhook was sent within 5 seconds")
			}
		}

		server.kill(t)
		m.hang.Store(false)
		letLeasesRunOut(t)
		checkDeliveryStatus(t, "processing")

		server.start(t)
		checkMerchantHasAll(t, m, alice.ID, 1)
	})

	// Bob's app keeps paying while the server is killed five times. Like any careful client, it
	// repeats a request that got no answer, with the same idempotency key.
	t.Run("at random moments under load", func(t *testing.T) {
		const payments, kills = 200, 5
		alice, bob, m := setup(t)
		seed(t, bob.ID, payments)
		server.start(t)

		paid := 0
		pay := func() {
			req, err := newPostRequest(t.Context(), server.baseURL+"/transfers", "Bob-key", fmt.Sprintf("payment-%d", paid), transferBody(bob.ID, alice.ID, 1))
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				return // the server is dead, so the next call repeats this payment
			}
			res.Body.Close()
			if res.StatusCode != http.StatusCreated {
				t.Fatalf("payment %d: status %d", paid, res.StatusCode)
			}
			paid++
		}

		for i := range kills {
			doomed := server.cmd.Process
			time.AfterFunc(time.Duration(50+rand.IntN(400))*time.Millisecond, func() { doomed.Kill() })
			dead := make(chan struct{})
			go func() { server.cmd.Wait(); close(dead) }()
			for alive := true; alive; {
				select {
				case <-dead:
					alive = false
				default:
					if paid < payments*(i+1)/(kills+1) {
						pay()
					} else {
						time.Sleep(time.Millisecond)
					}
				}
			}
			letLeasesRunOut(t)
			server.start(t)
		}
		for paid < payments {
			pay()
		}

		checkMerchantHasAll(t, m, alice.ID, payments)
		checkBalances(t, map[int64]int64{alice.ID: payments, bob.ID: 0})
		checkLedgerClean(t)
	})
}
