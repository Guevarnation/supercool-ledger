package money

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
)

func TestNew(t *testing.T) {
	tests := []struct {
		name     string
		minor    int64
		currency string
		wantErr  error
	}{
		{"positive", 1999, "USD", nil},
		{"negative", -1999, "USD", nil},
		{"zero", 0, "EUR", nil},
		{"max int64", math.MaxInt64, "USD", nil},
		{"min int64", math.MinInt64, "USD", nil},
		{"three letter gbp", 100, "GBP", nil},
		{"empty currency", 1, "", ErrInvalidCurrency},
		{"two letter", 1, "US", ErrInvalidCurrency},
		{"four letter", 1, "USDD", ErrInvalidCurrency},
		{"lowercase", 1, "usd", ErrInvalidCurrency},
		{"mixed case", 1, "Usd", ErrInvalidCurrency},
		{"lead digit", 1, "1SD", ErrInvalidCurrency},
		{"digits only", 1, "123", ErrInvalidCurrency},
		{"mixed digit and letter", 1, "Us1", ErrInvalidCurrency},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, err := New(tt.minor, tt.currency)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("New(%d, %q) err = %v, want errors.Is(%v)", tt.minor, tt.currency, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("New(%d, %q) unexpected error: %v", tt.minor, tt.currency, err)
			}
			if m.Minor() != tt.minor {
				t.Errorf("Minor() = %d, want %d", m.Minor(), tt.minor)
			}
			if m.Currency() != tt.currency {
				t.Errorf("Currency() = %q, want %q", m.Currency(), tt.currency)
			}
		})
	}
}

func TestZero(t *testing.T) {
	z := Zero("USD")
	if !z.IsZero() {
		t.Errorf("Zero(\"USD\").IsZero() = false, want true")
	}
	if z.Currency() != "USD" {
		t.Errorf("Zero(\"USD\").Currency() = %q, want %q", z.Currency(), "USD")
	}
	if z.Minor() != 0 {
		t.Errorf("Zero(\"USD\").Minor() = %d, want 0", z.Minor())
	}

	defer func() {
		if r := recover(); r == nil {
			t.Errorf("Zero(\"usd\") did not panic on invalid currency")
		}
	}()
	_ = Zero("usd")
}

func TestAdd(t *testing.T) {
	usd := func(v int64) Money {
		m, err := New(v, "USD")
		if err != nil {
			t.Fatalf("setup New(%d, USD): %v", v, err)
		}
		return m
	}
	eur := func(v int64) Money {
		m, err := New(v, "EUR")
		if err != nil {
			t.Fatalf("setup New(%d, EUR): %v", v, err)
		}
		return m
	}

	tests := []struct {
		name    string
		a, b    Money
		want    int64
		wantErr error
	}{
		{"same currency happy", usd(100), usd(250), 350, nil},
		{"negative and positive", usd(-100), usd(250), 150, nil},
		{"identity zero", usd(1999), usd(0), 1999, nil},
		{"overflow", usd(math.MaxInt64), usd(1), 0, ErrOverflow},
		{"overflow both max", usd(math.MaxInt64), usd(math.MaxInt64), 0, ErrOverflow},
		{"underflow", usd(math.MinInt64), usd(-1), 0, ErrOverflow},
		{"currency mismatch", usd(1), eur(1), 0, ErrCurrencyMismatch},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.a.Add(tt.b)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("Add err = %v, want errors.Is(%v)", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Add unexpected error: %v", err)
			}
			if got.Minor() != tt.want {
				t.Errorf("Add Minor() = %d, want %d", got.Minor(), tt.want)
			}
			if got.Currency() != tt.a.Currency() {
				t.Errorf("Add Currency() = %q, want %q", got.Currency(), tt.a.Currency())
			}
		})
	}
}

func TestSub(t *testing.T) {
	usd := func(v int64) Money {
		m, err := New(v, "USD")
		if err != nil {
			t.Fatalf("setup New(%d, USD): %v", v, err)
		}
		return m
	}
	eur := func(v int64) Money {
		m, err := New(v, "EUR")
		if err != nil {
			t.Fatalf("setup New(%d, EUR): %v", v, err)
		}
		return m
	}

	tests := []struct {
		name    string
		a, b    Money
		want    int64
		wantErr error
	}{
		{"same currency happy", usd(500), usd(200), 300, nil},
		{"produces negative", usd(100), usd(250), -150, nil},
		{"zero minus zero", usd(0), usd(0), 0, nil},
		{"underflow MinInt64 - 1", usd(math.MinInt64), usd(1), 0, ErrOverflow},
		{"overflow 0 - MinInt64", usd(0), usd(math.MinInt64), 0, ErrOverflow},
		{"overflow MaxInt64 - -1", usd(math.MaxInt64), usd(-1), 0, ErrOverflow},
		{"currency mismatch", usd(10), eur(5), 0, ErrCurrencyMismatch},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.a.Sub(tt.b)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("Sub err = %v, want errors.Is(%v)", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Sub unexpected error: %v", err)
			}
			if got.Minor() != tt.want {
				t.Errorf("Sub Minor() = %d, want %d", got.Minor(), tt.want)
			}
			if got.Currency() != tt.a.Currency() {
				t.Errorf("Sub Currency() = %q, want %q", got.Currency(), tt.a.Currency())
			}
		})
	}
}

