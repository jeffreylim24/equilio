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

// testMoneyPaths are the two endpoints that simulate money entering and leaving.
var testMoneyPaths = []string{"/test/deposits", "/test/withdrawals"}

// checkKeyOperation checks which kind of movement an idempotency key was saved for.
func checkKeyOperation(t *testing.T, key, want string) {
	t.Helper()
	var got string
	err := testPool.QueryRow(t.Context(),
		"SELECT operation FROM idempotency_keys WHERE idempotency_key = $1", key).Scan(&got)
	if err != nil {
		t.Fatalf("read operation of key %q: %v", key, err)
	}
	if got != want {
		t.Errorf("key %q saved for operation %q, want %q", key, got, want)
	}
}

func TestTestDeposit(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")

	rec := postTest("Alice", "/test/deposits", "k", alice.ID, 500)

	checkStatus(t, rec, http.StatusCreated)
	got := decode[db.Transfer](t, rec)
	if got.Type != "deposit" || got.FromAccountID != fundingID || got.ToAccountID != alice.ID || got.Amount != 500 {
		t.Errorf("transfer = %+v, want a deposit of 500 from %d to %d", got, fundingID, alice.ID)
	}
	checkKeyOperation(t, "k", "deposit")
	checkBalances(t, map[int64]int64{fundingID: -500, alice.ID: 500})
	checkLedgerClean(t)
}

func TestTestWithdrawal(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	seed(t, alice.ID, 500)

	rec := postTest("Alice", "/test/withdrawals", "k", alice.ID, 200)

	checkStatus(t, rec, http.StatusCreated)
	got := decode[db.Transfer](t, rec)
	if got.Type != "withdrawal" || got.FromAccountID != alice.ID || got.ToAccountID != fundingID || got.Amount != 200 {
		t.Errorf("transfer = %+v, want a withdrawal of 200 from %d to %d", got, alice.ID, fundingID)
	}
	checkKeyOperation(t, "k", "withdrawal")
	checkBalances(t, map[int64]int64{fundingID: -300, alice.ID: 300})
	checkLedgerClean(t)
}

