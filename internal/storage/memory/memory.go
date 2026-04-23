// Package memory provides an in-memory implementation of ledger.Store.
//
// It is intended for tests and local development. All operations are guarded
// by a single store-level mutex. For a production store, see
// internal/storage/postgres. The behavior here is the reference semantics that
// the shared storagetest suite validates; any other Store implementation must
// pass the same suite.
package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/guevarnation/supercool-ledger/internal/ledger"
	"github.com/guevarnation/supercool-ledger/internal/money"
)

// maxIdempKeyLen mirrors the service-layer cap. Duplicated here so the store
// can reject oversize keys even if called directly (e.g. from tests), keeping
// the store's behavioral contract self-contained.
const maxIdempKeyLen = 128

// Store is an in-memory ledger.Store. The zero value is not usable; call New.
type Store struct {
	mu               sync.Mutex
	accounts         map[string]ledger.Account
	transfers        map[string]ledger.Transfer
	transfersByKey   map[string]string
	entriesByAccount map[string][]ledger.Entry
}

// New returns a ready-to-use in-memory Store with the seeded system accounts
// (cash_in_USD, cash_out_USD) matching the migration in DESIGN.md §4.
func New() *Store {
	s := &Store{
		accounts:         make(map[string]ledger.Account),
		transfers:        make(map[string]ledger.Transfer),
		transfersByKey:   make(map[string]string),
		entriesByAccount: make(map[string][]ledger.Entry),
	}
	now := time.Now().UTC()
	systemOwner := ledger.SystemOwnerID.String()
	s.accounts[ledger.CashInUSDID] = ledger.Account{
		ID:        ledger.CashInUSDID,
		OwnerID:   systemOwner,
		Currency:  "USD",
		Type:      ledger.AccountTypeSystem,
		CreatedAt: now,
	}
	s.accounts[ledger.CashOutUSDID] = ledger.Account{
		ID:        ledger.CashOutUSDID,
		OwnerID:   systemOwner,
		Currency:  "USD",
		Type:      ledger.AccountTypeSystem,
		CreatedAt: now,
	}
	return s
}

// Compile-time assertion that *Store satisfies ledger.Store.
var _ ledger.Store = (*Store)(nil)

