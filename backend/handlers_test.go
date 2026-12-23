package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jeffreylim24/equilio/backend/db"
)

// TestSendJSON reads the header as the client received it: one set after WriteHeader would
// show up in rec.Header() but never be sent.
func TestSendJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	sendJSON(rec, http.StatusCreated, map[string]int{"id": 1})

	if rec.Code != http.StatusCreated {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusCreated)
	}
	if got := rec.Result().Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want %q", got, "application/json")
	}
	if got, want := strings.TrimSpace(rec.Body.String()), `{"id":1}`; got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestCreateAccount_BlankName(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}

	for _, name := range []string{"", " ", "\t", "\n"} {
		t.Run(fmt.Sprintf("name=%q", name), func(t *testing.T) {
			resetDB(t)
			createMerchant(t, "Alice", "alice-key")

			// json.Marshal escapes \t and \n; hand-built JSON would be invalid and
			// get a 400 for the wrong reason.
			payload, err := json.Marshal(map[string]string{"name": name})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			req := httptest.NewRequest(http.MethodPost, "/accounts", bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer alice-key")
			rec := httptest.NewRecorder()
			srv.routes().ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
			}

			var got struct {
				Error string `json:"error"`
			}
			if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
				t.Fatalf("decode body: %v (body: %s)", err, rec.Body.String())
			}
			if got.Error == "" {
				t.Errorf("error message is empty, want non-empty")
			}

			var n int64
			err = testPool.QueryRow(t.Context(), "SELECT count(*) FROM accounts WHERE NOT is_funding").Scan(&n)
			if err != nil {
				t.Fatalf("count accounts: %v", err)
			}
			if n != 0 {
				t.Errorf("merchant accounts = %d, want 0", n)
			}
		})
	}
}

// TestCreateAccount_MalformedJSON checks the message too: without the JSON check the name
// would be empty, which is also a 400 but blames the wrong thing.
func TestCreateAccount_MalformedJSON(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	resetDB(t)
	createMerchant(t, "Alice", "alice-key")

	req := httptest.NewRequest(http.MethodPost, "/accounts", strings.NewReader(`{"name": `))
	req.Header.Set("Authorization", "Bearer alice-key")
	rec := httptest.NewRecorder()
	srv.routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if got, want := strings.TrimSpace(rec.Body.String()), `{"error":"invalid JSON body"}`; got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestCreateAccount_StartsAtZero(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	resetDB(t)
	createMerchant(t, "Alice", "alice-key")

	payload, err := json.Marshal(map[string]string{"name": "Alice"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/accounts", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer alice-key")
	rec := httptest.NewRecorder()
	srv.routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}

	var got db.Account
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decode body: %v (body: %s)", err, rec.Body.String())
	}
	if got.ID <= 0 {
		t.Errorf("id = %d, want > 0", got.ID)
	}
	if got.Name != "Alice" {
		t.Errorf("name = %q, want %q", got.Name, "Alice")
	}
	if got.Balance != 0 {
		t.Errorf("balance = %d, want 0", got.Balance)
	}

	// The response alone doesn't prove what was stored.
	stored, err := srv.queries.GetAccountByID(t.Context(), got.ID)
	if err != nil {
		t.Fatalf("read account %d back: %v", got.ID, err)
	}
	if stored != got {
		t.Errorf("stored = %+v, want it to match response %+v", stored, got)
	}
}

// TestCreateAccount_OwnedByCaller sends Bob's key with Alice's merchant ID in the body. The
// owner must come from the key, or anyone could open accounts in Alice's name.
func TestCreateAccount_OwnedByCaller(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	resetDB(t)
	aliceID := createMerchant(t, "Alice", "alice-key")
	bobID := createMerchant(t, "Bob", "bob-key")

	payload, err := json.Marshal(map[string]any{"name": "Savings", "merchant_id": aliceID})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/accounts", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer bob-key")
	rec := httptest.NewRecorder()
	srv.routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}
	var owner int64
	err = testPool.QueryRow(t.Context(), "SELECT merchant_id FROM accounts WHERE NOT is_funding").Scan(&owner)
	if err != nil {
		t.Fatalf("read owner: %v", err)
	}
	if owner != bobID {
		t.Errorf("owner = %d, want %d (Bob)", owner, bobID)
	}
}

