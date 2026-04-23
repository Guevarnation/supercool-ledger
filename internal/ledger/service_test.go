package ledger

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/guevarnation/supercool-ledger/internal/metrics"
	"github.com/guevarnation/supercool-ledger/internal/money"
)

// fakeStore is a minimal Store used only to exercise Service logic. Each
// method dispatches to a per-test hook if present; otherwise it fails
// loudly so unexpected calls are easy to diagnose.
type fakeStore struct {
	createAccountFn  func(ctx context.Context, in NewAccountInput) (Account, error)
	getAccountFn     func(ctx context.Context, id string) (Account, error)
	accountBalanceFn func(ctx context.Context, id string) (money.Money, error)
	listEntriesFn    func(ctx context.Context, params ListEntriesParams) (ListEntriesResult, error)
	postTransferFn   func(ctx context.Context, in PostTransferInput) (Transfer, error)
	allBalancesFn    func(ctx context.Context) ([]AccountBalanceRow, error)
}

func (f *fakeStore) CreateAccount(ctx context.Context, in NewAccountInput) (Account, error) {
	if f.createAccountFn == nil {
		return Account{}, errors.New("fakeStore: CreateAccount not set")
	}
	return f.createAccountFn(ctx, in)
}

func (f *fakeStore) GetAccount(ctx context.Context, id string) (Account, error) {
	if f.getAccountFn == nil {
		return Account{}, errors.New("fakeStore: GetAccount not set")
	}
	return f.getAccountFn(ctx, id)
}

func (f *fakeStore) AccountBalance(ctx context.Context, id string) (money.Money, error) {
	if f.accountBalanceFn == nil {
		return money.Money{}, errors.New("fakeStore: AccountBalance not set")
	}
	return f.accountBalanceFn(ctx, id)
}

func (f *fakeStore) ListEntries(ctx context.Context, params ListEntriesParams) (ListEntriesResult, error) {
	if f.listEntriesFn == nil {
		return ListEntriesResult{}, errors.New("fakeStore: ListEntries not set")
	}
	return f.listEntriesFn(ctx, params)
}

func (f *fakeStore) PostTransfer(ctx context.Context, in PostTransferInput) (Transfer, error) {
	if f.postTransferFn == nil {
		return Transfer{}, errors.New("fakeStore: PostTransfer not set")
	}
	return f.postTransferFn(ctx, in)
}

func (f *fakeStore) AllBalances(ctx context.Context) ([]AccountBalanceRow, error) {
	if f.allBalancesFn == nil {
		return nil, errors.New("fakeStore: AllBalances not set")
	}
	return f.allBalancesFn(ctx)
}

// Compile-time assertion: *fakeStore satisfies Store.
var _ Store = (*fakeStore)(nil)

func mustMoney(t *testing.T, minor int64, currency string) money.Money {
	t.Helper()
	m, err := money.New(minor, currency)
	if err != nil {
		t.Fatalf("money.New(%d, %q): %v", minor, currency, err)
	}
	return m
}

// newCaller returns a fresh CallerContext with a non-nil OwnerID. Tests that
// care about a specific OwnerID override it after construction.
func newCaller(t *testing.T) (CallerContext, string) {
	t.Helper()
	id := uuid.New()
	return CallerContext{OwnerID: id}, id.String()
}

func newAdmin(t *testing.T) CallerContext {
	t.Helper()
	return CallerContext{OwnerID: uuid.New(), Role: RoleAdmin}
}

// -----------------------------------------------------------------------------
// CreateAccount
// -----------------------------------------------------------------------------

