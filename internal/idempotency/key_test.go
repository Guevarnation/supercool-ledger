package idempotency

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateKey(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		wantErr error
	}{
		{
			name:    "simple ascii",
			key:     "abc",
			wantErr: nil,
		},
		{
			name:    "uuid-shaped",
			key:     "550e8400-e29b-41d4-a716-446655440000",
			wantErr: nil,
		},
		{
			name:    "exactly max length",
			key:     strings.Repeat("a", MaxKeyLength),
			wantErr: nil,
		},
		{
			name:    "unicode opaque bytes",
			key:     "clave-é-unicode-中文",
			wantErr: nil,
		},
		{
			name:    "single byte",
			key:     "x",
			wantErr: nil,
		},
		{
			name:    "empty",
			key:     "",
			wantErr: ErrEmptyKey,
		},
		{
			name:    "one over max length",
			key:     strings.Repeat("a", MaxKeyLength+1),
			wantErr: ErrKeyTooLong,
		},
		{
			name:    "very long",
			key:     strings.Repeat("x", 10_000),
			wantErr: ErrKeyTooLong,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateKey(tc.key)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("ValidateKey(%q) = %v, want nil", tc.key, err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ValidateKey(len=%d) error = %v, want errors.Is(%v)", len(tc.key), err, tc.wantErr)
			}
		})
	}
}

// TestValidateKey_LengthIsBytesNotRunes locks in the opaque-bytes semantics
// required by DESIGN.md §6: a multi-byte-rune string whose rune count is
// below the limit but whose byte count exceeds it must be rejected.
func TestValidateKey_LengthIsBytesNotRunes(t *testing.T) {
	t.Parallel()
	// "中" is 3 bytes in UTF-8; 43 copies = 129 bytes, 43 runes.
	k := strings.Repeat("中", 43)
	if len(k) <= MaxKeyLength {
		t.Fatalf("test precondition failed: len=%d", len(k))
	}
	if err := ValidateKey(k); !errors.Is(err, ErrKeyTooLong) {
		t.Fatalf("ValidateKey(multibyte, len=%d) = %v, want ErrKeyTooLong", len(k), err)
	}
}

func TestMaxKeyLengthConstant(t *testing.T) {
	t.Parallel()
	// Guardrail: the constant is part of the public API and shifting it
	// silently would break key-persistence assumptions elsewhere.
	if MaxKeyLength != 128 {
		t.Fatalf("MaxKeyLength = %d, want 128", MaxKeyLength)
	}
}
