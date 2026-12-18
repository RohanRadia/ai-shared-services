// Package approval is the layer side of owner approval in the Grok Bot app
// (Option P, MS-10, ADR-0015): the canonical draft and its hash, the request and
// nonce, the WebAuthn challenge, and the small HTTP service that renders the draft
// in full and verifies a passkey assertion.
//
// Nothing here sends a message and nothing here holds a send credential. The
// package imports no SMTP, WhatsApp or dispatcher code (internal/fit enforces
// that). It never logs a body, an address, a JID, a number, a nonce, a token, a
// public key or an assertion.
package approval

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/example-org/ai-context-layer/internal/attach"
)

// CanonVersion is the first line of every canonical encoding. A change to the
// encoding is a new version, never an edit of this one.
const (
	CanonVersion   = "ms10-canon-v1"
	CanonVersionV2 = "ms10-canon-v2"
)

// challengeDomain separates the WebAuthn challenge from every other hash.
const challengeDomain = "ms10-approve-v1"

// Hard limits. A draft that exceeds one is refused with an error page, never
// shown truncated (AC3).
const (
	MaxFieldBytes = 60000
	MaxFields     = 64
	MaxRecipients = 20
)

// ErrUnrenderable is returned for a draft the page cannot show in full and
// faithfully: too large, an unknown field, or a character that would mislead the
// reader (control, bidi override, zero-width). The approval is refused; nothing
// is cut to fit.
var ErrUnrenderable = errors.New("approval: draft cannot be rendered in full")

// Field is one labelled value, in the order shown and hashed.
type Field struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	// Block marks a value shown as a pre-formatted block (a body), not a line.
	Block bool `json:"block,omitempty"`
}

// Canonical is exactly what the page shows and what the hash covers: the draft id,
// the channel and kind, then every field. The renderer iterates Fields, so a field
// cannot be hashed and not shown, or the reverse.
type Canonical struct {
	Version string
	DraftID string
	Channel string
	Kind    string
	Fields  []Field
}

// Attachment is a named attachment and the SHA-256 of its content. No channel
// carries attachments yet (media is MS-06/07); the shape is hashed so one cannot be
// added later without changing the hash.
type Attachment struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

type emailTarget struct {
	Mode          string   `json:"mode"`
	From          string   `json:"from"`
	To            []string `json:"to"`
	Cc            []string `json:"cc"`
	SourceFrom    string   `json:"source_from"`     // policy metadata, not sent
	SourceReplyTo []string `json:"source_reply_to"` // policy metadata, not sent
}

type emailPayload struct {
	Subject     string        `json:"subject"`
	BodyText    string        `json:"body_text"`
	InReplyTo   string        `json:"in_reply_to"`
	References  []string      `json:"references"`
	Attachments []attach.Part `json:"attachments"`
}

type waQuote struct {
	MessageID string `json:"message_id"`
	FromMe    bool   `json:"from_me"`
}

type waTarget struct {
	ChatJID    string   `json:"chat_jid"`
	IsGroup    bool     `json:"is_group"`
	HandleKind string   `json:"handle_kind"` // policy metadata, not sent
	Handle     string   `json:"handle"`      // policy metadata, not sent
	Quote      *waQuote `json:"quote"`
}

type waPayload struct {
	Text        string       `json:"text"`
	Emoji       string       `json:"emoji"`
	Attachments []Attachment `json:"attachments"`
}

func decodeStrict(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w: unknown or malformed field", ErrUnrenderable)
	}
	if dec.More() {
		return fmt.Errorf("%w: trailing data", ErrUnrenderable)
	}
	return nil
}

// unsafeText reports text the owner could misread: invalid UTF-8, a control
// character other than newline and tab, a bidi override or isolate, a zero-width
// space, word joiner or BOM, or a line or paragraph separator. Emoji joiners
// (U+200D, U+200C) are allowed. The same rule as the MS-05 preview: nothing is
// stripped, so what the owner reads is what is hashed.
func unsafeText(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
		case unicode.IsControl(r):
			return true
		case r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069, r == 0x200E, r == 0x200F, r == 0x061C:
			return true
		case r == 0x200B, r == 0x2060, r == 0xFEFF, r == 0x2028, r == 0x2029:
			return true
		}
	}
	return false
}

