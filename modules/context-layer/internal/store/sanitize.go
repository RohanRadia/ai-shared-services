package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Postgres text and jsonb cannot hold U+0000, and jsonb refuses a lone UTF-16
// surrogate escape (SQLSTATE 22P05) and invalid UTF-8 (22021). One such byte
// in one message used to fail its land, and because the checkpoint may not
// pass an unlanded item, it blocked the whole mailbox (SA-445). Land runs
// every text value and JSON string through these before the write, for every
// source. The content hash is taken from the raw bytes first, so the same
// message still lands as a no-op.

// ErrInvalidPayload is a payload that is not JSON even after sanitising.
var ErrInvalidPayload = errors.New("land: payload is not json")

// surrogateEscape matches a JSON \uD800-\uDFFF escape. A valid pair is also
// matched; re-encoding it is harmless.
var surrogateEscape = regexp.MustCompile(`\\u[dD][89a-fA-F][0-9a-fA-F]{2}`)

// SanitizeText replaces NUL and every invalid UTF-8 byte (which is how a lone
// surrogate arrives in a Go string) with U+FFFD.
func SanitizeText(s string) string {
	if utf8.ValidString(s) && strings.IndexByte(s, 0) < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == 0 || (r == utf8.RuneError && size == 1) {
			b.WriteRune(utf8.RuneError)
		} else {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

// SanitizeJSON returns payload with NUL, lone surrogates and invalid UTF-8 in
// every string value and key replaced by U+FFFD. A payload that needs nothing
// is returned unchanged, byte for byte.
func SanitizeJSON(payload []byte) ([]byte, error) {
	if !jsonNeedsSanitizing(payload) {
		if !json.Valid(payload) {
			return nil, ErrInvalidPayload
		}
		return payload, nil
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, ErrInvalidPayload
	}
	if dec.More() {
		return nil, ErrInvalidPayload
	}
	// The decoder already turned invalid UTF-8 and lone surrogate escapes
	// into U+FFFD; \u0000 decodes to a NUL byte, which the walk replaces.
	v = sanitizeValue(v)
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(out.Bytes(), "\n"), nil
}

func jsonNeedsSanitizing(b []byte) bool {
	return !utf8.Valid(b) ||
		bytes.IndexByte(b, 0) >= 0 ||
		bytes.Contains(b, []byte(`\u0000`)) ||
		surrogateEscape.Match(b)
}

func sanitizeValue(v any) any {
	switch t := v.(type) {
	case string:
		return SanitizeText(t)
	case []any:
		for i := range t {
			t[i] = sanitizeValue(t[i])
		}
		return t
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[SanitizeText(k)] = sanitizeValue(val)
		}
		return out
	default:
		return v
	}
}
