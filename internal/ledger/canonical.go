package ledger

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// CanonicalJSON takes an arbitrary JSON document and returns its canonical
// form: parsed into a generic value and re-encoded with sorted keys and no
// extraneous whitespace. Used for idempotency replay comparison so that
// trivial client-side serialization differences (key order, whitespace,
// optional fields omitted vs. set to null) don't produce phantom 409s.
// See DESIGN.md §6.
//
// encoding/json sorts map[string]T keys lexicographically by default, so
// the re-encode step gives us stable, byte-comparable output.
func CanonicalJSON(raw []byte) ([]byte, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // preserve integer precision; no float round-trip
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("%w: malformed JSON: %v", ErrInvalidInput, err)
	}
	out, err := json.Marshal(v)
	if err != nil {
		// json.Marshal failing on a value produced by json.Decode is a stdlib
		// invariant violation; surface it rather than hide it.
		return nil, fmt.Errorf("canonical-encode failed: %w", err)
	}
	return out, nil
}

// ReconcileStatus is "balanced" when the global invariant holds, "drift"
// when at least one currency has a non-zero net.
type ReconcileStatus string

const (
	ReconcileStatusBalanced ReconcileStatus = "balanced"
	ReconcileStatusDrift    ReconcileStatus = "drift"
)

// CurrencyTotals is the per-currency summary returned by /reconcile.
type CurrencyTotals struct {
	SumMinor     int64 `json:"sum_minor"`
	AccountCount int   `json:"account_count"`
}

// AccountDrift identifies a single account that contributes to a currency's
// non-zero net. Surfaces in drift_detail so operators can chase the offender.
type AccountDrift struct {
	AccountID    string `json:"account_id"`
	OwnerID      string `json:"owner_id"`
	Currency     string `json:"currency"`
	BalanceMinor int64  `json:"balance_minor"`
}

// ReconcileReport is the response shape of GET /reconcile. PerCurrency is
// always populated (one entry per observed currency). DriftDetail is empty
// iff Status == ReconcileStatusBalanced.
type ReconcileReport struct {
	Status      ReconcileStatus            `json:"status"`
	PerCurrency map[string]CurrencyTotals  `json:"per_currency"`
	DriftDetail []AccountDrift             `json:"drift_detail"`
}