func TestService_CreateAccount(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	type tc struct {
		name    string
		makeIn  func(callerOwner string) NewAccountInput
		admin   bool
		wantErr error
	}

	tests := []tc{
		{
			name:    "empty owner",
			makeIn:  func(_ string) NewAccountInput { return NewAccountInput{OwnerID: "", Currency: "USD", Type: AccountTypeUser} },
			wantErr: ErrInvalidInput,
		},
		{
			name:    "unknown type",
			makeIn:  func(o string) NewAccountInput { return NewAccountInput{OwnerID: o, Currency: "USD", Type: AccountType("admin")} },
			wantErr: ErrInvalidInput,
		},
		{
			name:    "empty type",
			makeIn:  func(o string) NewAccountInput { return NewAccountInput{OwnerID: o, Currency: "USD", Type: ""} },
			wantErr: ErrInvalidInput,
		},
		{
			name:    "invalid currency lowercase",
			makeIn:  func(o string) NewAccountInput { return NewAccountInput{OwnerID: o, Currency: "usd", Type: AccountTypeUser} },
			wantErr: ErrInvalidInput,
		},
		{
			name:    "invalid currency too short",
			makeIn:  func(o string) NewAccountInput { return NewAccountInput{OwnerID: o, Currency: "US", Type: AccountTypeUser} },
			wantErr: ErrInvalidInput,
		},
		{
			name:    "invalid currency empty",
			makeIn:  func(o string) NewAccountInput { return NewAccountInput{OwnerID: o, Currency: "", Type: AccountTypeUser} },
			wantErr: ErrInvalidInput,
		},
		{
			name:    "owner_id mismatch forbidden",
			makeIn:  func(_ string) NewAccountInput { return NewAccountInput{OwnerID: "someone-else", Currency: "USD", Type: AccountTypeUser} },
			wantErr: ErrForbidden,
		},
		{
			name:    "non-admin cannot create system account",
			makeIn:  func(o string) NewAccountInput { return NewAccountInput{OwnerID: o, Currency: "USD", Type: AccountTypeSystem} },
			wantErr: ErrForbidden,
		},
		{
			name:    "happy path user",
			makeIn:  func(o string) NewAccountInput { return NewAccountInput{OwnerID: o, Currency: "USD", Type: AccountTypeUser} },
			wantErr: nil,
		},
		{
			name:    "admin may create system account",
			makeIn:  func(o string) NewAccountInput { return NewAccountInput{OwnerID: o, Currency: "EUR", Type: AccountTypeSystem} },
			admin:   true,
			wantErr: nil,
		},
	}

	for _, c := range tests {
		c := c
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			caller, callerOwner := newCaller(t)
			if c.admin {
				caller.Role = RoleAdmin
			}
			in := c.makeIn(callerOwner)
			var got NewAccountInput
			var called bool
			fs := &fakeStore{
				createAccountFn: func(_ context.Context, in NewAccountInput) (Account, error) {
					called = true
					got = in
					return Account{
						ID:        "acc-1",
						OwnerID:   in.OwnerID,
						Currency:  in.Currency,
						Type:      in.Type,
						CreatedAt: time.Unix(0, 0),
					}, nil
				},
			}
			svc := NewService(fs)
			acc, err := svc.CreateAccount(ctx, caller, in)

			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("err = %v, want errors.Is %v", err, c.wantErr)
				}
				if called {
					t.Fatalf("store should not be called on rejection, got in=%+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if !called {
				t.Fatal("store was not called on happy path")
			}
			if got != in {
				t.Fatalf("store received %+v, want %+v", got, in)
			}
			if acc.ID != "acc-1" {
				t.Fatalf("returned account ID = %q, want %q", acc.ID, "acc-1")
			}
		})
	}
}

func TestService_RejectsNilUUIDOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fs := &fakeStore{} // should never be called
	svc := NewService(fs)

	nilCaller := CallerContext{OwnerID: uuid.Nil}
	if _, err := svc.CreateAccount(ctx, nilCaller, NewAccountInput{OwnerID: "x", Currency: "USD", Type: AccountTypeUser}); !errors.Is(err, ErrNilUUIDOwner) {
		t.Fatalf("CreateAccount: want ErrNilUUIDOwner, got %v", err)
	}
	if _, err := svc.GetAccount(ctx, nilCaller, "x"); !errors.Is(err, ErrNilUUIDOwner) {
		t.Fatalf("GetAccount: want ErrNilUUIDOwner, got %v", err)
	}
	if _, err := svc.GetBalance(ctx, nilCaller, "x"); !errors.Is(err, ErrNilUUIDOwner) {
		t.Fatalf("GetBalance: want ErrNilUUIDOwner, got %v", err)
	}
	if _, err := svc.ListTransactions(ctx, ListTransactionsInput{Caller: nilCaller, AccountID: "x"}); !errors.Is(err, ErrNilUUIDOwner) {
		t.Fatalf("ListTransactions: want ErrNilUUIDOwner, got %v", err)
	}
	if _, err := svc.Transfer(ctx, nilCaller, []byte("{}"), PostTransferInput{}); !errors.Is(err, ErrNilUUIDOwner) {
		t.Fatalf("Transfer: want ErrNilUUIDOwner, got %v", err)
	}
	if _, err := svc.Deposit(ctx, nilCaller, []byte("{}"), DepositInput{}); !errors.Is(err, ErrNilUUIDOwner) {
		t.Fatalf("Deposit: want ErrNilUUIDOwner, got %v", err)
	}
	if _, err := svc.Withdraw(ctx, nilCaller, []byte("{}"), WithdrawInput{}); !errors.Is(err, ErrNilUUIDOwner) {
		t.Fatalf("Withdraw: want ErrNilUUIDOwner, got %v", err)
	}
	if _, err := svc.Reconcile(ctx, nilCaller); !errors.Is(err, ErrNilUUIDOwner) {
		t.Fatalf("Reconcile: want ErrNilUUIDOwner, got %v", err)
	}
}

// -----------------------------------------------------------------------------
// Transfer — validation + canonicalization + cross-currency check
// -----------------------------------------------------------------------------

