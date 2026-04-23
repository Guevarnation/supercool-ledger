package http_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	gohttp "net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	httppkg "github.com/guevarnation/supercool-ledger/internal/http"
	"github.com/guevarnation/supercool-ledger/internal/ledger"
	"github.com/guevarnation/supercool-ledger/internal/metrics"
	"github.com/guevarnation/supercool-ledger/internal/money"
	"github.com/guevarnation/supercool-ledger/internal/storage/memory"
)

// -----------------------------------------------------------------------------
// Test harness
// -----------------------------------------------------------------------------

// testEnv bundles the Server with a handle to the shared accounts/tokens
// that tests reference. Three tokens are registered:
//
//   - "alice-token"  — regular user.
//   - "bob-token"    — a second regular user (to test cross-tenant forbidden).
//   - "admin-token"  — role=admin.
type testEnv struct {
	server     *httppkg.Server
	store      *memory.Store
	svc        *ledger.Service
	logger     *slog.Logger
	logBuf     *bytes.Buffer
	alice      ledger.CallerContext
	bob        ledger.CallerContext
	admin      ledger.CallerContext
	aliceAcct  ledger.Account
	bobAcct    ledger.Account
	adminAcct  ledger.Account
	aliceEURID string
}

// newTestServer builds a fresh environment. The memory store seeds
// cash_in_USD / cash_out_USD at the committed IDs, so no options need
// to be passed to NewService — the package defaults match the store.
func newTestServer(t *testing.T) *testEnv {
	t.Helper()
	store := memory.New()
	svc := ledger.NewService(store)

	buf := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	aliceID := uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	bobID := uuid.MustParse("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	adminID := uuid.MustParse("ddddaaaa-dddd-4ddd-8ddd-dddddddddddd")

	alice := ledger.CallerContext{OwnerID: aliceID}
	bob := ledger.CallerContext{OwnerID: bobID}
	admin := ledger.CallerContext{OwnerID: adminID, Role: ledger.RoleAdmin}

	tokens := httppkg.AuthTokens{
		"alice-token": alice,
		"bob-token":   bob,
		"admin-token": admin,
	}
	srv := httppkg.NewServer(httppkg.Config{
		Service: svc,
		Tokens:  tokens,
		Logger:  logger,
	})

	ctx := context.Background()
	aliceAcct, err := svc.CreateAccount(ctx, alice, ledger.NewAccountInput{
		OwnerID: alice.OwnerID.String(), Currency: "USD", Type: ledger.AccountTypeUser,
	})
	if err != nil {
		t.Fatalf("seed alice account: %v", err)
	}
	bobAcct, err := svc.CreateAccount(ctx, bob, ledger.NewAccountInput{
		OwnerID: bob.OwnerID.String(), Currency: "USD", Type: ledger.AccountTypeUser,
	})
	if err != nil {
		t.Fatalf("seed bob account: %v", err)
	}
	adminAcct, err := svc.CreateAccount(ctx, admin, ledger.NewAccountInput{
		OwnerID: admin.OwnerID.String(), Currency: "USD", Type: ledger.AccountTypeUser,
	})
	if err != nil {
		t.Fatalf("seed admin account: %v", err)
	}
	// An EUR-denominated account belonging to alice, for currency-mismatch tests.
	aliceEUR, err := svc.CreateAccount(ctx, alice, ledger.NewAccountInput{
		OwnerID: alice.OwnerID.String(), Currency: "EUR", Type: ledger.AccountTypeUser,
	})
	if err != nil {
		t.Fatalf("seed alice eur account: %v", err)
	}

	return &testEnv{
		server:     srv,
		store:      store,
		svc:        svc,
		logger:     logger,
		logBuf:     buf,
		alice:      alice,
		bob:        bob,
		admin:      admin,
		aliceAcct:  aliceAcct,
		bobAcct:    bobAcct,
		adminAcct:  adminAcct,
		aliceEURID: aliceEUR.ID,
	}
}

// doRequest issues a synthetic HTTP request through the server. headers is
// flattened to pairs; odd counts panic to catch wiring typos.
func doRequest(t *testing.T, srv *httppkg.Server, method, path, token string, body any, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	if len(headers)%2 != 0 {
		t.Fatalf("headers must be key/value pairs, got %d", len(headers))
	}
	var buf io.Reader
	if body != nil {
		switch v := body.(type) {
		case string:
			buf = strings.NewReader(v)
		case []byte:
			buf = bytes.NewReader(v)
		default:
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			buf = bytes.NewReader(b)
		}
	}
	r := httptest.NewRequest(method, path, buf)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	return w
}

// decodeError parses an error envelope. Fails the test if the shape is
// wrong — helps surface response-shape regressions early.
func decodeError(t *testing.T, body []byte) (code, msg string) {
	t.Helper()
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode error envelope: %v (body=%s)", err, string(body))
	}
	if env.Error.Code == "" {
		t.Fatalf("empty error code (body=%s)", string(body))
	}
	return env.Error.Code, env.Error.Message
}

// -----------------------------------------------------------------------------
// /healthz and /readyz
// -----------------------------------------------------------------------------

func TestHealthz_AlwaysOK(t *testing.T) {
	t.Parallel()
	env := newTestServer(t)
	w := doRequest(t, env.server, "GET", "/healthz", "", nil)
	if w.Code != gohttp.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type = %q", ct)
	}
}

func TestReadyz_DefaultOK(t *testing.T) {
	t.Parallel()
	env := newTestServer(t)
	w := doRequest(t, env.server, "GET", "/readyz", "", nil)
	if w.Code != gohttp.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
}

