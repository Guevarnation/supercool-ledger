// Package storagetest provides a shared, black-box conformance suite for any
// ledger.Store implementation. The in-memory store in internal/storage/memory
// is the reference implementation; future implementations (e.g. Postgres) are
// expected to pass the same suite without modification.
//
// Usage:
//
//	func TestMyStore_Suite(t *testing.T) {
//	    storagetest.RunSuite(t, func() ledger.Store { return mystore.New() })
//	}
//
// The factory MUST return a fresh, empty store on every call; each subtest
// asks for its own isolated store.
package storagetest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guevarnation/supercool-ledger/internal/idempotency"
	"github.com/guevarnation/supercool-ledger/internal/ledger"
	"github.com/guevarnation/supercool-ledger/internal/money"
)

// RunSuite runs the conformance suite against the Store returned by factory.
func RunSuite(t *testing.T, factory func() ledger.Store) {
	t.Helper()

	t.Run("CreateAccount_RoundTrip", func(t *testing.T) { testCreateAccountRoundTrip(t, factory()) })
	t.Run("GetAccount_NotFound", func(t *testing.T) { testGetAccountNotFound(t, factory()) })
	t.Run("AccountBalance_FreshIsZero", func(t *testing.T) { testFreshBalanceIsZero(t, factory()) })
	t.Run("AccountWithBalance", func(t *testing.T) { testAccountWithBalance(t, factory()) })
	t.Run("PostTransfer_HappyPath", func(t *testing.T) { testPostTransferHappyPath(t, factory()) })
	t.Run("PostTransfer_InsufficientFunds", func(t *testing.T) { testInsufficientFunds(t, factory()) })
	t.Run("PostTransfer_SystemMayGoNegative", func(t *testing.T) { testSystemMayGoNegative(t, factory()) })
	t.Run("PostTransfer_SelfTransfer", func(t *testing.T) { testSelfTransfer(t, factory()) })
	t.Run("PostTransfer_CurrencyMismatch", func(t *testing.T) { testCurrencyMismatch(t, factory()) })
	t.Run("PostTransfer_AccountNotFound", func(t *testing.T) { testPostTransferAccountNotFound(t, factory()) })
	t.Run("PostTransfer_NonPositiveAmount", func(t *testing.T) { testNonPositiveAmount(t, factory()) })
	t.Run("Idempotency_HappyPath", func(t *testing.T) { testIdempotencyHappyPath(t, factory()) })
	t.Run("Idempotency_ResponseBodyByteIdentity", func(t *testing.T) { testIdempotencyResponseBodyByteIdentity(t, factory()) })
	t.Run("Idempotency_Conflict", func(t *testing.T) { testIdempotencyConflict(t, factory()) })
	t.Run("Idempotency_FailureNotCached", func(t *testing.T) { testIdempotencyFailureNotCached(t, factory()) })
	t.Run("Idempotency_ConcurrentSameKey", func(t *testing.T) { testIdempotencyConcurrentSameKey(t, factory()) })
	t.Run("ListEntries", func(t *testing.T) { testListEntries(t, factory()) })
	t.Run("ListEntries_Cursor", func(t *testing.T) { testListEntriesCursor(t, factory()) })
	t.Run("AllBalances_NetZero", func(t *testing.T) { testAllBalancesNetZero(t, factory()) })
	t.Run("Concurrency_Torture", func(t *testing.T) { testConcurrencyTorture(t, factory()) })
}

// ----- helpers -----

// newOwnerID mints a fresh v4 UUID for use as an owner_id. The Store contract
// accepts any non-empty string, but the production Postgres schema stores
// owner_id as a UUID column (DESIGN.md §4), so the suite mints real UUIDs
// rather than using human-readable literals like "owner-1". Tests that want
// to reference the same owner across calls should store the result in a
// local variable.
func newOwnerID() string { return ledger.NewID() }

func mustMoney(t *testing.T, minor int64, currency string) money.Money {
	t.Helper()
	m, err := money.New(minor, currency)
	if err != nil {
		t.Fatalf("money.New(%d, %q): %v", minor, currency, err)
	}
	return m
}

func newCtx(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(context.Background(), 30*time.Second)
}

func createAccount(t *testing.T, ctx context.Context, s ledger.Store, owner, currency string, typ ledger.AccountType) ledger.Account {
	t.Helper()
	a, err := s.CreateAccount(ctx, ledger.NewAccountInput{
		OwnerID:  owner,
		Currency: currency,
		Type:     typ,
	})
	if err != nil {
		t.Fatalf("CreateAccount(owner=%q, currency=%q, type=%q): %v", owner, currency, typ, err)
	}
	return a
}

// canonicalBodyFor produces a stable canonical request body for the given
// transfer params — tests that want idempotent replays should re-use the
// same key+inputs here.
func canonicalBodyFor(t *testing.T, key, from, to string, amount money.Money) []byte {
	t.Helper()
	raw := fmt.Sprintf(
		`{"idempotency_key":%q,"from_account_id":%q,"to_account_id":%q,"amount_minor":%d,"currency":%q}`,
		key, from, to, amount.Minor(), amount.Currency(),
	)
	c, err := idempotency.CanonicalJSON([]byte(raw))
	if err != nil {
		t.Fatalf("canonicalize body: %v", err)
	}
	return c
}

func postTransfer(t *testing.T, ctx context.Context, s ledger.Store, key, from, to string, amount money.Money) ledger.Transfer {
	t.Helper()
	tr, err := s.PostTransfer(ctx, ledger.PostTransferInput{
		IdempotencyKey: key,
		FromAccountID:  from,
		ToAccountID:    to,
		Amount:         amount,
		RequestBody:    canonicalBodyFor(t, key, from, to, amount),
	})
	if err != nil {
		t.Fatalf("PostTransfer(key=%q, from=%q, to=%q, amount=%s): %v", key, from, to, amount, err)
	}
	return tr
}