func TestMul(t *testing.T) {
	usd := func(v int64) Money {
		m, err := New(v, "USD")
		if err != nil {
			t.Fatalf("setup New(%d, USD): %v", v, err)
		}
		return m
	}

	tests := []struct {
		name    string
		a       Money
		factor  int64
		want    int64
		wantErr error
	}{
		{"by zero", usd(1999), 0, 0, nil},
		{"by one", usd(1999), 1, 1999, nil},
		{"by negative one", usd(1999), -1, -1999, nil},
		{"negative by negative one", usd(-500), -1, 500, nil},
		{"by small positive", usd(100), 7, 700, nil},
		{"zero by max", usd(0), math.MaxInt64, 0, nil},
		{"overflow max * 2", usd(math.MaxInt64), 2, 0, ErrOverflow},
		{"overflow min * 2", usd(math.MinInt64), 2, 0, ErrOverflow},
		{"min * -1 overflows", usd(math.MinInt64), -1, 0, ErrOverflow},
		{"1 * min overflows", usd(1), math.MinInt64, 0, ErrOverflow},
		{"max * -1 fits", usd(math.MaxInt64), -1, -math.MaxInt64, nil},
		{"large * large overflow", usd(1 << 40), 1 << 40, 0, ErrOverflow},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.a.Mul(tt.factor)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("Mul err = %v, want errors.Is(%v)", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Mul unexpected error: %v", err)
			}
			if got.Minor() != tt.want {
				t.Errorf("Mul Minor() = %d, want %d", got.Minor(), tt.want)
			}
			if got.Currency() != tt.a.Currency() {
				t.Errorf("Mul Currency() = %q, want %q", got.Currency(), tt.a.Currency())
			}
		})
	}
}

func mustNew(t *testing.T, minor int64, currency string) Money {
	t.Helper()
	m, err := New(minor, currency)
	if err != nil {
		t.Fatalf("setup New(%d, %q): %v", minor, currency, err)
	}
	return m
}

