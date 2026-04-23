// Package postgres provides a Postgres-backed implementation of ledger.Store.
//
// The store never owns its *pgxpool.Pool — the caller constructs and closes
// the pool. Migrations are applied out-of-band (docker-compose runs the
// golang-migrate CLI; see DESIGN.md §3). This binary does NOT run migrations.
//
// Concurrency strategy (DESIGN.md §5): every PostTransfer takes row-level
// locks on both accounts via SELECT ... FOR UPDATE in deterministic (ORDER BY
// id) order. The ordering is load-bearing — it guarantees two concurrent
// transfers touching the same pair can never circular-wait.
//
// Idempotency strategy (DESIGN.md §6): successful posts are persisted; the
// transfers row carries the canonical request body and the generated response
// body. Retries with a matching canonical body return the stored response
// verbatim. Failures are NOT cached — if the transaction rolls back, the
// idempotency key is not bound and a future retry runs against current state.
package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/guevarnation/supercool-ledger/internal/idempotency"
	"github.com/guevarnation/supercool-ledger/internal/ledger"
	"github.com/guevarnation/supercool-ledger/internal/money"
)

// maxIdempKeyLen mirrors the service-layer cap so the store's behavioral
// contract is self-contained (matches the in-memory reference store).
const maxIdempKeyLen = 128

// pgUniqueViolation is the Postgres SQLSTATE for a unique-constraint failure.
// We handle it on the idempotency path via ON CONFLICT; any leak out of the
// store is a programmer error worth surfacing.
const pgUniqueViolation = "23505"

// Store is a Postgres-backed ledger.Store. Construct with New.
type Store struct {
	pool *pgxpool.Pool
}

// New wraps the given pool and returns a Store. The Store does NOT take
// ownership of the pool — the caller is responsible for its lifecycle.
func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// Compile-time assertion that *Store satisfies ledger.Store.
var _ ledger.Store = (*Store)(nil)

// parseAccountID tries to parse s as a UUID. A failure is surfaced to callers
// as ErrAccountNotFound: non-UUID strings cannot be real account IDs in this
// schema, and returning a parse error would leak implementation detail.
func parseAccountID(s string) (uuid.UUID, bool) {
	if s == "" {
		return uuid.Nil, false
	}
	u, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, false
	}
	return u, true
}

// wrap annotates a pgx/pgconn error with a package prefix so callers can see
// which layer the error came from without losing the original.
func wrap(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("postgres: %w", err)
}

// CreateAccount validates the input, mints a UUID, and inserts the row.
// Follows the same validation shape as the in-memory reference store.
func (s *Store) CreateAccount(ctx context.Context, in ledger.NewAccountInput) (ledger.Account, error) {
	if err := ctx.Err(); err != nil {
		return ledger.Account{}, err
	}
	if in.OwnerID == "" {
		return ledger.Account{}, fmt.Errorf("%w: owner_id is required", ledger.ErrInvalidInput)
	}
	// owner_id is stored as UUID (DESIGN.md §4). Pre-validate here so non-UUID
	// input surfaces as ErrInvalidInput rather than a raw pg cast error.
	if _, err := uuid.Parse(in.OwnerID); err != nil {
		return ledger.Account{}, fmt.Errorf("%w: owner_id must be a UUID", ledger.ErrInvalidInput)
	}
	switch in.Type {
	case ledger.AccountTypeUser, ledger.AccountTypeSystem:
	default:
		return ledger.Account{}, fmt.Errorf("%w: unknown account type %q", ledger.ErrInvalidInput, string(in.Type))
	}
	if _, err := money.New(0, in.Currency); err != nil {
		return ledger.Account{}, fmt.Errorf("%w: invalid currency %q", ledger.ErrInvalidInput, in.Currency)
	}

	id := uuid.MustParse(ledger.NewID())
	createdAt := time.Now().UTC()

	const q = `
		INSERT INTO accounts (id, owner_id, currency, account_type, created_at)
		VALUES ($1, $2, $3, $4, $5)
	`
	if _, err := s.pool.Exec(ctx, q, id, in.OwnerID, in.Currency, string(in.Type), createdAt); err != nil {
		return ledger.Account{}, wrap(err)
	}
	return ledger.Account{
		ID:        id.String(),
		OwnerID:   in.OwnerID,
		Currency:  in.Currency,
		Type:      in.Type,
		CreatedAt: createdAt,
	}, nil
}

