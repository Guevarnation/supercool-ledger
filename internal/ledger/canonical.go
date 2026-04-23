package ledger

// The canonical-JSON implementation used for idempotency replay comparison
// lives in the idempotency package (see idempotency.CanonicalJSON). This
// file previously exported a duplicate; consolidating on a single
// implementation eliminates the drift risk called out in DESIGN.md §6.
// Service and store callers go through idempotency.CanonicalJSON and wrap
// parse failures as ledger.ErrInvalidInput so the HTTP classifier maps
// them to 400 invalid_input unchanged.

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
