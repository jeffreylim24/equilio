package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jeffreylim24/equilio/backend/db"
)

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
			if tc.status == http.StatusBadRequest {
				if got, want := errorMessage(t, rec), "name must be at most 200 characters"; got != want {
					t.Errorf("error = %q, want %q", got, want)
				}
			}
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

// postAccount sends POST /accounts. caller is the merchant's name, as given to createAccount.
func postAccount(caller string) *httptest.ResponseRecorder {
	return send(request{method: http.MethodPost, path: "/accounts", apiKey: caller + "-key", body: `{"name": "Savings"}`})
}

// addAccounts gives a merchant n more accounts with SQL, to get close to the limit quickly.
func addAccounts(t *testing.T, merchantID int64, n int) {
	t.Helper()
	exec(t, "INSERT INTO accounts (name, merchant_id) SELECT 'Spare', $1 FROM generate_series(1, $2::int)", merchantID, n)
}

// accountsOf counts a merchant's accounts.
func accountsOf(t *testing.T, merchantID int64) int {
	t.Helper()
	return queryInt(t, fmt.Sprintf("SELECT count(*) FROM accounts WHERE merchant_id = %d", merchantID))
}

func TestListAccounts(t *testing.T) {
	resetDB(t)
	merchantID := createMerchant(t, "Alice", "Alice-key")
	// The higher ID is stored first, so the table holds Alice's accounts in the wrong order and
	// only sorting can put them right.
	const laterID = 1000
	exec(t, "INSERT INTO accounts (id, name, merchant_id) OVERRIDING SYSTEM VALUE VALUES ($1, 'Later', $2)", laterID, merchantID)
	addAccounts(t, merchantID, 1)
	createAccount(t, "Bob")
	spareID := int64(queryInt(t, fmt.Sprintf("SELECT min(id) FROM accounts WHERE merchant_id = %d", merchantID)))
	seed(t, spareID, 100)

	rec := send(request{method: http.MethodGet, path: "/accounts", apiKey: "Alice-key"})

	checkStatus(t, rec, http.StatusOK)
	want := fmt.Sprintf(`{"data":[`+
		`{"id":%d,"name":"Spare","balance":100,"is_funding":false,"merchant_id":%d},`+
		`{"id":%d,"name":"Later","balance":0,"is_funding":false,"merchant_id":%d}]}`,
		spareID, merchantID, laterID, merchantID)
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// TestListAccounts_Empty checks that a merchant with no accounts gets an empty array, not null.
func TestListAccounts_Empty(t *testing.T) {
	resetDB(t)
	createMerchant(t, "Alice", "Alice-key")

	rec := send(request{method: http.MethodGet, path: "/accounts", apiKey: "Alice-key"})

	checkStatus(t, rec, http.StatusOK)
	if got, want := strings.TrimSpace(rec.Body.String()), `{"data":[]}`; got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// TestListAccounts_NoAPIKey checks the route itself is behind the API key check.
func TestListAccounts_NoAPIKey(t *testing.T) {
	resetDB(t)

	rec := send(request{method: http.MethodGet, path: "/accounts"})

	checkStatus(t, rec, http.StatusUnauthorized)
}

// TestCreateAccount_LimitUnderConcurrency leaves room for one more account and asks for 50 at
// once, so counting and inserting must not interleave.
func TestCreateAccount_LimitUnderConcurrency(t *testing.T) {
	resetDB(t)
	aliceID := createMerchant(t, "Alice", "Alice-key")
	addAccounts(t, aliceID, 99)

	recs := sendAtOnce(50, func(int) *httptest.ResponseRecorder { return postAccount("Alice") })

	got := countStatuses(recs)
	if got[http.StatusCreated] != 1 || got[http.StatusConflict] != 49 {
		t.Errorf("statuses = %v, want 1 x 201, 49 x 409", got)
	}
	for _, rec := range recs {
		if rec.Code != http.StatusConflict {
			continue
		}
		if msg, want := errorMessage(t, rec), "a merchant can have at most 100 accounts"; msg != want {
			t.Errorf("error = %q, want %q", msg, want)
		}
		break
	}
	if n := accountsOf(t, aliceID); n != 100 {
		t.Errorf("accounts = %d, want 100", n)
	}
}

func TestCreateAccount_LimitIsPerMerchant(t *testing.T) {
	resetDB(t)
	aliceID := createMerchant(t, "Alice", "Alice-key")
	createMerchant(t, "Bob", "Bob-key")
	addAccounts(t, aliceID, 100)

	checkStatus(t, postAccount("Bob"), http.StatusCreated)
}

// TestCreateAccount_DoesNotBlockTransfers holds the lock that account creation takes and sends a
// transfer meanwhile. The transfer's foreign key checks lock the same merchant row, so a
// stronger lock would make every payment wait behind account creation.
func TestCreateAccount_DoesNotBlockTransfers(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 100)

	tx, err := testPool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	// Not t.Context(), which is canceled by the time cleanups run.
	t.Cleanup(func() { tx.Rollback(context.Background()) })
	if _, err := db.New(tx).LockMerchant(t.Context(), alice.MerchantID.Int64); err != nil {
		t.Fatalf("lock merchant: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req, err := newPostRequest(ctx, "/transfers", "Alice-key", rand.Text(), transferBody(alice.ID, bob.ID, 30))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	rec := httptest.NewRecorder()
	(&Server{queries: db.New(testPool), pool: testPool}).routes().ServeHTTP(rec, req)

	checkStatus(t, rec, http.StatusCreated)
}

// TestCreateAccount_CommitFails lets the insert succeed and then fails the COMMIT: a 201 would
// promise an account that doesn't exist.
func TestCreateAccount_CommitFails(t *testing.T) {
	fundingID := resetDB(t)
	aliceID := createMerchant(t, "Alice", "Alice-key")
	failCommits(t, "accounts")

	rec := postAccount("Alice")

	checkStatus(t, rec, http.StatusInternalServerError)
	if n := accountsOf(t, aliceID); n != 0 {
		t.Errorf("accounts = %d, want 0", n)
	}
	checkBalances(t, map[int64]int64{fundingID: 0})
	checkLedgerClean(t)
}

// historyEntry is one entry of GET /accounts/{id}/entries, with the keys written out by hand.
type historyEntry struct {
	ID             int64     `json:"id"`
	TransferID     int64     `json:"transfer_id"`
	Type           string    `json:"type"`
	Amount         int64     `json:"amount"`
	OtherAccountID int64     `json:"other_account_id"`
	CreatedAt      time.Time `json:"created_at"`
}

// history is one page of an account's history.
type history struct {
	Data    []historyEntry `json:"data"`
	HasMore bool           `json:"has_more"`
}

// getEntries sends GET /accounts/{id}/entries with query, such as "?limit=2". caller is the
// merchant's name, as given to createAccount.
func getEntries(caller string, accountID int64, query string) *httptest.ResponseRecorder {
	return send(request{
		method: http.MethodGet,
		path:   fmt.Sprintf("/accounts/%d/entries%s", accountID, query),
		apiKey: caller + "-key",
	})
}

// readHistory reads one page of an account's history, which must succeed.
func readHistory(t *testing.T, caller string, accountID int64, query string) history {
	t.Helper()
	rec := getEntries(caller, accountID, query)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	return decode[history](t, rec)
}

// checkEntries compares a page's entries with want. Creation times can't be written by hand, so
// they only have to be recent.
func checkEntries(t *testing.T, got history, want ...historyEntry) {
	t.Helper()
	for i := range got.Data {
		if age := time.Since(got.Data[i].CreatedAt); age < -time.Minute || age > time.Minute {
			t.Errorf("entry %d: created_at = %v, want about now", got.Data[i].ID, got.Data[i].CreatedAt)
		}
		got.Data[i].CreatedAt = time.Time{}
	}
	if !slices.Equal(got.Data, want) {
		t.Errorf("entries = %+v, want %+v", got.Data, want)
	}
}

// TestListEntries checks both sides of every kind of movement: the type, the sign and who was on
// the other side. Newest comes first.
func TestListEntries(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 500)
	checkStatus(t, postTransfer("Alice", alice.ID, bob.ID, 200), http.StatusCreated)
	checkStatus(t, postTest("Alice", "/test/withdrawals", "w", alice.ID, 100), http.StatusCreated)

	// Each movement wrote two entries, so one account's IDs have gaps.
	checkEntries(t, readHistory(t, "Alice", alice.ID, ""),
		historyEntry{ID: 5, TransferID: 3, Type: "withdrawal", Amount: -100, OtherAccountID: fundingID},
		historyEntry{ID: 3, TransferID: 2, Type: "transfer", Amount: -200, OtherAccountID: bob.ID},
		historyEntry{ID: 2, TransferID: 1, Type: "deposit", Amount: 500, OtherAccountID: fundingID},
	)
	checkEntries(t, readHistory(t, "Bob", bob.ID, ""),
		historyEntry{ID: 4, TransferID: 2, Type: "transfer", Amount: 200, OtherAccountID: alice.ID},
	)
}

// TestListEntries_Pages walks five deposits two at a time. A deposit made between two pages must
// not shift what the next ones hold.
func TestListEntries_Pages(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	for range 5 {
		seed(t, alice.ID, 10)
	}
	// The funding account's entries are the odd IDs.
	deposit := func(id, transferID int64) historyEntry {
		return historyEntry{ID: id, TransferID: transferID, Type: "deposit", Amount: 10, OtherAccountID: fundingID}
	}
	checkPage := func(query string, hasMore bool, want ...historyEntry) {
		t.Helper()
		got := readHistory(t, "Alice", alice.ID, query)
		if got.HasMore != hasMore {
			t.Errorf("%s: has_more = %t, want %t", query, got.HasMore, hasMore)
		}
		checkEntries(t, got, want...)
	}

	checkPage("?limit=2", true, deposit(10, 5), deposit(8, 4))
	seed(t, alice.ID, 10)
	checkPage("?limit=2&before=8", true, deposit(6, 3), deposit(4, 2))
	checkPage("?limit=2&before=4", false, deposit(2, 1))
	// A page that holds exactly what is left has nothing after it.
	checkPage("?limit=2&before=6", false, deposit(4, 2), deposit(2, 1))
}

// TestListEntries_DefaultLimit has one entry more than a page holds when no limit is given.
func TestListEntries_DefaultLimit(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")
	for range 51 {
		seed(t, alice.ID, 1)
	}

	got := readHistory(t, "Alice", alice.ID, "")

	if len(got.Data) != 50 || !got.HasMore {
		t.Errorf("got %d entries, has_more = %t, want 50 and true", len(got.Data), got.HasMore)
	}
}

// TestListEntries_Empty checks that no entries is an empty array, not null, with has_more sent.
func TestListEntries_Empty(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")

	rec := getEntries("Alice", alice.ID, "")

	checkStatus(t, rec, http.StatusOK)
	if got, want := strings.TrimSpace(rec.Body.String()), `{"data":[],"has_more":false}`; got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// TestListEntries_BadPage checks that the endpoint refuses a bad page rather than ignoring it.
func TestListEntries_BadPage(t *testing.T) {
	resetDB(t)
	alice := createAccount(t, "Alice")

	for query, want := range map[string]string{
		"?limit=101": "limit must be from 1 to 100",
		"?before=0":  "before must be a positive integer",
	} {
		rec := getEntries("Alice", alice.ID, query)

		checkStatus(t, rec, http.StatusBadRequest)
		if got := errorMessage(t, rec); got != want {
			t.Errorf("%s: error = %q, want %q", query, got, want)
		}
	}
}

// TestHistory_OnlyOwner checks that an account's history is shown to its owner and nobody else.
func TestHistory_OnlyOwner(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	createAccount(t, "Bob")
	seed(t, alice.ID, 100)

	for _, tc := range []struct {
		name, path, apiKey string
		wantStatus         int
		wantError          string
	}{
		{"another merchant", fmt.Sprintf("/accounts/%d/entries", alice.ID), "Bob-key",
			http.StatusForbidden, "account belongs to another merchant"},
		{"funding account", fmt.Sprintf("/accounts/%d/entries", fundingID), "Bob-key",
			http.StatusForbidden, "account belongs to another merchant"},
		{"unknown account", "/accounts/999/entries", "Bob-key", http.StatusNotFound, "account 999 not found"},
		{"bad ID", "/accounts/abc/entries", "Bob-key", http.StatusBadRequest, "invalid ID"},
		{"no key", fmt.Sprintf("/accounts/%d/entries", alice.ID), "",
			http.StatusUnauthorized, "missing or invalid API key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := send(request{method: http.MethodGet, path: tc.path, apiKey: tc.apiKey})

			checkStatus(t, rec, tc.wantStatus)
			if got := errorMessage(t, rec); got != tc.wantError {
				t.Errorf("error = %q, want %q", got, tc.wantError)
			}
		})
	}
}