func TestReadyz_PingFailure(t *testing.T) {
	t.Parallel()
	store := memory.New()
	svc := ledger.NewService(store)
	srv := httppkg.NewServer(httppkg.Config{
		Service: svc,
		Tokens:  httppkg.AuthTokens{},
		Ping:    func(context.Context) error { return errors.New("db down") },
	})
	w := doRequest(t, srv, "GET", "/readyz", "", nil)
	if w.Code != gohttp.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
}

// -----------------------------------------------------------------------------
// POST /accounts
// -----------------------------------------------------------------------------

func TestCreateAccount(t *testing.T) {
	t.Parallel()
	env := newTestServer(t)

	t.Run("happy", func(t *testing.T) {
		t.Parallel()
		w := doRequest(t, env.server, "POST", "/accounts", "alice-token",
			map[string]string{"currency": "USD"})
		if w.Code != gohttp.StatusCreated {
			t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
		}
		var out struct {
			ID       string `json:"id"`
			OwnerID  string `json:"owner_id"`
			Currency string `json:"currency"`
			Type     string `json:"type"`
			Balance  struct {
				AmountMinor int64  `json:"amount_minor"`
				Currency    string `json:"currency"`
			} `json:"balance"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if out.OwnerID != env.alice.OwnerID.String() {
			t.Fatalf("owner_id = %q", out.OwnerID)
		}
		if out.Currency != "USD" || out.Type != string(ledger.AccountTypeUser) {
			t.Fatalf("unexpected account shape: %+v", out)
		}
		if out.Balance.AmountMinor != 0 || out.Balance.Currency != "USD" {
			t.Fatalf("balance = %+v, want zero USD", out.Balance)
		}
	})

	t.Run("missing currency", func(t *testing.T) {
		t.Parallel()
		w := doRequest(t, env.server, "POST", "/accounts", "alice-token", map[string]string{})
		if w.Code != gohttp.StatusBadRequest {
			t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
		}
		code, _ := decodeError(t, w.Body.Bytes())
		if code != "invalid_input" {
			t.Fatalf("code = %q", code)
		}
	})

	t.Run("unauthenticated", func(t *testing.T) {
		t.Parallel()
		w := doRequest(t, env.server, "POST", "/accounts", "", map[string]string{"currency": "USD"})
		if w.Code != gohttp.StatusUnauthorized {
			t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("bad token", func(t *testing.T) {
		t.Parallel()
		w := doRequest(t, env.server, "POST", "/accounts", "nope", map[string]string{"currency": "USD"})
		if w.Code != gohttp.StatusUnauthorized {
			t.Fatalf("status = %d", w.Code)
		}
	})
}

// -----------------------------------------------------------------------------
// GET /accounts/{id}
// -----------------------------------------------------------------------------

func TestGetAccount(t *testing.T) {
	t.Parallel()
	env := newTestServer(t)

	t.Run("happy owner", func(t *testing.T) {
		t.Parallel()
		w := doRequest(t, env.server, "GET", "/accounts/"+env.aliceAcct.ID, "alice-token", nil)
		if w.Code != gohttp.StatusOK {
			t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("forbidden cross-owner", func(t *testing.T) {
		t.Parallel()
		w := doRequest(t, env.server, "GET", "/accounts/"+env.aliceAcct.ID, "bob-token", nil)
		if w.Code != gohttp.StatusForbidden {
			t.Fatalf("status = %d", w.Code)
		}
	})

	t.Run("admin sees anyone", func(t *testing.T) {
		t.Parallel()
		w := doRequest(t, env.server, "GET", "/accounts/"+env.aliceAcct.ID, "admin-token", nil)
		if w.Code != gohttp.StatusOK {
			t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("not found", func(t *testing.T) {
		t.Parallel()
		w := doRequest(t, env.server, "GET", "/accounts/00000000-0000-0000-0000-000000000099", "alice-token", nil)
		if w.Code != gohttp.StatusNotFound {
			t.Fatalf("status = %d", w.Code)
		}
	})

	t.Run("unauthenticated", func(t *testing.T) {
		t.Parallel()
		w := doRequest(t, env.server, "GET", "/accounts/"+env.aliceAcct.ID, "", nil)
		if w.Code != gohttp.StatusUnauthorized {
			t.Fatalf("status = %d", w.Code)
		}
	})
}

// -----------------------------------------------------------------------------
// GET /accounts/{id}/transactions
// -----------------------------------------------------------------------------

func TestListTransactions(t *testing.T) {
	t.Parallel()
	env := newTestServer(t)
	// Seed alice with a few deposits so there are entries to page through.
	for i := 0; i < 5; i++ {
		body := map[string]any{
			"idempotency_key": fmt.Sprintf("dep-%d", i),
			"to_account_id":   env.aliceAcct.ID,
			"amount_minor":    100,
			"currency":        "USD",
		}
		w := doRequest(t, env.server, "POST", "/deposits", "alice-token", body,
			"Idempotency-Key", fmt.Sprintf("dep-%d", i))
		if w.Code != gohttp.StatusCreated {
			t.Fatalf("seed deposit %d: status=%d body=%s", i, w.Code, w.Body.String())
		}
	}

	t.Run("default limit returns all entries no cursor", func(t *testing.T) {
		t.Parallel()
		w := doRequest(t, env.server, "GET", "/accounts/"+env.aliceAcct.ID+"/transactions", "alice-token", nil)
		if w.Code != gohttp.StatusOK {
			t.Fatalf("status = %d", w.Code)
		}
		var out struct {
			Entries    []map[string]any `json:"entries"`
			NextCursor string           `json:"next_cursor"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(out.Entries) != 5 {
			t.Fatalf("entries = %d, want 5", len(out.Entries))
		}
		if out.NextCursor != "" {
			t.Fatalf("expected empty next_cursor on full fetch, got %q", out.NextCursor)
		}
	})

	t.Run("cursor round-trip pages through all entries", func(t *testing.T) {
		t.Parallel()
		// First page: limit=2 → 2 entries + a cursor.
		w := doRequest(t, env.server, "GET", "/accounts/"+env.aliceAcct.ID+"/transactions?limit=2", "alice-token", nil)
		if w.Code != gohttp.StatusOK {
			t.Fatalf("page 1 status = %d", w.Code)
		}
		var p1 struct {
			Entries    []map[string]any `json:"entries"`
			NextCursor string           `json:"next_cursor"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &p1); err != nil {
			t.Fatalf("page 1 decode: %v", err)
		}
		if len(p1.Entries) != 2 {
			t.Fatalf("page 1 entries = %d, want 2", len(p1.Entries))
		}
		if p1.NextCursor == "" {
			t.Fatal("page 1: expected next_cursor")
		}

		// Second page: same limit, pass cursor.
		w = doRequest(t, env.server, "GET",
			"/accounts/"+env.aliceAcct.ID+"/transactions?limit=2&cursor="+p1.NextCursor,
			"alice-token", nil)
		if w.Code != gohttp.StatusOK {
			t.Fatalf("page 2 status = %d body=%s", w.Code, w.Body.String())
		}
		var p2 struct {
			Entries    []map[string]any `json:"entries"`
			NextCursor string           `json:"next_cursor"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &p2); err != nil {
			t.Fatalf("page 2 decode: %v", err)
		}
		if len(p2.Entries) != 2 {
			t.Fatalf("page 2 entries = %d, want 2", len(p2.Entries))
		}
		if p2.NextCursor == "" {
			t.Fatal("page 2: expected next_cursor (one more entry remaining)")
		}

		// Third page: the final entry, no further cursor.
		w = doRequest(t, env.server, "GET",
			"/accounts/"+env.aliceAcct.ID+"/transactions?limit=2&cursor="+p2.NextCursor,
			"alice-token", nil)
		if w.Code != gohttp.StatusOK {
			t.Fatalf("page 3 status = %d", w.Code)
		}
		var p3 struct {
			Entries    []map[string]any `json:"entries"`
			NextCursor string           `json:"next_cursor"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &p3); err != nil {
			t.Fatalf("page 3 decode: %v", err)
		}
		if len(p3.Entries) != 1 {
			t.Fatalf("page 3 entries = %d, want 1", len(p3.Entries))
		}
		if p3.NextCursor != "" {
			t.Fatalf("page 3: expected empty cursor, got %q", p3.NextCursor)
		}

		// No duplicate entries across pages.
		seen := map[string]struct{}{}
		for _, page := range [][]map[string]any{p1.Entries, p2.Entries, p3.Entries} {
			for _, e := range page {
				id, _ := e["id"].(string)
				if _, dup := seen[id]; dup {
					t.Fatalf("duplicate entry id %q across pages", id)
				}
				seen[id] = struct{}{}
			}
		}
	})

	t.Run("malformed cursor 400", func(t *testing.T) {
		t.Parallel()
		w := doRequest(t, env.server, "GET",
			"/accounts/"+env.aliceAcct.ID+"/transactions?cursor=not-a-cursor",
			"alice-token", nil)
		if w.Code != gohttp.StatusBadRequest {
			t.Fatalf("status = %d, want 400, body=%s", w.Code, w.Body.String())
		}
		code, _ := decodeError(t, w.Body.Bytes())
		if code != "invalid_input" {
			t.Fatalf("code = %q, want invalid_input", code)
		}
	})

	t.Run("forbidden cross-owner", func(t *testing.T) {
		t.Parallel()
		w := doRequest(t, env.server, "GET", "/accounts/"+env.aliceAcct.ID+"/transactions", "bob-token", nil)
		if w.Code != gohttp.StatusForbidden {
			t.Fatalf("status = %d", w.Code)
		}
	})

	t.Run("unauthenticated", func(t *testing.T) {
		t.Parallel()
		w := doRequest(t, env.server, "GET", "/accounts/"+env.aliceAcct.ID+"/transactions", "", nil)
		if w.Code != gohttp.StatusUnauthorized {
			t.Fatalf("status = %d", w.Code)
		}
	})
}

// -----------------------------------------------------------------------------
// POST /deposits
// -----------------------------------------------------------------------------

func TestDeposits(t *testing.T) {
	t.Parallel()
	env := newTestServer(t)

	t.Run("happy", func(t *testing.T) {
		t.Parallel()
		body := map[string]any{
			"idempotency_key": "dep-happy-1",
			"to_account_id":   env.aliceAcct.ID,
			"amount_minor":    500,
			"currency":        "USD",
		}
		w := doRequest(t, env.server, "POST", "/deposits", "alice-token", body,
			"Idempotency-Key", "dep-happy-1")
		if w.Code != gohttp.StatusCreated {
			t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("unsupported currency returns 503", func(t *testing.T) {
		t.Parallel()
		body := map[string]any{
			"idempotency_key": "dep-eur",
			"to_account_id":   env.aliceEURID,
			"amount_minor":    500,
			"currency":        "EUR",
		}
		w := doRequest(t, env.server, "POST", "/deposits", "alice-token", body,
			"Idempotency-Key", "dep-eur")
		if w.Code != gohttp.StatusServiceUnavailable {
			t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
		}
		code, _ := decodeError(t, w.Body.Bytes())
		if code != "system_account_unavailable" {
			t.Fatalf("code = %q", code)
		}
	})

	t.Run("unauthenticated", func(t *testing.T) {
		t.Parallel()
		body := map[string]any{
			"idempotency_key": "dep-x",
			"to_account_id":   env.aliceAcct.ID,
			"amount_minor":    500,
			"currency":        "USD",
		}
		w := doRequest(t, env.server, "POST", "/deposits", "", body,
			"Idempotency-Key", "dep-x")
		if w.Code != gohttp.StatusUnauthorized {
			t.Fatalf("status = %d", w.Code)
		}
	})
}

// -----------------------------------------------------------------------------
// POST /withdrawals
// -----------------------------------------------------------------------------

func TestWithdrawals(t *testing.T) {
	t.Parallel()
	env := newTestServer(t)

	// Fund alice first via deposit.
	fund := map[string]any{
		"idempotency_key": "w-fund",
		"to_account_id":   env.aliceAcct.ID,
		"amount_minor":    1000,
		"currency":        "USD",
	}
	w := doRequest(t, env.server, "POST", "/deposits", "alice-token", fund,
		"Idempotency-Key", "w-fund")
	if w.Code != gohttp.StatusCreated {
		t.Fatalf("fund: status=%d body=%s", w.Code, w.Body.String())
	}

	t.Run("happy", func(t *testing.T) {
		body := map[string]any{
			"idempotency_key": "w-1",
			"from_account_id": env.aliceAcct.ID,
			"amount_minor":    200,
			"currency":        "USD",
		}
		w := doRequest(t, env.server, "POST", "/withdrawals", "alice-token", body,
			"Idempotency-Key", "w-1")
		if w.Code != gohttp.StatusCreated {
			t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("insufficient funds", func(t *testing.T) {
		body := map[string]any{
			"idempotency_key": "w-too-much",
			"from_account_id": env.aliceAcct.ID,
			"amount_minor":    9_999_999,
			"currency":        "USD",
		}
		w := doRequest(t, env.server, "POST", "/withdrawals", "alice-token", body,
			"Idempotency-Key", "w-too-much")
		if w.Code != gohttp.StatusUnprocessableEntity {
			t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
		}
		code, _ := decodeError(t, w.Body.Bytes())
		if code != "insufficient_funds" {
			t.Fatalf("code = %q", code)
		}
	})

	t.Run("unauthenticated", func(t *testing.T) {
		body := map[string]any{
			"idempotency_key": "w-unauth",
			"from_account_id": env.aliceAcct.ID,
			"amount_minor":    100,
			"currency":        "USD",
		}
		w := doRequest(t, env.server, "POST", "/withdrawals", "", body,
			"Idempotency-Key", "w-unauth")
		if w.Code != gohttp.StatusUnauthorized {
			t.Fatalf("status = %d", w.Code)
		}
	})
}

// -----------------------------------------------------------------------------
// POST /transfers — the heavy one
// -----------------------------------------------------------------------------

func TestTransfers(t *testing.T) {
	t.Parallel()
	env := newTestServer(t)

	// Seed alice with $10 so she can transfer to bob.
	fund := map[string]any{
		"idempotency_key": "t-fund",
		"to_account_id":   env.aliceAcct.ID,
		"amount_minor":    1000,
		"currency":        "USD",
	}
	if w := doRequest(t, env.server, "POST", "/deposits", "alice-token", fund,
		"Idempotency-Key", "t-fund"); w.Code != gohttp.StatusCreated {
		t.Fatalf("fund: %d %s", w.Code, w.Body.String())
	}

	t.Run("happy", func(t *testing.T) {
		body := map[string]any{
			"idempotency_key": "t-1",
			"from_account_id": env.aliceAcct.ID,
			"to_account_id":   env.bobAcct.ID,
			"amount_minor":    100,
			"currency":        "USD",
		}
		w := doRequest(t, env.server, "POST", "/transfers", "alice-token", body,
			"Idempotency-Key", "t-1")
		if w.Code != gohttp.StatusCreated {
			t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
		}
		var out struct {
			ID      string `json:"id"`
			Entries []struct {
				AccountID string `json:"account_id"`
				Direction string `json:"direction"`
				Amount    struct {
					AmountMinor int64  `json:"amount_minor"`
					Currency    string `json:"currency"`
				} `json:"amount"`
			} `json:"entries"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(out.Entries) != 2 {
			t.Fatalf("entries = %d", len(out.Entries))
		}
		if out.Entries[0].Direction != "debit" || out.Entries[1].Direction != "credit" {
			t.Fatalf("entry directions = %+v", out.Entries)
		}
		if out.Entries[0].Amount.AmountMinor != 100 {
			t.Fatalf("debit amount = %d", out.Entries[0].Amount.AmountMinor)
		}
	})

	t.Run("self transfer", func(t *testing.T) {
		body := map[string]any{
			"idempotency_key": "t-self",
			"from_account_id": env.aliceAcct.ID,
			"to_account_id":   env.aliceAcct.ID,
			"amount_minor":    10,
			"currency":        "USD",
		}
		w := doRequest(t, env.server, "POST", "/transfers", "alice-token", body,
			"Idempotency-Key", "t-self")
		if w.Code != gohttp.StatusBadRequest {
			t.Fatalf("status = %d", w.Code)
		}
		code, _ := decodeError(t, w.Body.Bytes())
		if code != "self_transfer" {
			t.Fatalf("code = %q", code)
		}
	})

	t.Run("insufficient funds", func(t *testing.T) {
		body := map[string]any{
			"idempotency_key": "t-broke",
			"from_account_id": env.aliceAcct.ID,
			"to_account_id":   env.bobAcct.ID,
			"amount_minor":    9_999_999,
			"currency":        "USD",
		}
		w := doRequest(t, env.server, "POST", "/transfers", "alice-token", body,
			"Idempotency-Key", "t-broke")
		if w.Code != gohttp.StatusUnprocessableEntity {
			t.Fatalf("status = %d", w.Code)
		}
	})

	t.Run("missing idempotency key header and body", func(t *testing.T) {
		body := map[string]any{
			"from_account_id": env.aliceAcct.ID,
			"to_account_id":   env.bobAcct.ID,
			"amount_minor":    10,
			"currency":        "USD",
		}
		w := doRequest(t, env.server, "POST", "/transfers", "alice-token", body)
		if w.Code != gohttp.StatusBadRequest {
			t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
		}
		code, _ := decodeError(t, w.Body.Bytes())
		if code != "invalid_idempotency_key" {
			t.Fatalf("code = %q", code)
		}
	})

	t.Run("idempotent replay", func(t *testing.T) {
		body := map[string]any{
			"idempotency_key": "t-replay",
			"from_account_id": env.aliceAcct.ID,
			"to_account_id":   env.bobAcct.ID,
			"amount_minor":    50,
			"currency":        "USD",
		}
		w1 := doRequest(t, env.server, "POST", "/transfers", "alice-token", body,
			"Idempotency-Key", "t-replay")
		if w1.Code != gohttp.StatusCreated {
			t.Fatalf("first call: %d %s", w1.Code, w1.Body.String())
		}
		var r1, r2 struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(w1.Body.Bytes(), &r1)

		w2 := doRequest(t, env.server, "POST", "/transfers", "alice-token", body,
			"Idempotency-Key", "t-replay")
		if w2.Code != gohttp.StatusCreated {
			t.Fatalf("replay: %d %s", w2.Code, w2.Body.String())
		}
		_ = json.Unmarshal(w2.Body.Bytes(), &r2)
		if r1.ID != r2.ID || r1.ID == "" {
			t.Fatalf("replay returned different transfer id: %q vs %q", r1.ID, r2.ID)
		}
	})

	t.Run("idempotency conflict different body", func(t *testing.T) {
		body1 := map[string]any{
			"idempotency_key": "t-conflict",
			"from_account_id": env.aliceAcct.ID,
			"to_account_id":   env.bobAcct.ID,
			"amount_minor":    11,
			"currency":        "USD",
		}
		w := doRequest(t, env.server, "POST", "/transfers", "alice-token", body1,
			"Idempotency-Key", "t-conflict")
		if w.Code != gohttp.StatusCreated {
			t.Fatalf("first: %d %s", w.Code, w.Body.String())
		}
		body2 := map[string]any{
			"idempotency_key": "t-conflict",
			"from_account_id": env.aliceAcct.ID,
			"to_account_id":   env.bobAcct.ID,
			"amount_minor":    22, // different
			"currency":        "USD",
		}
		w2 := doRequest(t, env.server, "POST", "/transfers", "alice-token", body2,
			"Idempotency-Key", "t-conflict")
		if w2.Code != gohttp.StatusConflict {
			t.Fatalf("conflict call: %d %s", w2.Code, w2.Body.String())
		}
		code, _ := decodeError(t, w2.Body.Bytes())
		if code != "idempotency_conflict" {
			t.Fatalf("code = %q", code)
		}
	})

	t.Run("account not found", func(t *testing.T) {
		body := map[string]any{
			"idempotency_key": "t-nope",
			"from_account_id": env.aliceAcct.ID,
			"to_account_id":   "00000000-0000-0000-0000-000000000099",
			"amount_minor":    10,
			"currency":        "USD",
		}
		w := doRequest(t, env.server, "POST", "/transfers", "alice-token", body,
			"Idempotency-Key", "t-nope")
		if w.Code != gohttp.StatusNotFound {
			t.Fatalf("status = %d", w.Code)
		}
	})

	t.Run("forbidden not owner of from", func(t *testing.T) {
		body := map[string]any{
			"idempotency_key": "t-steal",
			"from_account_id": env.aliceAcct.ID, // bob trying to move alice's money
			"to_account_id":   env.bobAcct.ID,
			"amount_minor":    10,
			"currency":        "USD",
		}
		w := doRequest(t, env.server, "POST", "/transfers", "bob-token", body,
			"Idempotency-Key", "t-steal")
		if w.Code != gohttp.StatusForbidden {
			t.Fatalf("status = %d", w.Code)
		}
	})

	t.Run("currency mismatch", func(t *testing.T) {
		body := map[string]any{
			"idempotency_key": "t-mismatch",
			"from_account_id": env.aliceAcct.ID,   // USD
			"to_account_id":   env.aliceEURID,     // EUR
			"amount_minor":    10,
			"currency":        "USD",
		}
		w := doRequest(t, env.server, "POST", "/transfers", "alice-token", body,
			"Idempotency-Key", "t-mismatch")
		if w.Code != gohttp.StatusUnprocessableEntity {
			t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
		}
		code, _ := decodeError(t, w.Body.Bytes())
		if code != "currency_mismatch" {
			t.Fatalf("code = %q", code)
		}
	})

	t.Run("idempotency header mismatches body", func(t *testing.T) {
		body := map[string]any{
			"idempotency_key": "t-header-a",
			"from_account_id": env.aliceAcct.ID,
			"to_account_id":   env.bobAcct.ID,
			"amount_minor":    10,
			"currency":        "USD",
		}
		w := doRequest(t, env.server, "POST", "/transfers", "alice-token", body,
			"Idempotency-Key", "t-header-b") // disagrees with body
		if w.Code != gohttp.StatusBadRequest {
			t.Fatalf("status = %d", w.Code)
		}
		code, _ := decodeError(t, w.Body.Bytes())
		if code != "invalid_idempotency_key" {
			t.Fatalf("code = %q", code)
		}
	})
}

// -----------------------------------------------------------------------------
// Byte-for-byte idempotency replay (DESIGN.md §6)
// -----------------------------------------------------------------------------

// TestIdempotencyReplay_ByteIdentical proves the §6 promise end-to-end: a
// retry with the same Idempotency-Key and a matching request body returns the
// response bytes of the original call, verbatim. Table-driven across all
// three mutating endpoints.
//
// The assertion is bytes.Equal, not a structural compare — re-marshaling the
// same struct can still drift across Go versions or tag changes, and the
// whole point of storing response_body on the transfer row is to pin the
// exact bytes the client saw the first time.
func TestIdempotencyReplay_ByteIdentical(t *testing.T) {
	t.Parallel()
	env := newTestServer(t)

	// Fund alice so she can run a transfer.
	fund := map[string]any{
		"idempotency_key": "br-fund",
		"to_account_id":   env.aliceAcct.ID,
		"amount_minor":    10_000,
		"currency":        "USD",
	}
	if w := doRequest(t, env.server, "POST", "/deposits", "alice-token", fund,
		"Idempotency-Key", "br-fund"); w.Code != gohttp.StatusCreated {
		t.Fatalf("fund: %d %s", w.Code, w.Body.String())
	}

	cases := []struct {
		name string
		path string
		key  string
		body map[string]any
	}{
		{
			name: "deposit",
			path: "/deposits",
			key:  "br-dep",
			body: map[string]any{
				"idempotency_key": "br-dep",
				"to_account_id":   env.aliceAcct.ID,
				"amount_minor":    123,
				"currency":        "USD",
			},
		},
		{
			name: "withdrawal",
			path: "/withdrawals",
			key:  "br-wd",
			body: map[string]any{
				"idempotency_key": "br-wd",
				"from_account_id": env.aliceAcct.ID,
				"amount_minor":    77,
				"currency":        "USD",
			},
		},
		{
			name: "transfer",
			path: "/transfers",
			key:  "br-xfer",
			body: map[string]any{
				"idempotency_key": "br-xfer",
				"from_account_id": env.aliceAcct.ID,
				"to_account_id":   env.bobAcct.ID,
				"amount_minor":    50,
				"currency":        "USD",
			},
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			// Fresh post.
			w1 := doRequest(t, env.server, "POST", c.path, "alice-token", c.body,
				"Idempotency-Key", c.key)
			if w1.Code != gohttp.StatusCreated {
				t.Fatalf("fresh: status=%d body=%s", w1.Code, w1.Body.String())
			}
			first := append([]byte(nil), w1.Body.Bytes()...)

			// Replay with same key and body — MUST return identical bytes.
			w2 := doRequest(t, env.server, "POST", c.path, "alice-token", c.body,
				"Idempotency-Key", c.key)
			if w2.Code != gohttp.StatusCreated {
				t.Fatalf("replay: status=%d body=%s", w2.Code, w2.Body.String())
			}
			second := w2.Body.Bytes()

			if !bytes.Equal(first, second) {
				t.Fatalf("replay body differs from fresh:\n  fresh  = %s\n  replay = %s",
					string(first), string(second))
			}

			// Content-Type must still be JSON — writing raw bytes must not
			// regress the handler's response headers.
			if ct := w2.Header().Get("Content-Type"); ct != "application/json" {
				t.Fatalf("replay Content-Type = %q, want application/json", ct)
			}
		})
	}
}

// -----------------------------------------------------------------------------
// GET /reconcile
// -----------------------------------------------------------------------------

func TestReconcile(t *testing.T) {
	t.Parallel()
	env := newTestServer(t)

	t.Run("admin sees balanced", func(t *testing.T) {
		w := doRequest(t, env.server, "GET", "/reconcile", "admin-token", nil)
		if w.Code != gohttp.StatusOK {
			t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
		}
		var out struct {
			Status      string                 `json:"status"`
			PerCurrency map[string]any         `json:"per_currency"`
			DriftDetail []map[string]any       `json:"drift_detail"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if out.Status != "balanced" {
			t.Fatalf("status = %q", out.Status)
		}
	})

	t.Run("non-admin forbidden", func(t *testing.T) {
		w := doRequest(t, env.server, "GET", "/reconcile", "alice-token", nil)
		if w.Code != gohttp.StatusForbidden {
			t.Fatalf("status = %d", w.Code)
		}
	})

	t.Run("still balanced after transfer", func(t *testing.T) {
		fund := map[string]any{
			"idempotency_key": "r-fund",
			"to_account_id":   env.aliceAcct.ID,
			"amount_minor":    1000,
			"currency":        "USD",
		}
		if w := doRequest(t, env.server, "POST", "/deposits", "alice-token", fund,
			"Idempotency-Key", "r-fund"); w.Code != gohttp.StatusCreated {
			t.Fatalf("fund: %d %s", w.Code, w.Body.String())
		}
		move := map[string]any{
			"idempotency_key": "r-move",
			"from_account_id": env.aliceAcct.ID,
			"to_account_id":   env.bobAcct.ID,
			"amount_minor":    300,
			"currency":        "USD",
		}
		if w := doRequest(t, env.server, "POST", "/transfers", "alice-token", move,
			"Idempotency-Key", "r-move"); w.Code != gohttp.StatusCreated {
			t.Fatalf("transfer: %d %s", w.Code, w.Body.String())
		}

		w := doRequest(t, env.server, "GET", "/reconcile", "admin-token", nil)
		if w.Code != gohttp.StatusOK {
			t.Fatalf("reconcile status = %d", w.Code)
		}
		var out struct {
			Status string `json:"status"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		if out.Status != "balanced" {
			t.Fatalf("status = %q, want balanced", out.Status)
		}
	})
}

// -----------------------------------------------------------------------------
// Middleware
// -----------------------------------------------------------------------------

func TestRequestID_Echoed(t *testing.T) {
	t.Parallel()
	env := newTestServer(t)

	// A valid UUID gets echoed verbatim.
	validID := "12345678-1234-4123-8123-123456789012"
	w := doRequest(t, env.server, "GET", "/healthz", "", nil, "X-Request-ID", validID)
	if got := w.Header().Get("X-Request-ID"); got != validID {
		t.Fatalf("valid ID echo: got %q, want %q", got, validID)
	}

	// Non-UUID is replaced with a minted one.
	w = doRequest(t, env.server, "GET", "/healthz", "", nil, "X-Request-ID", "not-a-uuid")
	got := w.Header().Get("X-Request-ID")
	if got == "" || got == "not-a-uuid" {
		t.Fatalf("invalid ID should be replaced, got %q", got)
	}
	if len(got) != 36 {
		t.Fatalf("minted ID = %q, want 36-char UUID", got)
	}

	// No header → minted.
	w = doRequest(t, env.server, "GET", "/healthz", "", nil)
	if got := w.Header().Get("X-Request-ID"); got == "" {
		t.Fatalf("expected minted X-Request-ID header")
	}
}

func TestLogging_NoBodyContents(t *testing.T) {
	t.Parallel()
	env := newTestServer(t)

	// Use a body that contains a distinctive token. If the logger leaks the
	// body, the captured log output will contain it.
	body := map[string]any{"currency": "USD", "secret_field_xyz": "SHOULD_NOT_APPEAR"}
	w := doRequest(t, env.server, "POST", "/accounts", "alice-token", body)
	if w.Code != gohttp.StatusCreated && w.Code != gohttp.StatusBadRequest {
		t.Fatalf("accounts call: %d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(env.logBuf.String(), "SHOULD_NOT_APPEAR") {
		t.Fatalf("log output leaked body contents:\n%s", env.logBuf.String())
	}
}

func TestPanic_Recovery(t *testing.T) {
	t.Parallel()

	buf := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(buf, nil))

	// Build a server with a service that panics. We can't trivially swap
	// the service's store; instead, register a custom handler that panics
	// inside the middleware chain by wiring the chain by hand and exercising
	// recoveryMiddleware through the public handler the same way the server
	// does. The cleanest way is to reuse NewServer but invoke a route we
	// know triggers a panic. Since no service path panics, we route a
	// panicking handler via httptest against the middleware stack directly
	// isn't exposed — instead, we hit a deliberately-broken setup.
	//
	// Simplest approach: mock Config so the auth map points alice-token at
	// a caller with OwnerID that triggers a panicky path? Not practical.
	// Instead, assert recoveryMiddleware behavior through a bespoke
	// net/http.Handler wired the same way.

	store := memory.New()
	svc := ledger.NewService(store)
	// Wire a server, then replace its handler by ServeHTTP-ing through a
	// tiny mux that delegates to the same middleware ordering via NewServer.
	// We only need to confirm: when a downstream handler panics, the
	// response is still a 500 with the recovery envelope and the log
	// captures "panic recovered".
	aliceID := uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	tokens := httppkg.AuthTokens{"alice-token": {OwnerID: aliceID}}
	// Use the standard NewServer; manufacture a panic by feeding it a
	// request that triggers a panic at the decoder level. The most
	// reliable way: pass an unreadable body via a custom request with a
	// body whose Read panics. Build that below.
	srv := httppkg.NewServer(httppkg.Config{Service: svc, Tokens: tokens, Logger: logger})

	r := httptest.NewRequest("POST", "/accounts", &panickingReader{})
	r.Header.Set("Authorization", "Bearer alice-token")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)

	if w.Code != gohttp.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}
	if !strings.Contains(buf.String(), "panic recovered") {
		t.Fatalf("expected panic log, got:\n%s", buf.String())
	}
}