// CreateAccount validates the input, mints an ID, and stores the account.
func (s *Store) CreateAccount(ctx context.Context, in ledger.NewAccountInput) (ledger.Account, error) {
	if err := ctx.Err(); err != nil {
		return ledger.Account{}, err
	}
	if in.OwnerID == "" {
		return ledger.Account{}, fmt.Errorf("%w: owner_id is required", ledger.ErrInvalidInput)
	}
	switch in.Type {
	case ledger.AccountTypeUser, ledger.AccountTypeSystem:
	default:
		return ledger.Account{}, fmt.Errorf("%w: unknown account type %q", ledger.ErrInvalidInput, string(in.Type))
	}
	if _, err := money.New(0, in.Currency); err != nil {
		return ledger.Account{}, fmt.Errorf("%w: invalid currency %q", ledger.ErrInvalidInput, in.Currency)
	}

	acct := ledger.Account{
		ID:        ledger.NewID(),
		OwnerID:   in.OwnerID,
		Currency:  in.Currency,
		Type:      in.Type,
		CreatedAt: time.Now().UTC(),
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.accounts[acct.ID] = acct
	return acct, nil
}

// GetAccount returns the account with the given ID, or ErrAccountNotFound.
func (s *Store) GetAccount(ctx context.Context, id string) (ledger.Account, error) {
	if err := ctx.Err(); err != nil {
		return ledger.Account{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	acct, ok := s.accounts[id]
	if !ok {
		return ledger.Account{}, ledger.ErrAccountNotFound
	}
	return acct, nil
}

// AccountBalance computes sum(credits) - sum(debits) over an account's entries.
func (s *Store) AccountBalance(ctx context.Context, id string) (money.Money, error) {
	if err := ctx.Err(); err != nil {
		return money.Money{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	acct, ok := s.accounts[id]
	if !ok {
		return money.Money{}, ledger.ErrAccountNotFound
	}
	return s.balanceLocked(acct), nil
}

// balanceLocked computes the derived balance. Caller must hold s.mu.
func (s *Store) balanceLocked(acct ledger.Account) money.Money {
	var net int64
	for _, e := range s.entriesByAccount[acct.ID] {
		switch e.Direction {
		case ledger.DirectionCredit:
			net += e.Amount.Minor()
		case ledger.DirectionDebit:
			net -= e.Amount.Minor()
		}
	}
	m, err := money.New(net, acct.Currency)
	if err != nil {
		return money.Zero(acct.Currency)
	}
	return m
}

// ListEntries returns entries for an account ordered (CreatedAt DESC, ID DESC)
// with cursor-based paging per DESIGN.md §7. See the Store interface doc for
// the contract; params.Limit is applied verbatim (the service layer enforces
// default/max).
//
// Internally entries are appended in (CreatedAt ASC, ID ASC) order, so we
// iterate the backing slice in reverse and drop anything whose (CreatedAt, ID)
// is >= the After cursor. Fetching Limit+1 lets us detect "is there more?"
// cheaply: if we drew the extra row, the last item returned becomes NextCursor
// and the extra is dropped from the response.
func (s *Store) ListEntries(ctx context.Context, params ledger.ListEntriesParams) (ledger.ListEntriesResult, error) {
	if err := ctx.Err(); err != nil {
		return ledger.ListEntriesResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.accounts[params.AccountID]; !ok {
		return ledger.ListEntriesResult{}, ledger.ErrAccountNotFound
	}
	limit := params.Limit
	if limit <= 0 {
		return ledger.ListEntriesResult{Entries: []ledger.Entry{}}, nil
	}

	all := s.entriesByAccount[params.AccountID]
	// Walk newest-first (reverse of append order) and collect up to limit+1
	// rows that are strictly less than the cursor tuple.
	fetch := limit + 1
	out := make([]ledger.Entry, 0, fetch)
	for i := len(all) - 1; i >= 0 && len(out) < fetch; i-- {
		e := all[i]
		if params.After != nil && !tupleLess(e.CreatedAt, e.ID, params.After.CreatedAt, params.After.ID) {
			continue
		}
		out = append(out, e)
	}

	var next *ledger.EntryCursor
	if len(out) > limit {
		last := out[limit-1]
		next = &ledger.EntryCursor{CreatedAt: last.CreatedAt, ID: last.ID}
		out = out[:limit]
	}
	return ledger.ListEntriesResult{Entries: out, NextCursor: next}, nil
}

// tupleLess reports whether (ca, ida) < (cb, idb) under the composite order
// used by the cursor: CreatedAt first, ID as tie-break. A return value of
// true means the candidate entry belongs on a page strictly newer than cb,idb.
func tupleLess(ca time.Time, ida string, cb time.Time, idb string) bool {
	if ca.Before(cb) {
		return true
	}
	if ca.After(cb) {
		return false
	}
	return ida < idb
}

// PostTransfer performs the double-entry posting atomically under s.mu.
// See DESIGN.md §4 and §5 for the invariants enforced here.
func (s *Store) PostTransfer(ctx context.Context, in ledger.PostTransferInput) (ledger.Transfer, error) {
	if err := ctx.Err(); err != nil {
		return ledger.Transfer{}, err
	}

	// Pre-lock input validation — cheap checks first.
	if in.IdempotencyKey == "" {
		return ledger.Transfer{}, fmt.Errorf("%w: idempotency_key is required", ledger.ErrInvalidInput)
	}
	if len(in.IdempotencyKey) > maxIdempKeyLen {
		return ledger.Transfer{}, fmt.Errorf("%w: idempotency_key exceeds %d chars", ledger.ErrInvalidInput, maxIdempKeyLen)
	}
	if in.FromAccountID == "" {
		return ledger.Transfer{}, fmt.Errorf("%w: from_account_id is required", ledger.ErrInvalidInput)
	}
	if in.ToAccountID == "" {
		return ledger.Transfer{}, fmt.Errorf("%w: to_account_id is required", ledger.ErrInvalidInput)
	}
	if in.FromAccountID == in.ToAccountID {
		return ledger.Transfer{}, ledger.ErrSelfTransfer
	}
	if !in.Amount.IsPositive() {
		return ledger.Transfer{}, ledger.ErrInvalidAmount
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Idempotency replay: compare canonical request bodies. Matching body
	// returns the stored Transfer (including its stored ResponseBody) verbatim;
	// differing body is a conflict.
	if existingID, ok := s.transfersByKey[in.IdempotencyKey]; ok {
		existing, ok := s.transfers[existingID]
		if !ok {
			return ledger.Transfer{}, fmt.Errorf("memory: index corruption for idempotency key %q", in.IdempotencyKey)
		}
		if !bytes.Equal(existing.RequestBody, in.RequestBody) {
			return ledger.Transfer{}, ledger.ErrIdempotencyConflict
		}
		return cloneTransfer(existing), nil
	}

	fromAcct, ok := s.accounts[in.FromAccountID]
	if !ok {
		return ledger.Transfer{}, ledger.ErrAccountNotFound
	}
	toAcct, ok := s.accounts[in.ToAccountID]
	if !ok {
		return ledger.Transfer{}, ledger.ErrAccountNotFound
	}

	amountCurrency := in.Amount.Currency()
	if fromAcct.Currency != amountCurrency || toAcct.Currency != amountCurrency {
		return ledger.Transfer{}, ledger.ErrAccountCurrencyMismatch
	}

	if fromAcct.Type == ledger.AccountTypeUser {
		balance := s.balanceLocked(fromAcct)
		less, err := balance.LessThan(in.Amount)
		if err != nil {
			return ledger.Transfer{}, err
		}
		if less {
			return ledger.Transfer{}, ledger.ErrInsufficientFunds
		}
	}

	now := time.Now().UTC()
	transferID := ledger.NewID()

	debit := ledger.Entry{
		ID:         ledger.NewID(),
		TransferID: transferID,
		AccountID:  fromAcct.ID,
		Direction:  ledger.DirectionDebit,
		Amount:     in.Amount,
		CreatedAt:  now,
	}
	credit := ledger.Entry{
		ID:         ledger.NewID(),
		TransferID: transferID,
		AccountID:  toAcct.ID,
		Direction:  ledger.DirectionCredit,
		Amount:     in.Amount,
		CreatedAt:  now,
	}

	transfer := ledger.Transfer{
		ID:             transferID,
		IdempotencyKey: in.IdempotencyKey,
		Currency:       amountCurrency,
		RequestBody:    cloneBytes(in.RequestBody),
		CreatedAt:      now,
		Entries:        []ledger.Entry{debit, credit},
	}

	// Build and store the response body: the transfer as JSON, with
	// RequestBody/ResponseBody omitted to avoid recursion.
	respBody, err := marshalResponseBody(transfer)
	if err != nil {
		return ledger.Transfer{}, fmt.Errorf("memory: marshal response body: %w", err)
	}
	transfer.ResponseBody = respBody

	s.transfers[transferID] = transfer
	s.transfersByKey[in.IdempotencyKey] = transferID
	s.entriesByAccount[fromAcct.ID] = append(s.entriesByAccount[fromAcct.ID], debit)
	s.entriesByAccount[toAcct.ID] = append(s.entriesByAccount[toAcct.ID], credit)

	return cloneTransfer(transfer), nil
}

// AllBalances returns one row per account with its derived balance.
func (s *Store) AllBalances(ctx context.Context) ([]ledger.AccountBalanceRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	rows := make([]ledger.AccountBalanceRow, 0, len(s.accounts))
	for _, acct := range s.accounts {
		bal := s.balanceLocked(acct)
		rows = append(rows, ledger.AccountBalanceRow{
			AccountID:    acct.ID,
			OwnerID:      acct.OwnerID,
			Currency:     acct.Currency,
			BalanceMinor: bal.Minor(),
		})
	}
	return rows, nil
}

// cloneTransfer returns a defensive copy so callers cannot mutate store state
// through the returned Transfer's Entries, RequestBody, or ResponseBody.
func cloneTransfer(t ledger.Transfer) ledger.Transfer {
	out := t
	if t.Entries != nil {
		out.Entries = make([]ledger.Entry, len(t.Entries))
		copy(out.Entries, t.Entries)
	}
	out.RequestBody = cloneBytes(t.RequestBody)
	out.ResponseBody = cloneBytes(t.ResponseBody)
	return out
}

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

// responseEntry mirrors ledger.Entry but serializes money as a nested object
// so the response JSON is self-describing.
type responseEntry struct {
	ID          string    `json:"id"`
	TransferID  string    `json:"transfer_id"`
	AccountID   string    `json:"account_id"`
	Direction   string    `json:"direction"`
	AmountMinor int64     `json:"amount_minor"`
	Currency    string    `json:"currency"`
	CreatedAt   time.Time `json:"created_at"`
}

type responseBody struct {
	ID              string          `json:"id"`
	IdempotencyKey  string          `json:"idempotency_key"`
	Currency        string          `json:"currency"`
	CreatedAt       time.Time       `json:"created_at"`
	Entries         []responseEntry `json:"entries"`
}

// marshalResponseBody produces the canonical response JSON stored on the
// transfer row. RequestBody and ResponseBody themselves are omitted to
// avoid recursion.
func marshalResponseBody(t ledger.Transfer) ([]byte, error) {
	entries := make([]responseEntry, len(t.Entries))
	for i, e := range t.Entries {
		entries[i] = responseEntry{
			ID:          e.ID,
			TransferID:  e.TransferID,
			AccountID:   e.AccountID,
			Direction:   string(e.Direction),
			AmountMinor: e.Amount.Minor(),
			Currency:    e.Amount.Currency(),
			CreatedAt:   e.CreatedAt,
		}
	}
	return json.Marshal(responseBody{
		ID:             t.ID,
		IdempotencyKey: t.IdempotencyKey,
		Currency:       t.Currency,
		CreatedAt:      t.CreatedAt,
		Entries:        entries,
	})
}
