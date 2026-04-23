package idempotency

// MaxKeyLength is the maximum allowed length, in bytes, of an idempotency key.
// Keys are treated as opaque bytes; this bound applies to len(k), not rune
// count. 128 bytes comfortably accommodates canonical UUIDs (36 chars) as well
// as longer client-chosen tokens while preventing unbounded growth of keys
// persisted alongside every mutating request.
const MaxKeyLength = 128

// ValidateKey enforces the structural rules for idempotency keys defined in
// DESIGN.md §6:
//
//   - Empty keys are invalid (ErrEmptyKey).
//   - Keys longer than MaxKeyLength bytes are invalid (ErrKeyTooLong).
//   - No character-class validation is performed. Keys are opaque; clients
//     typically use UUIDs but the server does not require any particular
//     format.
//
// A valid key returns nil.
func ValidateKey(k string) error {
	if len(k) == 0 {
		return ErrEmptyKey
	}
	if len(k) > MaxKeyLength {
		return ErrKeyTooLong
	}
	return nil
}
