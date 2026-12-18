package imap

import (
	"strings"
	"testing"
)

// leakedFolderName returns the first full folder name that appears in text.
// Callers must pass complete folder names (for example Zq-Private-Folder-7781),
// never a bare digit run or a "Zq-" prefix: those also occur in slog timestamps
// and UUIDs (Deploy run 46450016984 failed when 15:27:49.778199666Z contained
// "7781").
func leakedFolderName(text string, names ...string) string {
	for _, name := range names {
		if name != "" && strings.Contains(text, name) {
			return name
		}
	}
	return ""
}

func TestFolderLeakMatcherIgnoresTimestampDigits(t *testing.T) {
	const private = "Zq-Private-Folder-7781"
	const missing = "Zq-Missing-Folder-7781"
	// Fractional seconds start with the fixture digits, as in the CI flake.
	log := `time=2026-11-30T15:27:49.778199666Z level=INFO msg="imap select" folder="user#2"`
	if got := leakedFolderName(log, private, missing); got != "" {
		t.Fatalf("timestamp .7781… counted as a folder leak %q in:\n%s", got, log)
	}
	// The old assertion also scanned bare "7781" and "Zq-"; those must not be
	// treated as a leak in this line (they would false-positive).
	if strings.Contains(log, "7781") && leakedFolderName(log, private, missing) == "" {
		// ok: the digits are present, but the whole folder name is not
	} else if !strings.Contains(log, "7781") {
		t.Fatal("the regression fixture no longer contains .7781…")
	}
	leaked := `time=2026-11-30T15:27:49.778199666Z level=INFO msg="imap select" folder="Zq-Private-Folder-7781"`
	if got := leakedFolderName(leaked, private, missing); got != private {
		t.Fatalf("real leaked folder name was not detected, got %q", got)
	}
}
