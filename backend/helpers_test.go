package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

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
	if _, err := deposit(t.Context(), testPool, accountID, amount); err != nil {
		t.Fatalf("seed account %d: %v", accountID, err)
	}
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

// blockCredits makes the credit entry, the last write of a transfer or deposit, fail. Everything
// before it, including the debit entry, still succeeds. Call it after seeding, because a deposit
// writes a credit too.
func blockCredits(t *testing.T) {
	t.Helper()
	// NOT VALID skips the entries that already exist.
	injectFault(t,
		"ALTER TABLE entries ADD CONSTRAINT test_block_credits CHECK (amount < 0) NOT VALID",
		"ALTER TABLE entries DROP CONSTRAINT test_block_credits")
}

// failCommits makes every transaction that writes a ledger entry fail at COMMIT, after all its
// statements have succeeded. Call it after seeding, because a deposit writes entries too.
func failCommits(t *testing.T) {
	t.Helper()
	injectFault(t,
		`CREATE FUNCTION test_fail_commit() RETURNS trigger LANGUAGE plpgsql
		AS $$ BEGIN RAISE EXCEPTION 'commit blocked by test'; END $$`,
		"DROP FUNCTION test_fail_commit CASCADE") // CASCADE drops the trigger below too
	// INITIALLY DEFERRED moves the check from the INSERT to the COMMIT.
	exec(t, `CREATE CONSTRAINT TRIGGER test_fail_commit AFTER INSERT ON entries
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION test_fail_commit()`)
}

// postTransfer sends POST /transfers with a fresh idempotency key, so every call is a new payment.
// caller is the merchant's name, as given to createAccount.
func postTransfer(t *testing.T, srv *Server, caller string, from, to, amount int64) *httptest.ResponseRecorder {
	t.Helper()
	return postTransferWithKey(t, srv, caller, rand.Text(), from, to, amount)
}

// postTransferWithKey sends POST /transfers through the real routes and returns the recorded response.
func postTransferWithKey(t *testing.T, srv *Server, caller, key string, from, to, amount int64) *httptest.ResponseRecorder {
	t.Helper()
	payload, err := json.Marshal(map[string]int64{
		"from_account_id": from,
		"to_account_id":   to,
		"amount":          amount,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/transfers", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+caller+"-key")
	req.Header.Set("Idempotency-Key", key)
	rec := httptest.NewRecorder()
	srv.routes().ServeHTTP(rec, req)
	return rec
}
