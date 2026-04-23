// Package idempotency provides shared helpers for validating idempotency keys
// and canonicalizing JSON request bodies so that Store implementations and the
// HTTP layer apply consistent semantics across the service.
//
// See DESIGN.md §6 for the full specification.
package idempotency

import "errors"

// Sentinel errors returned by this package. Callers should use errors.Is to
// detect them; CanonicalJSON wraps ErrInvalidJSON with additional context via
// fmt.Errorf and %w.
var (
	// ErrEmptyKey is returned by ValidateKey when the key is the empty string.
	ErrEmptyKey = errors.New("idempotency: key is empty")

	// ErrKeyTooLong is returned by ValidateKey when the key exceeds
	// MaxKeyLength bytes.
	ErrKeyTooLong = errors.New("idempotency: key exceeds max length")

	// ErrInvalidJSON is returned (wrapped) by CanonicalJSON when the input
	// cannot be parsed as JSON.
	ErrInvalidJSON = errors.New("idempotency: invalid JSON")
)
