package ledger

import (
	"crypto/rand"
	"encoding/hex"
)

// NewID returns a RFC 4122 v4 UUID string in the canonical 8-4-4-4-12
// hex format. It reads 16 bytes from crypto/rand and sets the version
// (0x40) and variant (0x80) bits as required by RFC 4122 §4.4.
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand.Read is documented to never fail on supported
		// platforms; if it does, there is no safe fallback for a ledger.
		panic("ledger: crypto/rand failed: " + err.Error())
	}
	// Version 4: top 4 bits of byte 6 are 0100.
	b[6] = (b[6] & 0x0f) | 0x40
	// Variant RFC 4122: top 2 bits of byte 8 are 10.
	b[8] = (b[8] & 0x3f) | 0x80

	var out [36]byte
	hex.Encode(out[0:8], b[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], b[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], b[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], b[8:10])
	out[23] = '-'
	hex.Encode(out[24:36], b[10:16])
	return string(out[:])
}