// TestTestMoney_Refused sends both endpoints requests that each break one rule. Nothing may move.
func TestTestMoney_Refused(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 500)
	seed(t, bob.ID, 500)

	const badAmount = "amount must be from 1 to 1000000 cents"
	for _, path := range testMoneyPaths {
		for _, tc := range []struct {
			name              string
			caller, key       string
			accountID, amount int64
			wantStatus        int
			wantError         string
		}{
			{"amount zero", "Alice", "k", alice.ID, 0, http.StatusBadRequest, badAmount},
			{"amount negative", "Alice", "k", alice.ID, -1, http.StatusBadRequest, badAmount},
			{"amount over the maximum", "Alice", "k", alice.ID, 1_000_001, http.StatusBadRequest, badAmount},
			{"account ID zero", "Alice", "k", 0, 10, http.StatusBadRequest, "invalid ID"},
			{"account ID negative", "Alice", "k", -1, 10, http.StatusBadRequest, "invalid ID"},
			{"no key", "Alice", "", alice.ID, 10, http.StatusBadRequest, "missing Idempotency-Key header"},
			{"unknown API key", "Mallory", "k", alice.ID, 10, http.StatusUnauthorized, "missing or invalid API key"},
			{"another merchant's account", "Alice", "k", bob.ID, 10, http.StatusForbidden, "account belongs to another merchant"},
			// A 409 here would tell Alice that Bob holds less than this.
			{"more than another merchant holds", "Alice", "k", bob.ID, 501, http.StatusForbidden, "account belongs to another merchant"},
			{"funding account", "Alice", "k", fundingID, 10, http.StatusForbidden, "account belongs to another merchant"},
		} {
			t.Run(path+" "+tc.name, func(t *testing.T) {
				rec := postTest(tc.caller, path, tc.key, tc.accountID, tc.amount)

				checkStatus(t, rec, tc.wantStatus)
				if got := errorMessage(t, rec); got != tc.wantError {
					t.Errorf("error = %q, want %q", got, tc.wantError)
				}
				checkBalances(t, map[int64]int64{fundingID: -1000, alice.ID: 500, bob.ID: 500})
				checkLedgerClean(t)
			})
		}

		t.Run(path+" unknown account", func(t *testing.T) {
			rec := postTest("Alice", path, "k", 999, 10)

			checkStatus(t, rec, http.StatusNotFound)
			if got := errorMessage(t, rec); !strings.HasSuffix(got, "account 999 not found") {
				t.Errorf("error = %q, want it to say account 999 was not found", got)
			}
			checkBalances(t, map[int64]int64{fundingID: -1000, alice.ID: 500, bob.ID: 500})
			checkLedgerClean(t)
		})

		t.Run(path+" malformed JSON", func(t *testing.T) {
			rec := send(request{method: http.MethodPost, path: path, apiKey: "Alice-key", idempotencyKey: "k", body: `{"account_id": `})

			checkStatus(t, rec, http.StatusBadRequest)
			if got := errorMessage(t, rec); got != "invalid JSON body" {
				t.Errorf("error = %q, want %q", got, "invalid JSON body")
			}
			checkBalances(t, map[int64]int64{fundingID: -1000, alice.ID: 500, bob.ID: 500})
			checkLedgerClean(t)
		})
	}

	t.Run("withdrawal of more than the balance", func(t *testing.T) {
		rec := postTest("Alice", "/test/withdrawals", "k", alice.ID, 501)

		checkStatus(t, rec, http.StatusConflict)
		if got := errorMessage(t, rec); got != "insufficient balance" {
			t.Errorf("error = %q, want %q", got, "insufficient balance")
		}
		checkBalances(t, map[int64]int64{fundingID: -1000, alice.ID: 500, bob.ID: 500})
		checkLedgerClean(t)
	})

	t.Run("exactly the minimum", func(t *testing.T) {
		checkStatus(t, postTest("Alice", "/test/deposits", "min-in", alice.ID, 1), http.StatusCreated)
		checkStatus(t, postTest("Alice", "/test/withdrawals", "min-out", alice.ID, 1), http.StatusCreated)
		checkBalances(t, map[int64]int64{fundingID: -1000, alice.ID: 500})
		checkLedgerClean(t)
	})

	t.Run("exactly the maximum", func(t *testing.T) {
		checkStatus(t, postTest("Alice", "/test/deposits", "max-in", alice.ID, 1_000_000), http.StatusCreated)
		checkStatus(t, postTest("Alice", "/test/withdrawals", "max-out", alice.ID, 1_000_000), http.StatusCreated)
		checkBalances(t, map[int64]int64{fundingID: -1000, alice.ID: 500})
		checkLedgerClean(t)
	})
}

// TestTestWithdrawal_Concurrent sends 50 simultaneous 10-cent withdrawals from an account holding
// 100, so exactly 10 can succeed.
func TestTestWithdrawal_Concurrent(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	seed(t, alice.ID, 100)

	recs := sendAtOnce(50, func(int) *httptest.ResponseRecorder {
		return postTest("Alice", "/test/withdrawals", rand.Text(), alice.ID, 10)
	})

	got := countStatuses(recs)
	if got[http.StatusCreated] != 10 || got[http.StatusConflict] != 40 {
		t.Errorf("statuses = %v, want 10 x 201, 40 x 409", got)
	}
	checkBalances(t, map[int64]int64{fundingID: 0, alice.ID: 0})
	checkTransfersFrom(t, alice.ID, 10)
	checkLedgerClean(t)
}

// TestTestDeposit_SameKeyConcurrent sends one deposit 50 times at once. Only one may happen.
func TestTestDeposit_SameKeyConcurrent(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")

	recs := sendAtOnce(50, func(int) *httptest.ResponseRecorder {
		return postTest("Alice", "/test/deposits", "k", alice.ID, 500)
	})

	if got := countStatuses(recs); got[http.StatusCreated] != 50 {
		t.Fatalf("statuses = %v, want 50 x 201", got)
	}
	ids := map[int64]bool{}
	for _, rec := range recs {
		ids[decode[db.Transfer](t, rec).ID] = true
	}
	if len(ids) != 1 {
		t.Errorf("transfer IDs = %v, want one", ids)
	}
	checkBalances(t, map[int64]int64{fundingID: -500, alice.ID: 500})
	checkLedgerClean(t)
}