// panickingReader is an io.Reader that panics on Read, which propagates up
// through io.ReadAll and into the handler — a realistic panic path that
// lets us verify the recovery middleware without crafting a fake handler.
type panickingReader struct{}

func (panickingReader) Read(_ []byte) (int, error) {
	panic("boom")
}

func (panickingReader) Close() error { return nil }

// -----------------------------------------------------------------------------
// Money marshal sanity — guard the wire shape we rely on.
// -----------------------------------------------------------------------------

func TestMoneyJSON_ShapeIsStable(t *testing.T) {
	t.Parallel()
	m, err := money.New(1999, "USD")
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b, []byte(`{"amount_minor":1999,"currency":"USD"}`)) {
		t.Fatalf("money marshal shape changed: %s", string(b))
	}
}

// -----------------------------------------------------------------------------
// /metrics endpoint
// -----------------------------------------------------------------------------

// newMetricsEnv is a variant of newTestServer that wires a metrics.Registry
// into both the service and the server. We need the same shared registry
// on both sides so ledger_* and http_* samples render in one scrape.
func newMetricsEnv(t *testing.T) (*httppkg.Server, *metrics.Registry, ledger.Account, ledger.CallerContext) {
	t.Helper()
	reg := metrics.NewRegistry()
	store := memory.New()
	svc := ledger.NewService(store, ledger.WithMetrics(reg))

	aliceID := uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	bobID := uuid.MustParse("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	alice := ledger.CallerContext{OwnerID: aliceID}
	bob := ledger.CallerContext{OwnerID: bobID}
	tokens := httppkg.AuthTokens{"alice-token": alice, "bob-token": bob}

	srv := httppkg.NewServer(httppkg.Config{
		Service:  svc,
		Tokens:   tokens,
		Registry: reg,
	})

	ctx := context.Background()
	aliceAcct, err := svc.CreateAccount(ctx, alice, ledger.NewAccountInput{
		OwnerID: alice.OwnerID.String(), Currency: "USD", Type: ledger.AccountTypeUser,
	})
	if err != nil {
		t.Fatalf("seed alice: %v", err)
	}
	// Bob exists so transfers have a counterparty, but the test only needs alice's ID.
	if _, err := svc.CreateAccount(ctx, bob, ledger.NewAccountInput{
		OwnerID: bob.OwnerID.String(), Currency: "USD", Type: ledger.AccountTypeUser,
	}); err != nil {
		t.Fatalf("seed bob: %v", err)
	}
	return srv, reg, aliceAcct, alice
}

func TestMetrics_BasicScrape(t *testing.T) {
	t.Parallel()
	srv, _, _, _ := newMetricsEnv(t)

	w := doRequest(t, srv, "GET", "/metrics", "", nil)
	if w.Code != gohttp.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	ct := w.Header().Get("Content-Type")
	// Canonical Prometheus content type — contains version token.
	if !strings.Contains(ct, "text/plain") || !strings.Contains(ct, "version=0.0.4") {
		t.Fatalf("content-type = %q, want Prometheus text", ct)
	}
}

func TestMetrics_NoAuthRequired(t *testing.T) {
	t.Parallel()
	srv, _, _, _ := newMetricsEnv(t)
	// No bearer token — scrapers don't carry one.
	w := doRequest(t, srv, "GET", "/metrics", "", nil)
	if w.Code != gohttp.StatusOK {
		t.Fatalf("status = %d, want 200 without auth", w.Code)
	}
}

func TestMetrics_ContainsHTTPSamplesAfterRequest(t *testing.T) {
	t.Parallel()
	srv, _, aliceAcct, _ := newMetricsEnv(t)

	// Drive a deposit so both the HTTP middleware and the ledger metrics
	// have something to record. 201 Created is the expected status.
	body := map[string]any{
		"idempotency_key": "m-dep",
		"to_account_id":   aliceAcct.ID,
		"amount_minor":    100,
		"currency":        "USD",
	}
	if w := doRequest(t, srv, "POST", "/deposits", "alice-token", body,
		"Idempotency-Key", "m-dep"); w.Code != gohttp.StatusCreated {
		t.Fatalf("deposit: status=%d body=%s", w.Code, w.Body.String())
	}

	w := doRequest(t, srv, "GET", "/metrics", "", nil)
	if w.Code != gohttp.StatusOK {
		t.Fatalf("metrics: status=%d", w.Code)
	}
	out := w.Body.String()

	// Substring match — the scraper cares about the sample being present,
	// not whitespace. The path label must be the route PATTERN, not the
	// raw URL (no account ID leaked here).
	mustContain := []string{
		`http_requests_total{method="POST",path="/deposits",status="201"} 1`,
		`ledger_transfer_outcomes_total{outcome="success"} 1`,
		`http_request_duration_seconds_count{method="POST",path="/deposits"} 1`,
	}
	for _, s := range mustContain {
		if !strings.Contains(out, s) {
			t.Fatalf("metrics missing %q:\n%s", s, out)
		}
	}
}

func TestMetrics_Disabled_WhenNoRegistry(t *testing.T) {
	t.Parallel()
	// Without a Registry in Config, /metrics is not mounted → the root mux
	// falls through to authed routes, which return 401 for an
	// unauthenticated GET /metrics. That's the disabled behavior: the
	// endpoint doesn't exist, so it can't serve metrics. The exact 401 is
	// just a side effect of the auth middleware catching the unmatched path.
	store := memory.New()
	svc := ledger.NewService(store)
	srv := httppkg.NewServer(httppkg.Config{
		Service: svc,
		Tokens:  httppkg.AuthTokens{},
	})
	w := doRequest(t, srv, "GET", "/metrics", "", nil)
	// Acceptable: 401 (authed path catches it) or 404 (if ever changed).
	// Inacceptable: 200 with a Prometheus body.
	if w.Code == gohttp.StatusOK && strings.Contains(w.Body.String(), "# HELP") {
		t.Fatalf("expected /metrics disabled, got 200 with metrics body:\n%s", w.Body.String())
	}
}
