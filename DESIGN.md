# SuperCool Finances — Ledger Service

A service for managing customer account balances, built with safety, concurrency, and data consistency as first principles.

---

## 1. Problem framing

This service owns account balances and the movement of money between them. In a financial context, three properties matter more than anything else:

1. **Correctness.** A balance must never be wrong. The sum of money in the system must be conserved across every operation.
2. **Safety under concurrency.** Two operations on the same account must never interleave in a way that violates invariants (e.g., double-spend, negative balance when not allowed).
3. **Auditability.** Every change must be reconstructable. You cannot "fix" a balance by overwriting it; you correct it by posting a compensating entry.

Everything in this design is downstream of those three goals.

---

## 2. Architectural style

**Decision: a single, well-bounded service — a monolith that is microservice-shaped.**

The prompt suggests microservices. I considered splitting this into separate services (accounts, ledger, transfers, auth) but rejected it for a system at this stage. Premature decomposition is a common failure mode: distributed systems pay a real cost in latency, partial-failure handling, and operational burden, and those costs are only worth paying when a clear scaling or ownership boundary justifies them.

Instead, the service is structured so it _can_ be split later without rewriting:

- The ledger logic lives behind a `Store` interface and a `LedgerService` boundary. It knows nothing about HTTP or auth.
- The HTTP layer is thin — parsing, validation, response shaping. No business logic.
- Auth is stubbed behind a middleware that produces a `CallerContext`. Replacing it with a call to a real auth service is a one-file change.

**If this service grew past the point where a monolith made sense, I would extract in this order:**

1. **Auth** (easy — already isolated behind middleware).
2. **Notifications / webhooks** for transaction events, consumed from an outbox table.
3. **Reporting / analytics**, reading from a read replica.

The ledger itself would stay as a single authoritative service until account-ID sharding became necessary (see §9).

### Internal structure

A lightweight layered structure, not Clean Architecture. CA's ceremony is unjustified at this scope; the useful idea (dependency inversion at the storage boundary) is preserved via the `Store` interface.

```
.
├── cmd/
│   └── api/
│       └── main.go              # entrypoint + wiring
├── internal/
│   ├── ledger/                  # domain: accounts, entries, transfers, invariants
│   ├── money/                   # Money value type, integer-minor-unit arithmetic
│   ├── http/                    # handlers, middleware, routing
│   ├── storage/                 # Store interface + postgres + memory implementations
│   └── idempotency/             # idempotency key handling
├── migrations/                  # SQL migrations
├── infra/
│   └── terraform/               # IaC for AWS
├── docker-compose.yml
├── Dockerfile
├── Makefile
├── go.mod
├── README.md
├── DESIGN.md
└── PROMPTS.md
```

Package names are domain-named (`ledger`, `money`, `storage`) rather than role-named (`service`, `repository`, `domain`) — the former is idiomatic Go, the latter reads as Java/Spring vocabulary.

---

## 3. Technology choices

