-- SuperCool Finances ledger — initial schema.
-- See DESIGN.md §4.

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
    request_body      JSONB NOT NULL,
    -- response_body is BYTEA, not JSONB: DESIGN.md §6 promises byte-for-byte
    -- identical response on idempotent replay, and JSONB normalizes whitespace
    -- and key order on write so bytes read back != bytes written. Storing the
    -- opaque blob preserves the exact marshaled response. See DESIGN.md §4.
    response_body     BYTEA NOT NULL CHECK (octet_length(response_body) > 0),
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

CREATE INDEX idx_entries_account_created ON entries(account_id, created_at DESC, id);
CREATE INDEX idx_entries_account_direction ON entries(account_id, direction) INCLUDE (amount_minor);