// TestCreateAccount_NoAPIKey checks the route itself is behind the API key check.
func TestCreateAccount_NoAPIKey(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	resetDB(t)

	req := httptest.NewRequest(http.MethodPost, "/accounts", bytes.NewReader([]byte(`{"name": "Alice"}`)))
	rec := httptest.NewRecorder()
	srv.routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want %d (body: %s)", rec.Code, http.StatusUnauthorized, rec.Body.String())
	}
}

// TestGetAccountByID_InvalidID sends IDs that no account can have. They must get a 400, not the
// 404 of a valid ID that isn't in use.
func TestGetAccountByID_InvalidID(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	resetDB(t)
	createMerchant(t, "Alice", "alice-key")

	// The last one is too big for int64.
	for _, id := range []string{"abc", "0", "-5", "99999999999999999999"} {
		t.Run(id, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/accounts/"+id, nil)
			req.Header.Set("Authorization", "Bearer alice-key")
			rec := httptest.NewRecorder()
			srv.routes().ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d (body: %s)", rec.Code, http.StatusBadRequest, rec.Body.String())
			}
		})
	}
}

// TestGetAccountByID_NotFound creates a decoy account so that a handler ignoring the
// ID would return 200 instead of 404.
func TestGetAccountByID_NotFound(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	resetDB(t)

	existing := createAccount(t, "Decoy")
	missing := existing.ID + 1

	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/accounts/%d", missing), nil)
	req.Header.Set("Authorization", "Bearer Decoy-key")
	rec := httptest.NewRecorder()
	srv.routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d (body: %s)", rec.Code, http.StatusNotFound, rec.Body.String())
	}

	var got struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decode body: %v (body: %s)", err, rec.Body.String())
	}
	want := fmt.Sprintf("account %d not found", missing)
	if got.Error != want {
		t.Errorf("error = %q, want %q", got.Error, want)
	}
}

// TestGetAccountByID_OnlyOwner checks that a balance is shown to the account's owner and
// nobody else.
func TestGetAccountByID_OnlyOwner(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	createAccount(t, "Mallory")

	for _, tc := range []struct {
		name       string
		header     string // Authorization value; "" means the header is not sent
		accountID  int64
		wantStatus int
	}{
		{"owner", "Bearer Alice-key", alice.ID, http.StatusOK},
		{"another merchant", "Bearer Mallory-key", alice.ID, http.StatusForbidden},
		{"funding account", "Bearer Mallory-key", fundingID, http.StatusForbidden},
		{"no key", "", alice.ID, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/accounts/%d", tc.accountID), nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			srv.routes().ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}
}

// TestParseTransferRequest_SmallestValues checks that 1 is allowed everywhere 0 is refused: the
// first account ID on either side, and a 1-cent transfer.
func TestParseTransferRequest_SmallestValues(t *testing.T) {
	for _, want := range []transferRequest{
		{FromAccountID: 1, ToAccountID: 2, Amount: 1, IdempotencyKey: "k"},
		{FromAccountID: 2, ToAccountID: 1, Amount: 1, IdempotencyKey: "k"},
	} {
		body := fmt.Sprintf(`{"from_account_id": %d, "to_account_id": %d, "amount": %d}`,
			want.FromAccountID, want.ToAccountID, want.Amount)
		req := httptest.NewRequest(http.MethodPost, "/transfers", strings.NewReader(body))
		req.Header.Set("Idempotency-Key", want.IdempotencyKey)

		got, err := parseTransferRequest(req)
		if err != nil {
			t.Errorf("body %s: error = %v, want none", body, err)
		}
		if got != want {
			t.Errorf("body %s: got %+v, want %+v", body, got, want)
		}
	}
}

// TestCreateTransfer_InvalidBody sends bodies that each break exactly one rule, from an
// account with enough money, so nothing but that rule's check can produce the 400.
func TestCreateTransfer_InvalidBody(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 100)

	body := func(from, to, amount int64) string {
		return fmt.Sprintf(`{"from_account_id": %d, "to_account_id": %d, "amount": %d}`, from, to, amount)
	}

	for _, tc := range []struct {
		name      string
		body      string
		wantError string // set only where another check would also answer 400
	}{
		// Undecoded fields are 0, so without the JSON check this would be "invalid ID".
		{"malformed JSON", `{"from_account_id": `, "invalid JSON body"},
		{"from ID zero", body(0, bob.ID, 10), ""},
		{"from ID negative", body(-1, bob.ID, 10), ""},
		{"to ID zero", body(alice.ID, 0, 10), ""},
		{"to ID negative", body(alice.ID, -1, 10), ""},
		{"same account", body(alice.ID, alice.ID, 10), ""},
		{"amount zero", body(alice.ID, bob.ID, 0), ""},
		{"amount negative", body(alice.ID, bob.ID, -10), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/transfers", bytes.NewReader([]byte(tc.body)))
			req.Header.Set("Authorization", "Bearer Alice-key")
			req.Header.Set("Idempotency-Key", rand.Text())
			rec := httptest.NewRecorder()
			srv.routes().ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d (body: %s)", rec.Code, http.StatusBadRequest, rec.Body.String())
			}
			var got struct {
				Error string `json:"error"`
			}
			if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
				t.Fatalf("decode body: %v (body: %s)", err, rec.Body.String())
			}
			if got.Error == "" {
				t.Errorf("error message is empty, want non-empty")
			}
			if tc.wantError != "" && got.Error != tc.wantError {
				t.Errorf("error = %q, want %q", got.Error, tc.wantError)
			}
			checkBalances(t, map[int64]int64{fundingID: -100, alice.ID: 100, bob.ID: 0})
		})
	}
}

