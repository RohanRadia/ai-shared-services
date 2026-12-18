package store

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// The change_log summary clip must never split a multi-byte character: a byte
// cut left a lone 0xe2 and Postgres refused the row (SQLSTATE 22021).
func TestClipKeepsValidUTF8(t *testing.T) {
	for _, s := range []string{
		strings.Repeat("a", 119) + "\u2019tail",
		strings.Repeat("a", 118) + "\u2026tail",
		strings.Repeat("\u00e9", 100),
		strings.Repeat("\U0001F600", 40),
	} {
		got := clip(s, 120)
		if !utf8.ValidString(got) || len(got) > 120 || !strings.HasPrefix(s, got) {
			t.Errorf("clip(%q) = %q: valid=%v len=%d", s[:10], got, utf8.ValidString(got), len(got))
		}
	}
	if got := clip("  short  ", 120); got != "short" {
		t.Errorf("clip short = %q", got)
	}
}
