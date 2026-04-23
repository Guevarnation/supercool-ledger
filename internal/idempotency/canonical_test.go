package idempotency

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestCanonicalJSON(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "object keys sorted",
			in:   `{"b":1,"a":2}`,
			want: `{"a":2,"b":1}`,
		},
		{
			name: "nested object keys sorted recursively",
			in:   `{"outer":{"b":1,"a":2}}`,
			want: `{"outer":{"a":2,"b":1}}`,
		},
		{
			name: "deeply nested",
			in:   `{"z":{"y":{"x":{"b":1,"a":2}}}}`,
			want: `{"z":{"y":{"x":{"a":2,"b":1}}}}`,
		},
		{
			name: "arrays preserve order",
			in:   `[3,1,2]`,
			want: `[3,1,2]`,
		},
		{
			name: "nested arrays of objects — inner keys sort, array order preserved",
			in:   `[{"b":1,"a":2},{"b":3,"a":4}]`,
			want: `[{"a":2,"b":1},{"a":4,"b":3}]`,
		},
		{
			name: "whitespace stripped",
			in:   "{ \"a\" : 1 ,\n\"b\":2}",
			want: `{"a":1,"b":2}`,
		},
		{
			name: "integer token preserved",
			in:   `1999`,
			want: `1999`,
		},
		{
			name: "float-looking token preserved (not equal to integer)",
			in:   `1999.0`,
			want: `1999.0`,
		},
		{
			name: "scientific notation preserved",
			in:   `1e3`,
			want: `1e3`,
		},
		{
			name: "large integer beyond 2^53 round-trips exactly",
			in:   `9007199254740993`,
			want: `9007199254740993`,
		},
		{
			name: "booleans and null with sorted keys",
			in:   `{"t":true,"f":false,"n":null}`,
			want: `{"f":false,"n":null,"t":true}`,
		},
		{
			name: "empty object",
			in:   `{}`,
			want: `{}`,
		},
		{
			name: "empty array",
			in:   `[]`,
			want: `[]`,
		},
		{
			name: "top-level string",
			in:   `"hello"`,
			want: `"hello"`,
		},
		{
			name: "top-level null",
			in:   `null`,
			want: `null`,
		},
		{
			name: "string escapes preserved",
			in:   `{"s":"line\nbreak\t\"quoted\""}`,
			want: `{"s":"line\nbreak\t\"quoted\""}`,
		},
		{
			name: "unicode in string preserved",
			in:   `{"s":"café 中文"}`,
			want: `{"s":"café 中文"}`,
		},
		{
			name: "realistic transfer payload",
			in:   `{"to_account_id":"acc_2","amount_minor":1999,"currency":"USD","from_account_id":"acc_1"}`,
			want: `{"amount_minor":1999,"currency":"USD","from_account_id":"acc_1","to_account_id":"acc_2"}`,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := CanonicalJSON([]byte(tc.in))
			if err != nil {
				t.Fatalf("CanonicalJSON(%q) error = %v", tc.in, err)
			}
			if string(got) != tc.want {
				t.Fatalf("CanonicalJSON(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestCanonicalJSON_HTMLCharactersNotEscaped locks in the chosen behavior:
// <, >, and & inside string values are NOT escaped as < / > / &.
// See CanonicalJSON doc comment for rationale.
func TestCanonicalJSON_HTMLCharactersNotEscaped(t *testing.T) {
	t.Parallel()
	in := `{"html":"<b>&"}`
	want := `{"html":"<b>&"}`
	got, err := CanonicalJSON([]byte(in))
	if err != nil {
		t.Fatalf("CanonicalJSON error = %v", err)
	}
	if string(got) != want {
		t.Fatalf("CanonicalJSON(%q) = %q, want %q", in, got, want)
	}
	// Negative assertion: make sure no \u00 escapes leaked in.
	if bytes.Contains(got, []byte(`\u00`)) {
		t.Fatalf("output contained \\u00 escape sequence: %s", got)
	}
}

func TestCanonicalJSON_Idempotent(t *testing.T) {
	t.Parallel()
	in := []byte(`{"z":[3,1,{"b":1,"a":2}],"a":{"c":"<x>","b":9007199254740993}}`)
	once, err := CanonicalJSON(in)
	if err != nil {
		t.Fatalf("first CanonicalJSON: %v", err)
	}
	twice, err := CanonicalJSON(once)
	if err != nil {
		t.Fatalf("second CanonicalJSON: %v", err)
	}
	if !bytes.Equal(once, twice) {
		t.Fatalf("CanonicalJSON not idempotent:\n  once:  %s\n  twice: %s", once, twice)
	}
}

// TestCanonicalJSON_DuplicateKeysDeterministic documents that, although JSON
// technically permits duplicate keys, encoding/json's map-decode keeps the
// last occurrence. The important contract for idempotency is determinism:
// the same input always yields the same canonical output.
func TestCanonicalJSON_DuplicateKeysDeterministic(t *testing.T) {
	t.Parallel()
	in := []byte(`{"a":1,"a":2}`)
	var last []byte
	for i := 0; i < 32; i++ {
		got, err := CanonicalJSON(in)
		if err != nil {
			t.Fatalf("iter %d: %v", i, err)
		}
		if last != nil && !bytes.Equal(last, got) {
			t.Fatalf("non-deterministic output across runs:\n  prev: %s\n  got:  %s", last, got)
		}
		last = got
	}
	// Must still be valid JSON with key "a" present exactly once.
	if !bytes.Contains(last, []byte(`"a":`)) {
		t.Fatalf("expected key \"a\" in output, got %s", last)
	}
	if bytes.Count(last, []byte(`"a":`)) != 1 {
		t.Fatalf("expected exactly one \"a\" key in canonical output, got %s", last)
	}
}

func TestCanonicalJSON_Malformed(t *testing.T) {
	tests := []struct {
		name string
		in   string
	}{
		{"truncated object", `{"a":}`},
		{"unterminated string", `{"a":"x`},
		{"bare identifier", `abc`},
		{"trailing comma", `{"a":1,}`},
		{"empty input", ``},
		{"trailing garbage", `{"a":1}garbage`},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := CanonicalJSON([]byte(tc.in))
			if err == nil {
				t.Fatalf("CanonicalJSON(%q) = nil error, want ErrInvalidJSON", tc.in)
			}
			if !errors.Is(err, ErrInvalidJSON) {
				t.Fatalf("CanonicalJSON(%q) error = %v, want errors.Is(ErrInvalidJSON)", tc.in, err)
			}
		})
	}
}

func TestCanonicalJSON_LargeNested(t *testing.T) {
	// Sanity check recursion on a moderately deep structure.
	t.Parallel()
	depth := 64
	in := strings.Repeat(`{"a":`, depth) + `1` + strings.Repeat(`}`, depth)
	out, err := CanonicalJSON([]byte(in))
	if err != nil {
		t.Fatalf("CanonicalJSON error = %v", err)
	}
	if string(out) != in {
		// Input already has no whitespace and a single key per level,
		// so canonical form equals input.
		t.Fatalf("mismatch:\n  in:  %s\n  out: %s", in, out)
	}
}

func TestEqualCanonical(t *testing.T) {
	tests := []struct {
		name    string
		a, b    string
		want    bool
		wantErr bool
	}{
		{
			name: "identical",
			a:    `{"a":1,"b":2}`,
			b:    `{"a":1,"b":2}`,
			want: true,
		},
		{
			name: "different key order — equal",
			a:    `{"a":1,"b":2}`,
			b:    `{"b":2,"a":1}`,
			want: true,
		},
		{
			name: "whitespace differences — equal",
			a:    "{ \"a\" : 1 ,\n\"b\":2}",
			b:    `{"a":1,"b":2}`,
			want: true,
		},
		{
			name: "nested reordered — equal",
			a:    `{"x":[{"b":1,"a":2}],"y":3}`,
			b:    `{"y":3,"x":[{"a":2,"b":1}]}`,
			want: true,
		},
		{
			name: "different values — not equal",
			a:    `{"a":1}`,
			b:    `{"a":2}`,
			want: false,
		},
		{
			name: "integer vs float literal — not equal (token preservation)",
			a:    `{"a":1}`,
			b:    `{"a":1.0}`,
			want: false,
		},
		{
			name: "array order differs — not equal",
			a:    `[1,2,3]`,
			b:    `[3,2,1]`,
			want: false,
		},
		{
			name: "string case differs — not equal",
			a:    `{"s":"hello"}`,
			b:    `{"s":"Hello"}`,
			want: false,
		},
		{
			name:    "a malformed",
			a:       `{`,
			b:       `{"a":1}`,
			wantErr: true,
		},
		{
			name:    "b malformed",
			a:       `{"a":1}`,
			b:       `{`,
			wantErr: true,
		},
		{
			name:    "both malformed",
			a:       `{`,
			b:       `}`,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eq, err := EqualCanonical([]byte(tc.a), []byte(tc.b))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("EqualCanonical(%q,%q) err = nil, want non-nil", tc.a, tc.b)
				}
				if !errors.Is(err, ErrInvalidJSON) {
					t.Fatalf("EqualCanonical(%q,%q) err = %v, want errors.Is(ErrInvalidJSON)", tc.a, tc.b, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("EqualCanonical(%q,%q) err = %v, want nil", tc.a, tc.b, err)
			}
			if eq != tc.want {
				t.Fatalf("EqualCanonical(%q,%q) = %v, want %v", tc.a, tc.b, eq, tc.want)
			}
		})
	}
}
