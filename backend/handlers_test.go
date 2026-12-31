package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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
	for _, name := range []string{"", " ", "\t", "\n"} {
		t.Run(fmt.Sprintf("name=%q", name), func(t *testing.T) {
			resetDB(t)
			createMerchant(t, "Alice", "Alice-key")

			// json.Marshal escapes \t and \n; hand-built JSON would be invalid and
			// get a 400 for the wrong reason.
			body, err := json.Marshal(map[string]string{"name": name})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			rec := send(request{method: http.MethodPost, path: "/accounts", apiKey: "Alice-key", body: string(body)})

			checkStatus(t, rec, http.StatusBadRequest)
			errorMessage(t, rec)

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

// TestCreateAccount_NullCharacterInName sends the one character that is valid in JSON but that
// Postgres can't store in text. That is bad input, not a server failure.
func TestCreateAccount_NullCharacterInName(t *testing.T) {
	resetDB(t)
	createMerchant(t, "Alice", "Alice-key")

	rec := send(request{method: http.MethodPost, path: "/accounts", apiKey: "Alice-key", body: `{"name": "a\u0000b"}`})

	checkStatus(t, rec, http.StatusBadRequest)
	errorMessage(t, rec)
}

// TestCreateAccount_NameLength uses a two-byte character, because the limit counts characters.
func TestCreateAccount_NameLength(t *testing.T) {
	for _, tc := range []struct {
		characters, status, accounts int
	}{
		{200, http.StatusCreated, 1},
		{201, http.StatusBadRequest, 0},
	} {
		t.Run(fmt.Sprintf("characters=%d", tc.characters), func(t *testing.T) {
			resetDB(t)
			createMerchant(t, "Alice", "Alice-key")
			body := fmt.Sprintf(`{"name": "%s"}`, strings.Repeat("é", tc.characters))

			rec := send(request{method: http.MethodPost, path: "/accounts", apiKey: "Alice-key", body: body})

			checkStatus(t, rec, tc.status)
			if n := queryInt(t, "SELECT count(*) FROM accounts WHERE NOT is_funding"); n != tc.accounts {
				t.Errorf("merchant accounts = %d, want %d", n, tc.accounts)
			}
		})
	}
}

// TestCreateAccount_MalformedJSON checks the message too: without the JSON check the name
// would be empty, which is also a 400 but blames the wrong thing.
func TestCreateAccount_MalformedJSON(t *testing.T) {
	resetDB(t)
	createMerchant(t, "Alice", "Alice-key")

	rec := send(request{method: http.MethodPost, path: "/accounts", apiKey: "Alice-key", body: `{"name": `})

	checkStatus(t, rec, http.StatusBadRequest)
	if got, want := errorMessage(t, rec), "invalid JSON body"; got != want {
		t.Errorf("error = %q, want %q", got, want)
	}
}

func TestCreateAccount_StartsAtZero(t *testing.T) {
	resetDB(t)
	createMerchant(t, "Alice", "Alice-key")

	rec := send(request{method: http.MethodPost, path: "/accounts", apiKey: "Alice-key", body: `{"name": "Alice"}`})

	checkStatus(t, rec, http.StatusCreated)
	got := decode[db.Account](t, rec)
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
	stored, err := db.New(testPool).GetAccountByID(t.Context(), got.ID)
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
	resetDB(t)
	aliceID := createMerchant(t, "Alice", "Alice-key")
	bobID := createMerchant(t, "Bob", "Bob-key")

	rec := send(request{
		method: http.MethodPost,
		path:   "/accounts",
		apiKey: "Bob-key",
		body:   fmt.Sprintf(`{"name": "Savings", "merchant_id": %d}`, aliceID),
	})

	checkStatus(t, rec, http.StatusCreated)
	var owner int64
	err := testPool.QueryRow(t.Context(), "SELECT merchant_id FROM accounts WHERE NOT is_funding").Scan(&owner)
	if err != nil {
		t.Fatalf("read owner: %v", err)
	}
	if owner != bobID {
		t.Errorf("owner = %d, want %d (Bob)", owner, bobID)
	}
}

// TestCreateAccount_NoAPIKey checks the route itself is behind the API key check.
func TestCreateAccount_NoAPIKey(t *testing.T) {
	resetDB(t)

	rec := send(request{method: http.MethodPost, path: "/accounts", body: `{"name": "Alice"}`})

	checkStatus(t, rec, http.StatusUnauthorized)
}

// TestGetAccountByID_InvalidID sends IDs that no account can have. They must get a 400, not the
// 404 of a valid ID that isn't in use.
func TestGetAccountByID_InvalidID(t *testing.T) {
	resetDB(t)
	createMerchant(t, "Alice", "Alice-key")

	// The last one is too big for int64.
	for _, id := range []string{"abc", "0", "-5", "99999999999999999999"} {
		t.Run(id, func(t *testing.T) {
			rec := send(request{method: http.MethodGet, path: "/accounts/" + id, apiKey: "Alice-key"})
			checkStatus(t, rec, http.StatusBadRequest)
		})
	}
}

// TestGetAccountByID_NotFound creates a decoy account so that a handler ignoring the
// ID would return 200 instead of 404.
func TestGetAccountByID_NotFound(t *testing.T) {
	resetDB(t)
	existing := createAccount(t, "Decoy")
	missing := existing.ID + 1

	rec := send(request{method: http.MethodGet, path: fmt.Sprintf("/accounts/%d", missing), apiKey: "Decoy-key"})

	checkStatus(t, rec, http.StatusNotFound)
	if got, want := errorMessage(t, rec), fmt.Sprintf("account %d not found", missing); got != want {
		t.Errorf("error = %q, want %q", got, want)
	}
}

// TestGetAccountByID_OnlyOwner checks that a balance is shown to the account's owner and
// nobody else.
func TestGetAccountByID_OnlyOwner(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	createAccount(t, "Mallory")

	for _, tc := range []struct {
		name       string
		apiKey     string // "" means the header is not sent
		accountID  int64
		wantStatus int
	}{
		{"owner", "Alice-key", alice.ID, http.StatusOK},
		{"another merchant", "Mallory-key", alice.ID, http.StatusForbidden},
		{"funding account", "Mallory-key", fundingID, http.StatusForbidden},
		{"no key", "", alice.ID, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := send(request{method: http.MethodGet, path: fmt.Sprintf("/accounts/%d", tc.accountID), apiKey: tc.apiKey})
			checkStatus(t, rec, tc.wantStatus)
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
		body := transferBody(want.FromAccountID, want.ToAccountID, want.Amount)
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
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 100)

	for _, tc := range []struct {
		name      string
		body      string
		wantError string // set only where another check would also answer 400
	}{
		// Undecoded fields are 0, so without the JSON check this would be "invalid ID".
		{"malformed JSON", `{"from_account_id": `, "invalid JSON body"},
		{"from ID zero", transferBody(0, bob.ID, 10), ""},
		{"from ID negative", transferBody(-1, bob.ID, 10), ""},
		{"to ID zero", transferBody(alice.ID, 0, 10), ""},
		{"to ID negative", transferBody(alice.ID, -1, 10), ""},
		{"same account", transferBody(alice.ID, alice.ID, 10), ""},
		{"amount zero", transferBody(alice.ID, bob.ID, 0), ""},
		{"amount negative", transferBody(alice.ID, bob.ID, -10), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := send(request{
				method:         http.MethodPost,
				path:           "/transfers",
				apiKey:         "Alice-key",
				idempotencyKey: rand.Text(),
				body:           tc.body,
			})

			checkStatus(t, rec, http.StatusBadRequest)
			if got := errorMessage(t, rec); tc.wantError != "" && got != tc.wantError {
				t.Errorf("error = %q, want %q", got, tc.wantError)
			}
			checkBalances(t, map[int64]int64{fundingID: -100, alice.ID: 100, bob.ID: 0})
		})
	}
}

// TestCreateTransfer_AccountNotFound sends transfers where either side is missing, with the
// missing ID both below and above the existing one. Locks are taken lowest ID first, so the
// cases cover both lock orders, and each 404 must name the missing side and ID.
func TestCreateTransfer_AccountNotFound(t *testing.T) {
	resetDB(t)

	gone := createAccount(t, "Gone")
	existing := createAccount(t, "Existing")
	// Deleted so there is a missing ID below the existing one; IDs are never reused.
	exec(t, "DELETE FROM accounts WHERE id = $1", gone.ID)
	missingLow, missingHigh := gone.ID, existing.ID+1

	for _, tc := range []struct {
		name     string
		from, to int64
		want     string
	}{
		{"from missing, lower ID", missingLow, existing.ID, fmt.Sprintf("from account %d not found", missingLow)},
		{"from missing, higher ID", missingHigh, existing.ID, fmt.Sprintf("from account %d not found", missingHigh)},
		{"to missing, lower ID", existing.ID, missingLow, fmt.Sprintf("to account %d not found", missingLow)},
		{"to missing, higher ID", existing.ID, missingHigh, fmt.Sprintf("to account %d not found", missingHigh)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := postTransfer("Existing", tc.from, tc.to, 10)

			checkStatus(t, rec, http.StatusNotFound)
			if got := errorMessage(t, rec); got != tc.want {
				t.Errorf("error = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCreateTransfer_NotOwner has Mallory send to their own account from accounts they don't
// own. Each must be refused with 403 and move nothing.
func TestCreateTransfer_NotOwner(t *testing.T) {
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
			rec := postTransfer("Mallory", from, mallory.ID, 300)

			checkStatus(t, rec, http.StatusForbidden)
			checkBalances(t, map[int64]int64{fundingID: -500, alice.ID: 500, mallory.ID: 0})
		})
	}
}

// TestCreateTransfer_ToFundingAccount has Alice send money they own and can afford, so only the
// receiving account can be the reason it is refused.
func TestCreateTransfer_ToFundingAccount(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	seed(t, alice.ID, 100)

	rec := postTransfer("Alice", alice.ID, fundingID, 30)

	checkStatus(t, rec, http.StatusForbidden)
	errorMessage(t, rec)
	checkBalances(t, map[int64]int64{fundingID: -100, alice.ID: 100})
	checkTransfersFrom(t, alice.ID, 0)
}

// TestCreateTransfer_InsufficientBalance sends more than a normal account holds. It must be
// refused with 409 and leave both balances and the transfers table unchanged.
func TestCreateTransfer_InsufficientBalance(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 100)

	rec := postTransfer("Alice", alice.ID, bob.ID, 500)

	checkStatus(t, rec, http.StatusConflict)
	errorMessage(t, rec)
	checkBalances(t, map[int64]int64{alice.ID: 100, bob.ID: 0})
	checkTransfersFrom(t, alice.ID, 0)
}

// TestCreateTransfer_WritesBalancedEntries seeds an account from the funding account, then
// transfers between two merchants. Every transfer must leave two entries, and the entries must
// add up to each account's balance.
func TestCreateTransfer_WritesBalancedEntries(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 1000)

	checkStatus(t, postTransfer("Alice", alice.ID, bob.ID, 300), http.StatusCreated)

	var transfers, entries int64
	err := testPool.QueryRow(t.Context(),
		"SELECT (SELECT count(*) FROM transfers), (SELECT count(*) FROM entries)").Scan(&transfers, &entries)
	if err != nil {
		t.Fatalf("count transfers and entries: %v", err)
	}
	if transfers != 2 || entries != 4 {
		t.Errorf("got %d transfers and %d entries, want 2 and 4 (the seed and Alice's payment)", transfers, entries)
	}
	checkBalances(t, map[int64]int64{fundingID: -1000, alice.ID: 700, bob.ID: 300})
	checkLedgerClean(t)
}

// TestCreateTransfer_RollsBackWhenLastEntryFails forces the credit entry, the last ledger write of
// a transfer, to fail. Both balance updates, the transfer row and the debit entry have run by
// then, and none of them may stick.
func TestCreateTransfer_RollsBackWhenLastEntryFails(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 100)
	blockCredits(t)

	rec := postTransfer("Alice", alice.ID, bob.ID, 30)

	// Any other status means the request never reached the writes.
	checkStatus(t, rec, http.StatusInternalServerError)
	checkBalances(t, map[int64]int64{alice.ID: 100, bob.ID: 0})
	// No transfer row also means no debit entry: an entry can't exist without its transfer.
	checkTransfersFrom(t, alice.ID, 0)
}

// TestCreateTransfer_CommitFails lets every write succeed and then fails the COMMIT. The
// response must be a 500: a 201 would tell the merchant that money moved when none did.
func TestCreateTransfer_CommitFails(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 100)
	failCommits(t, "entries")

	rec := postTransfer("Alice", alice.ID, bob.ID, 30)

	checkStatus(t, rec, http.StatusInternalServerError)
	checkBalances(t, map[int64]int64{fundingID: -100, alice.ID: 100, bob.ID: 0})
	checkLedgerClean(t)
}

// TestCreateTransfer_ConcurrentWithdrawals sends 50 simultaneous 10-cent transfers from an
// account holding 100, so exactly 10 can succeed and the other 40 must be refused with 409.
func TestCreateTransfer_ConcurrentWithdrawals(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 100)

	recs := sendAtOnce(50, func(int) *httptest.ResponseRecorder {
		return postTransfer("Alice", alice.ID, bob.ID, 10)
	})

	got := countStatuses(recs)
	if got[http.StatusCreated] != 10 || got[http.StatusConflict] != 40 {
		t.Errorf("statuses = %v, want 10 x 201, 40 x 409", got)
	}
	checkBalances(t, map[int64]int64{alice.ID: 0, bob.ID: 100})
	checkTransfersFrom(t, alice.ID, 10)
	checkLedgerClean(t)
}