// sumByCurrency is a test helper that rolls AllBalances up into a per-currency
// net, matching the old SumByCurrency contract the tests originally used.
func sumByCurrency(t *testing.T, ctx context.Context, s ledger.Store) map[string]int64 {
	t.Helper()
	rows, err := s.AllBalances(ctx)
	if err != nil {
		t.Fatalf("AllBalances: %v", err)
	}
	out := make(map[string]int64)
	for _, r := range rows {
		out[r.Currency] += r.BalanceMinor
	}
	return out
}

// ----- individual tests -----

func testCreateAccountRoundTrip(t *testing.T, s ledger.Store) {
	ctx, cancel := newCtx(t)
	defer cancel()

	cases := []struct {
		name     string
		owner    string
		currency string
		typ      ledger.AccountType
	}{
		{"user_usd", newOwnerID(), "USD", ledger.AccountTypeUser},
		{"user_eur", newOwnerID(), "EUR", ledger.AccountTypeUser},
		{"system_usd", newOwnerID(), "USD", ledger.AccountTypeSystem},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			a := createAccount(t, ctx, s, c.owner, c.currency, c.typ)
			if a.ID == "" {
				t.Fatal("expected non-empty account ID")
			}
			if a.OwnerID != c.owner || a.Currency != c.currency || a.Type != c.typ {
				t.Fatalf("CreateAccount returned unexpected fields: %+v", a)
			}
			if a.CreatedAt.IsZero() {
				t.Fatal("expected non-zero CreatedAt")
			}

			got, err := s.GetAccount(ctx, a.ID)
			if err != nil {
				t.Fatalf("GetAccount(%q): %v", a.ID, err)
			}
			if got.ID != a.ID || got.OwnerID != a.OwnerID || got.Currency != a.Currency || got.Type != a.Type {
				t.Fatalf("GetAccount returned different data: got=%+v want=%+v", got, a)
			}
		})
	}
}

func testGetAccountNotFound(t *testing.T, s ledger.Store) {
	ctx, cancel := newCtx(t)
	defer cancel()

	_, err := s.GetAccount(ctx, "does-not-exist")
	if !errors.Is(err, ledger.ErrAccountNotFound) {
		t.Fatalf("expected ErrAccountNotFound, got %v", err)
	}
}

func testFreshBalanceIsZero(t *testing.T, s ledger.Store) {
	ctx, cancel := newCtx(t)
	defer cancel()

	a := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)
	bal, err := s.AccountBalance(ctx, a.ID)
	if err != nil {
		t.Fatalf("AccountBalance: %v", err)
	}
	if !bal.IsZero() {
		t.Fatalf("expected zero balance, got %s", bal)
	}
	if bal.Currency() != "USD" {
		t.Fatalf("expected USD currency on balance, got %q", bal.Currency())
	}
}

// testAccountWithBalance exercises the single-query atomic read contract from
// DESIGN.md §7 (GET /accounts/{id} returns metadata and balance together, not
// two separate reads). Covers: funded account returns correct balance paired
// with the right metadata; zero-balance account with no entries returns a
// zero Money in the account's currency; unknown id returns ErrAccountNotFound.
func testAccountWithBalance(t *testing.T, s ledger.Store) {
	ctx, cancel := newCtx(t)
	defer cancel()

	// Funded account: seed 1000 into A, then move 300 A→B. A's balance should
	// be 700 and B's 300; each read must also return the original metadata
	// that CreateAccount produced (owner, currency, type, id).
	sys := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeSystem)
	ownerA := newOwnerID()
	ownerB := newOwnerID()
	a := createAccount(t, ctx, s, ownerA, "USD", ledger.AccountTypeUser)
	b := createAccount(t, ctx, s, ownerB, "USD", ledger.AccountTypeUser)

	postTransfer(t, ctx, s, "seed-a", sys.ID, a.ID, mustMoney(t, 1000, "USD"))
	postTransfer(t, ctx, s, "a-to-b", a.ID, b.ID, mustMoney(t, 300, "USD"))

	gotA, balA, err := s.AccountWithBalance(ctx, a.ID)
	if err != nil {
		t.Fatalf("AccountWithBalance(A): %v", err)
	}
	if gotA.ID != a.ID || gotA.OwnerID != ownerA || gotA.Currency != "USD" || gotA.Type != ledger.AccountTypeUser {
		t.Fatalf("AccountWithBalance(A) returned wrong metadata: got=%+v want id=%q owner=%q currency=USD type=user",
			gotA, a.ID, ownerA)
	}
	if balA.Minor() != 700 {
		t.Fatalf("AccountWithBalance(A) balance = %d, want 700", balA.Minor())
	}
	if balA.Currency() != "USD" {
		t.Fatalf("AccountWithBalance(A) balance currency = %q, want USD", balA.Currency())
	}

	gotB, balB, err := s.AccountWithBalance(ctx, b.ID)
	if err != nil {
		t.Fatalf("AccountWithBalance(B): %v", err)
	}
	if gotB.ID != b.ID || gotB.OwnerID != ownerB {
		t.Fatalf("AccountWithBalance(B) returned wrong metadata: got=%+v want id=%q owner=%q",
			gotB, b.ID, ownerB)
	}
	if balB.Minor() != 300 {
		t.Fatalf("AccountWithBalance(B) balance = %d, want 300", balB.Minor())
	}

	// Zero-balance account: account exists, but has no entries. The LEFT JOIN
	// + COALESCE must yield 0 (not ErrAccountNotFound).
	ownerZ := newOwnerID()
	z := createAccount(t, ctx, s, ownerZ, "USD", ledger.AccountTypeUser)
	gotZ, balZ, err := s.AccountWithBalance(ctx, z.ID)
	if err != nil {
		t.Fatalf("AccountWithBalance(zero-balance account): %v", err)
	}
	if gotZ.ID != z.ID || gotZ.OwnerID != ownerZ {
		t.Fatalf("AccountWithBalance(Z) returned wrong metadata: got=%+v", gotZ)
	}
	if !balZ.IsZero() {
		t.Fatalf("AccountWithBalance(Z) balance = %s, want zero", balZ)
	}
	if balZ.Currency() != "USD" {
		t.Fatalf("AccountWithBalance(Z) balance currency = %q, want USD", balZ.Currency())
	}

	// Missing-account case: a well-formed but never-created UUID must surface
	// as ErrAccountNotFound, matching GetAccount's behavior.
	_, _, err = s.AccountWithBalance(ctx, "00000000-0000-0000-0000-000000000099")
	if !errors.Is(err, ledger.ErrAccountNotFound) {
		t.Fatalf("AccountWithBalance(missing): expected ErrAccountNotFound, got %v", err)
	}
}

