// Package waid holds the pure WhatsApp identity helpers shared by the
// normaliser, the store's sender join and the MCP views. It has no
// dependencies, so none of them import each other to get at it.
//
// Nothing here logs. JIDs, E.164 numbers and push names are personal data:
// callers must not log what these functions return (MS-00a, C-00a-5).
package waid

import (
	"regexp"
	"strings"
	"unicode"
)

const (
	// PhoneServer is the server part of a phone-number JID.
	PhoneServer = "s.whatsapp.net"
	// LIDServer is the server part of a hidden-user (LID) JID.
	LIDServer = "lid"
)

// Kinds written to identities.kind for a WhatsApp sender.
const (
	KindJID = "whatsapp_jid"
	KindLID = "whatsapp_lid"
)

// LIDHandle is the constant masked handle for a sender known only by LID.
const LIDHandle = "lid"

var e164 = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)

// NormalisePhone keeps the digits of s and a leading '+'. It is the one
// phone normaliser: the CardDAV contact normaliser and the WhatsApp join both
// call it, so a card number and a JID-derived number are comparable.
func NormalisePhone(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsDigit(r) {
			b.WriteRune(r)
		}
		if r == '+' && b.Len() == 0 {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// IsE164 reports whether s is a '+', a non-zero digit and 7 to 14 more digits.
func IsE164(s string) bool { return e164.MatchString(s) }

// Split returns the user part (without agent or device suffix) and the server
// of a JID string. ok is false when there is no '@' or either side is empty.
func Split(jid string) (user, server string, ok bool) {
	jid = strings.TrimSpace(jid)
	at := strings.LastIndexByte(jid, '@')
	if at <= 0 || at == len(jid)-1 {
		return "", "", false
	}
	user, server = jid[:at], strings.ToLower(jid[at+1:])
	if i := strings.IndexByte(user, ':'); i >= 0 {
		user = user[:i]
	}
	if i := strings.IndexByte(user, '.'); i >= 0 {
		user = user[:i]
	}
	if user == "" {
		return "", "", false
	}
	return user, server, true
}

// IsLID reports whether jid is a hidden-user (LID) JID.
func IsLID(jid string) bool {
	_, server, ok := Split(jid)
	return ok && server == LIDServer
}

// IsPhoneJID reports whether jid has the phone-number server, whether or not
// its user part is a valid number.
func IsPhoneJID(jid string) bool {
	_, server, ok := Split(jid)
	return ok && server == PhoneServer
}

// IdentityKind is the identities.kind for a sender or alternate JID.
func IdentityKind(jid string) string {
	if strings.HasSuffix(strings.ToLower(strings.TrimSpace(jid)), "@"+LIDServer) {
		return KindLID
	}
	return KindJID
}

// PhoneE164 turns a phone JID into an exact E.164 number. It never guesses:
// the JID must have the phone server, a digits-only user part, and the result
// must pass IsE164. "0770..." (a national form), letters, or a missing server
// all return false.
func PhoneE164(jid string) (string, bool) {
	user, server, ok := Split(jid)
	if !ok || server != PhoneServer {
		return "", false
	}
	for _, r := range user {
		if r < '0' || r > '9' {
			return "", false
		}
	}
	p := NormalisePhone("+" + user)
	if p != "+"+user || !IsE164(p) {
		return "", false
	}
	return p, true
}

// Status says what Resolve found.
type Status string

const (
	// StatusNone: no phone JID is known for the sender.
	StatusNone Status = "no_phone"
	// StatusOK: exactly one valid E.164 number.
	StatusOK Status = "ok"
	// StatusConflict: two or more candidates gave different numbers (for
	// example GetPNForLID and SenderAlt disagree). Never merge.
	StatusConflict Status = "lid_pn_conflict"
	// StatusMalformed: a phone JID was present but is not an exact E.164.
	StatusMalformed Status = "malformed_jid"
)

// Resolve combines the sender JID, the alternate JID and the phone JID the
// bridge captured with GetPNForLID (pn), and returns a number only when every
// phone JID among them is valid and they all name the same number.
func Resolve(sender, alt, pn string) (string, Status) {
	phone := ""
	for _, jid := range []string{sender, alt, pn} {
		if !IsPhoneJID(jid) {
			continue
		}
		p, ok := PhoneE164(jid)
		if !ok {
			return "", StatusMalformed
		}
		if phone != "" && p != phone {
			return "", StatusConflict
		}
		phone = p
	}
	if phone == "" {
		return "", StatusNone
	}
	return phone, StatusOK
}

// Mask returns "****" and the last four digits of an E.164 number.
func Mask(e164 string) string {
	var digits []rune
	for _, r := range e164 {
		if r >= '0' && r <= '9' {
			digits = append(digits, r)
		}
	}
	if len(digits) < 4 {
		return ""
	}
	return "****" + string(digits[len(digits)-4:])
}

// Handle is the masked handle shown to a reader: the last four digits when a
// single phone is known, the constant "lid" when the sender is known only by
// LID, and "" for anything else.
func Handle(sender, alt, pn string) string {
	if p, st := Resolve(sender, alt, pn); st == StatusOK {
		return Mask(p)
	}
	for _, j := range []string{sender, alt, pn} {
		if IsLID(j) {
			return LIDHandle
		}
	}
	// A phone JID that is malformed or conflicting reveals nothing usable.
	return ""
}

// LooksLikeIdentifier reports whether a display string carries a JID or a
// phone-length run of digits, so a view can drop it instead of leaking it.
func LooksLikeIdentifier(s string) bool {
	if strings.Contains(s, "@") {
		return true
	}
	n := 0
	for _, r := range s {
		if r >= '0' && r <= '9' {
			n++
		}
	}
	return n >= 7
}

var (
	jidInText  = regexp.MustCompile(`[0-9A-Za-z._:-]+@(?:s\.whatsapp\.net|lid|g\.us|broadcast|newsletter|c\.us)`)
	e164InText = regexp.MustCompile(`\+[1-9][0-9]{7,14}`)
)

// Redact removes any WhatsApp JID or E.164 number from s. A 1:1 chat with no
// name falls back to the chat JID as its stored title; a reader gets "".
func Redact(s string) string {
	s = jidInText.ReplaceAllString(s, "")
	s = e164InText.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

// A date is not a number: ISO (2026-11-28) and day/month/year (28/11/2026).
var isoDate = regexp.MustCompile(`^(?:[0-9]{4}-[0-9]{2}-[0-9]{2}|[0-9]{1,2}[/.-][0-9]{1,2}[/.-][0-9]{2,4})$`)

// phoneRun separators: any Unicode space (NBSP, thin space ...), brackets, dot,
// hyphen, slash and middle dot (50-r2 R2-F4).
//
// R52-N1 widens it: tab, underscore, any dash punctuation (U+2011, U+2013 ...),
// format characters (zero-width space and kin) and fullwidth digits. The match
// is folded to ASCII (foldRun) before the date and identifier checks.
var phoneRun = regexp.MustCompile(`\+?[0-9０-９][0-9０-９\p{Zs}\t_\p{Pd}\p{Cf} ().\-/·]{5,}[0-9０-９]`)

// foldRun maps a phoneRun match to plain ASCII: fullwidth digits to 0-9, dash
// punctuation to '-', format characters dropped, tab and underscore to a space.
func foldRun(m string) string {
	var b strings.Builder
	for _, r := range m {
		switch {
		case r >= '０' && r <= '９':
			b.WriteRune('0' + (r - '０'))
		case unicode.Is(unicode.Pd, r):
			b.WriteByte('-')
		case unicode.Is(unicode.Cf, r):
		case r == '\t' || r == '_':
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// RedactText cleans free text that may be a chat title or a message snippet:
// JIDs and E.164 numbers (Redact), then any run that reads as a phone number
// in a national or spaced format (07700 900123, +44 (0)7700 900123). A string
// that is itself a bare identifier comes out empty.
func RedactText(s string) string {
	s = Redact(s)
	s = phoneRun.ReplaceAllStringFunc(s, func(m string) string {
		if f := foldRun(m); isoDate.MatchString(f) || !LooksLikeIdentifier(f) {
			return m // a date or a short figure, not a number
		}
		return ""
	})
	s = strings.TrimSpace(s)
	if LooksLikeIdentifier(s) && !strings.ContainsAny(s, " \t") {
		return ""
	}
	return s
}

// SafeName is a display name a reader may be shown: "" when it is empty or
// looks like a JID or a number.
func SafeName(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || LooksLikeIdentifier(s) {
		return ""
	}
	return s
}