// TestCreateTransfer_AccountNotFound sends transfers where either side is missing, with the
// missing ID both below and above the existing one. Locks are taken lowest ID first, so the
// cases cover both lock orders, and each 404 must name the missing side and ID.
func TestCreateTransfer_AccountNotFound(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	resetDB(t)

	gone := createAccount(t, "Gone")
	existing := createAccount(t, "Existing")
	// Deleted so there is a missing ID below the existing one; IDs are never reused.
	if _, err := testPool.Exec(t.Context(), "DELETE FROM accounts WHERE id = $1", gone.ID); err != nil {
		t.Fatalf("delete account %d: %v", gone.ID, err)
	}
	missingLow, missingHigh := gone.ID, existing.ID+1

	for _, c := range []struct {
		name     string
		from, to int64
		want     string
	}{
		{"from missing, lower ID", missingLow, existing.ID, fmt.Sprintf("from account %d not found", missingLow)},
		{"from missing, higher ID", missingHigh, existing.ID, fmt.Sprintf("from account %d not found", missingHigh)},
		{"to missing, lower ID", existing.ID, missingLow, fmt.Sprintf("to account %d not found", missingLow)},
		{"to missing, higher ID", existing.ID, missingHigh, fmt.Sprintf("to account %d not found", missingHigh)},
	} {
		t.Run(c.name, func(t *testing.T) {
			payload, err := json.Marshal(map[string]int64{
				"from_account_id": c.from,
				"to_account_id":   c.to,
				"amount":          10,
			})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}

			req := httptest.NewRequest(http.MethodPost, "/transfers", bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer Existing-key")
			req.Header.Set("Idempotency-Key", rand.Text())
			rec := httptest.NewRecorder()
			srv.routes().ServeHTTP(rec, req)

			if rec.Code != http.StatusNotFound {
				t.Errorf("status = %d, want %d (body: %s)", rec.Code, http.StatusNotFound, rec.Body.String())
			}

			var got struct {
				Error string `json:"error"`
			}
			if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
				t.Fatalf("decode body: %v (body: %s)", err, rec.Body.String())
			}
			if got.Error != c.want {
				t.Errorf("error = %q, want %q", got.Error, c.want)
			}
		})
	}
}

// TestCreateTransfer_NotOwner has Mallory send to their own account from accounts they don't
// own. Each must be refused with 403 and move nothing.
func TestCreateTransfer_NotOwner(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}

	for _, victim := range []string{"Alice", "funding"} {
		t.Run("from "+victim, func(t *testing.T) {
			fundingID := resetDB(t)
			alice := createAccount(t, "Alice")
			mallory := createAccount(t, "Mallory")
			seed(t, alice.ID, 500)

			from := alice.ID
			if victim == "funding" {
				from = fundingID
			}
			// Less than Alice holds, so only the ownership check can refuse it.
			rec := postTransfer(t, srv, "Mallory", from, mallory.ID, 300)

			if rec.Code != http.StatusForbidden {
				t.Errorf("status = %d, want %d (body: %s)", rec.Code, http.StatusForbidden, rec.Body.String())
			}
			checkBalances(t, map[int64]int64{fundingID: -500, alice.ID: 500, mallory.ID: 0})
		})
	}
}