func testPostTransferHappyPath(t *testing.T, s ledger.Store) {
	ctx, cancel := newCtx(t)
	defer cancel()

	sys := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeSystem)
	a := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)
	b := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)

	seed := mustMoney(t, 1000, "USD")
	postTransfer(t, ctx, s, "seed-a", sys.ID, a.ID, seed)

	amt := mustMoney(t, 300, "USD")
	tr := postTransfer(t, ctx, s, "a-to-b", a.ID, b.ID, amt)

	if tr.ID == "" {
		t.Fatal("expected non-empty transfer ID")
	}
	if tr.Currency != "USD" {
		t.Fatalf("expected currency USD on transfer, got %q", tr.Currency)
	}
	if len(tr.RequestBody) == 0 {
		t.Fatal("expected RequestBody populated on returned transfer")
	}
	if len(tr.ResponseBody) == 0 {
		t.Fatal("expected ResponseBody populated on returned transfer")
	}
	if len(tr.Entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(tr.Entries))
	}

	debit := tr.Entries[0]
	credit := tr.Entries[1]
	if debit.Direction != ledger.DirectionDebit {
		t.Fatalf("expected Entries[0] direction debit, got %q", debit.Direction)
	}
	if credit.Direction != ledger.DirectionCredit {
		t.Fatalf("expected Entries[1] direction credit, got %q", credit.Direction)
	}
	if debit.AccountID != a.ID {
		t.Fatalf("expected debit AccountID=From=%q, got %q", a.ID, debit.AccountID)
	}
	if credit.AccountID != b.ID {
		t.Fatalf("expected credit AccountID=To=%q, got %q", b.ID, credit.AccountID)
	}

	balA, err := s.AccountBalance(ctx, a.ID)
	if err != nil {
		t.Fatalf("AccountBalance(A): %v", err)
	}
	if balA.Minor() != 700 {
		t.Fatalf("expected A balance 700, got %d", balA.Minor())
	}
	balB, err := s.AccountBalance(ctx, b.ID)
	if err != nil {
		t.Fatalf("AccountBalance(B): %v", err)
	}
	if balB.Minor() != 300 {
		t.Fatalf("expected B balance 300, got %d", balB.Minor())
	}
}

func testInsufficientFunds(t *testing.T, s ledger.Store) {
	ctx, cancel := newCtx(t)
	defer cancel()

	sys := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeSystem)
	a := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)
	b := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)

	postTransfer(t, ctx, s, "seed", sys.ID, a.ID, mustMoney(t, 100, "USD"))

	_, err := s.PostTransfer(ctx, ledger.PostTransferInput{
		IdempotencyKey: "overdraft",
		FromAccountID:  a.ID,
		ToAccountID:    b.ID,
		Amount:         mustMoney(t, 101, "USD"),
		RequestBody:    canonicalBodyFor(t, "overdraft", a.ID, b.ID, mustMoney(t, 101, "USD")),
	})
	if !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("expected ErrInsufficientFunds, got %v", err)
	}

	bal, err := s.AccountBalance(ctx, a.ID)
	if err != nil {
		t.Fatalf("AccountBalance(A): %v", err)
	}
	if bal.Minor() != 100 {
		t.Fatalf("expected A balance unchanged at 100, got %d", bal.Minor())
	}
}

func testSystemMayGoNegative(t *testing.T, s ledger.Store) {
	ctx, cancel := newCtx(t)
	defer cancel()

	sys := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeSystem)
	user := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)

	postTransfer(t, ctx, s, "sys-to-user", sys.ID, user.ID, mustMoney(t, 500, "USD"))

	bal, err := s.AccountBalance(ctx, sys.ID)
	if err != nil {
		t.Fatalf("AccountBalance(sys): %v", err)
	}
	if bal.Minor() != -500 {
		t.Fatalf("expected system balance -500, got %d", bal.Minor())
	}
}

func testSelfTransfer(t *testing.T, s ledger.Store) {
	ctx, cancel := newCtx(t)
	defer cancel()

	a := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)
	amt := mustMoney(t, 10, "USD")
	_, err := s.PostTransfer(ctx, ledger.PostTransferInput{
		IdempotencyKey: "self",
		FromAccountID:  a.ID,
		ToAccountID:    a.ID,
		Amount:         amt,
		RequestBody:    canonicalBodyFor(t, "self", a.ID, a.ID, amt),
	})
	if !errors.Is(err, ledger.ErrSelfTransfer) {
		t.Fatalf("expected ErrSelfTransfer, got %v", err)
	}
}