func TestService_Transfer_Validation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	usd10 := mustMoney(t, 1000, "USD")
	usd0 := mustMoney(t, 0, "USD")
	usdNeg := mustMoney(t, -1, "USD")

	caller, ownerOK := newCaller(t)

	// Accounts for the happy path + same-currency check. FromAccountID="a",
	// ToAccountID="b", both owned by caller, both USD.
	accts := map[string]Account{
		"a": {ID: "a", OwnerID: ownerOK, Currency: "USD", Type: AccountTypeUser},
		"b": {ID: "b", OwnerID: ownerOK, Currency: "USD", Type: AccountTypeUser},
	}

	tests := []struct {
		name    string
		in      PostTransferInput
		wantErr error
	}{
		{
			name:    "empty idempotency key",
			in:      PostTransferInput{IdempotencyKey: "", FromAccountID: "a", ToAccountID: "b", Amount: usd10},
			wantErr: ErrInvalidInput,
		},
		{
			name:    "idempotency key too long",
			in:      PostTransferInput{IdempotencyKey: strings.Repeat("k", 129), FromAccountID: "a", ToAccountID: "b", Amount: usd10},
			wantErr: ErrInvalidInput,
		},
		{
			name:    "empty from account",
			in:      PostTransferInput{IdempotencyKey: "k", FromAccountID: "", ToAccountID: "b", Amount: usd10},
			wantErr: ErrInvalidInput,
		},
		{
			name:    "empty to account",
			in:      PostTransferInput{IdempotencyKey: "k", FromAccountID: "a", ToAccountID: "", Amount: usd10},
			wantErr: ErrInvalidInput,
		},
		{
			name:    "self transfer",
			in:      PostTransferInput{IdempotencyKey: "k", FromAccountID: "a", ToAccountID: "a", Amount: usd10},
			wantErr: ErrSelfTransfer,
		},
		{
			name:    "zero amount",
			in:      PostTransferInput{IdempotencyKey: "k", FromAccountID: "a", ToAccountID: "b", Amount: usd0},
			wantErr: ErrInvalidAmount,
		},
		{
			name:    "negative amount",
			in:      PostTransferInput{IdempotencyKey: "k", FromAccountID: "a", ToAccountID: "b", Amount: usdNeg},
			wantErr: ErrInvalidAmount,
		},
		{
			name:    "happy path reaches store",
			in:      PostTransferInput{IdempotencyKey: strings.Repeat("k", 128), FromAccountID: "a", ToAccountID: "b", Amount: usd10},
			wantErr: nil,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var called bool
			fs := &fakeStore{
				getAccountFn: func(_ context.Context, id string) (Account, error) {
					if a, ok := accts[id]; ok {
						return a, nil
					}
					return Account{}, ErrAccountNotFound
				},
				postTransferFn: func(_ context.Context, in PostTransferInput) (Transfer, error) {
					called = true
					return Transfer{ID: "t-1", IdempotencyKey: in.IdempotencyKey}, nil
				},
			}
			svc := NewService(fs)
			_, err := svc.Transfer(ctx, caller, []byte(`{}`), tc.in)

			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want errors.Is %v", err, tc.wantErr)
				}
				if called {
					t.Fatal("store should not be called on validation failure")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if !called {
				t.Fatal("store was not called when input was valid")
			}
		})
	}
}

func TestService_Transfer_CanonicalizesRequestBody(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	caller, owner := newCaller(t)

	accts := map[string]Account{
		"a": {ID: "a", OwnerID: owner, Currency: "USD", Type: AccountTypeUser},
		"b": {ID: "b", OwnerID: owner, Currency: "USD", Type: AccountTypeUser},
	}

	var gotBody []byte
	fs := &fakeStore{
		getAccountFn: func(_ context.Context, id string) (Account, error) {
			if a, ok := accts[id]; ok {
				return a, nil
			}
			return Account{}, ErrAccountNotFound
		},
		postTransferFn: func(_ context.Context, in PostTransferInput) (Transfer, error) {
			gotBody = in.RequestBody
			return Transfer{ID: "t-1"}, nil
		},
	}
	svc := NewService(fs)

	// Non-canonical input: unsorted keys, whitespace.
	raw := []byte(`{  "to_account_id"  :  "b" ,  "from_account_id" : "a" , "amount" : 100 }`)
	if _, err := svc.Transfer(ctx, caller, raw, PostTransferInput{
		IdempotencyKey: "k",
		FromAccountID:  "a",
		ToAccountID:    "b",
		Amount:         mustMoney(t, 100, "USD"),
	}); err != nil {
		t.Fatalf("Transfer: %v", err)
	}

	// Must parse and have sorted keys.
	var decoded map[string]any
	if err := json.Unmarshal(gotBody, &decoded); err != nil {
		t.Fatalf("stored body is not valid JSON: %v", err)
	}
	// Canonical output from Go's json.Marshal on map[string]any sorts keys.
	// amount_minor key order must be lexicographic: amount, from_account_id, to_account_id.
	if !bytes.Equal(gotBody, []byte(`{"amount":100,"from_account_id":"a","to_account_id":"b"}`)) {
		t.Fatalf("expected canonical sorted-key body, got %s", string(gotBody))
	}
}

func TestService_Transfer_CrossCurrencyRejected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	caller, owner := newCaller(t)

	accts := map[string]Account{
		"a": {ID: "a", OwnerID: owner, Currency: "USD", Type: AccountTypeUser},
		"b": {ID: "b", OwnerID: owner, Currency: "EUR", Type: AccountTypeUser},
	}
	fs := &fakeStore{
		getAccountFn: func(_ context.Context, id string) (Account, error) {
			if a, ok := accts[id]; ok {
				return a, nil
			}
			return Account{}, ErrAccountNotFound
		},
		postTransferFn: func(_ context.Context, _ PostTransferInput) (Transfer, error) {
			t.Fatal("store should not be called")
			return Transfer{}, nil
		},
	}
	svc := NewService(fs)
	_, err := svc.Transfer(ctx, caller, []byte(`{}`), PostTransferInput{
		IdempotencyKey: "k",
		FromAccountID:  "a",
		ToAccountID:    "b",
		Amount:         mustMoney(t, 100, "USD"),
	})
	if !errors.Is(err, ErrAccountCurrencyMismatch) {
		t.Fatalf("want ErrAccountCurrencyMismatch, got %v", err)
	}
}