// TestCreateTransfer_InsufficientBalance sends more than a normal account holds. It must be
// refused with 409 and leave both balances and the transfers table unchanged.
func TestCreateTransfer_InsufficientBalance(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	resetDB(t)

	sender := createAccount(t, "Sender")
	receiver := createAccount(t, "Receiver")

	// Seed through the funding account so the sender's 100 has ledger entries.
	seed(t, sender.ID, 100)

	rec := postTransfer(t, srv, "Sender", sender.ID, receiver.ID, 500)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusConflict, rec.Body.String())
	}
	var got struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decode body: %v (body: %s)", err, rec.Body.String())
	}
	if got.Error == "" {
		t.Errorf("error message is empty")
	}

	for _, c := range []struct {
		name string
		id   int64
		want int64
	}{
		{"sender", sender.ID, 100},
		{"receiver", receiver.ID, 0},
	} {
		acc, err := srv.queries.GetAccountByID(t.Context(), c.id)
		if err != nil {
			t.Fatalf("read %s account: %v", c.name, err)
		}
		if acc.Balance != c.want {
			t.Errorf("%s balance = %d, want %d (unchanged)", c.name, acc.Balance, c.want)
		}
	}

	// Only the seed transfer should exist.
	var n int64
	if err := testPool.QueryRow(t.Context(), "SELECT count(*) FROM transfers").Scan(&n); err != nil {
		t.Fatalf("count transfers: %v", err)
	}
	if n != 1 {
		t.Errorf("transfers = %d, want 1 (the seed only)", n)
	}
}

// TestCreateTransfer_WritesBalancedEntries seeds an account from the funding account, then
// transfers between two merchants. Every transfer must leave two entries, all entries must sum
// to 0, and each account's entries must add up to its balance.
func TestCreateTransfer_WritesBalancedEntries(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	fundingID := resetDB(t)

	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")

	seed(t, alice.ID, 1000)
	if rec := postTransfer(t, srv, "Alice", alice.ID, bob.ID, 300); rec.Code != http.StatusCreated {
		t.Fatalf("transfer: status = %d, want %d (body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}

	var transfers, entries, total int64
	err := testPool.QueryRow(t.Context(), "SELECT count(*) FROM transfers").Scan(&transfers)
	if err != nil {
		t.Fatalf("count transfers: %v", err)
	}
	// SUM of bigint is numeric, and NULL over zero rows; cast and COALESCE so it scans into int64.
	err = testPool.QueryRow(t.Context(),
		"SELECT count(*), COALESCE(SUM(amount), 0)::bigint FROM entries").Scan(&entries, &total)
	if err != nil {
		t.Fatalf("count entries: %v", err)
	}
	if entries != 2*transfers {
		t.Errorf("entries = %d, want %d (2 per transfer, %d transfers)", entries, 2*transfers, transfers)
	}
	if total != 0 {
		t.Errorf("sum of all entries = %d, want 0", total)
	}

	for _, c := range []struct {
		name string
		id   int64
	}{
		{"funding", fundingID},
		{"alice", alice.ID},
		{"bob", bob.ID},
	} {
		acc, err := srv.queries.GetAccountByID(t.Context(), c.id)
		if err != nil {
			t.Fatalf("read %s account: %v", c.name, err)
		}
		var sum int64
		err = testPool.QueryRow(t.Context(),
			"SELECT COALESCE(SUM(amount), 0)::bigint FROM entries WHERE account_id = $1", c.id).Scan(&sum)
		if err != nil {
			t.Fatalf("sum %s entries: %v", c.name, err)
		}
		if sum != acc.Balance {
			t.Errorf("%s: entries sum to %d, balance is %d", c.name, sum, acc.Balance)
		}
	}
}

// TestCreateTransfer_RollsBackWhenLastEntryFails forces the credit entry, the last write of
// a transfer, to fail. Both balance updates, the transfer row and the debit entry have run by
// then, and none of them may stick.
func TestCreateTransfer_RollsBackWhenLastEntryFails(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	resetDB(t)

	sender := createAccount(t, "Sender")
	receiver := createAccount(t, "Receiver")
	seed(t, sender.ID, 100)

	blockCredits(t)

	rec := postTransfer(t, srv, "Sender", sender.ID, receiver.ID, 30)

	// Any other status means the request never reached the writes.
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusInternalServerError, rec.Body.String())
	}

	for _, c := range []struct {
		name string
		id   int64
		want int64
	}{
		{"sender", sender.ID, 100},
		{"receiver", receiver.ID, 0},
	} {
		acc, err := srv.queries.GetAccountByID(t.Context(), c.id)
		if err != nil {
			t.Fatalf("read %s account: %v", c.name, err)
		}
		if acc.Balance != c.want {
			t.Errorf("%s balance = %d, want %d (unchanged)", c.name, acc.Balance, c.want)
		}
	}

	// Only the seed's rows may remain.
	for _, c := range []struct {
		table string
		want  int64
	}{
		{"transfers", 1},
		{"entries", 2},
	} {
		var n int64
		if err := testPool.QueryRow(t.Context(), "SELECT count(*) FROM "+c.table).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", c.table, err)
		}
		if n != c.want {
			t.Errorf("%s = %d, want %d (the seed only)", c.table, n, c.want)
		}
	}
}