func testCurrencyMismatch(t *testing.T, s ledger.Store) {
	ctx, cancel := newCtx(t)
	defer cancel()

	a := createAccount(t, ctx, s, newOwnerID(), "EUR", ledger.AccountTypeUser)
	b := createAccount(t, ctx, s, newOwnerID(), "EUR", ledger.AccountTypeUser)
	amt := mustMoney(t, 10, "USD")

	_, err := s.PostTransfer(ctx, ledger.PostTransferInput{
		IdempotencyKey: "xfer",
		FromAccountID:  a.ID,
		ToAccountID:    b.ID,
		Amount:         amt,
		RequestBody:    canonicalBodyFor(t, "xfer", a.ID, b.ID, amt),
	})
	if !errors.Is(err, ledger.ErrAccountCurrencyMismatch) {
		t.Fatalf("expected ErrAccountCurrencyMismatch, got %v", err)
	}
}

func testPostTransferAccountNotFound(t *testing.T, s ledger.Store) {
	ctx, cancel := newCtx(t)
	defer cancel()

	a := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)
	amt := mustMoney(t, 10, "USD")

	_, err := s.PostTransfer(ctx, ledger.PostTransferInput{
		IdempotencyKey: "xfer-1",
		FromAccountID:  "ghost-from",
		ToAccountID:    a.ID,
		Amount:         amt,
		RequestBody:    canonicalBodyFor(t, "xfer-1", "ghost-from", a.ID, amt),
	})
	if !errors.Is(err, ledger.ErrAccountNotFound) {
		t.Fatalf("expected ErrAccountNotFound for unknown from, got %v", err)
	}

	_, err = s.PostTransfer(ctx, ledger.PostTransferInput{
		IdempotencyKey: "xfer-2",
		FromAccountID:  a.ID,
		ToAccountID:    "ghost-to",
		Amount:         amt,
		RequestBody:    canonicalBodyFor(t, "xfer-2", a.ID, "ghost-to", amt),
	})
	if !errors.Is(err, ledger.ErrAccountNotFound) {
		t.Fatalf("expected ErrAccountNotFound for unknown to, got %v", err)
	}
}

func testNonPositiveAmount(t *testing.T, s ledger.Store) {
	ctx, cancel := newCtx(t)
	defer cancel()

	a := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)
	b := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)
	amt := mustMoney(t, 0, "USD")

	_, err := s.PostTransfer(ctx, ledger.PostTransferInput{
		IdempotencyKey: "zero",
		FromAccountID:  a.ID,
		ToAccountID:    b.ID,
		Amount:         amt,
		RequestBody:    canonicalBodyFor(t, "zero", a.ID, b.ID, amt),
	})
	if !errors.Is(err, ledger.ErrInvalidAmount) {
		t.Fatalf("expected ErrInvalidAmount for zero, got %v", err)
	}
}

func testIdempotencyHappyPath(t *testing.T, s ledger.Store) {
	ctx, cancel := newCtx(t)
	defer cancel()

	sys := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeSystem)
	a := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)
	b := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)
	postTransfer(t, ctx, s, "seed", sys.ID, a.ID, mustMoney(t, 1000, "USD"))

	amt := mustMoney(t, 250, "USD")
	body := canonicalBodyFor(t, "same-key", a.ID, b.ID, amt)
	in := ledger.PostTransferInput{
		IdempotencyKey: "same-key",
		FromAccountID:  a.ID,
		ToAccountID:    b.ID,
		Amount:         amt,
		RequestBody:    body,
	}
	t1, err := s.PostTransfer(ctx, in)
	if err != nil {
		t.Fatalf("first PostTransfer: %v", err)
	}
	t2, err := s.PostTransfer(ctx, in)
	if err != nil {
		t.Fatalf("second PostTransfer (replay): %v", err)
	}
	if t1.ID != t2.ID {
		t.Fatalf("expected replay to return same transfer ID, got %q vs %q", t1.ID, t2.ID)
	}
	if !bytes.Equal(t1.ResponseBody, t2.ResponseBody) {
		t.Fatalf("expected replay to return identical response body")
	}

	entriesA, err := s.ListEntries(ctx, ledger.ListEntriesParams{AccountID: a.ID, Limit: 50})
	if err != nil {
		t.Fatalf("ListEntries(A): %v", err)
	}
	if len(entriesA.Entries) != 2 {
		t.Fatalf("expected 2 entries on A, got %d", len(entriesA.Entries))
	}
	entriesB, err := s.ListEntries(ctx, ledger.ListEntriesParams{AccountID: b.ID, Limit: 50})
	if err != nil {
		t.Fatalf("ListEntries(B): %v", err)
	}
	if len(entriesB.Entries) != 1 {
		t.Fatalf("expected 1 entry on B, got %d", len(entriesB.Entries))
	}
}