// GetAccount returns the account with the given ID, or ErrAccountNotFound.
func (s *Store) GetAccount(ctx context.Context, id string) (ledger.Account, error) {
	if err := ctx.Err(); err != nil {
		return ledger.Account{}, err
	}
	u, ok := parseAccountID(id)
	if !ok {
		return ledger.Account{}, ledger.ErrAccountNotFound
	}
	return s.getAccount(ctx, s.pool, u)
}

// querier abstracts *pgxpool.Pool and pgx.Tx so private helpers work inside
// or outside a transaction.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func (s *Store) getAccount(ctx context.Context, q querier, id uuid.UUID) (ledger.Account, error) {
	const sql = `
		SELECT id, owner_id, currency, account_type, created_at
		FROM accounts
		WHERE id = $1
	`
	var (
		gotID    uuid.UUID
		ownerID  string
		currency string
		typ      string
		created  time.Time
	)
	if err := q.QueryRow(ctx, sql, id).Scan(&gotID, &ownerID, &currency, &typ, &created); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ledger.Account{}, ledger.ErrAccountNotFound
		}
		return ledger.Account{}, wrap(err)
	}
	return ledger.Account{
		ID:        gotID.String(),
		OwnerID:   ownerID,
		Currency:  currency,
		Type:      ledger.AccountType(typ),
		CreatedAt: created,
	}, nil
}

// AccountBalance returns the derived balance as Money in the account's currency.
// Implementation uses a single JOIN + GROUP BY so the read is atomic with
// respect to concurrent transfer commits (DESIGN.md §7: "Balance reads are atomic").
func (s *Store) AccountBalance(ctx context.Context, id string) (money.Money, error) {
	if err := ctx.Err(); err != nil {
		return money.Money{}, err
	}
	u, ok := parseAccountID(id)
	if !ok {
		return money.Money{}, ledger.ErrAccountNotFound
	}

	const q = `
		SELECT a.currency,
		       COALESCE(SUM(CASE WHEN e.direction = 'credit' THEN e.amount_minor
		                         WHEN e.direction = 'debit'  THEN -e.amount_minor
		                         ELSE 0 END), 0)::BIGINT
		FROM accounts a
		LEFT JOIN entries e ON e.account_id = a.id
		WHERE a.id = $1
		GROUP BY a.currency
	`
	var (
		currency string
		sumMinor int64
	)
	if err := s.pool.QueryRow(ctx, q, u).Scan(&currency, &sumMinor); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return money.Money{}, ledger.ErrAccountNotFound
		}
		return money.Money{}, wrap(err)
	}
	return money.New(sumMinor, currency)
}