// TestCreateTransfer_CommitFails lets every write succeed and then fails the COMMIT. The
// response must be a 500: a 201 would tell the merchant that money moved when none did.
func TestCreateTransfer_CommitFails(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 100)
	failCommits(t)

	rec := postTransfer(t, srv, "Alice", alice.ID, bob.ID, 30)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d (body: %s)", rec.Code, http.StatusInternalServerError, rec.Body.String())
	}
	checkBalances(t, map[int64]int64{fundingID: -100, alice.ID: 100, bob.ID: 0})
	checkLedgerClean(t)
}

// TestCreateTransfer_ConcurrentWithdrawals sends 50 simultaneous 10-cent transfers from an
// account holding 100, so exactly 10 can succeed and the other 40 must be refused with 409.
func TestCreateTransfer_ConcurrentWithdrawals(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	fundingID := resetDB(t)

	from := createAccount(t, "Sender")
	to := createAccount(t, "Receiver")

	seed(t, from.ID, 100)

	payload, err := json.Marshal(map[string]int64{
		"from_account_id": from.ID,
		"to_account_id":   to.ID,
		"amount":          10,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	codes := make([]int, 50)
	h := srv.routes()
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			// A reader is consumed once read, so each request needs its own.
			req := httptest.NewRequest(http.MethodPost, "/transfers", bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer Sender-key")
			req.Header.Set("Idempotency-Key", rand.Text())
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			// Each goroutine writes only its own slot, so no mutex is needed.
			// t.Fatal is not allowed here (it must run on the test's goroutine);
			// all checks happen after Wait.
			codes[i] = rec.Code
		})
	}
	wg.Wait()

	got := map[int]int{}
	for _, c := range codes {
		got[c]++
	}
	if got[http.StatusCreated] != 10 || got[http.StatusConflict] != 40 {
		t.Errorf("statuses = %v, want 10 x 201, 40 x 409", got)
	}

	for _, c := range []struct {
		name string
		id   int64
		want int64
	}{
		{"from", from.ID, 0},
		{"to", to.ID, 100},
	} {
		acc, err := srv.queries.GetAccountByID(t.Context(), c.id)
		if err != nil {
			t.Fatalf("read %s account: %v", c.name, err)
		}
		if acc.Balance != c.want {
			t.Errorf("%s balance = %d, want %d", c.name, acc.Balance, c.want)
		}
	}

	// Leaves out the seed deposit.
	var n int64
	err = testPool.QueryRow(t.Context(), "SELECT count(*) FROM transfers WHERE from_account_id <> $1", fundingID).Scan(&n)
	if err != nil {
		t.Fatalf("count transfers: %v", err)
	}
	if n != 10 {
		t.Errorf("transfers = %d, want 10", n)
	}
	checkLedgerClean(t)
}