type canonBuilder struct {
	fields []Field
	err    error
}

func (b *canonBuilder) add(name, value string, block bool) {
	if b.err != nil {
		return
	}
	if len(value) > MaxFieldBytes || unsafeText(value) || len(b.fields) >= MaxFields {
		b.err = fmt.Errorf("%w: field %s", ErrUnrenderable, name)
		return
	}
	b.fields = append(b.fields, Field{Name: name, Value: value, Block: block})
}

func (b *canonBuilder) addAttachments(list []Attachment) {
	for _, a := range list {
		if a.Name == "" || len(a.SHA256) != 64 {
			b.err = fmt.Errorf("%w: attachment", ErrUnrenderable)
			return
		}
		b.add("attachment", a.Name+" sha256:"+a.SHA256, false)
	}
}

func (b *canonBuilder) addEmailParts(parts []attach.Part) {
	for _, p := range parts {
		if p.Disposition == attach.DispositionInline {
			b.add("inline", fmt.Sprintf("%s (%s, %d bytes, sha256:%s, gen:%d, cid:%s)",
				p.Filename, p.MIME, p.Size, p.SHA256, p.Generation, p.CID), false)
		} else {
			b.add("attachment", fmt.Sprintf("%s (%s, %d bytes, sha256:%s, gen:%d)",
				p.Filename, p.MIME, p.Size, p.SHA256, p.Generation), false)
		}
	}
}

// Build is the one function that turns a stored draft into what is shown and
// hashed: the draft id, the channel and kind, every recipient handle in stored
// order, the full body, and attachments (name, mime, size, sha256, generation,
// and server CID for inline parts). A target or payload key this function does
// not know is refused (ErrUnrenderable), so a field cannot be added later and
// silently stay outside the hash. Metadata the dispatcher never sends
// (source_from, source_reply_to, handle, handle_kind) is declared and not shown;
// it stays covered by the database's own content digest, which approve and claim
// re-check.
func Build(draftID, channel, kind string, target, payload json.RawMessage) (Canonical, error) {
	if draftID == "" || len(draftID) > 64 || (channel != "email" && channel != "whatsapp") || len(kind) > 40 {
		return Canonical{}, fmt.Errorf("%w: identity", ErrUnrenderable)
	}
	b := &canonBuilder{}
	version := CanonVersion
	switch channel {
	case "email":
		var t emailTarget
		var p emailPayload
		if err := decodeStrict(target, &t); err != nil {
			return Canonical{}, err
		}
		if err := decodeStrict(payload, &p); err != nil {
			return Canonical{}, err
		}
		if t.From == "" || len(t.To)+len(t.Cc) == 0 || len(t.To)+len(t.Cc) > MaxRecipients || strings.TrimSpace(p.BodyText) == "" {
			return Canonical{}, fmt.Errorf("%w: email shape", ErrUnrenderable)
		}
		if err := attach.ValidatePartsAndMarkers(p.BodyText, p.Attachments, true); err != nil {
			return Canonical{}, fmt.Errorf("%w: email attachments", ErrUnrenderable)
		}
		b.add("from", t.From, false)
		for _, a := range t.To {
			b.add("to", a, false)
		}
		for _, a := range t.Cc {
			b.add("cc", a, false)
		}
		b.add("subject", p.Subject, false)
		if p.InReplyTo != "" {
			b.add("in_reply_to", p.InReplyTo, false)
		}
		for _, r := range p.References {
			b.add("reference", r, false)
		}
		b.add("body", p.BodyText, true)
		if len(p.Attachments) > 0 {
			version = CanonVersionV2
			b.addEmailParts(p.Attachments)
		}
	case "whatsapp":
		var t waTarget
		var p waPayload
		if err := decodeStrict(target, &t); err != nil {
			return Canonical{}, err
		}
		if err := decodeStrict(payload, &p); err != nil {
			return Canonical{}, err
		}
		if t.ChatJID == "" || (p.Text == "") == (p.Emoji == "") {
			return Canonical{}, fmt.Errorf("%w: whatsapp shape", ErrUnrenderable)
		}
		b.add("chat", t.ChatJID, false)
		b.add("group", strconv.FormatBool(t.IsGroup), false)
		if t.Quote != nil {
			b.add("quoted_message_id", t.Quote.MessageID, false)
			b.add("quoted_from_me", strconv.FormatBool(t.Quote.FromMe), false)
		}
		if p.Text != "" {
			b.add("text", p.Text, true)
		} else {
			b.add("reaction", p.Emoji, false)
		}
		b.addAttachments(p.Attachments)
	}
	if b.err != nil {
		return Canonical{}, b.err
	}
	return Canonical{Version: version, DraftID: draftID, Channel: channel, Kind: kind, Fields: b.fields}, nil
}

