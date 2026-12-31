package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// signUp sends POST /merchants, which needs no API key.
func signUp(body string) *httptest.ResponseRecorder {
	return send(request{method: http.MethodPost, path: "/merchants", body: body})
}

// signUpName is signUp with a name, escaped as JSON.
func signUpName(t *testing.T, name string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return signUp(string(body))
}

// signUpResponse is the body of a successful sign-up, written out here so that a renamed or
// missing field fails the tests.
type signUpResponse struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	APIKey    string `json:"api_key"`
	CreatedAt string `json:"created_at"`
}

func TestCreateMerchant_KeyWorks(t *testing.T) {
	resetDB(t)

	rec := signUp(`{"name": "Kopi App"}`)

	checkStatus(t, rec, http.StatusCreated)
	got := decode[signUpResponse](t, rec)
	if got.ID <= 0 || got.Name != "Kopi App" || got.CreatedAt == "" {
		t.Errorf("merchant = %+v, want an ID, the name Kopi App and a creation time", got)
	}
	if !strings.HasPrefix(got.APIKey, "eq_test_") {
		t.Errorf("api_key = %q, want it to start with eq_test_", got.APIKey)
	}
	if strings.Contains(rec.Body.String(), "api_key_hash") {
		t.Errorf("body %s must not contain the hash", rec.Body.String())
	}

	account := send(request{method: http.MethodPost, path: "/accounts", apiKey: got.APIKey, body: `{"name": "Till"}`})
	checkStatus(t, account, http.StatusCreated)

	var hashed, plain int
	err := testPool.QueryRow(t.Context(), `SELECT
			count(*) FILTER (WHERE id = $2 AND api_key_hash = sha256($1)),
			count(*) FILTER (WHERE m::text LIKE '%' || $3 || '%'
				OR m::text LIKE '%' || encode($1, 'hex') || '%')
		FROM merchants m`, []byte(got.APIKey), got.ID, got.APIKey).Scan(&hashed, &plain)
	if err != nil {
		t.Fatalf("read merchants: %v", err)
	}
	if hashed != 1 {
		t.Errorf("merchants storing the key's hash = %d, want 1", hashed)
	}
	if plain != 0 {
		t.Errorf("merchants storing the key itself = %d, want 0", plain)
	}
}

func TestCreateMerchant_KeysDiffer(t *testing.T) {
	resetDB(t)

	first := signUp(`{"name": "Kopi App"}`)
	second := signUp(`{"name": "Kopi App"}`)

	checkStatus(t, first, http.StatusCreated)
	checkStatus(t, second, http.StatusCreated)
	a, b := decode[signUpResponse](t, first), decode[signUpResponse](t, second)
	if a.ID == b.ID {
		t.Errorf("both merchants have ID %d", a.ID)
	}
	if a.APIKey == b.APIKey {
		t.Error("both merchants got the same API key")
	}
}

func TestCreateMerchant_InvalidName(t *testing.T) {
	for _, tc := range []struct {
		desc, name string
	}{
		{"empty", ""},
		{"blank", "  "},
		{"null character", "a\x00b"},
		{"201 characters", strings.Repeat("é", 201)},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			resetDB(t)

			rec := signUpName(t, tc.name)

			checkStatus(t, rec, http.StatusBadRequest)
			errorMessage(t, rec)
			if n := queryInt(t, "SELECT count(*) FROM merchants"); n != 0 {
				t.Errorf("merchants = %d, want 0", n)
			}
		})
	}
}

// TestCreateMerchant_LongestName is 200 characters but 400 bytes: the limit counts characters.
func TestCreateMerchant_LongestName(t *testing.T) {
	resetDB(t)

	rec := signUpName(t, strings.Repeat("é", 200))

	checkStatus(t, rec, http.StatusCreated)
}

// TestCreateMerchant_MalformedJSON uses a body with a good name before the bad part, and checks
// the message, so that a sign-up which ignored the decoding error could not pass.
func TestCreateMerchant_MalformedJSON(t *testing.T) {
	resetDB(t)

	rec := signUp(`{"name": "Kopi App", "name": 5}`)

	checkStatus(t, rec, http.StatusBadRequest)
	if got, want := errorMessage(t, rec), "invalid JSON body"; got != want {
		t.Errorf("error = %q, want %q", got, want)
	}
}

// TestCreateMerchant_CommitFails checks that a key is only handed out once it is saved.
func TestCreateMerchant_CommitFails(t *testing.T) {
	resetDB(t)
	failCommits(t, "merchants")

	rec := signUp(`{"name": "Kopi App"}`)

	checkStatus(t, rec, http.StatusInternalServerError)
	// The exact body, so it can hold neither a key nor the database's error.
	if got, want := strings.TrimSpace(rec.Body.String()), `{"error":"internal error"}`; got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
	if n := queryInt(t, "SELECT count(*) FROM merchants"); n != 0 {
		t.Errorf("merchants = %d, want 0", n)
	}
	checkLedgerClean(t)
}
