package ledger

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/guevarnation/supercool-ledger/internal/idempotency"
	"github.com/guevarnation/supercool-ledger/internal/metrics"
	"github.com/guevarnation/supercool-ledger/internal/money"
)

// IsReplay reports whether tr — returned by Transfer/Deposit/Withdraw — is
// an idempotency replay of a previously successful post rather than a
// freshly created transfer. The heuristic compares tr.CreatedAt against the
// call start time (minus replayTolerance) and exists so callers that need
// to distinguish replays (e.g. the HTTP logging layer tagging the request
// outcome) don't have to duplicate the rule. It is load-bearing only for
// observability; correctness does not depend on it.
func IsReplay(callStart time.Time, tr Transfer) bool {
	return tr.CreatedAt.Before(callStart.Add(-replayTolerance))
}

// replayTolerance is the slop given to the replay-detection heuristic.
// We call a returned Transfer a "replay" when its CreatedAt predates the
// call start (minus this tolerance). The heuristic is load-bearing only
// for metrics — not for correctness — so a few ms either way is fine.
// The tolerance guards against clock skew between the service-layer
// `time.Now()` and the store's `time.Now()` / NOW() in Postgres, which
// for in-memory tests is the same clock but for pgx is the DB server.
const replayTolerance = 100 * time.Millisecond

const (
	// defaultListLimit and maxListLimit match DESIGN.md §7: default page size
	// 50, max 200. Enforced at the service layer; the store respects what it
	// is given.
	defaultListLimit = 50
	maxListLimit     = 200
	maxIdempKeyLen   = 128
)

// Service orchestrates ledger operations on top of a Store. It owns
// input validation, authorization against the CallerContext, request-body
// canonicalization for idempotency, and the cross-table currency invariant.
// The Store owns atomicity, locking, and persistence.
type Service struct {
	store        Store
	cashInUSDID  string
	cashOutUSDID string

	// Optional observability hooks. Nil instruments are no-ops, so
	// callers that wire no registry pay zero cost. See WithMetrics.
	transferOutcomes *metrics.Counter
	reconcileHealth  *metrics.Gauge
}

// Option configures a Service at construction. Options are processed in
// order; later options win on conflict. The zero set of options preserves
// the production defaults (CashInUSDID / CashOutUSDID from this package).
type Option func(*Service)

// WithCashInUSD overrides the cash_in_USD system-account ID used by
// Deposit. Intended for tests that cannot rely on the committed migration
// IDs (e.g. when a fresh store generates its own UUIDs).
func WithCashInUSD(id string) Option {
	return func(s *Service) { s.cashInUSDID = id }
}

// WithCashOutUSD overrides the cash_out_USD system-account ID used by
// Withdraw. See WithCashInUSD.
func WithCashOutUSD(id string) Option {
	return func(s *Service) { s.cashOutUSDID = id }
}

// WithMetrics wires a metrics.Registry so the service records the
// per-call outcomes and reconciliation health described in DESIGN.md §11.
// A nil registry is accepted as a no-op (same effect as omitting the
// option) so test wiring stays ergonomic. Re-registering against the
// same names is idempotent on the Registry side.
func WithMetrics(reg *metrics.Registry) Option {
	return func(s *Service) {
		if reg == nil {
			return
		}
		s.transferOutcomes = reg.Counter(
			"ledger_transfer_outcomes_total",
			"Count of Transfer/Deposit/Withdraw calls, by outcome.",
			[]string{"outcome"},
		)
		s.reconcileHealth = reg.Gauge(
			"ledger_reconciliation_last_status",
			"1 if the last Reconcile returned balanced, 0 otherwise.",
			nil,
		)
	}
}

// recordTransferOutcome is the single place the transfer metric is bumped.
// Centralizing the call and passing the call-start timestamp keeps the
// replay heuristic in one place (see replayTolerance) and the Counter
// nil-safety transparent to the call sites.
func (s *Service) recordTransferOutcome(start time.Time, tr Transfer, err error) {
	if s.transferOutcomes == nil {
		return
	}
	switch {
	case err != nil:
		s.transferOutcomes.Inc("failure")
	case tr.CreatedAt.Before(start.Add(-replayTolerance)):
		// Store returned an older row → idempotent replay, not a fresh post.
		s.transferOutcomes.Inc("idempotency_replay")
	default:
		s.transferOutcomes.Inc("success")
	}
}

