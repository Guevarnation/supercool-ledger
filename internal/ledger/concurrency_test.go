package ledger_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/guevarnation/supercool-ledger/internal/ledger"
	"github.com/guevarnation/supercool-ledger/internal/money"
	"github.com/guevarnation/supercool-ledger/internal/storage/memory"
)

// TestService_ConcurrencyStress is the empirical proof that the ledger's
// locking strategy works end-to-end through the Service layer.
//
// Per DESIGN.md §10 item 3: spin up ~200 goroutines performing random
// transfers among ~20 accounts, seeded from known opening balances. After
// all goroutines complete, the sum of user-account balances must equal the
// net of deposits minus withdrawals, and reconciliation must pass. Here the
// stress phase does zero deposits/withdrawals, so the expected user total
// is identical to what was seeded — a strictly stronger invariant that
// catches the same class of bugs (and any drift introduced by lost updates,
// torn reads, or deadlock-recovery races through the service boundary).
//
// An equivalent store-level torture test lives in internal/storage/storagetest.
// This version exercises ledger.Service, so its validation, ownership checks,
// and canonicalization paths are included in the contention surface.
//
// This test lives in package ledger_test (not ledger) because the memory
// store imports ledger; an internal test in package ledger that imported
// memory would form a cycle. The black-box vantage is what the spec asks
// for anyway — exercise the public Service API, not package internals.
func TestService_ConcurrencyStress(t *testing.T) {
	t.Parallel()

	const (
		currency       = "USD"
		numAccounts    = 20
		numGoroutines  = 200
		opsPerGoro     = 25
		seedPerAccount = int64(1_000_000) // $10,000 in minor units
		maxTransferAmt = 500              // [1, 500] minor units per op
		overallTimeout = 30 * time.Second
	)

	ctx, cancel := context.WithTimeout(context.Background(), overallTimeout)
	defer cancel()

	store := memory.New()
	svc := ledger.NewService(store)

	// A single admin caller drives the whole test. Admins bypass per-account
	// ownership checks, which lets us create the system account, seed user
	// accounts from it, and move funds between user accounts owned by
	// unrelated users — the randomness in the stress phase assumes any
	// pair is transferable. Production flows would route each call through
	// its owning caller; here we're testing the Store's lock/commit path
	// through the Service, not the authz surface.
	admin := ledger.CallerContext{OwnerID: uuid.New(), Role: ledger.RoleAdmin}

	// One system account (owner = nil UUID per DESIGN.md §4). Created via
	// Service to exercise the same path a real admin-provisioning call
	// would take.
	sys, err := svc.CreateAccount(ctx, admin, ledger.NewAccountInput{
		OwnerID:  uuid.Nil.String(),
		Currency: currency,
		Type:     ledger.AccountTypeSystem,
	})
	if err != nil {
		t.Fatalf("create system account: %v", err)
	}

	// 20 user accounts, each with its own owner UUID.
	accounts := make([]ledger.Account, numAccounts)
	for i := range accounts {
		a, err := svc.CreateAccount(ctx, admin, ledger.NewAccountInput{
			OwnerID:  uuid.NewString(),
			Currency: currency,
			Type:     ledger.AccountTypeUser,
		})
		if err != nil {
			t.Fatalf("create user account %d: %v", i, err)
		}
		accounts[i] = a
	}

	// Seed opening balances: system -> each user account for seedPerAccount.
	// System accounts are permitted to go negative (DESIGN.md §4), so this
	// bypasses the sufficient-funds check.
	seed, err := money.New(seedPerAccount, currency)
	if err != nil {
		t.Fatalf("money.New(seed): %v", err)
	}
	for i, a := range accounts {
		key := fmt.Sprintf("seed-%d", i)
		body := []byte(fmt.Sprintf(
			`{"idempotency_key":%q,"from_account_id":%q,"to_account_id":%q,"amount_minor":%d,"currency":%q}`,
			key, sys.ID, a.ID, seedPerAccount, currency,
		))
		if _, err := svc.Transfer(ctx, admin, body, ledger.PostTransferInput{
			IdempotencyKey: key,
			FromAccountID:  sys.ID,
			ToAccountID:    a.ID,
			Amount:         seed,
		}); err != nil {
			t.Fatalf("seed transfer %d: %v", i, err)
		}
	}
	totalSeeded := seedPerAccount * int64(numAccounts)

	// Stress phase: 200 goroutines x 25 ops = 5000 user-to-user attempts.
	// Each goroutine owns its own *rand.Rand so we avoid contention on the
	// global rand and keep failures reproducible from the seed formula.
	var (
		wg           sync.WaitGroup
		firstErr     atomic.Value // holds error; first non-benign failure wins
		successCount atomic.Int64
		insuffCount  atomic.Int64
	)
	recordErr := func(err error) {
		// Store only the first unexpected error; subsequent unexpected
		// errors from other goroutines are dropped.
		firstErr.CompareAndSwap(nil, err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for g := 0; g < numGoroutines; g++ {
			g := g
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := rand.New(rand.NewSource(int64(g)*1_000_003 + 7))
				for op := 0; op < opsPerGoro; op++ {
					if ctx.Err() != nil {
						return
					}
					fromIdx := r.Intn(numAccounts)
					toIdx := r.Intn(numAccounts)
					for toIdx == fromIdx {
						toIdx = r.Intn(numAccounts)
					}
					amt := int64(r.Intn(maxTransferAmt) + 1)
					m, merr := money.New(amt, currency)
					if merr != nil {
						recordErr(fmt.Errorf("money.New(%d,%s): %w", amt, currency, merr))
						return
					}
					key := fmt.Sprintf("stress-%d-%d", g, op)
					body := []byte(fmt.Sprintf(
						`{"idempotency_key":%q,"from_account_id":%q,"to_account_id":%q,"amount_minor":%d,"currency":%q}`,
						key, accounts[fromIdx].ID, accounts[toIdx].ID, amt, currency,
					))
					_, terr := svc.Transfer(ctx, admin, body, ledger.PostTransferInput{
						IdempotencyKey: key,
						FromAccountID:  accounts[fromIdx].ID,
						ToAccountID:    accounts[toIdx].ID,
						Amount:         m,
					})
					switch {
					case terr == nil:
						successCount.Add(1)
					case errors.Is(terr, ledger.ErrInsufficientFunds):
						// Expected under contention: a source account may
						// be drained by concurrent transfers before this
						// op commits. Count and continue.
						insuffCount.Add(1)
					default:
						recordErr(fmt.Errorf("g=%d op=%d from=%s to=%s amt=%d: unexpected error: %w",
							g, op, accounts[fromIdx].ID, accounts[toIdx].ID, amt, terr))
						return
					}
				}
			}()
		}
		wg.Wait()
	}()

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("concurrency test hung — Service appears deadlocked")
	}

	// 1. No unexpected errors observed.
	if v := firstErr.Load(); v != nil {
		t.Fatalf("unexpected error from goroutine: %v", v.(error))
	}

	// 2. Sum of user balances == totalSeeded (no money created or destroyed
	//    among user accounts since seeding). Also 3. no user account went
	//    negative.
	var userTotal int64
	for i, a := range accounts {
		bal, err := svc.GetBalance(ctx, admin, a.ID)
		if err != nil {
			t.Fatalf("GetBalance(user %d, id=%s): %v", i, a.ID, err)
		}
		if bal.IsNegative() {
			t.Fatalf("user account %d (id=%s) went negative: %d %s",
				i, a.ID, bal.Minor(), bal.Currency())
		}
		userTotal += bal.Minor()
	}
	if userTotal != totalSeeded {
		t.Fatalf("user balance drift: got sum=%d, want %d (diff=%d); success=%d insufficient=%d",
			userTotal, totalSeeded, userTotal-totalSeeded,
			successCount.Load(), insuffCount.Load())
	}

	// 4. Reconciliation passes — per-currency net across ALL accounts
	//    (system + user) must be zero.
	report, err := svc.Reconcile(ctx, admin)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if report.Status != ledger.ReconcileStatusBalanced {
		t.Fatalf("reconcile status=%q, want %q; per_currency=%+v drift=%+v",
			report.Status, ledger.ReconcileStatusBalanced,
			report.PerCurrency, report.DriftDetail)
	}

	t.Logf("stress summary: goroutines=%d ops_per=%d attempts=%d success=%d insufficient=%d user_total=%d",
		numGoroutines, opsPerGoro, numGoroutines*opsPerGoro,
		successCount.Load(), insuffCount.Load(), userTotal)
}