// Bytes is the canonical encoding: the version line, then the draft id, channel and
// kind, then each field as name:<byte length>:value, every part length-prefixed so no
// value can be confused with a name or a boundary.
func (c Canonical) Bytes() []byte {
	var sb strings.Builder
	w := func(name, value string) {
		sb.WriteString(name)
		sb.WriteByte(':')
		sb.WriteString(strconv.Itoa(len(value)))
		sb.WriteByte(':')
		sb.WriteString(value)
		sb.WriteByte('\n')
	}
	ver := c.Version
	if ver == "" {
		ver = CanonVersion
	}
	sb.WriteString(ver)
	sb.WriteByte('\n')
	w("draft_id", c.DraftID)
	w("channel", c.Channel)
	w("kind", c.Kind)
	w("fields", strconv.Itoa(len(c.Fields)))
	for _, f := range c.Fields {
		w(f.Name, f.Value)
	}
	return []byte(sb.String())
}

// Hash is the SHA-256 of the canonical encoding, as lower-case hex.
func (c Canonical) Hash() string {
	sum := sha256.Sum256(c.Bytes())
	return hex.EncodeToString(sum[:])
}

// Prefix is the short form shown on the card and the page: the first 8 hex
// characters in two groups.
func Prefix(hash string) string {
	if len(hash) < 8 {
		return hash
	}
	return hash[:4] + " " + hash[4:8]
}

// NewNonce returns 32 random bytes (256 bits).
func NewNonce() ([]byte, error) {
	n := make([]byte, 32)
	if _, err := rand.Read(n); err != nil {
		return nil, fmt.Errorf("nonce: %w", err)
	}
	return n, nil
}

// NonceHash is the SHA-256 of a nonce as lower-case hex: the only form stored.
func NonceHash(nonce []byte) string {
	sum := sha256.Sum256(nonce)
	return hex.EncodeToString(sum[:])
}

// EncodeNonce and DecodeNonce use unpadded base64url, the form in the link
// fragment and the request body.
func EncodeNonce(n []byte) string { return base64.RawURLEncoding.EncodeToString(n) }

// DecodeNonce rejects anything that is not exactly 32 bytes.
func DecodeNonce(s string) ([]byte, error) {
	n, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(n) != 32 {
		return nil, errors.New("approval: bad nonce")
	}
	return n, nil
}

// Challenge is the WebAuthn challenge: SHA-256("ms10-approve-v1" || content hash
// bytes || nonce). It is bound to the canonical draft hash and to this request's
// single-use nonce, so an assertion made for another draft, another request or a
// guessed nonce does not verify.
func Challenge(contentHash string, nonce []byte) ([]byte, error) {
	h, err := hex.DecodeString(contentHash)
	if err != nil || len(h) != sha256.Size || len(nonce) != 32 {
		return nil, errors.New("approval: bad challenge input")
	}
	m := sha256.New()
	m.Write([]byte(challengeDomain))
	m.Write(h)
	m.Write(nonce)
	return m.Sum(nil), nil
}