// testIdempotencyResponseBodyByteIdentity locks in the DESIGN.md §6 promise
// that an idempotency replay returns the stored response body verbatim — same
// bytes as the original call. Uses amount_minor > 2^53 so a silent float
// re-encode would corrupt the digits (9007199254740993 != 9007199254740992.0).
func testIdempotencyResponseBodyByteIdentity(t *testing.T, s ledger.Store) {
	ctx, cancel := newCtx(t)
	defer cancel()

	const largeAmount = int64(9007199254740993) // 2^53 + 1
	amt := mustMoney(t, largeAmount, "USD")

	sys := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeSystem)
	a := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)
	b := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)
	postTransfer(t, ctx, s, "seed-large", sys.ID, a.ID, amt)

	body := canonicalBodyFor(t, "large-key", a.ID, b.ID, amt)
	in := ledger.PostTransferInput{
		IdempotencyKey: "large-key",
		FromAccountID:  a.ID,
		ToAccountID:    b.ID,
		Amount:         amt,
		RequestBody:    body,
	}

	fresh, err := s.PostTransfer(ctx, in)
	if err != nil {
		t.Fatalf("first PostTransfer: %v", err)
	}
	replay, err := s.PostTransfer(ctx, in)
	if err != nil {
		t.Fatalf("second PostTransfer (replay): %v", err)
	}

	if !bytes.Equal(fresh.ResponseBody, replay.ResponseBody) {
		t.Fatalf("replay response_body differs from fresh:\n  fresh = %s\n  replay = %s", fresh.ResponseBody, replay.ResponseBody)
	}

	rb := string(fresh.ResponseBody)
	if !strings.Contains(rb, "9007199254740993") {
		t.Errorf("response body missing exact integer literal 9007199254740993; got %s", rb)
	}
	// Isolate each entry's nested amount_minor token and assert it's an
	// integer literal. The canonical response shape is
	// {"entries":[{...,"amount":{"amount_minor":N,"currency":"USD"},...}]} —
	// scanning the whole body would false-positive on `created_at` (contains
	// '.') and field names containing 'e', so we walk JSON explicitly.
	var top map[string]json.RawMessage
	if err := json.Unmarshal(fresh.ResponseBody, &top); err != nil {
		t.Fatalf("unmarshal response body: %v", err)
	}
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(top["entries"], &entries); err != nil {
		t.Fatalf("unmarshal entries: %v", err)
	}
	for i, e := range entries {
		var amt map[string]json.RawMessage
		if err := json.Unmarshal(e["amount"], &amt); err != nil {
			t.Fatalf("entries[%d] amount not object: %v", i, err)
		}
		tok := string(amt["amount_minor"])
		if strings.ContainsAny(tok, ".eE\"") {
			t.Errorf("entries[%d].amount.amount_minor token = %s; must be an integer literal", i, tok)
		}
		var got int64
		if err := json.Unmarshal(amt["amount_minor"], &got); err != nil {
			t.Fatalf("entries[%d] amount.amount_minor not int64: %v", i, err)
		}
		if got != largeAmount {
			t.Errorf("entries[%d].amount.amount_minor = %d, want %d", i, got, largeAmount)
		}
	}
}

func testIdempotencyConflict(t *testing.T, s ledger.Store) {
	ctx, cancel := newCtx(t)
	defer cancel()

	sys := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeSystem)
	a := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)
	b := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)
	postTransfer(t, ctx, s, "seed", sys.ID, a.ID, mustMoney(t, 1000, "USD"))

	postTransfer(t, ctx, s, "key", a.ID, b.ID, mustMoney(t, 250, "USD"))

	amtDifferent := mustMoney(t, 251, "USD")
	_, err := s.PostTransfer(ctx, ledger.PostTransferInput{
		IdempotencyKey: "key",
		FromAccountID:  a.ID,
		ToAccountID:    b.ID,
		Amount:         amtDifferent,
		RequestBody:    canonicalBodyFor(t, "key", a.ID, b.ID, amtDifferent),
	})
	if !errors.Is(err, ledger.ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict, got %v", err)
	}
}

// testIdempotencyFailureNotCached enforces DESIGN.md §6 rule 3: a failed
// request must NOT bind its idempotency key, so a later retry with the same
// key against newly-valid state succeeds rather than replaying the failure.
//
// Scenario:
//  1. Seed A with 100.
//  2. Attempt to transfer 500 A→B with key K. Fails with ErrInsufficientFunds.
//     If failures were cached, the key K would now be bound to that failure.
//  3. Seed A with another 600 (via a different key).
//  4. Retry 500 A→B with the SAME key K. Must succeed.
func testIdempotencyFailureNotCached(t *testing.T, s ledger.Store) {
	ctx, cancel := newCtx(t)
	defer cancel()

	sys := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeSystem)
	a := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)
	b := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)

	postTransfer(t, ctx, s, "seed-1", sys.ID, a.ID, mustMoney(t, 100, "USD"))

	amt := mustMoney(t, 500, "USD")
	body := canonicalBodyFor(t, "reused-key", a.ID, b.ID, amt)

	_, err := s.PostTransfer(ctx, ledger.PostTransferInput{
		IdempotencyKey: "reused-key",
		FromAccountID:  a.ID,
		ToAccountID:    b.ID,
		Amount:         amt,
		RequestBody:    body,
	})
	if !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("first attempt: expected ErrInsufficientFunds, got %v", err)
	}

	// Fund A enough for the retry to succeed. Different idempotency key so
	// the seed doesn't collide with the reused one.
	postTransfer(t, ctx, s, "seed-2", sys.ID, a.ID, mustMoney(t, 600, "USD"))

	// Retry the original (now-valid) request with the SAME key + body.
	tr, err := s.PostTransfer(ctx, ledger.PostTransferInput{
		IdempotencyKey: "reused-key",
		FromAccountID:  a.ID,
		ToAccountID:    b.ID,
		Amount:         amt,
		RequestBody:    body,
	})
	if err != nil {
		t.Fatalf("retry after failure: expected success, got %v", err)
	}
	if tr.ID == "" {
		t.Fatal("retry after failure: expected non-empty transfer ID")
	}
	if len(tr.Entries) != 2 {
		t.Fatalf("retry after failure: expected 2 entries, got %d", len(tr.Entries))
	}

	// Balances reflect exactly one successful transfer.
	balA, err := s.AccountBalance(ctx, a.ID)
	if err != nil {
		t.Fatalf("AccountBalance(A): %v", err)
	}
	if balA.Minor() != 200 { // 100 + 600 - 500
		t.Fatalf("expected A balance 200, got %d", balA.Minor())
	}
	balB, err := s.AccountBalance(ctx, b.ID)
	if err != nil {
		t.Fatalf("AccountBalance(B): %v", err)
	}
	if balB.Minor() != 500 {
		t.Fatalf("expected B balance 500, got %d", balB.Minor())
	}
}