| Choice                                            | Reason                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| ------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| **Go 1.22+**                                      | Strong concurrency primitives (the exercise's named concerns), a standard library that covers HTTP, SQL, and testing without third-party frameworks, and static binaries that deploy cleanly to containers.                                                                                                                                                                                                                                                              |
| **`net/http` standard library**                   | Go 1.22's pattern-matching mux covers routing needs. Every dependency is a liability — a lesson underlined by the recent supply-chain attacks on npm and PyPI (Shai-Hulud, the compromised `axios` releases, and the PyPI typosquatting waves of the last year). Using stdlib here is a deliberate security posture, not laziness.                                                                                                                                       |
| **PostgreSQL (via `pgx`)**                        | ACID transactions and row-level locking are load-bearing in this design. `pgx` is widely audited, actively maintained, and the de facto Postgres driver for Go.                                                                                                                                                                                                                                                                                                          |
| **`shopspring/decimal`** _(considered, rejected)_ | Rejected in favor of `int64` minor-units. Money as integer cents is the industry-standard approach for ledgers; decimals add a dependency and computational overhead without a real correctness benefit at this precision. Floats were never on the table.                                                                                                                                                                                                               |
| **`sqlc`** _(optional)_                           | Type-safe SQL without an ORM. Considered adding it for production ergonomics; left out of the submission to keep dependency surface minimal.                                                                                                                                                                                                                                                                                                                             |
| **Docker + Docker Compose**                       | One-command local setup (`docker compose up`) covering the app + Postgres.                                                                                                                                                                                                                                                                                                                                                                                               |
| **Terraform**                                     | Industry-standard IaC; cloud-agnostic syntax even though the target here is AWS.                                                                                                                                                                                                                                                                                                                                                                                         |
| **`golang-migrate` CLI**                          | Migrations run as a separate operational step, not from the application binary. `docker-compose` runs a dedicated migrator container before the app starts, matching how production should work (ECS pre-deploy task, CodeBuild step, etc.). Embedding the migrator library in the Go binary was considered and rejected: it adds a dependency to runtime and blurs the line between "app running" and "schema ready," both of which should be observable independently. |

### Dependencies, explicitly

| Package                   | Purpose         | Justification                                                                                             |
| ------------------------- | --------------- | --------------------------------------------------------------------------------------------------------- |
| `github.com/jackc/pgx/v5` | Postgres driver | Required; stdlib `database/sql` works but pgx is better-performing and has first-class Postgres features. |
| `github.com/google/uuid`  | UUID generation | Tiny, stable, widely used.                                                                                |

That's it. Every added dependency was weighed against the supply-chain risk argument above.

---

## 4. Data model — a double-entry ledger

**This is the most important decision in the design.**

The naive approach is to store a `balance` column on `accounts` and update it with each transaction. This is how most tutorials teach it and it is wrong for a system that matters. You lose auditability, you invite race conditions, and you have no way to prove correctness after the fact.

Instead, the canonical fintech approach: **double-entry bookkeeping**. Balances are not stored — they are _derived_ from an append-only log of entries.

### Schema

```sql
CREATE TABLE accounts (
    id            UUID PRIMARY KEY,
    owner_id      UUID NOT NULL,
    currency      TEXT NOT NULL CHECK (length(currency) = 3),
    account_type  TEXT NOT NULL CHECK (account_type IN ('user', 'system')),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE transfers (
    id                UUID PRIMARY KEY,
    idempotency_key   TEXT UNIQUE NOT NULL,
    currency          TEXT NOT NULL CHECK (length(currency) = 3),
    request_body      JSONB NOT NULL,   -- for Stripe-style idempotency replay comparison
    response_body     BYTEA NOT NULL CHECK (octet_length(response_body) > 0),   -- stored original successful response, returned verbatim on replay
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE entries (
    id            UUID PRIMARY KEY,
    transfer_id   UUID NOT NULL REFERENCES transfers(id),
    account_id    UUID NOT NULL REFERENCES accounts(id),
    direction     TEXT NOT NULL CHECK (direction IN ('debit', 'credit')),
    amount_minor  BIGINT NOT NULL CHECK (amount_minor > 0),
    currency      TEXT NOT NULL CHECK (length(currency) = 3),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Supports history pagination AND the derived-balance aggregate via index-only scan.
CREATE INDEX idx_entries_account_created ON entries(account_id, created_at DESC, id);
CREATE INDEX idx_entries_account_direction ON entries(account_id, direction) INCLUDE (amount_minor);
```

**Notes on the schema:**

- `transfers` has no `status` column. Only successful posts are persisted; failures aren't written (see §6 for the idempotency semantics this implies).
- `transfers.response_body` is `BYTEA`, not `JSONB`. The idempotency contract (§6) promises byte-for-byte identical replays, and Postgres normalizes JSONB on write — stripping whitespace and reordering keys — so bytes read back differ from bytes written. `BYTEA` stores the opaque blob verbatim, which is exactly what a verbatim-replay contract needs. `transfers.request_body` stays `JSONB` because it is a comparison input, not a verbatim output: both the stored row and the incoming body are re-canonicalized via `CanonicalJSON` before comparison, so JSONB's normalization is irrelevant on that path, and keeping the column as JSONB preserves psql inspectability and the implicit valid-JSON check.
- `transfers.currency` plus the matching CHECK on `entries.currency` lifts the "same-currency both sides" invariant from application code into the database at the row level. Cross-table equality (entry currency == transfer currency == account currency) is enforced in the service layer — Postgres CHECKs can't span tables, and a trigger-based approach wouldn't translate to the in-memory store. One integration test deliberately violates this to prove the service catches it.
- `currency` is `TEXT` with a length check, not `CHAR(3)` — `CHAR(3)` pads with spaces and `'USD' != 'USD '` footguns are real.
- **System accounts** are seeded in a migration with fixed, committed UUIDs so tests and service code reference them statically. For the submission, only USD is seeded: `cash_in_USD` (`11111111-1111-1111-1111-111111111111`) and `cash_out_USD` (`22222222-2222-2222-2222-222222222222`). Both have `owner_id = 00000000-0000-0000-0000-000000000000` (the nil UUID). The auth middleware rejects any request whose `CallerContext.OwnerID` is the nil UUID, so the system owner is never a caller.
- **Currency is treated as an opaque 3-char code at the server.** The **code** is validated against a USD-only allowlist (unknown codes are rejected at construction); the **scale** is not — per-ISO-4217 minor-unit enforcement (e.g., rejecting `amount_minor: 1999, currency: "JPY"` because JPY has zero minor units) is deliberately out of scope for the submission. USD is the only allowlisted currency, so scale mismatch cannot occur in practice. When FX lands (§13), a `currencies` metadata table defines per-code scale and validation moves server-side.

### Rules the ledger enforces

1. **Every transfer produces exactly two entries** — one debit, one credit — of equal amount and matching currency.
2. **Entries are immutable.** No UPDATE, no DELETE. A correction is a new compensating transfer.
3. **Balance is derived**: `SUM(credits) - SUM(debits)` for an account, computed on read, accelerated by a covering index on `(account_id, direction)`. The covering index reduces the read width (index-only scan) but not the row count, so hot system accounts like `cash_in_USD` still scan linearly with all-time deposits. This is acceptable at submission scale; the §9 scaling roadmap's 100k-user row describes the transactional snapshot-table plan that replaces it without sacrificing auditability.
4. **Money is `BIGINT` minor units** (cents, centavos). No floats, ever.
5. **External money** (deposits, withdrawals) is posted against **system accounts** (`cash_in`, `cash_out`). This keeps the invariant clean: every transfer has two sides, even one-sided user operations.

### Invariant

For any valid point-in-time snapshot: **the sum of credits across all accounts equals the sum of debits.** Equivalently, summing balances across _user and system accounts together_ yields zero — user balances alone do not sum to zero, because deposits and withdrawals create offsetting positions in the `cash_in` / `cash_out` system accounts. A reconciliation endpoint verifies this globally (see §7).

---

## 5. Concurrency strategy

The canonical race condition for a ledger: two concurrent withdrawals both read balance=100, both approve a 80 withdrawal, balance ends at -60. The defense must be explicit, not accidental.

**Chosen approach: pessimistic locking with deterministic lock ordering.**

Before locking anything, the service rejects self-transfers (`from_account_id == to_account_id`) with `ErrSelfTransfer`. A self-transfer would post a debit and a credit on the same account — technically invariant-preserving, but semantically meaningless and almost certainly a client bug.

Inside a transfer's database transaction:

```sql
BEGIN;
-- Lock accounts in deterministic order (lower UUID first) to prevent deadlocks
SELECT id FROM accounts WHERE id IN ($1, $2) ORDER BY id FOR UPDATE;
-- Compute live balances from entries, validate sufficient funds
-- Insert transfer row (with idempotency_key; UNIQUE constraint catches duplicates)
-- Insert two entries (debit + credit)
COMMIT;
```

**Why this over the alternatives:**

- **Optimistic locking (version column + retry).** Good for low-contention workloads. A ledger has pathologically high contention on hot accounts (e.g., a system cash account every deposit touches). Retry storms under load would be worse than a short lock.
- **Serializable isolation (`SET TRANSACTION ISOLATION LEVEL SERIALIZABLE`).** Gives Postgres-managed correctness but with higher serialization-failure rates; in practice still requires retry handling and costs more reasoning.
- **Single-writer actor per account (channel-fed goroutine).** Elegant at small scale but doesn't survive multi-instance deployment — the actor only exists in one process. Rejected as architecturally incompatible with horizontal scaling.

**Deadlock prevention:** the `ORDER BY id` in the `FOR UPDATE` is load-bearing. Any two transfers touching the same pair of accounts will acquire locks in the same order, so they can never circular-wait.

**Starvation:** acceptable for this scope. Production would add row-lock timeouts and observability on long waits.

---

## 6. Idempotency

Every mutating endpoint (`POST /transfers`, `POST /deposits`, `POST /withdrawals`) requires an `Idempotency-Key` header. This is table stakes in payments: network retries are a fact of life, and double-charging a customer because of a flaky mobile connection is unacceptable.

**Semantics (Stripe-style):**

1. **Successful posts are cached.** The `transfers` row stores the original request body and response body. A retry with the same key and a matching request body returns the stored response unchanged — byte-for-byte, same transfer ID, same timestamps.
2. **Request-body mismatch is a conflict.** A retry with the same key but a different body returns `409 idempotency_conflict`. This catches the case where a client reuses a key by accident across semantically different operations.
3. **Failures are not cached.** If a request fails — insufficient funds, currency mismatch, validation error — no row is written. A retry with the same key runs the operation again and is evaluated against current state. This is the correct behavior: the failure never committed, so retrying is safe. A subsequent successful attempt with that key writes the row and caches the success from that point forward.

**Implementation:**

- `transfers.idempotency_key` has a `UNIQUE` constraint.
- On `POST /transfers`: begin transaction, attempt to insert the transfer row alongside its two entries. Use `INSERT … ON CONFLICT (idempotency_key) DO NOTHING RETURNING id`. If a row is returned, the insert was fresh and the transaction commits normally. If no row is returned, the key already exists: read the existing row (same transaction, read-committed is sufficient because the conflicting row was committed before our attempt) and run the replay comparison below.
- **Request-body comparison is canonical-JSON, not raw bytes.** Both the stored `request_body` and the incoming body are parsed to `map[string]any`, re-encoded with sorted keys and no extraneous whitespace, then compared. Raw-byte comparison produces phantom 409s from trivial client-side serialization differences (key order, whitespace, optional fields omitted vs. set to null) — unacceptable ergonomics for a payments API.
- Keys are opaque strings; clients SHOULD use UUIDs. **Uniqueness is global in this service for submission simplicity.** Two unrelated callers submitting the same key with the same canonical request body would have caller B receive caller A's response — a real cross-tenant information leak under the stubbed auth. This is a known, scoped exercise limitation (see §8); the one-line production fix is a composite `UNIQUE (caller_id, idempotency_key)` constraint.

---

## 7. API surface

Minimal and deliberate. Depth over breadth.

| Method | Path                          | Purpose                                                                                                  |
| ------ | ----------------------------- | -------------------------------------------------------------------------------------------------------- |
| `POST` | `/accounts`                   | Create a user account.                                                                                   |
| `GET`  | `/accounts/{id}`              | Account metadata + current derived balance.                                                              |
| `GET`  | `/accounts/{id}/transactions` | Paginated entry history for an account.                                                                  |
| `POST` | `/transfers`                  | Move funds between two accounts. Requires `Idempotency-Key`.                                             |
| `POST` | `/deposits`                   | Credit a user account from the cash_in system account.                                                   |
| `POST` | `/withdrawals`                | Debit a user account to the cash_out system account.                                                     |
| `GET`  | `/reconcile`                  | Admin-only. Verifies the global invariant per-currency. Response shape below.                            |
| `GET`  | `/healthz`                    | Liveness.                                                                                                |
| `GET`  | `/readyz`                     | Readiness (includes DB ping).                                                                            |

**`/reconcile` response shape.** Verifies that for each currency, `Σ(balances of accounts in that currency) == 0`.

```json
{
  "status": "balanced",
  "per_currency": {
    "USD": { "sum_minor": 0, "account_count": 42 }
  },
  "drift_detail": []
}
```

When `status` is `"drift"`, `drift_detail` contains per-account breakdowns for the affected currencies so an operator can chase the offender.

### Request/response conventions

- JSON bodies, `application/json`.
- **All money fields are integer minor units plus a currency code. No floats in transit.** A request to move $19.99 sends `{"amount_minor": 1999, "currency": "USD"}`, not `{"amount": 19.99}`. This mirrors Stripe's convention and eliminates any chance of float drift at the API boundary. The client is responsible for knowing each currency's scale (USD/MXN = 2 decimals, JPY = 0, BTC = 8).
- **Int64 safety for JSON clients.** JSON numbers are safe up to 2^53 (~9 × 10^15); at `amount_minor` granularity that's ~$90 trillion in USD, well past any realistic balance. Should a future requirement push past this, amounts would migrate to string encoding. Documented here so the limit is explicit.
- Errors follow a consistent shape: `{"error": {"code": "...", "message": "..."}}`.
- All mutating endpoints require `Idempotency-Key`.
- Authenticated requests carry `Authorization: Bearer <token>` — stubbed in this service (see §8).
- **Pagination** on `/accounts/{id}/transactions` is cursor-based. The cursor is the base64-encoded composite `(created_at, id)` of the last item returned; default page size 50, max 200. Composite ordering keeps pagination stable across duplicate timestamps — which is common for entries written in the same transaction.
- **Balance reads are atomic.** `GET /accounts/{id}` returns metadata and balance from a single `JOIN + GROUP BY` query, not two separate reads. A concurrent transfer cannot land between the reads and produce a transiently-wrong balance.

---

## 8. Security

### In-scope for this submission

- **Input validation** at the handler layer. Rejected fields produce 400s with clear error codes.
- **Prepared statements everywhere** via pgx — SQL injection is structurally impossible.
- **No money as floats.** Eliminates a whole class of rounding-based correctness bugs.
- **Idempotency** (§6) closes the double-charge attack surface under retries.
- **Auth stub** — a middleware extracts `CallerContext { OwnerID, Role }` from a bearer token. For the submission, tokens are lookup keys against a small dev map mapping tokens to caller contexts; in production this would be a JWT from the real auth service (validated against a JWKS endpoint), and the ledger would not issue or manage credentials itself. MFA, password policies, and session management are explicitly _not_ this service's concern.
- **Authorization** — every request is checked against the caller's `OwnerID`. A caller cannot read another owner's accounts, and cannot debit an account they don't own; crediting another owner's account is permitted — that's a normal payment. Admin (`Role = "admin"`) bypasses per-account ownership checks on every endpoint, and is additionally required to call `/reconcile` (a global read that would otherwise leak cross-tenant balance information). Admin is intended for operator tooling — ops/support reading any account, posting compensating transfers, and similar; regular users always have `Role = ""` and are strictly scoped to `OwnerID`.
- **Structured logging without PII.** Request IDs, caller IDs, and error codes are logged; account balances and user-identifying data are not.
- **Known exercise-scope gaps.** Two are called out explicitly rather than left implicit: (1) cross-caller idempotency-key collisions are a cross-tenant information-leak vector under global key uniqueness (§6), resolved in production by scoping uniqueness to `(caller_id, idempotency_key)`; (2) the currency **code** is validated against a USD-only allowlist today, but per-ISO-4217 **scale** enforcement (e.g., rejecting `{amount_minor: 1999, currency: "JPY"}` because JPY has zero minor units) is deliberately out of scope (§4) and moves server-side when multi-currency support lands (§13).

### Production posture (what the deployment assumes)

- **TLS termination at the load balancer** with ACM-managed certificates.
- **Secrets in AWS Secrets Manager**, loaded at container start; never in environment files committed to the repo.
- **IAM task roles** for ECS — no long-lived AWS credentials on the instance.
- **WAF in front of the ALB** with AWS managed rule sets (Core Rule Set, Known Bad Inputs, SQLi, rate-based rules).
- **Operator MFA** required on all IAM principals with console access.
- **Dependency hygiene.** The short dependency list (§3) is a deliberate defense against supply-chain attacks — the npm and PyPI incidents of the last year are a live threat model, and minimizing surface area is the cheapest defense available.

---

## 9. Deployment architecture

### What the Terraform in `infra/terraform/` provisions

A single-region, multi-AZ deployment on AWS:

```
Internet
   │
   ▼
┌──────────────────────────────────────────────┐
│                    WAF                       │
│  (AWS managed rules: CRS, KBI, SQLi, rate)   │
└──────────────────────────────────────────────┘
   │
   ▼
┌──────────────────────────────────────────────┐
│    Application Load Balancer (public subnets)│
│    TLS termination via ACM                   │
└──────────────────────────────────────────────┘
   │
   ▼
┌──────────────────────────────────────────────┐
│   ECS Fargate (private subnets, 2 AZs)       │
│   - Graviton (ARM64) tasks                   │
│   - 2 tasks min, autoscaled on CPU + RPS     │
│   - IAM task role, Secrets Manager injection │
└──────────────────────────────────────────────┘
   │
   ▼
┌──────────────────────────────────────────────┐
│   Aurora Serverless v2 Postgres (Multi-AZ)   │
│   (private subnets, no public access)        │
└──────────────────────────────────────────────┘
```

- **VPC** with public subnets for the ALB only; ECS and RDS live in private subnets with egress via NAT for OS/package updates.
- **ECS Fargate on Graviton** — Fargate because the service is stateless and I don't want to manage EC2 instances for an API of this scope. Graviton (ARM64) for the ~20% price/performance win; the Go build produces ARM binaries cleanly. The Dockerfile builds `--platform=linux/arm64` explicitly — a silent amd64 build on an ARM target fails at task start, which is the kind of deployment footgun worth pre-empting.
- **Aurora Serverless v2** because the workload is spiky by nature (financial services see heavy diurnal and end-of-month patterns), and paying for provisioned capacity at 3am is waste. Multi-AZ gives automatic failover within the region.
- **Secrets Manager** for the DB password, rotated automatically.
- **CloudWatch** for logs and metrics; alarms on 5xx rate, p99 latency, and DB CPU.

### Why not more

I considered multi-region active-active with Aurora Global Database and rejected it for this exercise. Cross-region active-active on a stateful financial service introduces real cross-region conflict-resolution problems that cannot be credibly solved in a take-home — Aurora Global replication is asynchronous (sub-second but not zero), and claiming automatic failover with zero data loss would be dishonest. The right path is documented below.

### Scaling roadmap

| Stage           | Change                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| --------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| **~10k users**  | Current design handles this comfortably.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| **~100k users** | The derived-balance SUM aggregate on hot system accounts (`cash_in_USD` grows with every deposit ever) becomes the first real perf cliff, despite the covering index. The fix: introduce a `balance_snapshots` table updated within the same transaction as entry inserts. Entries remain the source of truth; the snapshot is a transactional cache with periodic `SUM(entries) == snapshot` integrity checks as part of reconciliation. This is a deliberate denormalization, not a shortcut — the ledger's auditability properties are preserved. Also add read replicas for `GET /accounts/*` endpoints, PgBouncer for connection pooling, and formal rate limiting. |
| **~1M users**   | Event emission via transactional outbox → SQS/SNS for downstream consumers (notifications, analytics). Cache derived balances with invalidation on write.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| **Global**      | Aurora Global Database with a warm standby in a second region — RTO ~1min, RPO <1s. Multi-region **active-active** would require sharding the ledger by account ID (each account has a home region) and routing accordingly; cross-region transfers become a two-phase operation. Non-trivial, and only worth doing when the business case demands it.                                                                                                                                                                                                                                                                                                                   |

---

## 10. Testing strategy

1. **Unit tests** on the ledger domain — table-driven, covering every validation branch, currency mismatches, insufficient-funds cases, and malformed inputs.
2. **Integration tests** against a real Postgres via testcontainers-go. These exercise the full transfer path, including the `FOR UPDATE` locking.
3. **Concurrency test — the one that actually matters.** Spin up ~200 goroutines performing random transfers among ~20 accounts, starting from known opening balances. After all goroutines complete, assert that the sum of balances across all user accounts equals the net of deposits minus withdrawals, and that the reconciliation endpoint passes. This test is the empirical proof that the locking strategy works.
4. **Idempotency tests** — fire the same request with the same key 100 times concurrently; assert exactly one transfer was posted.

---

## 11. Observability

- **Structured logs** (`slog`) with request ID, caller ID, transfer ID, and outcome on every mutating request.
- **Metrics** exposed for scrape: request count, latency histogram by endpoint, transfer success/failure rates, reconciliation status.
- **Request IDs.** A middleware accepts an incoming `X-Request-ID` header if it parses as a UUID; otherwise it mints a fresh UUID. The ID is echoed in the response header and included in every log line for the request. This makes traces usable without requiring every client to generate IDs correctly.

---

## 12. Trade-offs I made deliberately

| Trade-off                            | Chose                                              | Gave up                                     |
| ------------------------------------ | -------------------------------------------------- | ------------------------------------------- |
| Monolith vs. microservices           | Monolith with clean internal boundaries            | Independent deploy/scale per concern        |
| Pessimistic locking                  | Correctness under contention, simple reasoning     | Peak throughput on cold paths               |
| Derived balances (no balance column) | Auditability, correctness-by-construction          | Slightly more expensive reads               |
| Go stdlib over frameworks            | Minimal supply-chain surface                       | Some ergonomics (middleware chaining, etc.) |
| Single region multi-AZ               | Honest about what's actually fault-tolerant        | Regional-outage survivability               |
| Stubbed auth                         | Focus on ledger correctness, which is the exercise | A production-realistic auth story           |

---

## 13. What I'd do with more time

1. **Transactional outbox** for emitting events (`TransferPosted`, `AccountCreated`) to a message bus — the right way to keep downstream systems consistent without distributed transactions.
2. **Hold / authorize / capture** flow, like real card networks — a transfer can be held (funds reserved but not posted), then captured or released. Today the design does single-step post only.
3. **Currency conversion (FX), e.g. USD ↔ MXN.** Today the design enforces same-currency transfers. The extension is well-understood in cross-border fintech and worth sketching in full:
   - **Four entries per FX transfer, not two.** A 100 USD → MXN transfer at rate 17.00 posts:

     ```
     DEBIT   user_a_USD           10,000 USD  (100.00)
     CREDIT  fx_holding_USD       10,000 USD
     DEBIT   fx_holding_MXN      170,000 MXN  (1,700.00)
     CREDIT  user_b_MXN          170,000 MXN
     ```

   - **The invariant becomes per-currency, not global.** For each currency independently, the sum of all entries must be zero. The `fx_holding_*` system accounts absorb the FX exposure.

   - **Rates are snapshotted, never computed live.** A `fx_rates` table stores `(from_currency, to_currency, rate, valid_at)`; the transfer references a specific rate row so the calculation is deterministic and auditable.

   - **FX P&L reconciliation.** The difference between internal booking rates and the actual rate obtained from the external liquidity provider posts to an `fx_pnl` account, reconciled daily.

   - **Currency metadata (scale).** A `currencies` constant defines the minor-unit scale per ISO 4217 code: USD=2, MXN=2, JPY=0. The API rejects amounts that don't match the currency's scale.

   This is the pattern used by Wise, Revolut, and every serious cross-border platform. Adding it here would double the implementation surface (new tables, new reconciliation paths, rate sourcing) and was cut in favor of making the single-currency core rock-solid — but the design accommodates it without structural change.

4. **Background reconciliation job** running on a schedule, alerting on drift.
5. **Property-based tests** (e.g., with `gopter`) on the ledger invariants — randomly generated transfer sequences that must preserve the global sum.
6. **Rate limiting per caller** — in-memory token bucket in this service, Redis-backed in production.

---

## Appendix: AI usage

Per the exercise's instructions, `PROMPTS.md` contains every prompt issued to an AI assistant during development, together with the responses. AI was used for design review, boilerplate generation, and test case brainstorming; all architectural decisions documented above were made by me.