func TestEqual(t *testing.T) {
	tests := []struct {
		name    string
		a, b    Money
		want    bool
		wantErr error
	}{
		{"equal", mustNew(t, 100, "USD"), mustNew(t, 100, "USD"), true, nil},
		{"not equal", mustNew(t, 100, "USD"), mustNew(t, 101, "USD"), false, nil},
		{"equal zero", mustNew(t, 0, "USD"), mustNew(t, 0, "USD"), true, nil},
		{"negatives equal", mustNew(t, -50, "USD"), mustNew(t, -50, "USD"), true, nil},
		{"mismatch currency", mustNew(t, 100, "USD"), mustNew(t, 100, "EUR"), false, ErrCurrencyMismatch},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.a.Equal(tt.b)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("Equal err = %v, want errors.Is(%v)", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Equal unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("Equal = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGreaterThan(t *testing.T) {
	tests := []struct {
		name    string
		a, b    Money
		want    bool
		wantErr error
	}{
		{"greater", mustNew(t, 200, "USD"), mustNew(t, 100, "USD"), true, nil},
		{"equal is not greater", mustNew(t, 100, "USD"), mustNew(t, 100, "USD"), false, nil},
		{"less is not greater", mustNew(t, 50, "USD"), mustNew(t, 100, "USD"), false, nil},
		{"neg greater than more neg", mustNew(t, -50, "USD"), mustNew(t, -100, "USD"), true, nil},
		{"mismatch currency", mustNew(t, 100, "USD"), mustNew(t, 100, "EUR"), false, ErrCurrencyMismatch},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.a.GreaterThan(tt.b)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("GreaterThan err = %v, want errors.Is(%v)", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("GreaterThan unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("GreaterThan = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLessThan(t *testing.T) {
	tests := []struct {
		name    string
		a, b    Money
		want    bool
		wantErr error
	}{
		{"less", mustNew(t, 50, "USD"), mustNew(t, 100, "USD"), true, nil},
		{"equal is not less", mustNew(t, 100, "USD"), mustNew(t, 100, "USD"), false, nil},
		{"greater is not less", mustNew(t, 200, "USD"), mustNew(t, 100, "USD"), false, nil},
		{"more neg less than neg", mustNew(t, -100, "USD"), mustNew(t, -50, "USD"), true, nil},
		{"mismatch currency", mustNew(t, 100, "USD"), mustNew(t, 100, "EUR"), false, ErrCurrencyMismatch},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.a.LessThan(tt.b)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("LessThan err = %v, want errors.Is(%v)", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("LessThan unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("LessThan = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsZero(t *testing.T) {
	tests := []struct {
		name string
		m    Money
		want bool
	}{
		{"zero", mustNew(t, 0, "USD"), true},
		{"positive", mustNew(t, 1, "USD"), false},
		{"negative", mustNew(t, -1, "USD"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.m.IsZero(); got != tt.want {
				t.Errorf("IsZero() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsPositive(t *testing.T) {
	tests := []struct {
		name string
		m    Money
		want bool
	}{
		{"zero", mustNew(t, 0, "USD"), false},
		{"positive", mustNew(t, 1, "USD"), true},
		{"negative", mustNew(t, -1, "USD"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.m.IsPositive(); got != tt.want {
				t.Errorf("IsPositive() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsNegative(t *testing.T) {
	tests := []struct {
		name string
		m    Money
		want bool
	}{
		{"zero", mustNew(t, 0, "USD"), false},
		{"positive", mustNew(t, 1, "USD"), false},
		{"negative", mustNew(t, -1, "USD"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.m.IsNegative(); got != tt.want {
				t.Errorf("IsNegative() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMarshalJSON(t *testing.T) {
	t.Run("exact bytes", func(t *testing.T) {
		m := mustNew(t, 1999, "USD")
		b, err := m.MarshalJSON()
		if err != nil {
			t.Fatalf("MarshalJSON: %v", err)
		}
		want := `{"amount_minor":1999,"currency":"USD"}`
		if string(b) != want {
			t.Errorf("MarshalJSON = %s, want %s", string(b), want)
		}
	})

	t.Run("negative", func(t *testing.T) {
		m := mustNew(t, -5, "USD")
		b, err := m.MarshalJSON()
		if err != nil {
			t.Fatalf("MarshalJSON: %v", err)
		}
		want := `{"amount_minor":-5,"currency":"USD"}`
		if string(b) != want {
			t.Errorf("MarshalJSON = %s, want %s", string(b), want)
		}
	})

	t.Run("integer not float", func(t *testing.T) {
		// 2^53 ± 1 are canonical witnesses for float64 precision loss.
		cases := []struct {
			name  string
			minor int64
		}{
			{"2^53 + 1", 9007199254740993},
			{"2^53 - 1 negated", -9007199254740991},
			{"max int64", math.MaxInt64},
			{"min int64", math.MinInt64},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				b, err := mustNew(t, tc.minor, "USD").MarshalJSON()
				if err != nil {
					t.Fatalf("MarshalJSON: %v", err)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(b, &fields); err != nil {
					t.Fatalf("Unmarshal envelope: %v", err)
				}
				raw, ok := fields["amount_minor"]
				if !ok {
					t.Fatalf("missing amount_minor in %s", b)
				}
				tok := string(raw)
				if strings.ContainsAny(tok, ".eE\"") {
					t.Errorf("amount_minor token = %s; must be an integer literal", tok)
				}
				var got int64
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatalf("amount_minor %s not int64: %v", tok, err)
				}
				if got != tc.minor {
					t.Errorf("amount_minor = %d, want %d", got, tc.minor)
				}
			})
		}
	})

	t.Run("round-trip preserves integral value above 2^53", func(t *testing.T) {
		// Decoding into map[string]any would route amount_minor through float64
		// and silently lose precision above 2^53 — precisely what this package
		// guards against. Use RawMessage to keep the numeric token intact, then
		// decode into int64 directly.
		m := mustNew(t, 9007199254740993, "USD") // 2^53 + 1
		b, err := m.MarshalJSON()
		if err != nil {
			t.Fatalf("MarshalJSON: %v", err)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(b, &raw); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		var got int64
		if err := json.Unmarshal(raw["amount_minor"], &got); err != nil {
			t.Fatalf("decode amount_minor: %v", err)
		}
		if got != 9007199254740993 {
			t.Errorf("amount_minor = %d, want 9007199254740993", got)
		}
		var cur string
		if err := json.Unmarshal(raw["currency"], &cur); err != nil {
			t.Fatalf("decode currency: %v", err)
		}
		if cur != "USD" {
			t.Errorf("currency = %q, want USD", cur)
		}
	})
}

func TestUnmarshalJSON(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    int64
		wantCur string
		wantErr error
	}{
		{"happy path", `{"amount_minor":1999,"currency":"USD"}`, 1999, "USD", nil},
		{"negative", `{"amount_minor":-500,"currency":"EUR"}`, -500, "EUR", nil},
		{"zero", `{"amount_minor":0,"currency":"GBP"}`, 0, "GBP", nil},
		{"missing amount_minor", `{"currency":"USD"}`, 0, "", ErrMissingField},
		{"missing currency", `{"amount_minor":1}`, 0, "", ErrMissingField},
		{"amount as string", `{"amount_minor":"1999","currency":"USD"}`, 0, "", errors.New("wrong type")},
		{"amount as float", `{"amount_minor":19.99,"currency":"USD"}`, 0, "", errors.New("float amount")},
		{"invalid currency lowercase", `{"amount_minor":1,"currency":"usd"}`, 0, "", ErrInvalidCurrency},
		{"invalid currency empty", `{"amount_minor":1,"currency":""}`, 0, "", ErrInvalidCurrency},
		{"invalid currency four letters", `{"amount_minor":1,"currency":"USDD"}`, 0, "", ErrInvalidCurrency},
		{"malformed json", `{not json`, 0, "", errors.New("malformed")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var m Money
			err := m.UnmarshalJSON([]byte(tt.input))
			if tt.wantErr != nil {
				if err == nil {
					t.Fatalf("UnmarshalJSON(%q) err = nil, want error", tt.input)
				}
				// For real sentinels (ErrInvalidCurrency, ErrMissingField), verify
				// errors.Is — so a future swap of which path returns which is caught.
				// For ad-hoc errors.New("..."), any non-nil err suffices.
				switch tt.wantErr {
				case ErrInvalidCurrency, ErrMissingField:
					if !errors.Is(err, tt.wantErr) {
						t.Errorf("UnmarshalJSON(%q) err = %v, want errors.Is(%v)", tt.input, err, tt.wantErr)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("UnmarshalJSON(%q) unexpected error: %v", tt.input, err)
			}
			if m.Minor() != tt.want {
				t.Errorf("UnmarshalJSON(%q) Minor() = %d, want %d", tt.input, m.Minor(), tt.want)
			}
			if m.Currency() != tt.wantCur {
				t.Errorf("UnmarshalJSON(%q) Currency() = %q, want %q", tt.input, m.Currency(), tt.wantCur)
			}
		})
	}
}

func TestString(t *testing.T) {
	tests := []struct {
		name  string
		minor int64
		cur   string
		want  string
	}{
		{"1999 USD", 1999, "USD", "USD 19.99"},
		{"zero USD", 0, "USD", "USD 0.00"},
		{"negative small", -5, "USD", "USD -0.05"},
		{"negative whole unit", -100, "USD", "USD -1.00"},
		{"thousand", 100000, "USD", "USD 1000.00"},
		{"single cent", 1, "USD", "USD 0.01"},
		{"negative single cent", -1, "USD", "USD -0.01"},
		{"negative 1999", -1999, "EUR", "EUR -19.99"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := mustNew(t, tt.minor, tt.cur)
			if got := m.String(); got != tt.want {
				t.Errorf("String() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRoundTrip(t *testing.T) {
	tests := []struct {
		name  string
		minor int64
		cur   string
	}{
		{"positive", 1999, "USD"},
		{"zero", 0, "EUR"},
		{"negative", -1999, "USD"},
		{"max int64", math.MaxInt64, "USD"},
		{"min int64", math.MinInt64, "USD"},
		{"large not float-safe", 9007199254740993, "GBP"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := mustNew(t, tt.minor, tt.cur)
			b, err := original.MarshalJSON()
			if err != nil {
				t.Fatalf("MarshalJSON: %v", err)
			}
			var decoded Money
			if err := decoded.UnmarshalJSON(b); err != nil {
				t.Fatalf("UnmarshalJSON(%s): %v", string(b), err)
			}
			eq, err := original.Equal(decoded)
			if err != nil {
				t.Fatalf("Equal after round-trip: %v", err)
			}
			if !eq {
				t.Errorf("round-trip mismatch: original=%+v decoded=%+v bytes=%s",
					original, decoded, string(b))
			}
			if decoded.Currency() != tt.cur {
				t.Errorf("round-trip Currency() = %q, want %q", decoded.Currency(), tt.cur)
			}
			if decoded.Minor() != tt.minor {
				t.Errorf("round-trip Minor() = %d, want %d", decoded.Minor(), tt.minor)
			}
		})
	}
}