func TestService_Transfer_ForbiddenWhenNotOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	caller, _ := newCaller(t)

	accts := map[string]Account{
		"a": {ID: "a", OwnerID: "someone-else", Currency: "USD", Type: AccountTypeUser},
		"b": {ID: "b", OwnerID: caller.OwnerID.String(), Currency: "USD", Type: AccountTypeUser},
	}
	fs := &fakeStore{
		getAccountFn: func(_ context.Context, id string) (Account, error) {
			if a, ok := accts[id]; ok {
				return a, nil
			}
			return Account{}, ErrAccountNotFound
		},
	}
	svc := NewService(fs)
	_, err := svc.Transfer(ctx, caller, []byte(`{}`), PostTransferInput{
		IdempotencyKey: "k",
		FromAccountID:  "a",
		ToAccountID:    "b",
		Amount:         mustMoney(t, 100, "USD"),
	})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("want ErrForbidden, got %v", err)
	}
}

// -----------------------------------------------------------------------------
// Transfer — delegation and error propagation
// -----------------------------------------------------------------------------

func TestService_Transfer_DelegatesAndPropagates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	caller, owner := newCaller(t)

	accts := map[string]Account{
		"a": {ID: "a", OwnerID: owner, Currency: "USD", Type: AccountTypeUser},
		"b": {ID: "b", OwnerID: owner, Currency: "USD", Type: AccountTypeUser},
	}

	amt := mustMoney(t, 500, "USD")
	validIn := PostTransferInput{
		IdempotencyKey: "key-1",
		FromAccountID:  "a",
		ToAccountID:    "b",
		Amount:         amt,
	}

	getAccount := func(_ context.Context, id string) (Account, error) {
		if a, ok := accts[id]; ok {
			return a, nil
		}
		return Account{}, ErrAccountNotFound
	}

	t.Run("happy path returns store transfer", func(t *testing.T) {
		t.Parallel()
		posted := time.Unix(1700000000, 0)
		want := Transfer{
			ID:             "t-xyz",
			IdempotencyKey: validIn.IdempotencyKey,
			Currency:       "USD",
			CreatedAt:      posted,
			Entries: []Entry{
				{ID: "e1", TransferID: "t-xyz", AccountID: "a", Direction: DirectionDebit, Amount: amt},
				{ID: "e2", TransferID: "t-xyz", AccountID: "b", Direction: DirectionCredit, Amount: amt},
			},
		}
		var gotIn PostTransferInput
		fs := &fakeStore{
			getAccountFn: getAccount,
			postTransferFn: func(_ context.Context, in PostTransferInput) (Transfer, error) {
				gotIn = in
				return want, nil
			},
		}
		svc := NewService(fs)
		got, err := svc.Transfer(ctx, caller, []byte(`{}`), validIn)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if gotIn.IdempotencyKey != validIn.IdempotencyKey || gotIn.FromAccountID != validIn.FromAccountID ||
			gotIn.ToAccountID != validIn.ToAccountID {
			t.Fatalf("store received %+v, want fields from %+v", gotIn, validIn)
		}
		if len(gotIn.RequestBody) == 0 {
			t.Fatal("store did not receive canonical RequestBody")
		}
		if got.ID != want.ID || got.Currency != want.Currency || len(got.Entries) != 2 {
			t.Fatalf("returned transfer = %+v, want %+v", got, want)
		}
	})

	t.Run("propagates insufficient funds", func(t *testing.T) {
		t.Parallel()
		fs := &fakeStore{
			getAccountFn: getAccount,
			postTransferFn: func(_ context.Context, _ PostTransferInput) (Transfer, error) {
				return Transfer{}, ErrInsufficientFunds
			},
		}
		svc := NewService(fs)
		_, err := svc.Transfer(ctx, caller, []byte(`{}`), validIn)
		if !errors.Is(err, ErrInsufficientFunds) {
			t.Fatalf("err = %v, want errors.Is ErrInsufficientFunds", err)
		}
	})

	t.Run("propagates idempotency conflict", func(t *testing.T) {
		t.Parallel()
		fs := &fakeStore{
			getAccountFn: getAccount,
			postTransferFn: func(_ context.Context, _ PostTransferInput) (Transfer, error) {
				return Transfer{}, ErrIdempotencyConflict
			},
		}
		svc := NewService(fs)
		_, err := svc.Transfer(ctx, caller, []byte(`{}`), validIn)
		if !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("err = %v, want errors.Is ErrIdempotencyConflict", err)
		}
	})

	t.Run("propagates arbitrary wrapped error", func(t *testing.T) {
		t.Parallel()
		sentinel := errors.New("boom")
		fs := &fakeStore{
			getAccountFn: getAccount,
			postTransferFn: func(_ context.Context, _ PostTransferInput) (Transfer, error) {
				return Transfer{}, fmt.Errorf("wrapped: %w", sentinel)
			},
		}
		svc := NewService(fs)
		_, err := svc.Transfer(ctx, caller, []byte(`{}`), validIn)
		if !errors.Is(err, sentinel) {
			t.Fatalf("err = %v, want errors.Is sentinel", err)
		}
	})
}