// AccountWithBalance returns account metadata and the derived balance from a
// single JOIN+GROUP BY — one round-trip, one server-side scan. A concurrent
// PostTransfer commit cannot land between the metadata and balance reads,
// satisfying DESIGN.md §7's atomic-read guarantee for GET /accounts/{id}.
func (s *Store) AccountWithBalance(ctx context.Context, id string) (ledger.Account, money.Money, error) {
	if err := ctx.Err(); err != nil {
		return ledger.Account{}, money.Money{}, err
	}
	u, ok := parseAccountID(id)
	if !ok {
		return ledger.Account{}, money.Money{}, ledger.ErrAccountNotFound
	}

	const q = `
		SELECT a.id, a.owner_id, a.currency, a.account_type, a.created_at,
		       COALESCE(SUM(CASE WHEN e.direction = 'credit' THEN e.amount_minor
		                         WHEN e.direction = 'debit'  THEN -e.amount_minor
		                         ELSE 0 END), 0)::BIGINT AS balance_minor
		FROM accounts a
		LEFT JOIN entries e ON e.account_id = a.id
		WHERE a.id = $1
		GROUP BY a.id
	`
	var (
		gotID    uuid.UUID
		ownerID  string
		currency string
		typ      string
		created  time.Time
		sumMinor int64
	)
	if err := s.pool.QueryRow(ctx, q, u).Scan(&gotID, &ownerID, &currency, &typ, &created, &sumMinor); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ledger.Account{}, money.Money{}, ledger.ErrAccountNotFound
		}
		return ledger.Account{}, money.Money{}, wrap(err)
	}
	acct := ledger.Account{
		ID:        gotID.String(),
		OwnerID:   ownerID,
		Currency:  currency,
		Type:      ledger.AccountType(typ),
		CreatedAt: created,
	}
	bal, err := money.New(sumMinor, currency)
	if err != nil {
		return ledger.Account{}, money.Money{}, fmt.Errorf("postgres: account balance money: %w", err)
	}
	return acct, bal, nil
}

