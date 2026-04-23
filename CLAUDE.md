# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Orientation

`DESIGN.md` is the authoritative spec and is kept in sync with the code. When a question is about *why* something is the way it is (schema shape, locking rules, idempotency semantics, reconciliation response), read the relevant section of `DESIGN.md` before exploring the code — section numbers are referenced in-source (e.g. `DESIGN.md §5`, `§6`, `§7`). `PROMPTS.md` is an exercise-mandated verbatim log of AI prompts; treat it as append-only historical record, not docs.

## Commands

```bash
# Default unit + in-memory-store suite. Fast, no Docker needed.
go test -race -count=1 ./...

# Postgres integration suite — spins up a real Postgres via testcontainers-go,
# applies migrations in lexical order, runs the shared conformance suite plus
# the concurrency torture test (DESIGN.md §10). Requires Docker.
go test -race -count=1 -tags integration ./internal/storage/postgres/...

# Run a single test (example)
go test -race -run TestTransfer_Concurrent ./internal/ledger/...

# Build / run the server
go run ./cmd/api/                                   # memory mode
DATABASE_URL="postgres://..." go run ./cmd/api/    # postgres mode

gofmt -l .   # formatting check (project has no separate linter wired)
```

There is no `Makefile`, `Dockerfile`, or `docker-compose.yml` populated — the files exist but are empty stubs. `infra/terraform/` is likewise empty. These are documented in `DESIGN.md` §3 / §9 but intentionally not implemented for this submission.

## Architecture — the non-obvious parts

**Double-entry ledger, balances are derived not stored.** There is no `balance` column on `accounts`. Balance = `SUM(credits) − SUM(debits)` over `entries`, computed on read. A correction is a new compensating transfer, never an UPDATE or DELETE. Money is always `int64` minor units — no floats anywhere in the money path.

**Every transfer writes exactly two entries (debit + credit), equal amount, same currency.** One-sided user operations (deposits, withdrawals) post against seeded **system accounts** (`cash_in_USD`, `cash_out_USD`) so the two-entry invariant holds universally. The global invariant: Σ(all account balances, user + system, per currency) == 0. `GET /reconcile` (admin-only) verifies this.

**System-account IDs differ by store backend — and this asymmetry is load-bearing.** The Postgres migration `0002_seed_system_accounts.up.sql` seeds fixed canonical UUIDs (`1111…`, `2222…`) that `ledger.NewService`'s defaults point at. The in-memory store mints its own UUIDs at startup, so `cmd/api/main.go:buildService` creates the two system accounts and injects their IDs via `ledger.WithCashInUSD` / `ledger.WithCashOutUSD`. If you add a new system account, update both paths.

### Layering

- `internal/ledger/` — domain. Owns validation, authorization against `CallerContext`, request-body canonicalization, and the cross-table currency invariant. Defines `Store` interface.
- `internal/storage/{memory,postgres}/` — `Store` implementations. Own atomicity, locking, persistence.
- `internal/storage/storagetest/suite.go` — **shared conformance suite**. Both backends must pass the same tests; add new `Store` behavior tests here, not per-backend. The memory store test file runs the suite directly; the postgres suite is behind the `integration` build tag and uses a single testcontainer shared across subtests via `TRUNCATE + reseed`.
- `internal/http/` — thin HTTP layer. Parsing, validation shape, response encoding, middleware (auth, request-ID, metrics). **No business logic** — keep it that way.
- `internal/money/` — the `Money` value type. All arithmetic goes through it; never reach into `amount_minor` by hand.
- `internal/idempotency/` — canonical-JSON encoder + key validation. Used by the service layer for replay comparison.
- `internal/metrics/` — stdlib-only Prometheus text emitter. One process-singleton `Registry` is wired in `main.go` and threaded to both the `ledger.Service` (via `WithMetrics`) and the HTTP middleware, so `/metrics` emits both layers' samples in one scrape.

### Concurrency & idempotency rules that must not drift

- **Lock ordering.** `PostTransfer` in both stores locks accounts in `ORDER BY id` (Postgres: `SELECT … FOR UPDATE ORDER BY id`; memory: mutex acquired in sorted order). Any change that touches this ordering is a correctness regression — reverse-direction transfers will deadlock. See `DESIGN.md` §5.
- **Self-transfers are rejected before locking** (`ErrSelfTransfer`).
- **Idempotency replay comparison is canonical-JSON, not raw bytes.** Use `idempotency.CanonicalJSON` on both sides. Raw-byte compare produces phantom 409s on trivial client serialization differences.
- **`transfers.response_body` is `BYTEA`, not `JSONB`.** The contract guarantees *byte-for-byte* identical replay responses; `JSONB` normalizes on write and would break that. `request_body` stays `JSONB` because it's re-canonicalized on read before comparison.
- **Failures are not cached.** No `transfers` row is written on failure — a retry with the same key re-evaluates against current state. Only successes bind the key.
- Idempotency key uniqueness is currently *global* (not scoped by caller). This is a known exercise-scope gap (`DESIGN.md` §6, §8). Production fix: composite `UNIQUE (caller_id, idempotency_key)`.

### Migrations are out-of-band

The binary does NOT run migrations. Tests apply them via `testcontainers` setup; production is expected to run `golang-migrate` as a separate step (ECS pre-deploy task, etc.). If you add a migration, update both `migrations/` and verify `internal/storage/postgres/testcontainer_test.go` still picks it up (it reads the folder in lexical order).

### Auth

Stubbed. `cmd/api/main.go:devAuthTokens` returns a hardcoded `token → CallerContext` map; `internal/http` middleware looks up the bearer token against it and injects the resulting `CallerContext { OwnerID, Role }`. Dev tokens: `dev-admin-token` (admin), `dev-user-1-token`, `dev-user-2-token`. Authorization checks happen in the service layer against `CallerContext.OwnerID`; `/reconcile` additionally requires `Role == RoleAdmin`. The nil-UUID owner is the system owner and is rejected by the middleware — it can never appear as a caller.

## Dependency posture

Minimal by design (supply-chain argument in `DESIGN.md` §3, §8). Direct runtime deps are only `jackc/pgx/v5` and `google/uuid`; `testcontainers-go` is test-only. HTTP, logging, and metrics use stdlib (`net/http`, `log/slog`, hand-rolled Prometheus emitter). Before adding a new dependency, check whether stdlib covers it — the existing code deliberately avoids common choices (chi, zap, prometheus/client_golang) to keep the surface small.