// -----------------------------------------------------------------------------
// ListTransactions — defaults, caps, and ownership
// -----------------------------------------------------------------------------

func TestService_ListTransactions_Defaults(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	caller, owner := newCaller(t)

	tests := []struct {
		name      string
		limitIn   int
		wantLimit int
	}{
		{name: "zero limit -> 50", limitIn: 0, wantLimit: 50},
		{name: "negative limit -> 50", limitIn: -10, wantLimit: 50},
		{name: "limit over cap -> 200", limitIn: 10000, wantLimit: 200},
		{name: "limit exactly 200 preserved", limitIn: 200, wantLimit: 200},
		{name: "limit under cap preserved", limitIn: 25, wantLimit: 25},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var gotParams ListEntriesParams
			fs := &fakeStore{
				getAccountFn: func(_ context.Context, id string) (Account, error) {
					return Account{ID: id, OwnerID: owner, Currency: "USD", Type: AccountTypeUser}, nil
				},
				listEntriesFn: func(_ context.Context, params ListEntriesParams) (ListEntriesResult, error) {
					gotParams = params
					return ListEntriesResult{Entries: []Entry{}}, nil
				},
			}
			svc := NewService(fs)
			_, err := svc.ListTransactions(ctx, ListTransactionsInput{
				Caller:    caller,
				AccountID: "acct-1",
				Limit:     tc.limitIn,
			})
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if gotParams.AccountID != "acct-1" {
				t.Fatalf("accountID passthrough = %q, want %q", gotParams.AccountID, "acct-1")
			}
			if gotParams.Limit != tc.wantLimit {
				t.Fatalf("limit = %d, want %d", gotParams.Limit, tc.wantLimit)
			}
			if gotParams.After != nil {
				t.Fatalf("expected nil After on first page, got %+v", gotParams.After)
			}
		})
	}
}

func TestService_ListTransactions_MalformedCursor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	caller, owner := newCaller(t)
	fs := &fakeStore{
		getAccountFn: func(_ context.Context, id string) (Account, error) {
			return Account{ID: id, OwnerID: owner, Currency: "USD", Type: AccountTypeUser}, nil
		},
		listEntriesFn: func(_ context.Context, _ ListEntriesParams) (ListEntriesResult, error) {
			t.Fatal("store must not be called on malformed cursor")
			return ListEntriesResult{}, nil
		},
	}
	svc := NewService(fs)
	// Empty string is "first page", so it's NOT in the negative set.
	cases := []string{
		"!!!not-base64!!!",
		// base64-valid payload missing the '|' separator
		base64.RawURLEncoding.EncodeToString([]byte("no-separator")),
		// base64-valid, has separator, but the timestamp is unparseable
		base64.RawURLEncoding.EncodeToString([]byte("not-a-time|some-id")),
	}
	for _, c := range cases {
		c := c
		t.Run(c, func(t *testing.T) {
			t.Parallel()
			_, err := svc.ListTransactions(ctx, ListTransactionsInput{
				Caller:    caller,
				AccountID: "acct-1",
				Cursor:    c,
			})
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("want ErrInvalidInput for cursor %q, got %v", c, err)
			}
		})
	}
}

func TestEntryCursor_RoundTrip(t *testing.T) {
	t.Parallel()
	ts := time.Date(2025, 6, 1, 12, 34, 56, 789_000_000, time.UTC)
	id := "abc123"
	enc := EncodeEntryCursor(EntryCursor{CreatedAt: ts, ID: id})
	got, err := DecodeEntryCursor(enc)
	if err != nil {
		t.Fatalf("DecodeEntryCursor(%q): %v", enc, err)
	}
	if !got.CreatedAt.Equal(ts) || got.ID != id {
		t.Fatalf("round-trip lost data: got %+v, want time=%s id=%q", got, ts, id)
	}
}

// -----------------------------------------------------------------------------
// Reconcile
// -----------------------------------------------------------------------------

