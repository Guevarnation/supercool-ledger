-- Seed the well-known USD system accounts. Their UUIDs are committed and
-- referenced by service code (see ledger.CashInUSDID / ledger.CashOutUSDID).
-- owner_id is the nil UUID — the auth middleware rejects any caller whose
-- OwnerID equals uuid.Nil, so the system owner is never a caller.
-- See DESIGN.md §4.

INSERT INTO accounts (id, owner_id, currency, account_type, created_at)
VALUES
    ('11111111-1111-1111-1111-111111111111',
     '00000000-0000-0000-0000-000000000000',
     'USD', 'system', NOW()),
    ('22222222-2222-2222-2222-222222222222',
     '00000000-0000-0000-0000-000000000000',
     'USD', 'system', NOW())
ON CONFLICT (id) DO NOTHING;
-- owner_id is stored as the canonical uuid.Nil string form; matches
-- ledger.SystemOwnerID.String().