func testListEntries(t *testing.T, s ledger.Store) {
	ctx, cancel := newCtx(t)
	defer cancel()

	sys := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeSystem)
	a := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)
	b := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)

	amounts := []int64{10, 20, 30}
	for i, amt := range amounts {
		postTransfer(t, ctx, s, fmt.Sprintf("seed-%d", i), sys.ID, a.ID, mustMoney(t, amt, "USD"))
	}
	postTransfer(t, ctx, s, "a-to-b", a.ID, b.ID, mustMoney(t, 5, "USD"))

	// Newest-first: the a->b debit was posted last; the 30-credit was third;
	// then 20, then 10. Order is (CreatedAt DESC, ID DESC).
	res, err := s.ListEntries(ctx, ledger.ListEntriesParams{AccountID: a.ID, Limit: 50})
	if err != nil {
		t.Fatalf("ListEntries(A, limit=50): %v", err)
	}
	if len(res.Entries) != 4 {
		t.Fatalf("expected 4 entries on A, got %d", len(res.Entries))
	}
	if res.NextCursor != nil {
		t.Fatalf("expected no NextCursor when limit exceeds row count, got %+v", res.NextCursor)
	}
	want := []struct {
		minor int64
		dir   ledger.Direction
	}{
		{5, ledger.DirectionDebit},
		{30, ledger.DirectionCredit},
		{20, ledger.DirectionCredit},
		{10, ledger.DirectionCredit},
	}
	for i, e := range res.Entries {
		if e.Amount.Minor() != want[i].minor || e.Direction != want[i].dir {
			t.Fatalf("entry[%d] = {%d, %q}, want {%d, %q}", i, e.Amount.Minor(), e.Direction, want[i].minor, want[i].dir)
		}
	}

	// A limit smaller than the row count yields a NextCursor.
	page, err := s.ListEntries(ctx, ledger.ListEntriesParams{AccountID: a.ID, Limit: 2})
	if err != nil {
		t.Fatalf("ListEntries(A, limit=2): %v", err)
	}
	if len(page.Entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(page.Entries))
	}
	if page.NextCursor == nil {
		t.Fatalf("expected NextCursor when more pages remain")
	}
	// Second page via cursor.
	page2, err := s.ListEntries(ctx, ledger.ListEntriesParams{AccountID: a.ID, Limit: 2, After: page.NextCursor})
	if err != nil {
		t.Fatalf("ListEntries(A, after): %v", err)
	}
	if len(page2.Entries) != 2 {
		t.Fatalf("expected 2 entries on page 2, got %d", len(page2.Entries))
	}
	if page2.NextCursor != nil {
		t.Fatalf("expected list exhausted on page 2, got cursor %+v", page2.NextCursor)
	}

	// Limit=0 yields an empty page with no cursor (store respects caller value).
	page, err = s.ListEntries(ctx, ledger.ListEntriesParams{AccountID: a.ID, Limit: 0})
	if err != nil {
		t.Fatalf("ListEntries(A, limit=0): %v", err)
	}
	if len(page.Entries) != 0 || page.NextCursor != nil {
		t.Fatalf("expected empty page for limit=0, got %+v", page)
	}

	_, err = s.ListEntries(ctx, ledger.ListEntriesParams{AccountID: "ghost", Limit: 10})
	if !errors.Is(err, ledger.ErrAccountNotFound) {
		t.Fatalf("expected ErrAccountNotFound for unknown account, got %v", err)
	}
}

// testListEntriesCursor seeds five entries and pages through them 2 at a time,
// asserting the full set is returned exactly once in (CreatedAt DESC, ID DESC)
// order. This is the end-to-end contract: any store impl that honors the
// cursor+tuple-seek spec passes without modification.
func testListEntriesCursor(t *testing.T, s ledger.Store) {
	ctx, cancel := newCtx(t)
	defer cancel()

	sys := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeSystem)
	a := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)

	// Five seed transfers into A — each posts one credit entry on A.
	for i := 0; i < 5; i++ {
		postTransfer(t, ctx, s, fmt.Sprintf("c-%d", i), sys.ID, a.ID, mustMoney(t, int64(10+i), "USD"))
	}

	seenIDs := make(map[string]struct{})
	var order []string
	var cursor *ledger.EntryCursor

	for page := 0; page < 10; page++ { // safety cap to avoid infinite loops on bugs
		res, err := s.ListEntries(ctx, ledger.ListEntriesParams{
			AccountID: a.ID,
			After:     cursor,
			Limit:     2,
		})
		if err != nil {
			t.Fatalf("page %d: ListEntries: %v", page, err)
		}
		for _, e := range res.Entries {
			if _, dup := seenIDs[e.ID]; dup {
				t.Fatalf("duplicate entry %q across pages", e.ID)
			}
			seenIDs[e.ID] = struct{}{}
			order = append(order, e.ID)
		}
		if res.NextCursor == nil {
			break
		}
		cursor = res.NextCursor
	}

	if len(order) != 5 {
		t.Fatalf("expected all 5 entries via paging, got %d (order=%v)", len(order), order)
	}

	// Assert newest-first ordering across pages: fetch the full list with no
	// cursor + limit large enough to get it all, then compare the ID sequence.
	full, err := s.ListEntries(ctx, ledger.ListEntriesParams{AccountID: a.ID, Limit: 50})
	if err != nil {
		t.Fatalf("ListEntries full: %v", err)
	}
	if len(full.Entries) != 5 {
		t.Fatalf("expected 5 entries in single page, got %d", len(full.Entries))
	}
	for i, e := range full.Entries {
		if e.ID != order[i] {
			t.Fatalf("page-vs-single ordering diverges at %d: paged=%q single=%q", i, order[i], e.ID)
		}
	}
}