func TestService_Reconcile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	admin := newAdmin(t)

	tests := []struct {
		name       string
		rows       []AccountBalanceRow
		storeErr   error
		wantStatus ReconcileStatus
		wantDrift  int
		wantErr    bool
	}{
		{
			name:       "no accounts is balanced",
			rows:       nil,
			wantStatus: ReconcileStatusBalanced,
		},
		{
			name: "balanced across two currencies",
			rows: []AccountBalanceRow{
				{AccountID: "s-usd", OwnerID: "sys", Currency: "USD", BalanceMinor: -100},
				{AccountID: "u-usd", OwnerID: "a", Currency: "USD", BalanceMinor: 100},
				{AccountID: "s-eur", OwnerID: "sys", Currency: "EUR", BalanceMinor: -50},
				{AccountID: "u-eur", OwnerID: "b", Currency: "EUR", BalanceMinor: 50},
			},
			wantStatus: ReconcileStatusBalanced,
		},
		{
			name: "drift in one currency reports detail",
			rows: []AccountBalanceRow{
				{AccountID: "s", OwnerID: "sys", Currency: "USD", BalanceMinor: -100},
				{AccountID: "u", OwnerID: "a", Currency: "USD", BalanceMinor: 99},
			},
			wantStatus: ReconcileStatusDrift,
			wantDrift:  2,
		},
		{
			name:     "store error propagates",
			storeErr: errors.New("db down"),
			wantErr:  true,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fs := &fakeStore{
				allBalancesFn: func(_ context.Context) ([]AccountBalanceRow, error) {
					if tc.storeErr != nil {
						return nil, tc.storeErr
					}
					return tc.rows, nil
				},
			}
			svc := NewService(fs)
			res, err := svc.Reconcile(ctx, admin)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if res.Status != tc.wantStatus {
				t.Fatalf("status = %v, want %v", res.Status, tc.wantStatus)
			}
			if len(res.DriftDetail) != tc.wantDrift {
				t.Fatalf("drift entries = %d, want %d (%+v)", len(res.DriftDetail), tc.wantDrift, res.DriftDetail)
			}
		})
	}
}

func TestService_Reconcile_RequiresAdmin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fs := &fakeStore{
		allBalancesFn: func(_ context.Context) ([]AccountBalanceRow, error) {
			t.Fatal("store should not be called for non-admin")
			return nil, nil
		},
	}
	svc := NewService(fs)
	caller, _ := newCaller(t)
	if _, err := svc.Reconcile(ctx, caller); !errors.Is(err, ErrForbidden) {
		t.Fatalf("want ErrForbidden, got %v", err)
	}
}

// -----------------------------------------------------------------------------
// Deposit / Withdraw
// -----------------------------------------------------------------------------

func TestService_Deposit_UsesCashInSystemAccount(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	caller, owner := newCaller(t)

	accts := map[string]Account{
		"u": {ID: "u", OwnerID: owner, Currency: "USD", Type: AccountTypeUser},
		CashInUSDID: {
			ID: CashInUSDID, OwnerID: uuid.Nil.String(), Currency: "USD", Type: AccountTypeSystem,
		},
	}
	var gotIn PostTransferInput
	fs := &fakeStore{
		getAccountFn: func(_ context.Context, id string) (Account, error) {
			if a, ok := accts[id]; ok {
				return a, nil
			}
			return Account{}, ErrAccountNotFound
		},
		postTransferFn: func(_ context.Context, in PostTransferInput) (Transfer, error) {
			gotIn = in
			return Transfer{ID: "t-dep"}, nil
		},
	}
	svc := NewService(fs)
	if _, err := svc.Deposit(ctx, caller, []byte(`{"amount_minor":500}`), DepositInput{
		IdempotencyKey: "d-1",
		ToAccountID:    "u",
		Amount:         mustMoney(t, 500, "USD"),
	}); err != nil {
		t.Fatalf("Deposit: %v", err)
	}
	if gotIn.FromAccountID != CashInUSDID {
		t.Fatalf("expected FromAccountID=cash_in_USD, got %q", gotIn.FromAccountID)
	}
	if gotIn.ToAccountID != "u" {
		t.Fatalf("expected ToAccountID=u, got %q", gotIn.ToAccountID)
	}
	if len(gotIn.RequestBody) == 0 {
		t.Fatal("expected canonical RequestBody on store call")
	}
}

func TestService_Withdraw_UsesCashOutSystemAccount(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	caller, owner := newCaller(t)

	accts := map[string]Account{
		"u": {ID: "u", OwnerID: owner, Currency: "USD", Type: AccountTypeUser},
		CashOutUSDID: {
			ID: CashOutUSDID, OwnerID: uuid.Nil.String(), Currency: "USD", Type: AccountTypeSystem,
		},
	}
	var gotIn PostTransferInput
	fs := &fakeStore{
		getAccountFn: func(_ context.Context, id string) (Account, error) {
			if a, ok := accts[id]; ok {
				return a, nil
			}
			return Account{}, ErrAccountNotFound
		},
		postTransferFn: func(_ context.Context, in PostTransferInput) (Transfer, error) {
			gotIn = in
			return Transfer{ID: "t-wd"}, nil
		},
	}
	svc := NewService(fs)
	if _, err := svc.Withdraw(ctx, caller, []byte(`{"amount_minor":100}`), WithdrawInput{
		IdempotencyKey: "w-1",
		FromAccountID:  "u",
		Amount:         mustMoney(t, 100, "USD"),
	}); err != nil {
		t.Fatalf("Withdraw: %v", err)
	}
	if gotIn.FromAccountID != "u" {
		t.Fatalf("expected FromAccountID=u, got %q", gotIn.FromAccountID)
	}
	if gotIn.ToAccountID != CashOutUSDID {
		t.Fatalf("expected ToAccountID=cash_out_USD, got %q", gotIn.ToAccountID)
	}
}

