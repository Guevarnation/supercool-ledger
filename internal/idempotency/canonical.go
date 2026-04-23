package idempotency

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
)

// CanonicalJSON returns a deterministic byte representation of the input JSON
// suitable for comparing two request bodies for idempotency-replay purposes.
//
// Guarantees:
//
//   - Object keys are sorted lexicographically at every nesting level.
//   - All insignificant whitespace is removed.
//   - Numeric tokens are preserved byte-for-byte as written in the input
//     (via json.Decoder.UseNumber). Consequently 1999 and 1999.0 canonicalize
//     to distinct outputs, and integers above 2^53 round-trip exactly.
//   - HTML-significant characters in strings (<, >, &) are NOT escaped. The
//     output is still valid JSON; this keeps CanonicalJSON(CanonicalJSON(x))
//     equal to CanonicalJSON(x) and avoids the surprise of canonical output
//     differing from what the client sent.
//
// Malformed input returns an error that wraps ErrInvalidJSON; callers can
// detect it with errors.Is.
func CanonicalJSON(data []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()

	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidJSON, err)
	}
	// Reject trailing garbage so `{}garbage` is not accepted as a valid
	// single JSON value.
	if dec.More() {
		return nil, fmt.Errorf("%w: unexpected trailing data", ErrInvalidJSON)
	}

	var buf bytes.Buffer
	buf.Grow(len(data))
	if err := writeCanonical(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// EqualCanonical reports whether a and b represent the same JSON value under
// canonicalization. It returns an error if either input is not valid JSON.
func EqualCanonical(a, b []byte) (bool, error) {
	ca, err := CanonicalJSON(a)
	if err != nil {
		return false, err
	}
	cb, err := CanonicalJSON(b)
	if err != nil {
		return false, err
	}
	return bytes.Equal(ca, cb), nil
}

// writeCanonical serializes v — a value produced by json.Decoder.UseNumber —
// into buf using the canonical rules documented on CanonicalJSON.
func writeCanonical(buf *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if x {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case string:
		if err := writeJSONString(buf, x); err != nil {
			return err
		}
	case json.Number:
		// json.Number holds the original numeric token verbatim, which is
		// exactly what we want: 1999 stays 1999, 1999.0 stays 1999.0, and
		// integers above 2^53 are not silently coerced through float64.
		buf.WriteString(string(x))
	case []any:
		buf.WriteByte('[')
		for i, el := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonical(buf, el); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeJSONString(buf, k); err != nil {
				return err
			}
			buf.WriteByte(':')
			if err := writeCanonical(buf, x[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		return fmt.Errorf("%w: unsupported type %T", ErrInvalidJSON, x)
	}
	return nil
}

// writeJSONString encodes s as a JSON string without escaping HTML-significant
// characters. It uses encoding/json's encoder under the hood to get correct
// handling of control characters and UTF-8, then strips the trailing newline
// that Encoder always appends.
func writeJSONString(buf *bytes.Buffer, s string) error {
	var tmp bytes.Buffer
	enc := json.NewEncoder(&tmp)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidJSON, err)
	}
	out := tmp.Bytes()
	// Encoder always writes a trailing '\n'; drop it.
	out = bytes.TrimRight(out, "\n")
	buf.Write(out)
	return nil
}
