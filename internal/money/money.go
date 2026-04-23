package money

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
)

var (
	ErrCurrencyMismatch = errors.New("money: currency mismatch")
	ErrOverflow         = errors.New("money: int64 overflow")
	ErrInvalidCurrency  = errors.New("money: invalid currency code")
	ErrMissingField     = errors.New("money: missing field")
)

// Money is an amount in a single currency, stored as int64 minor units.
//
// MinInt64 is a permitted value: New and UnmarshalJSON accept it, and Add/Sub
// may produce it under adversarial inputs. The practical consequence is that
// Mul(-1) on a MinInt64 Money returns ErrOverflow (there is no int64 negation
// of MinInt64). String handles it via uint64 arithmetic. Real-world balances
// never approach int64 extrema — USD MaxInt64 minor is ~$92 quintillion — so
// this is an accepted limitation, not a bug.
type Money struct {
	minor    int64
	currency string
}

func validCurrency(c string) bool {
	if len(c) != 3 {
		return false
	}
	for i := range 3 {
		ch := c[i]
		if ch < 'A' || ch > 'Z' {
			return false
		}
	}
	return true
}

func New(minor int64, currency string) (Money, error) {
	if !validCurrency(currency) {
		return Money{}, ErrInvalidCurrency
	}
	return Money{minor: minor, currency: currency}, nil
}

// Zero panics on invalid currency: callers should treat currency codes as
// validated inputs, and a panic surfaces programmer error loudly since the
// signature cannot return one.
func Zero(currency string) Money {
	if !validCurrency(currency) {
		panic(ErrInvalidCurrency)
	}
	return Money{minor: 0, currency: currency}
}

func (m Money) Minor() int64       { return m.minor }
func (m Money) Currency() string   { return m.currency }

func (m Money) sameCurrency(o Money) error {
	if m.currency != o.currency {
		return ErrCurrencyMismatch
	}
	return nil
}

func (m Money) Add(other Money) (Money, error) {
	if err := m.sameCurrency(other); err != nil {
		return Money{}, err
	}
	a, b := m.minor, other.minor
	if b > 0 && a > math.MaxInt64-b {
		return Money{}, ErrOverflow
	}
	if b < 0 && a < math.MinInt64-b {
		return Money{}, ErrOverflow
	}
	return Money{minor: a + b, currency: m.currency}, nil
}

func (m Money) Sub(other Money) (Money, error) {
	if err := m.sameCurrency(other); err != nil {
		return Money{}, err
	}
	a, b := m.minor, other.minor
	if b < 0 && a > math.MaxInt64+b {
		return Money{}, ErrOverflow
	}
	if b > 0 && a < math.MinInt64+b {
		return Money{}, ErrOverflow
	}
	return Money{minor: a - b, currency: m.currency}, nil
}

func (m Money) Mul(factor int64) (Money, error) {
	a := m.minor
	if a == 0 || factor == 0 {
		return Money{minor: 0, currency: m.currency}, nil
	}
	// MinInt64 * -1 overflows.
	if (a == math.MinInt64 && factor == -1) || (factor == math.MinInt64 && a == -1) {
		return Money{}, ErrOverflow
	}
	r := a * factor
	if r/factor != a {
		return Money{}, ErrOverflow
	}
	// Refuse to produce MinInt64; it has no safe negation.
	if r == math.MinInt64 {
		return Money{}, ErrOverflow
	}
	return Money{minor: r, currency: m.currency}, nil
}

func (m Money) Equal(other Money) (bool, error) {
	if err := m.sameCurrency(other); err != nil {
		return false, err
	}
	return m.minor == other.minor, nil
}

func (m Money) GreaterThan(other Money) (bool, error) {
	if err := m.sameCurrency(other); err != nil {
		return false, err
	}
	return m.minor > other.minor, nil
}

func (m Money) LessThan(other Money) (bool, error) {
	if err := m.sameCurrency(other); err != nil {
		return false, err
	}
	return m.minor < other.minor, nil
}

func (m Money) IsZero() bool     { return m.minor == 0 }
func (m Money) IsPositive() bool { return m.minor > 0 }
func (m Money) IsNegative() bool { return m.minor < 0 }

type moneyJSON struct {
	AmountMinor *int64  `json:"amount_minor"`
	Currency    *string `json:"currency"`
}

func (m Money) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		AmountMinor int64  `json:"amount_minor"`
		Currency    string `json:"currency"`
	}{
		AmountMinor: m.minor,
		Currency:    m.currency,
	})
}

func (m *Money) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var raw moneyJSON
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	if raw.AmountMinor == nil {
		return fmt.Errorf("%w: amount_minor", ErrMissingField)
	}
	if raw.Currency == nil {
		return fmt.Errorf("%w: currency", ErrMissingField)
	}
	if !validCurrency(*raw.Currency) {
		return ErrInvalidCurrency
	}
	m.minor = *raw.AmountMinor
	m.currency = *raw.Currency
	return nil
}

// String uses a hardcoded scale of 2 for debugging only; real per-currency
// scale (JPY=0, BTC=8, etc.) belongs elsewhere — see DESIGN.md §13.
func (m Money) String() string {
	n := m.minor
	neg := n < 0
	// Avoid overflow on negation of MinInt64 by working in uint64.
	var u uint64
	if neg {
		u = uint64(-(n + 1)) + 1
	} else {
		u = uint64(n)
	}
	whole := u / 100
	frac := u % 100
	sign := ""
	if neg {
		sign = "-"
	}
	return fmt.Sprintf("%s %s%d.%02d", m.currency, sign, whole, frac)
}