// TestCreateTransfer_Crossfire sends 50 simultaneous 10-cent transfers between two accounts
// holding 1000 each, half Alice→Bob and half Bob→Alice. Neither balance can run short, so every transfer
// must succeed and both balances end where they started.
func TestCreateTransfer_Crossfire(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 1000)
	seed(t, bob.ID, 1000)

	recs := sendAtOnce(50, func(i int) *httptest.ResponseRecorder {
		if i%2 == 0 {
			return postTransfer("Alice", alice.ID, bob.ID, 10)
		}
		return postTransfer("Bob", bob.ID, alice.ID, 10)
	})

	if got := countStatuses(recs); got[http.StatusCreated] != 50 {
		t.Errorf("statuses = %v, want 50 x 201", got)
	}
	checkBalances(t, map[int64]int64{alice.ID: 1000, bob.ID: 1000})
	checkTransfersFrom(t, alice.ID, 25)
	checkTransfersFrom(t, bob.ID, 25)
	checkLedgerClean(t)
}

// TestDatabaseFailure_Is500 breaks the query each endpoint depends on, after the API key check.
// The merchant did nothing wrong, so the answer must be a 500 and not a 4xx, and it must not
// show the database's error.
func TestDatabaseFailure_Is500(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 100)
	checkStatus(t, postTransferWithKey("Alice", "used-key", alice.ID, bob.ID, 10), http.StatusCreated)

	const (
		hideAccounts = "ALTER TABLE accounts RENAME TO accounts_hidden"
		showAccounts = "ALTER TABLE accounts_hidden RENAME TO accounts"
		hideResponse = "ALTER TABLE idempotency_keys RENAME COLUMN response_status TO status_hidden"
		showResponse = "ALTER TABLE idempotency_keys RENAME COLUMN status_hidden TO response_status"
	)

	for _, tc := range []struct {
		name                string
		breakSQL, repairSQL string
		send                func() *httptest.ResponseRecorder
	}{
		{"create account", hideAccounts, showAccounts, func() *httptest.ResponseRecorder {
			return send(request{method: http.MethodPost, path: "/accounts", apiKey: "Alice-key", body: `{"name": "Savings"}`})
		}},
		{"read account", hideAccounts, showAccounts, func() *httptest.ResponseRecorder {
			return send(request{method: http.MethodGet, path: fmt.Sprintf("/accounts/%d", alice.ID), apiKey: "Alice-key"})
		}},
		{"lock accounts", hideAccounts, showAccounts, func() *httptest.ResponseRecorder {
			return postTransfer("Alice", alice.ID, bob.ID, 10)
		}},
		// Claiming the key still works; only reading the saved response fails.
		{"replay response", hideResponse, showResponse, func() *httptest.ResponseRecorder {
			return postTransferWithKey("Alice", "used-key", alice.ID, bob.ID, 10)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			injectFault(t, tc.breakSQL, tc.repairSQL)

			rec := tc.send()

			checkStatus(t, rec, http.StatusInternalServerError)
			// The exact body, because anything more could be the database's error.
			if got, want := strings.TrimSpace(rec.Body.String()), `{"error":"internal error"}`; got != want {
				t.Errorf("body = %s, want %s", got, want)
			}
		})
	}
}