// TestCreateTransfer_Crossfire sends 50 simultaneous 10-cent transfers between two accounts
// holding 1000 each, half A→B and half B→A. Neither balance can run short, so every transfer
// must succeed and both balances end where they started.
func TestCreateTransfer_Crossfire(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	fundingID := resetDB(t)

	account_A := createAccount(t, "Alice")
	account_B := createAccount(t, "Bob")

	seed(t, account_A.ID, 1000)
	seed(t, account_B.ID, 1000)

	// callers[i] owns the from account of bodies[i].
	callers := []string{"Alice", "Bob"}
	bodies := make([][]byte, 2)
	for i, dir := range []struct{ from, to int64 }{
		{account_A.ID, account_B.ID},
		{account_B.ID, account_A.ID},
	} {
		body, err := json.Marshal(map[string]int64{
			"from_account_id": dir.from,
			"to_account_id":   dir.to,
			"amount":          10,
		})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		bodies[i] = body
	}

	codes := make([]int, 50)
	h := srv.routes()
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			req := httptest.NewRequest(http.MethodPost, "/transfers", bytes.NewReader(bodies[i%2]))
			req.Header.Set("Authorization", "Bearer "+callers[i%2]+"-key")
			req.Header.Set("Idempotency-Key", rand.Text())
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			codes[i] = rec.Code
		})
	}
	wg.Wait()

	got := map[int]int{}
	for _, c := range codes {
		got[c]++
	}
	if got[http.StatusCreated] != 50 {
		t.Errorf("statuses = %v, want 50 x 201", got)
	}

	// Equal transfers each way, so both balances end where they started.
	for _, c := range []struct {
		name string
		id   int64
	}{
		{"A", account_A.ID},
		{"B", account_B.ID},
	} {
		acc, err := srv.queries.GetAccountByID(t.Context(), c.id)
		if err != nil {
			t.Fatalf("read account %s: %v", c.name, err)
		}
		if acc.Balance != 1000 {
			t.Errorf("account %s balance = %d, want 1000", c.name, acc.Balance)
		}
	}

	// Leaves out the seed deposits.
	var n int64
	err := testPool.QueryRow(t.Context(), "SELECT count(*) FROM transfers WHERE from_account_id <> $1", fundingID).Scan(&n)
	if err != nil {
		t.Fatalf("count transfers: %v", err)
	}
	if n != 50 {
		t.Errorf("transfers = %d, want 50", n)
	}
	checkLedgerClean(t)
}

// TestDatabaseFailure_Is500 breaks the query each endpoint depends on, after the API key check.
// The merchant did nothing wrong, so the answer must be a 500 and not a 4xx, and it must not
// show the database's error.
func TestDatabaseFailure_Is500(t *testing.T) {
	srv := &Server{queries: db.New(testPool), pool: testPool}
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 100)
	if rec := postTransferWithKey(t, srv, "Alice", "used-key", alice.ID, bob.ID, 10); rec.Code != http.StatusCreated {
		t.Fatalf("first payment: status = %d, want %d (body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}

	const (
		hideAccounts = "ALTER TABLE accounts RENAME TO accounts_hidden"
		showAccounts = "ALTER TABLE accounts_hidden RENAME TO accounts"
		hideResponse = "ALTER TABLE idempotency_keys RENAME COLUMN response_status TO status_hidden"
		showResponse = "ALTER TABLE idempotency_keys RENAME COLUMN status_hidden TO response_status"
	)
	transfer := fmt.Sprintf(`{"from_account_id": %d, "to_account_id": %d, "amount": 10}`, alice.ID, bob.ID)

	for _, tc := range []struct {
		name                string
		breakSQL, repairSQL string
		method, path        string
		body, key           string
	}{
		{"create account", hideAccounts, showAccounts, http.MethodPost, "/accounts", `{"name": "Savings"}`, ""},
		{"read account", hideAccounts, showAccounts, http.MethodGet, fmt.Sprintf("/accounts/%d", alice.ID), "", ""},
		{"lock accounts", hideAccounts, showAccounts, http.MethodPost, "/transfers", transfer, "new-key"},
		// Claiming the key still works; only reading the saved response fails.
		{"replay response", hideResponse, showResponse, http.MethodPost, "/transfers", transfer, "used-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			injectFault(t, tc.breakSQL, tc.repairSQL)

			req := httptest.NewRequest(tc.method, tc.path, bytes.NewReader([]byte(tc.body)))
			req.Header.Set("Authorization", "Bearer Alice-key")
			req.Header.Set("Idempotency-Key", tc.key)
			rec := httptest.NewRecorder()
			srv.routes().ServeHTTP(rec, req)

			if rec.Code != http.StatusInternalServerError {
				t.Errorf("status = %d, want %d (body: %s)", rec.Code, http.StatusInternalServerError, rec.Body.String())
			}
			// The exact body, because anything more could be the database's error.
			if got, want := strings.TrimSpace(rec.Body.String()), `{"error":"internal error"}`; got != want {
				t.Errorf("body = %s, want %s", got, want)
			}
		})
	}
}