// TestTestMoney_KeyReusedAcrossOperations reuses a key with the same body on the other endpoint,
// in both orders. Replaying the first answer would claim that the second movement happened.
func TestTestMoney_KeyReusedAcrossOperations(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second string
		wantBalance   int64
	}{
		{"deposit then withdrawal", "/test/deposits", "/test/withdrawals", 1500},
		{"withdrawal then deposit", "/test/withdrawals", "/test/deposits", 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fundingID := resetDB(t)
			alice := createAccount(t, "Alice")
			seed(t, alice.ID, 1000)
			checkStatus(t, postTest("Alice", tc.first, "k", alice.ID, 500), http.StatusCreated)

			rec := postTest("Alice", tc.second, "k", alice.ID, 500)

			checkStatus(t, rec, http.StatusUnprocessableEntity)
			if got := errorMessage(t, rec); got != "idempotency key already used for a different request" {
				t.Errorf("error = %q, want the reused key", got)
			}
			checkBalances(t, map[int64]int64{fundingID: -tc.wantBalance, alice.ID: tc.wantBalance})
			checkLedgerClean(t)
		})
	}
}

// TestTestWithdrawal_RefusalFreesKey checks that a refused withdrawal can be retried with the
// same key once there is money.
func TestTestWithdrawal_RefusalFreesKey(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	checkStatus(t, postTest("Alice", "/test/withdrawals", "k", alice.ID, 100), http.StatusConflict)

	seed(t, alice.ID, 100)

	checkStatus(t, postTest("Alice", "/test/withdrawals", "k", alice.ID, 100), http.StatusCreated)
	checkBalances(t, map[int64]int64{fundingID: 0, alice.ID: 0})
	checkLedgerClean(t)
}

// TestTestMoney_NoDeadlock runs deposits, withdrawals and transfers in both directions at once.
// They share accounts, including the funding account, so locks taken in different orders would
// deadlock.
func TestTestMoney_NoDeadlock(t *testing.T) {
	fundingID := resetDB(t)
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	seed(t, alice.ID, 1000)
	seed(t, bob.ID, 1000)

	recs := sendAtOnce(80, func(i int) *httptest.ResponseRecorder {
		switch i % 4 {
		case 0:
			return postTest("Alice", "/test/deposits", rand.Text(), alice.ID, 10)
		case 1:
			return postTest("Bob", "/test/withdrawals", rand.Text(), bob.ID, 10)
		case 2:
			return postTransfer("Alice", alice.ID, bob.ID, 10)
		default:
			return postTransfer("Bob", bob.ID, alice.ID, 10)
		}
	})

	if got := countStatuses(recs); got[http.StatusCreated] != 80 {
		t.Errorf("statuses = %v, want 80 x 201", got)
	}
	checkBalances(t, map[int64]int64{fundingID: -2000, alice.ID: 1200, bob.ID: 800})
	checkLedgerClean(t)
}

// TestTestMoney_RollsBack fails each endpoint at its last ledger write, and again at COMMIT.
// Neither may move money or answer 201.
func TestTestMoney_RollsBack(t *testing.T) {
	for _, path := range testMoneyPaths {
		for _, fault := range []struct {
			name   string
			inject func(t *testing.T)
		}{
			{"last entry fails", blockCredits},
			{"commit fails", func(t *testing.T) { failCommits(t, "entries") }},
		} {
			t.Run(path+" "+fault.name, func(t *testing.T) {
				fundingID := resetDB(t)
				alice := createAccount(t, "Alice")
				seed(t, alice.ID, 100)
				fault.inject(t)

				rec := postTest("Alice", path, "k", alice.ID, 30)

				checkStatus(t, rec, http.StatusInternalServerError)
				checkBalances(t, map[int64]int64{fundingID: -100, alice.ID: 100})
				checkLedgerClean(t)
			})
		}
	}
}

