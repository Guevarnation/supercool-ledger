# Follow-ups

Items deferred in earlier passes. Nothing currently open — this file is kept
as a historical log of what was tracked and how it resolved.

## Resolved

- **`ErrSameAccount` → `ErrSelfTransfer`** — matched DESIGN.md §5.
- **`Transfer.Status` / `TransferStatus` removed** — DESIGN.md §4 dropped the `status` column; the Go type caught up.
- **`SumByCurrency` → `AllBalances`** — richer `/reconcile` shape per DESIGN.md §7.
- **System accounts seeded** — via `migrations/0002_seed_system_accounts.up.sql` and `ledger.CashInUSDID` / `ledger.CashOutUSDID` constants.
- **`Deposit` and `Withdraw` service methods** — thin wrappers over `PostTransfer` with the appropriate system counterparty.
- **Memory store idempotency replay uses canonical-JSON** — `bytes.Equal(existing.RequestBody, in.RequestBody)` in [internal/storage/memory/memory.go:241](internal/storage/memory/memory.go#L241). Matches the postgres store's behavior.
- **Offset-based pagination → cursor-based** — DESIGN.md §7 now honored. `ListEntries` takes `ListEntriesParams{After *EntryCursor, Limit int}` and returns `ListEntriesResult{Entries, NextCursor}`. HTTP exposes `?cursor=&limit=`.
- **Concurrent-same-key idempotency test** — DESIGN.md §10 item 4. `Idempotency_ConcurrentSameKey` in the shared suite; 100 goroutines, closed-channel start barrier, both backends pass.
- **Metrics endpoint** — DESIGN.md §11. `/metrics` emits Prometheus text format, stdlib-only. Instruments HTTP request count + latency histogram, transfer outcomes, reconciliation status.
- **`response_body` byte-identity** — explicit `Idempotency_ResponseBodyByteIdentity` test in the shared suite locks in the §6 verbatim-replay contract using `amount_minor > 2^53` to catch silent float re-encoding.
- **`BYTEA` zero-length CHECK** — `CHECK (octet_length(response_body) > 0)` added to `migrations/0001_initial.up.sql`.
- **`bytesEqual` → `bytes.Equal`** — local helper in `internal/storage/postgres/postgres.go` replaced with stdlib.
- **`CreateAccount` pre-validates owner_id is a UUID** — surfaces non-UUID input as `ErrInvalidInput` instead of a raw pg cast error.
- **money `round-trip into map` test** — no longer decodes through `float64`. Uses `json.RawMessage` with a 2^53+1 test value so precision regressions fail loudly.
- **money `TestUnmarshalJSON` tightened** — the missing-field rows now assert `errors.Is(err, ErrMissingField)` instead of only `err != nil`.
- **MinInt64 in Money** — accepted design. Documented on the `Money` type in [internal/money/money.go](internal/money/money.go). Real balances never approach int64 extrema; `Mul(-1)` correctly errors; `String` handles the negation trap via uint64.

## Remaining — non-code

- `Dockerfile`, `docker-compose.yml`, `Makefile`, `infra/terraform/` are empty. DESIGN.md §3 promises `docker compose up` for local setup; §9 describes a Terraform-provisioned ECS/Aurora deployment. These are infra artifacts, not code.