// ListEntries returns entries for an account ordered (CreatedAt DESC, ID DESC)
// with cursor-based pagination per DESIGN.md §7. The idx_entries_account_created
// index backs both the ordering and the tuple seek.
//
// Composite seek uses Postgres row-tuple comparison: (created_at, id) < ($2, $3).
// Fetching Limit+1 lets us detect "more rows available?" without a follow-up
// count query: the extra row becomes NextCursor and is dropped from the
// returned slice.
func (s *Store) ListEntries(ctx context.Context, params ledger.ListEntriesParams) (ledger.ListEntriesResult, error) {
	if err := ctx.Err(); err != nil {
		return ledger.ListEntriesResult{}, err
	}
	u, ok := parseAccountID(params.AccountID)
	if !ok {
		return ledger.ListEntriesResult{}, ledger.ErrAccountNotFound
	}
	// Existence check — preserves ErrAccountNotFound for unknown accounts even
	// when there are zero entries.
	if _, err := s.getAccount(ctx, s.pool, u); err != nil {
		return ledger.ListEntriesResult{}, err
	}
	limit := params.Limit
	if limit <= 0 {
		return ledger.ListEntriesResult{Entries: []ledger.Entry{}}, nil
	}

	// Two branches rather than a NULL-guarded composite: Postgres short-
	// circuits the (created_at, id) < ($2, $3) predicate at plan time only when
	// $2's type is known. Splitting avoids any cast-error surprise on the $3
	// uuid placeholder when the cursor is absent.
	var (
		rows pgx.Rows
		err  error
	)
	if params.After != nil {
		afterID, parseOK := parseAccountID(params.After.ID)
		if !parseOK {
			return ledger.ListEntriesResult{}, fmt.Errorf("%w: cursor id is not a uuid", ledger.ErrInvalidInput)
		}
		const q = `
			SELECT id, transfer_id, account_id, direction, amount_minor, currency, created_at
			FROM entries
			WHERE account_id = $1
			  AND (created_at, id) < ($2, $3)
			ORDER BY created_at DESC, id DESC
			LIMIT $4
		`
		rows, err = s.pool.Query(ctx, q, u, params.After.CreatedAt, afterID, limit+1)
	} else {
		const q = `
			SELECT id, transfer_id, account_id, direction, amount_minor, currency, created_at
			FROM entries
			WHERE account_id = $1
			ORDER BY created_at DESC, id DESC
			LIMIT $2
		`
		rows, err = s.pool.Query(ctx, q, u, limit+1)
	}
	if err != nil {
		return ledger.ListEntriesResult{}, wrap(err)
	}
	defer rows.Close()

	out := make([]ledger.Entry, 0, limit+1)
	for rows.Next() {
		var (
			entryID    uuid.UUID
			transferID uuid.UUID
			acctID     uuid.UUID
			dir        string
			amtMinor   int64
			cur        string
			createdAt  time.Time
		)
		if err := rows.Scan(&entryID, &transferID, &acctID, &dir, &amtMinor, &cur, &createdAt); err != nil {
			return ledger.ListEntriesResult{}, wrap(err)
		}
		m, err := money.New(amtMinor, cur)
		if err != nil {
			return ledger.ListEntriesResult{}, fmt.Errorf("postgres: entry money: %w", err)
		}
		out = append(out, ledger.Entry{
			ID:         entryID.String(),
			TransferID: transferID.String(),
			AccountID:  acctID.String(),
			Direction:  ledger.Direction(dir),
			Amount:     m,
			CreatedAt:  createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		return ledger.ListEntriesResult{}, wrap(err)
	}

	var next *ledger.EntryCursor
	if len(out) > limit {
		last := out[limit-1]
		next = &ledger.EntryCursor{CreatedAt: last.CreatedAt, ID: last.ID}
		out = out[:limit]
	}
	return ledger.ListEntriesResult{Entries: out, NextCursor: next}, nil
}

// AllBalances returns one row per account with its derived balance. Used by
// Reconcile to compute per-currency sums and per-account drift.
func (s *Store) AllBalances(ctx context.Context) ([]ledger.AccountBalanceRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	const q = `
		SELECT a.id, a.owner_id, a.currency,
		       COALESCE(SUM(CASE WHEN e.direction = 'credit' THEN e.amount_minor
		                         WHEN e.direction = 'debit'  THEN -e.amount_minor
		                         ELSE 0 END), 0)::BIGINT
		FROM accounts a
		LEFT JOIN entries e ON e.account_id = a.id
		GROUP BY a.id, a.owner_id, a.currency
	`
	rows, err := s.pool.Query(ctx, q)
	if err != nil {
		return nil, wrap(err)
	}
	defer rows.Close()

	out := make([]ledger.AccountBalanceRow, 0)
	for rows.Next() {
		var (
			id       uuid.UUID
			owner    string
			currency string
			sumMinor int64
		)
		if err := rows.Scan(&id, &owner, &currency, &sumMinor); err != nil {
			return nil, wrap(err)
		}
		out = append(out, ledger.AccountBalanceRow{
			AccountID:    id.String(),
			OwnerID:      owner,
			Currency:     currency,
			BalanceMinor: sumMinor,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, wrap(err)
	}
	return out, nil
}

// PostTransfer performs the double-entry posting inside a single transaction.
// The 10-step protocol (DESIGN.md §5 and §6) is:
//
//  1. Validate the input outside the transaction (cheap checks).
//  2. BEGIN.
//  3. Lock both accounts FOR UPDATE in deterministic (ORDER BY id) order.
//     Fewer than 2 rows returned => ErrAccountNotFound.
//  4. Both accounts' currency must equal the amount's currency.
//  5. For user-type From accounts, compute the live balance from entries and
//     reject on insufficient funds. System accounts skip this check.
//  6. Canonicalize the request body.
//  7. Build the response BEFORE the insert using pre-minted IDs + timestamps,
//     then INSERT the transfer row with ON CONFLICT (idempotency_key) DO NOTHING
//     RETURNING id. This lets us include a complete response_body in the same
//     insert and avoid an UPDATE round-trip.
//  8. If a row was inserted: insert both entries with those pre-minted IDs and
//     COMMIT; the pre-built Transfer value is what we return.
//  9. If no row was inserted: another transaction owns this key. Read the
//     stored request_body/response_body. Canonical match => return the stored
//     Transfer. Mismatch => ErrIdempotencyConflict.
//  10. Any pgx error rolls back via the deferred Rollback.
func (s *Store) PostTransfer(ctx context.Context, in ledger.PostTransferInput) (ledger.Transfer, error) {
	if err := ctx.Err(); err != nil {
		return ledger.Transfer{}, err
	}

	// -- Step 1: pre-flight validation (matches the in-memory store).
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

	fromU, ok := parseAccountID(in.FromAccountID)
	if !ok {
		return ledger.Transfer{}, ledger.ErrAccountNotFound
	}
	toU, ok := parseAccountID(in.ToAccountID)
	if !ok {
		return ledger.Transfer{}, ledger.ErrAccountNotFound
	}

	// -- Step 2: BEGIN.
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return ledger.Transfer{}, wrap(err)
	}
	// Safety net: if we return before COMMIT, Rollback cleans up. pgx.Tx
	// treats Rollback after Commit as a no-op, so this is always safe.
	defer func() { _ = tx.Rollback(ctx) }()

	// -- Step 3: lock both accounts in deterministic order. Using = ANY($1)
	// with a uuid[] lets Postgres plan a single index lookup; ORDER BY id
	// inside the SELECT means lock acquisition order is independent of the
	// caller's argument order, so two transfers on the same pair cannot
	// circular-wait (DESIGN.md §5).
	const lockSQL = `
		SELECT id, owner_id, currency, account_type
		FROM accounts
		WHERE id = ANY($1)
		ORDER BY id
		FOR UPDATE
	`
	rows, err := tx.Query(ctx, lockSQL, []uuid.UUID{fromU, toU})
	if err != nil {
		return ledger.Transfer{}, wrap(err)
	}
	type lockedAcct struct {
		id       uuid.UUID
		owner    string
		currency string
		typ      ledger.AccountType
	}
	var locked []lockedAcct
	for rows.Next() {
		var la lockedAcct
		var typ string
		if err := rows.Scan(&la.id, &la.owner, &la.currency, &typ); err != nil {
			rows.Close()
			return ledger.Transfer{}, wrap(err)
		}
		la.typ = ledger.AccountType(typ)
		locked = append(locked, la)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return ledger.Transfer{}, wrap(err)
	}
	// fromU != toU was enforced above, so a fresh lock SHOULD return 2 rows.
	if len(locked) < 2 {
		return ledger.Transfer{}, ledger.ErrAccountNotFound
	}

	// Index back to from/to by id (lock set was ORDER BY id, not caller order).
	var fromAcct, toAcct lockedAcct
	for _, a := range locked {
		switch a.id {
		case fromU:
			fromAcct = a
		case toU:
			toAcct = a
		}
	}

	// -- Step 4: currency invariant. Cross-table equality is enforced in the
	// service layer for the amount/account match; here we reject any row-level
	// inconsistency the caller may have bypassed.
	amountCurrency := in.Amount.Currency()
	if fromAcct.currency != amountCurrency || toAcct.currency != amountCurrency {
		return ledger.Transfer{}, ledger.ErrAccountCurrencyMismatch
	}

	// Balance check is deferred until after the ON CONFLICT insert — running it
	// here would cause idempotent replays of drained accounts to fail with
	// ErrInsufficientFunds, violating DESIGN.md §6's verbatim-replay contract.
	// See the fresh-insert branch below.

	// -- Step 6: canonicalize the incoming request body. The service layer
	// already canonicalizes for real callers; direct callers of the store
	// (tests, internal plumbing) may pass pre-canonical bytes. Either way,
	// re-canonicalizing is idempotent and safe. We wrap the idempotency
	// package's parse error as ledger.ErrInvalidInput so the HTTP
	// classifier keeps mapping it to 400 invalid_input.
	canonicalReq, err := idempotency.CanonicalJSON(in.RequestBody)
	if err != nil {
		return ledger.Transfer{}, fmt.Errorf("%w: malformed JSON: %v", ledger.ErrInvalidInput, err)
	}

	// -- Step 7: build the full Transfer in memory using pre-minted IDs and a
	// single timestamp, serialize the response body, then INSERT the transfer
	// row with the response pre-computed. This is the cleaner variant of the
	// protocol note: no follow-up UPDATE, no need to read back inserted rows
	// just to fill the response.
	now := time.Now().UTC()
	transferID := uuid.MustParse(ledger.NewID())
	debitID := uuid.MustParse(ledger.NewID())
	creditID := uuid.MustParse(ledger.NewID())

	debit := ledger.Entry{
		ID:         debitID.String(),
		TransferID: transferID.String(),
		AccountID:  fromAcct.id.String(),
		Direction:  ledger.DirectionDebit,
		Amount:     in.Amount,
		CreatedAt:  now,
	}
	credit := ledger.Entry{
		ID:         creditID.String(),
		TransferID: transferID.String(),
		AccountID:  toAcct.id.String(),
		Direction:  ledger.DirectionCredit,
		Amount:     in.Amount,
		CreatedAt:  now,
	}
	transfer := ledger.Transfer{
		ID:             transferID.String(),
		IdempotencyKey: in.IdempotencyKey,
		Currency:       amountCurrency,
		RequestBody:    canonicalReq,
		CreatedAt:      now,
		Entries:        []ledger.Entry{debit, credit},
	}
	respBody, err := marshalResponseBody(transfer)
	if err != nil {
		return ledger.Transfer{}, fmt.Errorf("postgres: marshal response body: %w", err)
	}
	transfer.ResponseBody = respBody

	const insertTransferSQL = `
		INSERT INTO transfers (id, idempotency_key, currency, request_body, response_body, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (idempotency_key) DO NOTHING
		RETURNING id
	`
	var insertedID uuid.UUID
	err = tx.QueryRow(ctx, insertTransferSQL,
		transferID, in.IdempotencyKey, amountCurrency,
		canonicalReq, respBody, now,
	).Scan(&insertedID)

	switch {
	case err == nil:
		// -- Step 8: fresh insert. Now check balance (under the row-level lock
		// from Step 3) and insert entries. A failed balance check ROLLBACKS the
		// transaction, which un-commits the transfer row — matching §6's
		// "failures are not cached" rule. Replays skip this entire branch.
		if fromAcct.typ == ledger.AccountTypeUser {
			const balanceSQL = `
				SELECT COALESCE(SUM(CASE WHEN direction = 'credit' THEN amount_minor
				                         WHEN direction = 'debit'  THEN -amount_minor
				                         ELSE 0 END), 0)::BIGINT
				FROM entries
				WHERE account_id = $1
			`
			var bal int64
			if err := tx.QueryRow(ctx, balanceSQL, fromU).Scan(&bal); err != nil {
				return ledger.Transfer{}, wrap(err)
			}
			if bal < in.Amount.Minor() {
				return ledger.Transfer{}, ledger.ErrInsufficientFunds
			}
		}
		const insertEntrySQL = `
			INSERT INTO entries (id, transfer_id, account_id, direction, amount_minor, currency, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
		`
		if _, err := tx.Exec(ctx, insertEntrySQL,
			debitID, transferID, fromAcct.id, string(ledger.DirectionDebit),
			in.Amount.Minor(), amountCurrency, now,
		); err != nil {
			return ledger.Transfer{}, wrap(err)
		}
		if _, err := tx.Exec(ctx, insertEntrySQL,
			creditID, transferID, toAcct.id, string(ledger.DirectionCredit),
			in.Amount.Minor(), amountCurrency, now,
		); err != nil {
			return ledger.Transfer{}, wrap(err)
		}
		if err := tx.Commit(ctx); err != nil {
			return ledger.Transfer{}, wrap(err)
		}
		return transfer, nil

	case errors.Is(err, pgx.ErrNoRows):
		// -- Step 9: the idempotency key already exists. Replay comparison.
		// Read the stored row in the same transaction — read-committed is
		// sufficient because the conflicting row was committed before our
		// INSERT saw the conflict.
		const selectStoredSQL = `
			SELECT id, request_body, response_body, created_at, currency
			FROM transfers
			WHERE idempotency_key = $1
		`
		var (
			storedID       uuid.UUID
			storedReqRaw   []byte
			storedRespBody []byte
			storedCreated  time.Time
			storedCurrency string
		)
		if err := tx.QueryRow(ctx, selectStoredSQL, in.IdempotencyKey).Scan(
			&storedID, &storedReqRaw, &storedRespBody, &storedCreated, &storedCurrency,
		); err != nil {
			return ledger.Transfer{}, wrap(err)
		}
		// The stored request body is JSONB — Postgres normalizes JSONB to a
		// canonical form that is NOT byte-identical to CanonicalJSON() output
		// (spacing around commas/colons differs). Re-canonicalize both sides
		// so comparison is semantic, not bytewise-against-driver-formatting.
		storedCanonical, err := idempotency.CanonicalJSON(storedReqRaw)
		if err != nil {
			return ledger.Transfer{}, fmt.Errorf("postgres: canonicalize stored request body: %w", err)
		}
		if !bytes.Equal(storedCanonical, canonicalReq) {
			return ledger.Transfer{}, ledger.ErrIdempotencyConflict
		}

		// Match: return a Transfer rebuilt from the stored columns plus the
		// entries we read back. The ResponseBody is returned verbatim so
		// clients see identical JSON on replay (Stripe-style semantics).
		existingEntries, err := readEntriesForTransfer(ctx, tx, storedID)
		if err != nil {
			return ledger.Transfer{}, err
		}
		// The replay path does no writes; still commit so the FOR UPDATE
		// locks from step 3 release promptly.
		if err := tx.Commit(ctx); err != nil {
			return ledger.Transfer{}, wrap(err)
		}
		return ledger.Transfer{
			ID:             storedID.String(),
			IdempotencyKey: in.IdempotencyKey,
			Currency:       storedCurrency,
			RequestBody:    storedCanonical,
			ResponseBody:   storedRespBody,
			CreatedAt:      storedCreated,
			Entries:        existingEntries,
		}, nil

	default:
		// -- Step 10: unexpected pgx/pg error. Rollback via defer.
		// Unique-violation on idempotency_key must NOT reach here — ON CONFLICT
		// catches it. If we somehow see one, surface it loudly.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
			return ledger.Transfer{}, fmt.Errorf("postgres: unexpected unique_violation: %w", err)
		}
		return ledger.Transfer{}, wrap(err)
	}
}

// readEntriesForTransfer fetches the two entries for a stored transfer, in
// debit-first then credit order (matches ledger.Transfer.Entries contract).
func readEntriesForTransfer(ctx context.Context, q querier, transferID uuid.UUID) ([]ledger.Entry, error) {
	const sql = `
		SELECT id, transfer_id, account_id, direction, amount_minor, currency, created_at
		FROM entries
		WHERE transfer_id = $1
		ORDER BY CASE direction WHEN 'debit' THEN 0 ELSE 1 END, id
	`
	rows, err := q.Query(ctx, sql, transferID)
	if err != nil {
		return nil, wrap(err)
	}
	defer rows.Close()
	out := make([]ledger.Entry, 0, 2)
	for rows.Next() {
		var (
			id       uuid.UUID
			xid      uuid.UUID
			acct     uuid.UUID
			dir      string
			amtMinor int64
			cur      string
			created  time.Time
		)
		if err := rows.Scan(&id, &xid, &acct, &dir, &amtMinor, &cur, &created); err != nil {
			return nil, wrap(err)
		}
		m, err := money.New(amtMinor, cur)
		if err != nil {
			return nil, fmt.Errorf("postgres: entry money: %w", err)
		}
		out = append(out, ledger.Entry{
			ID:         id.String(),
			TransferID: xid.String(),
			AccountID:  acct.String(),
			Direction:  ledger.Direction(dir),
			Amount:     m,
			CreatedAt:  created,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, wrap(err)
	}
	return out, nil
}

// marshalResponseBody delegates to ledger.MarshalTransferResponse so the
// Postgres store persists the exact JSON bytes the HTTP handler serves on a
// fresh post. On a retry under the same idempotency key, those bytes are
// returned verbatim — both stores produce byte-identical output for the
// same inputs, as DESIGN.md §6 requires.
func marshalResponseBody(t ledger.Transfer) ([]byte, error) {
	return ledger.MarshalTransferResponse(t)
}