func testAllBalancesNetZero(t *testing.T, s ledger.Store) {
	ctx, cancel := newCtx(t)
	defer cancel()

	sys := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeSystem)
	a := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)
	b := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)
	c := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)

	postTransfer(t, ctx, s, "seed-a", sys.ID, a.ID, mustMoney(t, 1000, "USD"))
	postTransfer(t, ctx, s, "seed-b", sys.ID, b.ID, mustMoney(t, 500, "USD"))
	postTransfer(t, ctx, s, "a-to-b", a.ID, b.ID, mustMoney(t, 100, "USD"))
	postTransfer(t, ctx, s, "b-to-c", b.ID, c.ID, mustMoney(t, 200, "USD"))
	postTransfer(t, ctx, s, "c-to-a", c.ID, a.ID, mustMoney(t, 50, "USD"))

	sums := sumByCurrency(t, ctx, s)
	got, ok := sums["USD"]
	if !ok {
		t.Fatalf("expected USD entry in sums, got %+v", sums)
	}
	if got != 0 {
		t.Fatalf("expected USD sum=0, got %d", got)
	}
}

// testIdempotencyConcurrentSameKey enforces DESIGN.md §10 item 4: firing the
// same request with the same idempotency key N times concurrently must result
// in exactly one posted transfer, and every caller must receive an identical
// successful result (no ErrIdempotencyConflict, since all requests carry the
// same canonical body).
//
// This is the stress-test complement to testIdempotencyHappyPath: the store is
// responsible for collapsing the ON CONFLICT race — the first writer wins,
// every subsequent caller reads and replays that winner's row.
func testIdempotencyConcurrentSameKey(t *testing.T, s ledger.Store) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Setup: fresh store, two user accounts + a system account, seed A with
	// enough to cover the one transfer we expect to be posted exactly once.
	sys := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeSystem)
	a := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)
	b := createAccount(t, ctx, s, newOwnerID(), "USD", ledger.AccountTypeUser)

	// Seed via a DIFFERENT idempotency key than the one under stress.
	const seedMinor = int64(1000)
	postTransfer(t, ctx, s, "seed-a-for-concurrent", sys.ID, a.ID, mustMoney(t, seedMinor, "USD"))

	// Single shared input: same key, same canonical body. Small amount so even
	// if a bug caused multiple posts we wouldn't trip ErrInsufficientFunds and
	// mask the real failure mode.
	const (
		key           = "concurrent-same-key"
		transferMinor = int64(1)
		numGoroutines = 100
	)
	amt := mustMoney(t, transferMinor, "USD")
	body := canonicalBodyFor(t, key, a.ID, b.ID, amt)
	in := ledger.PostTransferInput{
		IdempotencyKey: key,
		FromAccountID:  a.ID,
		ToAccountID:    b.ID,
		Amount:         amt,
		RequestBody:    body,
	}

	// Start barrier: all goroutines construct themselves, then block on a
	// closed-channel broadcast so their PostTransfer calls race as tightly as
	// possible and maximize the ON CONFLICT window.
	start := make(chan struct{})
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		results = make([]ledger.Transfer, 0, numGoroutines)
		errs    = make([]error, 0, numGoroutines)
		calls   atomic.Int64
	)

	done := make(chan struct{})
	go func() {
		for i := 0; i < numGoroutines; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start // simultaneous-start barrier
				tr, err := s.PostTransfer(ctx, in)
				calls.Add(1)
				mu.Lock()
				results = append(results, tr)
				errs = append(errs, err)
				mu.Unlock()
			}()
		}
		close(start)
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("concurrent-same-key test timed out: %v", ctx.Err())
	}

	// Assertion 1: zero errors — every call should succeed (winner writes,
	// everyone else replays). No ErrIdempotencyConflict since bodies match.
	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d returned error: %v", i, err)
		}
	}
	if got := int(calls.Load()); got != numGoroutines {
		t.Fatalf("expected %d calls, observed %d", numGoroutines, got)
	}
	if len(results) != numGoroutines {
		t.Fatalf("expected %d results, got %d", numGoroutines, len(results))
	}

	// Assertion 2-4: all callers must see the SAME transfer — same ID,
	// same CreatedAt, same Entries (IDs, amounts, directions, accounts).
	first := results[0]
	if first.ID == "" {
		t.Fatal("expected non-empty transfer ID on all replays")
	}
	if len(first.Entries) != 2 {
		t.Fatalf("expected 2 entries on the winning transfer, got %d", len(first.Entries))
	}
	for i, tr := range results[1:] {
		if tr.ID != first.ID {
			t.Fatalf("result[%d] ID=%q differs from first=%q", i+1, tr.ID, first.ID)
		}
		if !tr.CreatedAt.Equal(first.CreatedAt) {
			t.Fatalf("result[%d] CreatedAt=%s differs from first=%s",
				i+1, tr.CreatedAt, first.CreatedAt)
		}
		if len(tr.Entries) != len(first.Entries) {
			t.Fatalf("result[%d] has %d entries, first has %d",
				i+1, len(tr.Entries), len(first.Entries))
		}
		for j, e := range tr.Entries {
			fe := first.Entries[j]
			if e.ID != fe.ID || e.AccountID != fe.AccountID ||
				e.Direction != fe.Direction ||
				e.Amount.Minor() != fe.Amount.Minor() ||
				e.Amount.Currency() != fe.Amount.Currency() {
				t.Fatalf("result[%d].Entries[%d]=%+v differs from first=%+v",
					i+1, j, e, fe)
			}
		}
	}

	// Assertion 5: only ONE transfer actually landed.
	// A has the seed credit + exactly one debit = 2 entries.
	entriesA, err := s.ListEntries(ctx, ledger.ListEntriesParams{AccountID: a.ID, Limit: 200})
	if err != nil {
		t.Fatalf("ListEntries(A): %v", err)
	}
	if len(entriesA.Entries) != 2 {
		t.Fatalf("expected exactly 2 entries on A (seed credit + 1 debit), got %d",
			len(entriesA.Entries))
	}
	// B has exactly one credit = 1 entry.
	entriesB, err := s.ListEntries(ctx, ledger.ListEntriesParams{AccountID: b.ID, Limit: 200})
	if err != nil {
		t.Fatalf("ListEntries(B): %v", err)
	}
	if len(entriesB.Entries) != 1 {
		t.Fatalf("expected exactly 1 entry on B (the single posted credit), got %d",
			len(entriesB.Entries))
	}

	balA, err := s.AccountBalance(ctx, a.ID)
	if err != nil {
		t.Fatalf("AccountBalance(A): %v", err)
	}
	if balA.Minor() != seedMinor-transferMinor {
		t.Fatalf("expected A balance=%d, got %d", seedMinor-transferMinor, balA.Minor())
	}
	balB, err := s.AccountBalance(ctx, b.ID)
	if err != nil {
		t.Fatalf("AccountBalance(B): %v", err)
	}
	if balB.Minor() != transferMinor {
		t.Fatalf("expected B balance=%d, got %d", transferMinor, balB.Minor())
	}

	// Assertion 6: global per-currency sum remains net zero.
	sums := sumByCurrency(t, ctx, s)
	if sums["USD"] != 0 {
		t.Fatalf("expected USD sum=0, got %d", sums["USD"])
	}
}

