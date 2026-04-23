package ledger

import (
	"encoding/json"
	"time"

	"github.com/guevarnation/supercool-ledger/internal/money"
)

// This file owns the wire shape of a POST /transfers, POST /deposits, and
// POST /withdrawals response. DESIGN.md §6 requires byte-for-byte replay of
// the original response on an idempotency retry; to make that contract
// enforceable at the store layer (which writes `response_body` on the
// transfer row), the canonical shape lives next to the service rather than
// the HTTP handler. The HTTP layer writes the resulting bytes verbatim —
// same JSON, same field order, same `Idempotency-Key` → same bytes, always.
//
// Keeping the struct and its tags here (not in internal/http) is the
// load-bearing detail: two packages can't fork on field order or omitempty
// rules because there's only one definition. The TransferResponse shape
// MUST NOT change without a coordinated release; existing clients rely on
// its field names, order, and types.

// transferResponseWire is the JSON shape of a posted transfer. Fields are
// listed in the order they must appear on the wire. entryResponseWire's
// Amount is money.Money so it serializes to {"amount_minor":N,"currency":C}
// (see money.Money.MarshalJSON) — identical to the previous handler-owned
// shape this replaced.
type transferResponseWire struct {
	ID             string              `json:"id"`
	IdempotencyKey string              `json:"idempotency_key"`
	Currency       string              `json:"currency"`
	CreatedAt      time.Time           `json:"created_at"`
	Entries        []entryResponseWire `json:"entries"`
}

type entryResponseWire struct {
	ID         string      `json:"id"`
	TransferID string      `json:"transfer_id"`
	AccountID  string      `json:"account_id"`
	Direction  string      `json:"direction"`
	Amount     money.Money `json:"amount"`
	CreatedAt  time.Time   `json:"created_at"`
}

// MarshalTransferResponse serializes the given Transfer into the canonical
// JSON bytes that both a fresh POST and an idempotency replay must return.
// Stores call this BEFORE inserting the transfer row so `response_body` on
// the row is exactly what the client saw. On replay, the store returns the
// stored bytes verbatim — the handler writes them to the ResponseWriter
// without re-marshaling, guaranteeing byte identity across retries.
//
// Only t.ID, t.IdempotencyKey, t.Currency, t.CreatedAt, and t.Entries
// participate in the output. t.RequestBody and t.ResponseBody are omitted
// intentionally: including them would recurse and bloat storage. Stores MAY
// call this with a Transfer whose ResponseBody is unset.
func MarshalTransferResponse(t Transfer) ([]byte, error) {
	entries := make([]entryResponseWire, len(t.Entries))
	for i, e := range t.Entries {
		entries[i] = entryResponseWire{
			ID:         e.ID,
			TransferID: e.TransferID,
			AccountID:  e.AccountID,
			Direction:  string(e.Direction),
			Amount:     e.Amount,
			CreatedAt:  e.CreatedAt,
		}
	}
	return json.Marshal(transferResponseWire{
		ID:             t.ID,
		IdempotencyKey: t.IdempotencyKey,
		Currency:       t.Currency,
		CreatedAt:      t.CreatedAt,
		Entries:        entries,
	})
}
