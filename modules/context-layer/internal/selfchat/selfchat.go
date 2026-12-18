// Package selfchat is the pure half of owner approval over the WhatsApp
// self-chat (MS-05, C-10): it renders the approval preview the owner reads on
// their phone, parses their reply, and defines the shapes the bridge hands to
// the dispatcher. It sends nothing, reads no database and has no network. It
// imports no whatsmeow package, so it can be tested with plain strings.
//
// The approval itself is decided in SQL (outbox_approve_selfchat), with the
// whole evidence set; this package only makes the two text surfaces exact:
//
//   - the preview shows the draft's full body (4,000 characters at most) and the
//     first four characters of its content hash, and a body with a control,
//     bidi or other invisible character is refused rather than shown differently
//     from what would be sent;
//   - the reply is exactly "YES xxxx" or "NO xxxx" (upper-case decision, one
//     space, four lower-case hex characters), nothing else.
package selfchat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/example-org/ai-context-layer/internal/mailcompose"
	"github.com/example-org/ai-context-layer/internal/waid"
)

// MaxBodyRunes is the longest body that can be approved in the chat (C-10).
const MaxBodyRunes = 4000

var (
	// ErrBodyTooLong: the body is over MaxBodyRunes; such a draft is not
	// approvable in the chat (the owner CLI handles class A).
	ErrBodyTooLong = errors.New("body too long for chat approval")
	// ErrUnsafe: the text holds a character the preview refuses to show.
	ErrUnsafe = errors.New("text has a control, bidi or invisible character")
	// ErrNotRenderable: the draft is not one this package can preview.
	ErrNotRenderable = errors.New("draft cannot be previewed")
)

// Draft is what the preview is rendered from. Everything is the stored row: a
// client can never supply a preview.
type Draft struct {
	ID        string
	Channel   string
	Kind      string
	RiskClass string
	Hash      string // full content_sha256
	ExpiresAt time.Time
	Target    json.RawMessage
	Payload   json.RawMessage
}

// Prefix is the four characters the owner types back.
func Prefix(hash string) string {
	if len(hash) < 4 {
		return hash
	}
	return hash[:4]
}

// ParseReply reads a self-chat reply. ok is true only for exactly "YES xxxx" or
// "NO xxxx" (surrounding whitespace is ignored; case and spacing are not).
func ParseReply(text string) (decision, prefix string, ok bool) {
	f := strings.Fields(strings.TrimSpace(text))
	if len(f) != 2 || strings.TrimSpace(text) != f[0]+" "+f[1] {
		return "", "", false
	}
	if f[0] != "YES" && f[0] != "NO" {
		return "", "", false
	}
	if len(f[1]) != 4 {
		return "", "", false
	}
	for _, r := range f[1] {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return "", "", false
		}
	}
	return f[0], f[1], true
}

