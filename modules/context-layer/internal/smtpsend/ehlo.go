package smtpsend

import (
	"bytes"
	"errors"
	"net/mail"
	"net/netip"
	"strings"
)

// EHLOEnv names the one environment variable that carries the EHLO client name. Terraform
// sets it on the approval service and the notice self-test job to local.smtp_ehlo, the RFC
// 5321 address literal of the reserved Direct VPC NAT IPv4 ("[x.x.x.x]"). Nothing defaults it.
const EHLOEnv = "SMTP_EHLO"

// ErrBadEHLO means the EHLO name is missing or is not a bracketed IPv4 address literal. No
// connection is made.
var ErrBadEHLO = errors.New("smtp: SMTP_EHLO must be an IPv4 address literal such as [203.0.113.10]")

// ValidateEHLO accepts only an RFC 5321 IPv4 address literal: "[" dotted-decimal "]", four
// octets, no leading zeros, no whitespace, no zone, no IPv6, no host name. The address must be
// a public unicast IPv4 (it is the NAT source address the receiving server sees): unspecified,
// loopback, private, link-local, multicast, broadcast and shared (100.64/10) are refused.
// There is no fallback name: a host name (run.app, an Apple domain or an invented one) is
// exactly what this refuses.
func ValidateEHLO(s string) error {
	if len(s) < len("[1.1.1.1]") || len(s) > len("[255.255.255.255]") || s[0] != '[' || s[len(s)-1] != ']' {
		return ErrBadEHLO
	}
	inner := s[1 : len(s)-1]
	for _, r := range inner {
		if (r < '0' || r > '9') && r != '.' {
			return ErrBadEHLO
		}
	}
	a, err := netip.ParseAddr(inner)
	if err != nil || !a.Is4() || a.String() != inner {
		return ErrBadEHLO
	}
	if !a.IsGlobalUnicast() || a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() ||
		a == netip.AddrFrom4([4]byte{255, 255, 255, 255}) || netip.MustParsePrefix("100.64.0.0/10").Contains(a) ||
		netip.MustParsePrefix("0.0.0.0/8").Contains(a) {
		return ErrBadEHLO
	}
	return nil
}

// EHLOFromEnv reads SMTP_EHLO (exactly as set: surrounding whitespace is refused, not
// trimmed) and validates it. An empty or invalid value is ErrBadEHLO.
func EHLOFromEnv(getenv func(string) string) (string, error) {
	v := getenv(EHLOEnv)
	if err := ValidateEHLO(v); err != nil {
		return "", err
	}
	return v, nil
}

// OwnerFromName is the display name on the From header of every notice the owner receives (the
// approval notice and its self-test). The address part is always the bare configured address,
// and the envelope MAIL FROM stays the bare address.
const OwnerFromName = "Context Owner"

// ErrBadFrom means the From address is not one bare address.
var ErrBadFrom = errors.New("smtp: From is not one bare address")

// FromHeader returns the From header value `Context Owner <addr>`. addr must be one bare
// address (no display name, brackets, quotes, spaces, separators or control characters).
func FromHeader(addr string) (string, error) {
	if addr == "" || strings.ContainsAny(addr, "\r\n\x00<>\"(),;: \t\\[]") {
		return "", ErrBadFrom
	}
	p, err := mail.ParseAddress(addr)
	if err != nil || p.Address != addr || p.Name != "" {
		return "", ErrBadFrom
	}
	return OwnerFromName + " <" + addr + ">", nil
}

// ErrCustomHeader means a notice carries an X- header.
var ErrCustomHeader = errors.New("smtp: a notice must not carry an X- header")

// RefuseCustomHeaders fails when the header section of raw has any field whose name starts
// with "X-" (any case). The approval notice and the self-test call it on the exact bytes they
// submit. (The mail dispatcher's private X-Context-Outbox header is a different path and does
// not use it.)
func RefuseCustomHeaders(raw []byte) error {
	head := raw
	if i := bytes.Index(raw, []byte("\r\n\r\n")); i >= 0 {
		head = raw[:i]
	}
	for _, line := range bytes.Split(head, []byte("\r\n")) {
		if len(line) >= 2 && (line[0] == 'X' || line[0] == 'x') && line[1] == '-' {
			return ErrCustomHeader
		}
	}
	return nil
}