func TestService_Deposit_UnsupportedCurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	caller, owner := newCaller(t)

	accts := map[string]Account{
		"u": {ID: "u", OwnerID: owner, Currency: "EUR", Type: AccountTypeUser},
	}
	fs := &fakeStore{
		getAccountFn: func(_ context.Context, id string) (Account, error) {
			if a, ok := accts[id]; ok {
				return a, nil
			}
			return Account{}, ErrAccountNotFound
		},
		postTransferFn: func(_ context.Context, _ PostTransferInput) (Transfer, error) {
			t.Fatal("store should not be called")
			return Transfer{}, nil
		},
	}
	svc := NewService(fs)
	_, err := svc.Deposit(ctx, caller, []byte(`{}`), DepositInput{
		IdempotencyKey: "d-1",
		ToAccountID:    "u",
		Amount:         mustMoney(t, 500, "EUR"),
	})
	if !errors.Is(err, ErrSystemAccountNotFound) {
		t.Fatalf("want ErrSystemAccountNotFound, got %v", err)
	}
}

// -----------------------------------------------------------------------------
// NewID — v4 UUID format
// -----------------------------------------------------------------------------

func TestNewID_Format(t *testing.T) {
	t.Parallel()

	isHex := func(r byte) bool {
		return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')
	}

	validate := func(t *testing.T, id string) {
		t.Helper()
		if len(id) != 36 {
			t.Fatalf("id %q length = %d, want 36", id, len(id))
		}
		for _, pos := range []int{8, 13, 18, 23} {
			if id[pos] != '-' {
				t.Fatalf("id %q: expected '-' at position %d, got %q", id, pos, id[pos])
			}
		}
		for i := 0; i < 36; i++ {
			if i == 8 || i == 13 || i == 18 || i == 23 {
				continue
			}
			if !isHex(id[i]) {
				t.Fatalf("id %q: non-hex char %q at position %d", id, id[i], i)
			}
		}
		if id[14] != '4' {
			t.Fatalf("id %q: version char at position 14 = %q, want '4'", id, id[14])
		}
		switch id[19] {
		case '8', '9', 'a', 'b':
		default:
			t.Fatalf("id %q: variant char at position 19 = %q, want one of 8/9/a/b", id, id[19])
		}
	}

	const n = 1000
	seen := make(map[string]struct{}, n)
	for i := 0; i < n; i++ {
		id := NewID()
		validate(t, id)
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate id at iter %d: %q", i, id)
		}
		seen[id] = struct{}{}
	}
	if len(seen) != n {
		t.Fatalf("got %d unique ids, want %d", len(seen), n)
	}
}

// -----------------------------------------------------------------------------
// CanonicalJSON — lean coverage of sorted-key behavior
// -----------------------------------------------------------------------------

func TestCanonicalJSON_SortsKeys(t *testing.T) {
	t.Parallel()

	raw := []byte(`{  "b" : 2, "a":1  , "c": 3 }`)
	got, err := CanonicalJSON(raw)
	if err != nil {
		t.Fatalf("CanonicalJSON: %v", err)
	}
	want := []byte(`{"a":1,"b":2,"c":3}`)
	if !bytes.Equal(got, want) {
		t.Fatalf("got %s, want %s", string(got), string(want))
	}

	// Same logical content but reordered keys must canonicalize to equal bytes.
	other, err := CanonicalJSON([]byte(`{"c":3,"a":1,"b":2}`))
	if err != nil {
		t.Fatalf("CanonicalJSON: %v", err)
	}
	if !bytes.Equal(got, other) {
		t.Fatalf("canonicalization not stable: %s vs %s", string(got), string(other))
	}
}

func TestCanonicalJSON_RejectsMalformed(t *testing.T) {
	t.Parallel()

	if _, err := CanonicalJSON([]byte(`{not json`)); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("want ErrInvalidInput, got %v", err)
	}
}

// -----------------------------------------------------------------------------
// Metrics — ledger_transfer_outcomes_total, ledger_reconciliation_last_status
// -----------------------------------------------------------------------------

// metricsScrape dumps a Registry to a string. The assertions below are
// substring-based, so the exact whitespace doesn't matter.
func metricsScrape(t *testing.T, reg *metrics.Registry) string {
	t.Helper()
	var buf bytes.Buffer
	if _, err := reg.WriteTo(&buf); err != nil {
		t.Fatalf("metrics.WriteTo: %v", err)
	}
	return buf.String()
}

func TestService_TransferMetrics_Success(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	reg := metrics.NewRegistry()
	caller, owner := newCaller(t)

	accts := map[string]Account{
		"a": {ID: "a", OwnerID: owner, Currency: "USD", Type: AccountTypeUser},
		"b": {ID: "b", OwnerID: owner, Currency: "USD", Type: AccountTypeUser},
	}
	fs := &fakeStore{
		getAccountFn: func(_ context.Context, id string) (Account, error) {
			if a, ok := accts[id]; ok {
				return a, nil
			}
			return Account{}, ErrAccountNotFound
		},
		postTransferFn: func(_ context.Context, in PostTransferInput) (Transfer, error) {
			// CreatedAt set to "now" — not a replay.
			return Transfer{ID: "t-1", IdempotencyKey: in.IdempotencyKey, CreatedAt: time.Now()}, nil
		},
	}
	svc := NewService(fs, WithMetrics(reg))
	_, err := svc.Transfer(ctx, caller, []byte(`{}`), PostTransferInput{
		IdempotencyKey: "k",
		FromAccountID:  "a",
		ToAccountID:    "b",
		Amount:         mustMoney(t, 100, "USD"),
	})
	if err != nil {
		t.Fatalf("Transfer: %v", err)
	}
	got := metricsScrape(t, reg)
	if !strings.Contains(got, `ledger_transfer_outcomes_total{outcome="success"} 1`) {
		t.Fatalf("expected success sample, got:\n%s", got)
	}
}