// getTransfer sends GET /transfers/{id}. caller is the merchant's name, as given to
// createAccount, and "" sends no key.
func getTransfer(caller, id string) *httptest.ResponseRecorder {
	r := request{method: http.MethodGet, path: "/transfers/" + id}
	if caller != "" {
		r.apiKey = caller + "-key"
	}
	return send(r)
}

// checkTransfer reads a transfer, which must succeed, and compares it with want: the whole body
// but created_at, which can't be written by hand.
func checkTransfer(t *testing.T, caller, id, want string) {
	t.Helper()
	rec := getTransfer(caller, id)
	checkStatus(t, rec, http.StatusOK)
	got := decode[map[string]any](t, rec)
	if created, _ := got["created_at"].(string); created == "" {
		t.Errorf("no created_at in %s", rec.Body.String())
	}
	delete(got, "created_at")
	// Marshalling sorts the keys, so want lists them in that order.
	body, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(body) != want {
		t.Errorf("%s reads transfer %s = %s, want %s", caller, id, body, want)
	}
}

// TestGetTransfer checks that the merchant on either side of a transfer can read it, with both
// ledger entries, and that nobody else can.
func TestGetTransfer(t *testing.T) {
	resetDB(t) // the funding account is 1, Alice's 2 and Bob's 3
	alice := createAccount(t, "Alice")
	bob := createAccount(t, "Bob")
	createAccount(t, "Carol")
	seed(t, alice.ID, 500)
	checkStatus(t, postTransfer("Alice", alice.ID, bob.ID, 200), http.StatusCreated)

	const payment = `{"amount":200,"entries":[{"account_id":2,"amount":-200},{"account_id":3,"amount":200}],` +
		`"from_account_id":2,"id":2,"to_account_id":3,"type":"transfer"}`
	checkTransfer(t, "Alice", "2", payment)
	checkTransfer(t, "Bob", "2", payment)
	// The funding account has no owner, so a deposit is read by the side that received it.
	checkTransfer(t, "Alice", "1", `{"amount":500,"entries":[{"account_id":1,"amount":-500},{"account_id":2,"amount":500}],`+
		`"from_account_id":1,"id":1,"to_account_id":2,"type":"deposit"}`)

	for _, tc := range []struct {
		name, caller, id string
		wantStatus       int
		wantError        string
	}{
		{"neither side", "Carol", "2", http.StatusForbidden, "transfer belongs to another merchant"},
		{"neither side of a deposit", "Bob", "1", http.StatusForbidden, "transfer belongs to another merchant"},
		{"unknown transfer", "Alice", "999", http.StatusNotFound, "transfer 999 not found"},
		{"not a number", "Alice", "abc", http.StatusBadRequest, "invalid ID"},
		{"zero", "Alice", "0", http.StatusBadRequest, "invalid ID"},
		{"no key", "", "2", http.StatusUnauthorized, "missing or invalid API key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := getTransfer(tc.caller, tc.id)

			checkStatus(t, rec, tc.wantStatus)
			if got := errorMessage(t, rec); got != tc.wantError {
				t.Errorf("error = %q, want %q", got, tc.wantError)
			}
		})
	}
}

// TestGetTransfer_FromSideFirst stores the receiving entry first, for the account with the lower
// ID, so neither the table's order nor an index's puts the sending side first.
func TestGetTransfer_FromSideFirst(t *testing.T) {
	resetDB(t) // the funding account is 1, Alice's 2 and Bob's 3
	createAccount(t, "Alice")
	createAccount(t, "Bob")
	exec(t, "INSERT INTO transfers (from_account_id, to_account_id, amount, type) VALUES (3, 2, 50, 'transfer')")
	exec(t, "INSERT INTO entries (transfer_id, account_id, amount) VALUES (1, 2, 50)")
	exec(t, "INSERT INTO entries (transfer_id, account_id, amount) VALUES (1, 3, -50)")

	checkTransfer(t, "Alice", "1", `{"amount":50,"entries":[{"account_id":3,"amount":-50},{"account_id":2,"amount":50}],`+
		`"from_account_id":3,"id":1,"to_account_id":2,"type":"transfer"}`)
}