// testConcurrencyTorture spawns many goroutines issuing random transfers among
// a fixed pool of user accounts seeded from a system account, and verifies:
//  1. The per-currency sum is 0.
//  2. No user balance went negative.
//  3. The total user-side balance equals the total seeded amount.
func testConcurrencyTorture(t *testing.T, s ledger.Store) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const (
		currency      = "USD"
		numAccounts   = 20
		numGoroutines = 200
		opsPerG       = 25
		seedPerAcct   = int64(10_000)
	)

	sys, err := s.CreateAccount(ctx, ledger.NewAccountInput{
		OwnerID: newOwnerID(), Currency: currency, Type: ledger.AccountTypeSystem,
	})
	if err != nil {
		t.Fatalf("CreateAccount(sys): %v", err)
	}

	accounts := make([]ledger.Account, numAccounts)
	for i := range accounts {
		a, err := s.CreateAccount(ctx, ledger.NewAccountInput{
			OwnerID:  newOwnerID(),
			Currency: currency,
			Type:     ledger.AccountTypeUser,
		})
		if err != nil {
			t.Fatalf("CreateAccount(user-%d): %v", i, err)
		}
		accounts[i] = a

		seed, err := money.New(seedPerAcct, currency)
		if err != nil {
			t.Fatalf("money.New(seed): %v", err)
		}
		key := fmt.Sprintf("seed-%d", i)
		if _, err := s.PostTransfer(ctx, ledger.PostTransferInput{
			IdempotencyKey: key,
			FromAccountID:  sys.ID,
			ToAccountID:    a.ID,
			Amount:         seed,
			RequestBody:    canonicalBodyFor(t, key, sys.ID, a.ID, seed),
		}); err != nil {
			t.Fatalf("seed transfer %d: %v", i, err)
		}
	}

	totalSeeded := seedPerAcct * int64(numAccounts)

	var (
		wg              sync.WaitGroup
		insufficient    atomic.Int64
		unexpectedErr   atomic.Value
		successfulXfers atomic.Int64
	)
	recordErr := func(err error) {
		unexpectedErr.CompareAndSwap(nil, err)
	}

	done := make(chan struct{})
	go func() {
		for g := 0; g < numGoroutines; g++ {
			g := g
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := rand.New(rand.NewSource(int64(1_000_003 + g)))
				for op := 0; op < opsPerG; op++ {
					if ctx.Err() != nil {
						return
					}
					fromIdx := r.Intn(numAccounts)
					toIdx := r.Intn(numAccounts)
					for toIdx == fromIdx {
						toIdx = r.Intn(numAccounts)
					}
					amt := int64(r.Intn(500) + 1)
					m, err := money.New(amt, currency)
					if err != nil {
						recordErr(fmt.Errorf("money.New: %w", err))
						return
					}
					key := fmt.Sprintf("g%d-op%d", g, op)
					body, err := idempotency.CanonicalJSON([]byte(fmt.Sprintf(
						`{"idempotency_key":%q,"from_account_id":%q,"to_account_id":%q,"amount_minor":%d,"currency":%q}`,
						key, accounts[fromIdx].ID, accounts[toIdx].ID, amt, currency,
					)))
					if err != nil {
						recordErr(fmt.Errorf("canonical: %w", err))
						return
					}
					_, err = s.PostTransfer(ctx, ledger.PostTransferInput{
						IdempotencyKey: key,
						FromAccountID:  accounts[fromIdx].ID,
						ToAccountID:    accounts[toIdx].ID,
						Amount:         m,
						RequestBody:    body,
					})
					switch {
					case err == nil:
						successfulXfers.Add(1)
					case errors.Is(err, ledger.ErrInsufficientFunds):
						insufficient.Add(1)
					default:
						recordErr(fmt.Errorf("unexpected PostTransfer error: %w", err))
						return
					}
				}
			}()
		}
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("concurrency test timed out: %v", ctx.Err())
	}

	if v := unexpectedErr.Load(); v != nil {
		t.Fatalf("goroutine error: %v", v)
	}

	sums := sumByCurrency(t, ctx, s)
	if sums[currency] != 0 {
		t.Fatalf("expected %s sum=0, got %d", currency, sums[currency])
	}

	var userTotal int64
	for i, a := range accounts {
		bal, err := s.AccountBalance(ctx, a.ID)
		if err != nil {
			t.Fatalf("AccountBalance(user-%d): %v", i, err)
		}
		if bal.IsNegative() {
			t.Fatalf("user account %d went negative: %d", i, bal.Minor())
		}
		userTotal += bal.Minor()
	}
	if userTotal != totalSeeded {
		t.Fatalf("expected user total=%d, got %d (insufficient=%d, success=%d)",
			totalSeeded, userTotal, insufficient.Load(), successfulXfers.Load())
	}
}
