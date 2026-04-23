package ledger

import (
	"time"

	"github.com/google/uuid"

	"github.com/guevarnation/supercool-ledger/internal/money"
)

// AccountType distinguishes user-owned accounts (which may never go negative)
// from internal system accounts (e.g. cash_in, cash_out), which are permitted
// to go negative as the counterparty of external money movement.
type AccountType string

const (
	AccountTypeUser   AccountType = "user"
	AccountTypeSystem AccountType = "system"
)

// Direction is the side of an entry in double-entry bookkeeping.
type Direction string

const (
	DirectionDebit  Direction = "debit"
	DirectionCredit Direction = "credit"
)

// RoleAdmin is the caller role required for global administrative reads
// (notably /reconcile). Regular callers have an empty role.
const RoleAdmin = "admin"

// SystemOwnerID is the reserved owner_id of system accounts (cash_in_*,
// cash_out_*). The auth middleware rejects any caller whose OwnerID equals
// uuid.Nil, so the system owner can never be used to authenticate a request.
// See DESIGN.md §4.
var SystemOwnerID = uuid.Nil

// Fixed UUIDs for the seeded USD system accounts. Committed to the migration
// so tests and service code can reference them statically. See DESIGN.md §4.
const (
	CashInUSDID  = "11111111-1111-1111-1111-111111111111"
	CashOutUSDID = "22222222-2222-2222-2222-222222222222"
)

// CallerContext is produced by the auth middleware and flows into every
// service method. OwnerID identifies the authenticated principal; Role is
// used for the narrow set of admin-only operations (currently /reconcile).
type CallerContext struct {
	OwnerID uuid.UUID
	Role    string
}

// IsAdmin reports whether the caller has the admin role.
func (c CallerContext) IsAdmin() bool { return c.Role == RoleAdmin }

// Account is ledger metadata. Balance is NOT stored here — it is derived
// from the entries table. See DESIGN.md §4.
type Account struct {
	ID        string
	OwnerID   string
	Currency  string
	Type      AccountType
	CreatedAt time.Time
}

// Entry is an immutable half of a double-entry posting. Every transfer
// produces exactly two entries of equal amount and matching currency.
type Entry struct {
	ID         string
	TransferID string
	AccountID  string
	Direction  Direction
	Amount     money.Money
	CreatedAt  time.Time
}

// Transfer is a single money movement between two accounts. Entries is
// always length 2: the debit entry at index 0, the credit entry at index 1.
//
// RequestBody is the canonicalized JSON of the original request (sorted
// keys, no extraneous whitespace) — used for Stripe-style idempotency
// replay comparison. ResponseBody is the JSON that was originally returned
// to the client and that will be replayed byte-for-byte on a matching
// idempotency-key retry. See DESIGN.md §6.
type Transfer struct {
	ID             string
	IdempotencyKey string
	Currency       string
	RequestBody    []byte
	ResponseBody   []byte
	CreatedAt      time.Time
	Entries        []Entry
}

// NewAccountInput is the input to CreateAccount.
type NewAccountInput struct {
	OwnerID  string
	Currency string
	Type     AccountType
}

// PostTransferInput is the input to PostTransfer. RequestBody MUST be
// canonical JSON (service layer produces this via idempotency.CanonicalJSON).
type PostTransferInput struct {
	IdempotencyKey string
	FromAccountID  string
	ToAccountID    string
	Amount         money.Money
	RequestBody    []byte
}

// DepositInput credits a user account from the cash_in system account
// matching the amount's currency. RequestBody is the canonical JSON of
// the client's original request.
type DepositInput struct {
	IdempotencyKey string
	ToAccountID    string
	Amount         money.Money
	RequestBody    []byte
}

// WithdrawInput debits a user account to the cash_out system account
// matching the amount's currency. RequestBody is the canonical JSON of
// the client's original request.
type WithdrawInput struct {
	IdempotencyKey string
	FromAccountID  string
	Amount         money.Money
	RequestBody    []byte
}