// unsafe reports a character the preview will not show: a control character other
// than newline and tab, a bidi override or isolate, a zero-width space, joiner
// word-joiner or BOM, a line or paragraph separator, or invalid UTF-8. The zero
// width non-joiner and joiner used inside emoji sequences are allowed.
func unsafe(s string) bool {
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

// checkBody refuses an empty, oversize or unsafe body. Nothing is stripped: what
// the owner reads is what was hashed and would be sent.
func checkBody(s string) error {
	if strings.TrimSpace(s) == "" {
		return ErrNotRenderable
	}
	if utf8.RuneCountInString(s) > MaxBodyRunes {
		return ErrBodyTooLong
	}
	if unsafe(s) {
		return ErrUnsafe
	}
	return nil
}

type waTarget struct {
	ChatJID     string `json:"chat_jid"`
	Handle      string `json:"handle"`
	IsGroup     bool   `json:"is_group"`
	DisplayName string `json:"display_name"`
	GroupSize   int    `json:"group_size"`
	Quote       *struct {
		Text string `json:"text"`
	} `json:"quote"`
}

type waPayload struct {
	Text  string `json:"text"`
	Emoji string `json:"emoji"`
}

// Render returns the full preview message for a draft. The body is shown whole.
// For email the canonical mailcompose preview is used (the same text the owner
// CLI shows); for WhatsApp the recipient is the display name (control and bidi
// characters removed) and a masked handle: last four digits, never the number.
func Render(d Draft) (string, error) {
	prefix := Prefix(d.Hash)
	if len(d.Hash) != 64 || len(prefix) != 4 {
		return "", ErrNotRenderable
	}
	var body string
	switch d.Channel {
	case "email":
		p, err := mailcompose.Preview(d.Target, d.Payload)
		if err != nil {
			if errors.Is(err, mailcompose.ErrBodyTooLong) {
				return "", ErrBodyTooLong
			}
			return "", fmt.Errorf("%w: %v", ErrNotRenderable, err)
		}
		if utf8.RuneCountInString(p) > MaxBodyRunes+2000 { // headers and the 4,000-character body
			return "", ErrBodyTooLong
		}
		body = p
	case "whatsapp":
		b, err := renderWhatsApp(d)
		if err != nil {
			return "", err
		}
		body = b
	default:
		return "", ErrNotRenderable
	}
	var b strings.Builder
	fmt.Fprintf(&b, "APPROVAL NEEDED (class %s)\n", d.RiskClass)
	fmt.Fprintf(&b, "Draft %s, hash %s\n", shortID(d.ID), prefix)
	fmt.Fprintf(&b, "Expires %s UTC\n", d.ExpiresAt.UTC().Format("2006-01-02 15:04"))
	b.WriteString("----------------\n")
	b.WriteString(strings.TrimRight(body, "\n"))
	b.WriteString("\n----------------\n")
	fmt.Fprintf(&b, "Reply to THIS message with exactly:\nYES %s  to approve\nNO %s  to reject", prefix, prefix)
	return b.String(), nil
}

func shortID(id string) string {
	if len(id) >= 8 {
		return id[:8]
	}
	return id
}

func renderWhatsApp(d Draft) (string, error) {
	var t waTarget
	var p waPayload
	if json.Unmarshal(d.Target, &t) != nil || json.Unmarshal(d.Payload, &p) != nil {
		return "", ErrNotRenderable
	}
	if t.ChatJID == "" {
		return "", ErrNotRenderable
	}
	var b strings.Builder
	name := strings.TrimSpace(mailcompose.StripUnsafe(t.DisplayName, false))
	if waid.LooksLikeIdentifier(name) {
		name = ""
	}
	switch {
	case t.IsGroup && t.GroupSize > 0:
		fmt.Fprintf(&b, "WHATSAPP %s to a group of %d", d.Kind, t.GroupSize)
	case t.IsGroup:
		fmt.Fprintf(&b, "WHATSAPP %s to a group", d.Kind)
	default:
		fmt.Fprintf(&b, "WHATSAPP %s to %s", d.Kind, last4(t.ChatJID))
	}
	if name != "" {
		fmt.Fprintf(&b, " (%s)", name)
	}
	b.WriteString("\n")
	switch d.Kind {
	case "message", "reply":
		if err := checkBody(p.Text); err != nil {
			return "", err
		}
		if d.Kind == "reply" && t.Quote != nil && t.Quote.Text != "" {
			q := mailcompose.StripUnsafe(t.Quote.Text, false)
			if r := []rune(q); len(r) > 200 {
				q = string(r[:200]) + "..."
			}
			fmt.Fprintf(&b, "Replying to: %s\n", q)
		}
		b.WriteString("\n")
		b.WriteString(p.Text)
	case "reaction":
		if p.Emoji == "" || unsafe(p.Emoji) || utf8.RuneCountInString(p.Emoji) > 16 {
			return "", ErrUnsafe
		}
		fmt.Fprintf(&b, "\nReaction: %s", p.Emoji)
	default:
		return "", ErrNotRenderable
	}
	return b.String(), nil
}

// last4 is "****" plus the last four digits of the user part of a JID, or
// "****" alone when it has none (a LID is not a number).
func last4(jid string) string {
	user := jid
	if i := strings.IndexAny(user, "@:"); i >= 0 {
		user = user[:i]
	}
	if strings.HasSuffix(jid, "@lid") || len(user) < 4 {
		return "****"
	}
	return "****" + user[len(user)-4:]
}

// Message is a landed self-chat reply the bridge hands to the dispatcher. It
// carries the facts the evidence set needs and the (never logged) text. The
// bridge fills it only for a message that quotes an approval preview.
type Message struct {
	MessageID    string
	QuotedID     string
	Text         string
	FromMe       bool
	InSelfChat   bool
	SenderDevice int
	BridgeDevice int
	At           time.Time
	RawItemID    string
	// Forwarded is true when the reply, or the message it quotes, carries a
	// forwarded flag or a forwarding score (Architect 61-r1 S2). A forwarded message is
	// never approval evidence: the handler refuses it.
	Forwarded bool
}

// Handler is implemented by the dispatcher and set on the bridge. The bridge never
// decides anything: it reports facts and the Handler (and SQL) decide.
type Handler interface {
	// SelfIdentity is the user parts (phone and LID digits) of the linked account
	// and this bridge's device id. ok is false until a client is attached.
	SelfIdentity() (users []string, bridgeDevice int, ok bool)
	// HandleSelfChat processes a landed reply. A non-nil error means "not
	// handled, redeliver": every action is one-time in SQL, so a retry is safe.
	HandleSelfChat(ctx context.Context, m Message) error
}
