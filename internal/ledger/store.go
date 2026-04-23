package ledger

import (
	"context"
	"time"

	"github.com/guevarnation/supercool-ledger/internal/money"
)

// AccountBalanceRow is a flat (account, currency, balance) tuple. The store
// produces these for reconciliation; the service rolls them up into a
// ReconcileReport.
type AccountBalanceRow struct {
	AccountID    string
	OwnerID      string
	Currency     string
	BalanceMinor int64
}

// EntryCursor is the opaque-to-clients composite position used for
// cursor-based pagination over entries. The composite ordering is
// (CreatedAt DESC, ID DESC) — the ID tie-break keeps pagination stable
// across entries that share a timestamp (common for the two entries of a
// single transfer). See DESIGN.md §7.
type EntryCursor struct {
	CreatedAt time.Time
	ID        string
}

// ListEntriesParams is the cursor-based input for Store.ListEntries.
// After == nil means "first page". Limit is applied verbatim by the store;
// the service layer is responsible for defaulting/clamping.
type ListEntriesParams struct {
	AccountID string
	After     *EntryCursor
	Limit     int
}

// ListEntriesResult carries a page of entries and the cursor to fetch the
// next one. NextCursor == nil means the list is exhausted (no further page).
type ListEntriesResult struct {
	Entries    []Entry
	NextCursor *EntryCursor
}

// Store is the persistence boundary for the ledger. Implementations MUST guarantee:
//   - PostTransfer is atomic and serializable with respect to the affected accounts.
//     Concurrent transfers on the same pair must produce a consistent result with no
//     negative balances for user accounts.
//   - Idempotency: if a transfer with the given IdempotencyKey already exists and its
//     canonical RequestBody matches the incoming one, the existing Transfer is
//     returned unchanged (no new entries, original RequestBody and ResponseBody
//     preserved). If the bodies differ, return ErrIdempotencyConflict.
//   - User accounts (AccountTypeUser) must never go negative. PostTransfer returns
//     ErrInsufficientFunds on attempted overdraft.
//   - System accounts (AccountTypeSystem) are permitted to go negative.
//   - PostTransfer persists the supplied RequestBody and a ResponseBody derived
//     from the posted Transfer; the returned Transfer has both fields populated.
//   - ListEntries orders results (CreatedAt DESC, ID DESC) — newest first, with
//     the ID tie-break guaranteeing a stable page boundary for entries sharing a
//     timestamp. The supplied Limit is applied verbatim; callers (the service
//     layer) enforce default/max.
type Store interface {
	CreateAccount(ctx context.Context, in NewAccountInput) (Account, error)
	GetAccount(ctx context.Context, id string) (Account, error)
	AccountBalance(ctx context.Context, id string) (money.Money, error)
	// AccountWithBalance returns account metadata and the derived balance
	// from a single atomic read (one query in Postgres; one locked section
	// in memory). A concurrent transfer cannot land mid-read, so the
	// returned (Account, balance) pair is always consistent with some
	// single point in the entries log. See DESIGN.md §7.
	AccountWithBalance(ctx context.Context, id string) (Account, money.Money, error)
	ListEntries(ctx context.Context, params ListEntriesParams) (ListEntriesResult, error)
	PostTransfer(ctx context.Context, in PostTransferInput) (Transfer, error)
	// AllBalances returns one row per account, with its derived balance.
	// Used by Reconcile to compute per-currency sums and per-account drift.
	AllBalances(ctx context.Context) ([]AccountBalanceRow, error)
}