func TestService_TransferMetrics_Failure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	reg := metrics.NewRegistry()
	caller, owner := newCaller(t)

	accts := map[string]Account{
		"a": {ID: "a", OwnerID: owner, Currency: "USD", Type: AccountTypeUser},
		"b": {ID: "b", OwnerID: owner, Currency: "USD", Type: AccountTypeUser},
	}
	fs := &fakeStore{
		getAccountFn: func(_ context.Context, id string) (Account, error) {
			if a, ok := accts[id]; ok {
				return a, nil
			}
			return Account{}, ErrAccountNotFound
		},
		postTransferFn: func(_ context.Context, _ PostTransferInput) (Transfer, error) {
			return Transfer{}, ErrInsufficientFunds
		},
	}
	svc := NewService(fs, WithMetrics(reg))
	_, err := svc.Transfer(ctx, caller, []byte(`{}`), PostTransferInput{
		IdempotencyKey: "k",
		FromAccountID:  "a",
		ToAccountID:    "b",
		Amount:         mustMoney(t, 100, "USD"),
	})
	if !errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("err = %v, want ErrInsufficientFunds", err)
	}
	got := metricsScrape(t, reg)
	if !strings.Contains(got, `ledger_transfer_outcomes_total{outcome="failure"} 1`) {
		t.Fatalf("expected failure sample, got:\n%s", got)
	}
}

func TestService_TransferMetrics_IdempotencyReplay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	reg := metrics.NewRegistry()
	caller, owner := newCaller(t)

	accts := map[string]Account{
		"a": {ID: "a", OwnerID: owner, Currency: "USD", Type: AccountTypeUser},
		"b": {ID: "b", OwnerID: owner, Currency: "USD", Type: AccountTypeUser},
	}
	// Store returns a Transfer whose CreatedAt is well before `start` — the
	// replay heuristic (CreatedAt < start - replayTolerance) flags it.
	oldCreated := time.Now().Add(-1 * time.Hour)
	fs := &fakeStore{
		getAccountFn: func(_ context.Context, id string) (Account, error) {
			if a, ok := accts[id]; ok {
				return a, nil
			}
			return Account{}, ErrAccountNotFound
		},
		postTransferFn: func(_ context.Context, in PostTransferInput) (Transfer, error) {
			return Transfer{ID: "t-old", IdempotencyKey: in.IdempotencyKey, CreatedAt: oldCreated}, nil
		},
	}
	svc := NewService(fs, WithMetrics(reg))
	if _, err := svc.Transfer(ctx, caller, []byte(`{}`), PostTransferInput{
		IdempotencyKey: "k",
		FromAccountID:  "a",
		ToAccountID:    "b",
		Amount:         mustMoney(t, 100, "USD"),
	}); err != nil {
		t.Fatalf("Transfer: %v", err)
	}
	got := metricsScrape(t, reg)
	if !strings.Contains(got, `ledger_transfer_outcomes_total{outcome="idempotency_replay"} 1`) {
		t.Fatalf("expected replay sample, got:\n%s", got)
	}
}

func TestService_ReconcileMetrics_HealthyGaugeIs1(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	reg := metrics.NewRegistry()
	admin := newAdmin(t)

	fs := &fakeStore{
		allBalancesFn: func(_ context.Context) ([]AccountBalanceRow, error) {
			// Sums to zero per currency → balanced.
			return []AccountBalanceRow{
				{AccountID: "s", OwnerID: "sys", Currency: "USD", BalanceMinor: -100},
				{AccountID: "u", OwnerID: "a", Currency: "USD", BalanceMinor: 100},
			}, nil
		},
	}
	svc := NewService(fs, WithMetrics(reg))
	if _, err := svc.Reconcile(ctx, admin); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	got := metricsScrape(t, reg)
	if !strings.Contains(got, "ledger_reconciliation_last_status 1\n") {
		t.Fatalf("expected gauge=1, got:\n%s", got)
	}
}

func TestService_ReconcileMetrics_DriftGaugeIs0(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	reg := metrics.NewRegistry()
	admin := newAdmin(t)

	fs := &fakeStore{
		allBalancesFn: func(_ context.Context) ([]AccountBalanceRow, error) {
			// Sums to 99, not 0 — drift.
			return []AccountBalanceRow{
				{AccountID: "s", OwnerID: "sys", Currency: "USD", BalanceMinor: -100},
				{AccountID: "u", OwnerID: "a", Currency: "USD", BalanceMinor: 199},
			}, nil
		},
	}
	svc := NewService(fs, WithMetrics(reg))
	rep, err := svc.Reconcile(ctx, admin)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if rep.Status != ReconcileStatusDrift {
		t.Fatalf("status = %v, want drift", rep.Status)
	}
	got := metricsScrape(t, reg)
	if !strings.Contains(got, "ledger_reconciliation_last_status 0\n") {
		t.Fatalf("expected gauge=0, got:\n%s", got)
	}
}