// NewService constructs a Service backed by the given Store. Options may
// override the default system-account IDs (see WithCashInUSD /
// WithCashOutUSD); callers that pass no options get the production
// constants baked into this package.
func NewService(store Store, opts ...Option) *Service {
	s := &Service{
		store:        store,
		cashInUSDID:  CashInUSDID,
		cashOutUSDID: CashOutUSDID,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// requireCaller rejects callers whose OwnerID is the nil UUID. The nil UUID
// is reserved as the owner of system accounts (see DESIGN.md §4), so any
// request bearing that principal is either a misconfiguration or an attempt
// to impersonate the system. Every public service method goes through here.
func requireCaller(caller CallerContext) error {
	if caller.OwnerID == uuid.Nil {
		return ErrNilUUIDOwner
	}
	return nil
}

// requireAdmin enforces the admin-only gate for global operations.
func requireAdmin(caller CallerContext) error {
	if err := requireCaller(caller); err != nil {
		return err
	}
	if !caller.IsAdmin() {
		return ErrForbidden
	}
	return nil
}

// requireOwns verifies the caller owns the given account (string OwnerID).
// Admins bypass the ownership check.
func requireOwns(caller CallerContext, acct Account) error {
	if caller.IsAdmin() {
		return nil
	}
	if caller.OwnerID.String() != acct.OwnerID {
		return ErrForbidden
	}
	return nil
}

// CreateAccount validates the input, enforces that the new account's owner
// matches the caller, and delegates to the store.
func (s *Service) CreateAccount(ctx context.Context, caller CallerContext, in NewAccountInput) (Account, error) {
	if err := requireCaller(caller); err != nil {
		return Account{}, err
	}
	if in.OwnerID == "" {
		return Account{}, fmt.Errorf("%w: owner_id is required", ErrInvalidInput)
	}
	// Callers may only create accounts for themselves (admins can create on behalf).
	if !caller.IsAdmin() && in.OwnerID != caller.OwnerID.String() {
		return Account{}, ErrForbidden
	}
	switch in.Type {
	case AccountTypeUser, AccountTypeSystem:
	default:
		return Account{}, fmt.Errorf("%w: unknown account type %q", ErrInvalidInput, string(in.Type))
	}
	if !caller.IsAdmin() && in.Type == AccountTypeSystem {
		return Account{}, ErrForbidden
	}
	if _, err := money.New(0, in.Currency); err != nil {
		return Account{}, fmt.Errorf("%w: invalid currency %q", ErrInvalidInput, in.Currency)
	}
	return s.store.CreateAccount(ctx, in)
}

// GetAccount returns the account, enforcing caller ownership.
func (s *Service) GetAccount(ctx context.Context, caller CallerContext, id string) (Account, error) {
	if err := requireCaller(caller); err != nil {
		return Account{}, err
	}
	acct, err := s.store.GetAccount(ctx, id)
	if err != nil {
		return Account{}, err
	}
	if err := requireOwns(caller, acct); err != nil {
		return Account{}, err
	}
	return acct, nil
}

// GetBalance returns the derived balance for an account owned by the caller.
func (s *Service) GetBalance(ctx context.Context, caller CallerContext, id string) (money.Money, error) {
	if err := requireCaller(caller); err != nil {
		return money.Money{}, err
	}
	acct, err := s.store.GetAccount(ctx, id)
	if err != nil {
		return money.Money{}, err
	}
	if err := requireOwns(caller, acct); err != nil {
		return money.Money{}, err
	}
	return s.store.AccountBalance(ctx, id)
}

// GetAccountWithBalance returns the account metadata and its derived balance
// in a single atomic read, enforcing caller ownership. This is the read path
// that backs GET /accounts/{id}: the store guarantees a concurrent transfer
// cannot land between the metadata and balance portions of the read, so the
// response reflects a consistent point in time (DESIGN.md §7).
func (s *Service) GetAccountWithBalance(ctx context.Context, caller CallerContext, id string) (Account, money.Money, error) {
	if err := requireCaller(caller); err != nil {
		return Account{}, money.Money{}, err
	}
	acct, bal, err := s.store.AccountWithBalance(ctx, id)
	if err != nil {
		return Account{}, money.Money{}, err
	}
	if err := requireOwns(caller, acct); err != nil {
		return Account{}, money.Money{}, err
	}
	return acct, bal, nil
}

// ListTransactionsInput is the cursor-based input for Service.ListTransactions.
// Cursor is the opaque base64 token previously returned as NextCursor; empty
// string means "first page". Limit follows DESIGN.md §7: non-positive values
// fall back to the default (50), anything over the cap (200) is clamped.
type ListTransactionsInput struct {
	Caller    CallerContext
	AccountID string
	Cursor    string
	Limit     int
}

// ListTransactionsResult is the wire-adjacent return from Service.ListTransactions.
// NextCursor is empty when the result exhausts the list; otherwise callers pass
// it back as the next request's Cursor to continue paging.
type ListTransactionsResult struct {
	Entries    []Entry
	NextCursor string
}

// ListTransactions returns a page of entries for an account owned by the caller,
// ordered (CreatedAt DESC, ID DESC). Pagination is cursor-based per DESIGN.md §7.
func (s *Service) ListTransactions(ctx context.Context, in ListTransactionsInput) (ListTransactionsResult, error) {
	if err := requireCaller(in.Caller); err != nil {
		return ListTransactionsResult{}, err
	}
	acct, err := s.store.GetAccount(ctx, in.AccountID)
	if err != nil {
		return ListTransactionsResult{}, err
	}
	if err := requireOwns(in.Caller, acct); err != nil {
		return ListTransactionsResult{}, err
	}

	limit := in.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}

	var after *EntryCursor
	if in.Cursor != "" {
		c, err := DecodeEntryCursor(in.Cursor)
		if err != nil {
			return ListTransactionsResult{}, err
		}
		after = &c
	}

	res, err := s.store.ListEntries(ctx, ListEntriesParams{
		AccountID: in.AccountID,
		After:     after,
		Limit:     limit,
	})
	if err != nil {
		return ListTransactionsResult{}, err
	}

	out := ListTransactionsResult{Entries: res.Entries}
	if res.NextCursor != nil {
		out.NextCursor = EncodeEntryCursor(*res.NextCursor)
	}
	return out, nil
}

// EncodeEntryCursor produces the opaque base64 cursor used on the wire.
// Format: base64url(no padding) of "RFC3339Nano(UTC)|id". Opaque to clients;
// this package owns the encoding.
func EncodeEntryCursor(c EntryCursor) string {
	raw := c.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + c.ID
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// DecodeEntryCursor parses a cursor produced by EncodeEntryCursor. Any
// malformed input returns ErrInvalidInput so callers surface it as
// 400 invalid_input.
func DecodeEntryCursor(s string) (EntryCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return EntryCursor{}, fmt.Errorf("%w: malformed cursor", ErrInvalidInput)
	}
	sep := strings.IndexByte(string(raw), '|')
	if sep <= 0 || sep == len(raw)-1 {
		return EntryCursor{}, fmt.Errorf("%w: malformed cursor", ErrInvalidInput)
	}
	tsStr := string(raw[:sep])
	id := string(raw[sep+1:])
	ts, err := time.Parse(time.RFC3339Nano, tsStr)
	if err != nil {
		return EntryCursor{}, fmt.Errorf("%w: malformed cursor", ErrInvalidInput)
	}
	return EntryCursor{CreatedAt: ts.UTC(), ID: id}, nil
}

// Transfer validates, canonicalizes the request body, enforces cross-table
// currency equality (from and to accounts and the amount all agree), and
// delegates to the store. Self-transfers are rejected before any locking.
func (s *Service) Transfer(ctx context.Context, caller CallerContext, rawRequestBody []byte, in PostTransferInput) (tr Transfer, err error) {
	// `start` anchors the replay-detection heuristic: a store-returned
	// Transfer whose CreatedAt predates `start` (minus tolerance) is a
	// replay of an earlier successful post under the same idempotency
	// key. Captured here rather than at recordTransferOutcome so the
	// same timestamp reflects the full call duration including store RTT.
	start := time.Now()
	defer func() { s.recordTransferOutcome(start, tr, err) }()

	if err = requireCaller(caller); err != nil {
		return Transfer{}, err
	}
	if err = validateIdempotencyKey(in.IdempotencyKey); err != nil {
		return Transfer{}, err
	}
	if in.FromAccountID == "" {
		err = fmt.Errorf("%w: from_account_id is required", ErrInvalidInput)
		return Transfer{}, err
	}
	if in.ToAccountID == "" {
		err = fmt.Errorf("%w: to_account_id is required", ErrInvalidInput)
		return Transfer{}, err
	}
	if in.FromAccountID == in.ToAccountID {
		err = ErrSelfTransfer
		return Transfer{}, err
	}
	if !in.Amount.IsPositive() {
		err = ErrInvalidAmount
		return Transfer{}, err
	}

	fromAcct, gerr := s.store.GetAccount(ctx, in.FromAccountID)
	if gerr != nil {
		err = gerr
		return Transfer{}, err
	}
	if oerr := requireOwns(caller, fromAcct); oerr != nil {
		err = oerr
		return Transfer{}, err
	}
	toAcct, gerr := s.store.GetAccount(ctx, in.ToAccountID)
	if gerr != nil {
		err = gerr
		return Transfer{}, err
	}
	// Cross-table currency invariant: amount, from-account, to-account must
	// all agree. Postgres CHECKs can't span tables; enforced here.
	if fromAcct.Currency != in.Amount.Currency() || toAcct.Currency != in.Amount.Currency() {
		err = ErrAccountCurrencyMismatch
		return Transfer{}, err
	}

	canonical, cerr := canonicalizeRequestBody(rawRequestBody)
	if cerr != nil {
		err = cerr
		return Transfer{}, err
	}
	in.RequestBody = canonical

	tr, err = s.store.PostTransfer(ctx, in)
	return tr, err
}

// Deposit credits a user account from the cash_in system account of the
// matching currency. The caller must own the destination account.
func (s *Service) Deposit(ctx context.Context, caller CallerContext, rawRequestBody []byte, in DepositInput) (tr Transfer, err error) {
	start := time.Now()
	defer func() { s.recordTransferOutcome(start, tr, err) }()

	if err = requireCaller(caller); err != nil {
		return Transfer{}, err
	}
	if err = validateIdempotencyKey(in.IdempotencyKey); err != nil {
		return Transfer{}, err
	}
	if in.ToAccountID == "" {
		err = fmt.Errorf("%w: to_account_id is required", ErrInvalidInput)
		return Transfer{}, err
	}
	if !in.Amount.IsPositive() {
		err = ErrInvalidAmount
		return Transfer{}, err
	}

	toAcct, gerr := s.store.GetAccount(ctx, in.ToAccountID)
	if gerr != nil {
		err = gerr
		return Transfer{}, err
	}
	if oerr := requireOwns(caller, toAcct); oerr != nil {
		err = oerr
		return Transfer{}, err
	}
	if toAcct.Currency != in.Amount.Currency() {
		err = ErrAccountCurrencyMismatch
		return Transfer{}, err
	}

	cashIn, cerr := s.cashInIDForCurrency(in.Amount.Currency())
	if cerr != nil {
		err = cerr
		return Transfer{}, err
	}
	if _, gerr := s.store.GetAccount(ctx, cashIn); gerr != nil {
		err = fmt.Errorf("%w: cash_in (%s)", ErrSystemAccountNotFound, in.Amount.Currency())
		return Transfer{}, err
	}

	canonical, cerr2 := canonicalizeRequestBody(rawRequestBody)
	if cerr2 != nil {
		err = cerr2
		return Transfer{}, err
	}
	tr, err = s.store.PostTransfer(ctx, PostTransferInput{
		IdempotencyKey: in.IdempotencyKey,
		FromAccountID:  cashIn,
		ToAccountID:    in.ToAccountID,
		Amount:         in.Amount,
		RequestBody:    canonical,
	})
	return tr, err
}

// Withdraw debits a user account to the cash_out system account of the
// matching currency. The caller must own the source account.
func (s *Service) Withdraw(ctx context.Context, caller CallerContext, rawRequestBody []byte, in WithdrawInput) (tr Transfer, err error) {
	start := time.Now()
	defer func() { s.recordTransferOutcome(start, tr, err) }()

	if err = requireCaller(caller); err != nil {
		return Transfer{}, err
	}
	if err = validateIdempotencyKey(in.IdempotencyKey); err != nil {
		return Transfer{}, err
	}
	if in.FromAccountID == "" {
		err = fmt.Errorf("%w: from_account_id is required", ErrInvalidInput)
		return Transfer{}, err
	}
	if !in.Amount.IsPositive() {
		err = ErrInvalidAmount
		return Transfer{}, err
	}

	fromAcct, gerr := s.store.GetAccount(ctx, in.FromAccountID)
	if gerr != nil {
		err = gerr
		return Transfer{}, err
	}
	if oerr := requireOwns(caller, fromAcct); oerr != nil {
		err = oerr
		return Transfer{}, err
	}
	if fromAcct.Currency != in.Amount.Currency() {
		err = ErrAccountCurrencyMismatch
		return Transfer{}, err
	}

	cashOut, cerr := s.cashOutIDForCurrency(in.Amount.Currency())
	if cerr != nil {
		err = cerr
		return Transfer{}, err
	}
	if _, gerr := s.store.GetAccount(ctx, cashOut); gerr != nil {
		err = fmt.Errorf("%w: cash_out (%s)", ErrSystemAccountNotFound, in.Amount.Currency())
		return Transfer{}, err
	}

	canonical, cerr2 := canonicalizeRequestBody(rawRequestBody)
	if cerr2 != nil {
		err = cerr2
		return Transfer{}, err
	}
	tr, err = s.store.PostTransfer(ctx, PostTransferInput{
		IdempotencyKey: in.IdempotencyKey,
		FromAccountID:  in.FromAccountID,
		ToAccountID:    cashOut,
		Amount:         in.Amount,
		RequestBody:    canonical,
	})
	return tr, err
}

// Reconcile is admin-only. It sums balances per currency and reports drift
// (per-account breakdowns for any currency whose net is non-zero).
//
// Sets ledger_reconciliation_last_status to 1 on a balanced result and 0
// on any non-healthy outcome (drift OR a store error). A store error sets
// 0 because an operator can't distinguish "didn't run" from "ran and is
// unhealthy" without a non-trivial alerting rule; encoding "couldn't
// verify" as unhealthy defaults to safety.
func (s *Service) Reconcile(ctx context.Context, caller CallerContext) (ReconcileReport, error) {
	if err := requireAdmin(caller); err != nil {
		return ReconcileReport{}, err
	}
	rows, err := s.store.AllBalances(ctx)
	if err != nil {
		s.reconcileHealth.Set(0)
		return ReconcileReport{}, err
	}

	sums := make(map[string]int64)
	counts := make(map[string]int)
	for _, r := range rows {
		sums[r.Currency] += r.BalanceMinor
		counts[r.Currency]++
	}

	per := make(map[string]CurrencyTotals, len(sums))
	for c, v := range sums {
		per[c] = CurrencyTotals{SumMinor: v, AccountCount: counts[c]}
	}

	status := ReconcileStatusBalanced
	var drift []AccountDrift
	for c, v := range sums {
		if v == 0 {
			continue
		}
		status = ReconcileStatusDrift
		for _, r := range rows {
			if r.Currency != c {
				continue
			}
			drift = append(drift, AccountDrift{
				AccountID:    r.AccountID,
				OwnerID:      r.OwnerID,
				Currency:     r.Currency,
				BalanceMinor: r.BalanceMinor,
			})
		}
	}
	if drift == nil {
		drift = []AccountDrift{}
	}

	if status == ReconcileStatusBalanced {
		s.reconcileHealth.Set(1)
	} else {
		s.reconcileHealth.Set(0)
	}

	return ReconcileReport{
		Status:      status,
		PerCurrency: per,
		DriftDetail: drift,
	}, nil
}

// canonicalizeRequestBody wraps idempotency.CanonicalJSON so parse failures
// surface as ledger.ErrInvalidInput. The HTTP classifier already maps that
// sentinel to 400 invalid_input; keeping the wrapping in one place preserves
// the public error shape after consolidating on the single canonical impl.
func canonicalizeRequestBody(raw []byte) ([]byte, error) {
	out, err := idempotency.CanonicalJSON(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: malformed JSON: %v", ErrInvalidInput, err)
	}
	return out, nil
}

func validateIdempotencyKey(k string) error {
	if k == "" {
		return fmt.Errorf("%w: idempotency_key is required", ErrInvalidInput)
	}
	if len(k) > maxIdempKeyLen {
		return fmt.Errorf("%w: idempotency_key exceeds %d chars", ErrInvalidInput, maxIdempKeyLen)
	}
	return nil
}

// cashInIDForCurrency returns the system-account UUID for the cash_in
// account of the given currency. Only USD is supported for the submission
// (see DESIGN.md §4). The concrete ID is configurable via WithCashInUSD;
// the default is the CashInUSDID constant committed to the migration.
func (s *Service) cashInIDForCurrency(currency string) (string, error) {
	switch currency {
	case "USD":
		return s.cashInUSDID, nil
	default:
		return "", fmt.Errorf("%w: cash_in (%s)", ErrSystemAccountNotFound, currency)
	}
}

func (s *Service) cashOutIDForCurrency(currency string) (string, error) {
	switch currency {
	case "USD":
		return s.cashOutUSDID, nil
	default:
		return "", fmt.Errorf("%w: cash_out (%s)", ErrSystemAccountNotFound, currency)
	}
}
