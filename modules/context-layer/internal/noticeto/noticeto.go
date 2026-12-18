// Package noticeto holds the allowlisted address that the Option R post-send notice
// and the notice self-test may be sent to (APPROVAL_NOTICE_TO). Both mailers
// (internal/approvalmail and cmd/ops) check the configured value against this package
// so they cannot drift.
//
// The allowed recipient is configured via NOTICE_TO_EMAIL (falling back to Address,
// a generic placeholder used in local/test runs).
//
// The check is exact equality: one bare lower-case address, no display name, no list,
// and no surrounding whitespace (nothing is trimmed or case-folded to make a value fit).
//
// Standard library only. Nothing here logs.
package noticeto

import (
	"errors"
	"os"
	"strings"
)

// EnvVar is the environment variable that pins the allowed notice recipient.
const EnvVar = "NOTICE_TO_EMAIL"

// Address is the default placeholder notice recipient used when NOTICE_TO_EMAIL is unset.
const Address = "owner-alerts@example.com"

// ErrNotAllowed is returned for any other value. It never quotes the value.
var ErrNotAllowed = errors.New("notice recipient is not the allowlisted address")

// Allowed returns the configured allowlisted notice recipient (NOTICE_TO_EMAIL, or
// Address if unset).
func Allowed() string {
	if v := os.Getenv(EnvVar); v != "" {
		return v
	}
	return Address
}

// Check returns nil only when raw is a valid bare lower-case address that matches
// Allowed() exactly.
func Check(raw string) error {
	want := Allowed()
	if !isBareLowerEmail(want) || raw != want {
		return ErrNotAllowed
	}
	return nil
}

func isBareLowerEmail(s string) bool {
	if s == "" || s != strings.ToLower(s) || strings.ContainsAny(s, " \t\r\n\x00<>\"(),;:\\[]") {
		return false
	}
	at := strings.IndexByte(s, '@')
	if at <= 0 || at != strings.LastIndexByte(s, '@') || at == len(s)-1 {
		return false
	}
	domain := s[at+1:]
	return strings.Contains(domain, ".") && !strings.HasPrefix(domain, ".") && !strings.HasSuffix(domain, ".")
}
