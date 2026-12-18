// Package mailcompose builds and checks the email a draft stands for (MS-02,
// C-04, FF-MS-10/11, MS-08c / Round 106). It does not send anything and imports
// no network code.
//
// The draft is stored as a target (who, from whom) and a payload (subject,
// body, threading headers, optional staged attachment/inline refs). Both are
// plain JSON that the database hashes (content_sha256). Everything an owner
// approves is rendered from those two values by Preview, so the preview is
// canonical: the bot that created the draft never supplies it. The dispatcher
// (MS-03) renders the MIME from the same two values (plus verified staged bytes
// when attachments are present) and must pass VerifyMIMEForPayload, so the
// recipients and parts in the message are exactly the hashed target and payload.
//
// Rules (C-04): addresses are parsed with net/mail and must be a plain
// dot-atom local part at an ASCII (punycode) domain; display names are never
// used; control and bidi characters are refused in subjects and bodies; From is
// fixed by the server; only a fixed header list is ever written; a CR or LF in
// any field is refused, never encoded.
package mailcompose

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net/mail"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-message"
	gomail "github.com/emersion/go-message/mail"
	"golang.org/x/net/idna"

	"github.com/example-org/ai-context-layer/internal/attach"
)

// Limits.
const (
	MaxBodyRunes     = 4000 // C-10: the approvable body, shown in full
	MaxSubjectRunes  = 200
	MaxRecipients    = 10 // policy maximum (Apple allows 500)
	MaxAddressLength = 254
)

// Modes.
const (
	ModeNew      = "new"
	ModeReply    = "reply"
	ModeReplyAll = "reply_all"
	ModeForward  = "forward"
)

var (
	// ErrInvalid wraps every refusal. The text names the field, never the value.
	ErrInvalid = errors.New("invalid")
	// ErrBodyTooLong is the one refusal with its own code (body_too_long).
	ErrBodyTooLong = errors.New("body too long")
)

func bad(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

var localPart = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+/=?^_`{|}~-]+(\\.[A-Za-z0-9!#$%&'*+/=?^_`{|}~-]+)*$")

// idnaProfile converts a domain to its ASCII (punycode) form and rejects
// anything the Lookup profile rejects (mixed scripts and invalid labels).
var idnaProfile = idna.New(idna.MapForLookup(), idna.StrictDomainName(true), idna.VerifyDNSLength(true), idna.BidiRule())

// NormalizeAddress parses one bare mailbox with net/mail and returns the
// canonical form: lower case, ASCII domain (punycode). A display name, a
// comment, a group, a non-ASCII local part, a control or bidi character is
// refused. The value is never echoed in the error.
func NormalizeAddress(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > MaxAddressLength {
		return "", bad("address length")
	}
	if hasControlOrBidi(s, false) || strings.ContainsAny(s, "<>\"(),;:\\ \t") {
		return "", bad("address characters")
	}
	a, err := mail.ParseAddress(s)
	if err != nil || a.Name != "" || a.Address != s {
		return "", bad("address syntax")
	}
	at := strings.LastIndex(a.Address, "@")
	if at < 1 || at == len(a.Address)-1 {
		return "", bad("address syntax")
	}
	local, domain := a.Address[:at], a.Address[at+1:]
	if !localPart.MatchString(local) {
		return "", bad("address local part")
	}
	ascii, err := idnaProfile.ToASCII(domain)
	if err != nil || !strings.Contains(ascii, ".") {
		return "", bad("address domain")
	}
	out := strings.ToLower(local) + "@" + strings.ToLower(ascii)
	if len(out) > MaxAddressLength {
		return "", bad("address length")
	}
	return out, nil
}

// NormalizeList normalises, de-duplicates and sorts nothing: order is kept so a
// reply keeps the sender first. A duplicate is dropped.
func NormalizeList(in []string) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		a, err := NormalizeAddress(s)
		if err != nil {
			return nil, err
		}
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	return out, nil
}

// hasControlOrBidi reports a control character (other than newline and tab when
// allowed), a bidi override or isolate, a zero-width or other format character,
// a line or paragraph separator, or invalid UTF-8.
func hasControlOrBidi(s string, allowNewlineTab bool) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		switch {
		case allowNewlineTab && (r == '\n' || r == '\t'):
		case r == 0x2028 || r == 0x2029:
			return true
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			// Cf covers U+200B..U+200F, U+202A..U+202E, U+2066..U+2069, U+FEFF, soft hyphen.
			return true
		}
	}
	return false
}

// StripUnsafe removes what hasControlOrBidi would refuse, for text that comes
// from a received message (a quoted body, a source subject) and not from the
// caller. The result is what the owner sees in the preview.
func StripUnsafe(s string, allowNewlineTab bool) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var b strings.Builder
	for _, r := range s {
		if hasControlOrBidi(string(r), allowNewlineTab) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// CheckSubject refuses a subject with a control or bidi character, a line break,
// or more than MaxSubjectRunes runes.
func CheckSubject(s string) error {
	if strings.TrimSpace(s) == "" || utf8.RuneCountInString(s) > MaxSubjectRunes || hasControlOrBidi(s, false) {
		return bad("subject")
	}
	return nil
}

// CheckBody refuses a body with a control or bidi character (a plain newline
// and tab are fine, CRLF is read as a newline) or one over MaxBodyRunes. It
// returns the body with CRLF folded to LF; that folded value is what is hashed,
// previewed and sent.
func CheckBody(s string) (string, error) {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if strings.TrimSpace(s) == "" {
		return "", bad("body")
	}
	if hasControlOrBidi(s, true) || strings.ContainsRune(s, '\r') {
		return "", bad("body characters")
	}
	if utf8.RuneCountInString(s) > MaxBodyRunes {
		return "", ErrBodyTooLong
	}
	return s, nil
}

// Target is who the mail goes to and from. Every address is canonical (see
// NormalizeAddress). SourceFrom and SourceReplyTo record the computed
// Reply-To/From pair of the message being answered; they are not recipients.
type Target struct {
	Mode          string   `json:"mode"`
	From          string   `json:"from"`
	To            []string `json:"to"`
	Cc            []string `json:"cc"`
	SourceFrom    string   `json:"source_from,omitempty"`
	SourceReplyTo []string `json:"source_reply_to,omitempty"`
}

// Part is an alias for attach.Part so callers can reference mailcompose.Part
// or attach.Part interchangeably.
type Part = attach.Part

// Payload is what is said: subject, body, threading headers (RFC 5322 3.6.4),
// and optional staged attachment/inline references (MS-08c). omitempty keeps
// every attachment-free payload byte-identical.
type Payload struct {
	Subject     string   `json:"subject"`
	BodyText    string   `json:"body_text"`
	InReplyTo   string   `json:"in_reply_to,omitempty"`
	References  []string `json:"references,omitempty"`
	Attachments []Part   `json:"attachments,omitempty"`
}

// Recipients is To then Cc, in order.
func (t Target) Recipients() []string {
	return append(append([]string{}, t.To...), t.Cc...)
}

func decodeStrict(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data")
	}
	return nil
}

// Validate re-checks a stored target and payload (the preview and the MIME
// renderer both call it, so a row that was not built by this package is refused).
func Validate(t Target, p Payload) error {
	switch t.Mode {
	case ModeNew, ModeReply, ModeReplyAll, ModeForward:
	default:
		return bad("mode")
	}
	from, err := NormalizeAddress(t.From)
	if err != nil || from != t.From {
		return bad("from")
	}
	rcpt := t.Recipients()
	if len(rcpt) == 0 || len(rcpt) > MaxRecipients {
		return bad("recipient count")
	}
	seen := map[string]bool{}
	for _, a := range rcpt {
		n, err := NormalizeAddress(a)
		if err != nil || n != a || seen[a] {
			return bad("recipient")
		}
		seen[a] = true
	}
	if t.SourceFrom != "" {
		if n, err := NormalizeAddress(t.SourceFrom); err != nil || n != t.SourceFrom {
			return bad("source from")
		}
	}
	for _, a := range t.SourceReplyTo {
		if n, err := NormalizeAddress(a); err != nil || n != a {
			return bad("source reply-to")
		}
	}
	if err := CheckSubject(p.Subject); err != nil {
		return err
	}
	if b, err := CheckBody(p.BodyText); err != nil || b != p.BodyText {
		if err == nil {
			err = bad("body")
		}
		return err
	}
	for _, id := range append([]string{p.InReplyTo}, p.References...) {
		if id != "" && !validMsgID(id) {
			return bad("message id")
		}
	}
	if len(p.Attachments) > 0 && t.Mode == ModeForward {
		return bad("forward attachments")
	}
	if err := attach.ValidatePartsAndMarkers(p.BodyText, p.Attachments, true); err != nil {
		return err
	}
	return nil
}

var msgIDRe = regexp.MustCompile(`^<[A-Za-z0-9!#$%&'*+/=?^_` + "`" + `{|}~.-]{1,200}@[A-Za-z0-9.-]{1,200}>$`)

func validMsgID(s string) bool { return msgIDRe.MatchString(s) }

// CleanMsgID returns the id in <local@domain> form, or "" when it is not a
// well-formed id (an untrusted header is dropped, never repaired).
func CleanMsgID(s string) string {
	s = strings.TrimSpace(s)
	if s != "" && !strings.HasPrefix(s, "<") {
		s = "<" + strings.Trim(s, "<>") + ">"
	}
	if validMsgID(s) {
		return s
	}
	return ""
}

// ThreadHeaders builds In-Reply-To and References for an answer to a parent
// (RFC 5322 3.6.4): References is the parent's References followed by the
// parent's Message-ID, or the parent's In-Reply-To in place of a missing
// References. At most 20 ids are kept (the newest).
func ThreadHeaders(parentID, parentInReplyTo string, parentRefs []string) (inReplyTo string, refs []string) {
	inReplyTo = CleanMsgID(parentID)
	var base []string
	for _, r := range parentRefs {
		if c := CleanMsgID(r); c != "" {
			base = append(base, c)
		}
	}
	if len(base) == 0 {
		if c := CleanMsgID(parentInReplyTo); c != "" {
			base = append(base, c)
		}
	}
	if inReplyTo != "" {
		base = append(base, inReplyTo)
	}
	if len(base) > 20 {
		base = base[len(base)-20:]
	}
	return inReplyTo, base
}

// Preview renders the canonical text the owner approves. It is a pure function
// of the stored target and payload. Domains are ASCII (punycode) by
// construction, so a look-alike domain is visible as xn--.
func Preview(targetJSON, payloadJSON json.RawMessage) (string, error) {
	var t Target
	var p Payload
	if err := decodeStrict(targetJSON, &t); err != nil {
		return "", bad("target")
	}
	if err := decodeStrict(payloadJSON, &p); err != nil {
		return "", bad("payload")
	}
	if err := Validate(t, p); err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "EMAIL (%s)\n", t.Mode)
	fmt.Fprintf(&b, "From: %s\n", t.From)
	fmt.Fprintf(&b, "To: %s\n", strings.Join(t.To, ", "))
	if len(t.Cc) > 0 {
		fmt.Fprintf(&b, "Cc: %s\n", strings.Join(t.Cc, ", "))
	}
	if len(t.SourceReplyTo) > 0 {
		fmt.Fprintf(&b, "Source Reply-To: %s (source From: %s)\n", strings.Join(t.SourceReplyTo, ", "), t.SourceFrom)
	}
	fmt.Fprintf(&b, "Subject: %s\n", p.Subject)
	if p.InReplyTo != "" {
		fmt.Fprintf(&b, "In-Reply-To: %s\n", p.InReplyTo)
	}
	for _, a := range p.Attachments {
		label := "Attachment"
		if a.Disposition == attach.DispositionInline {
			label = "Inline"
		}
		fmt.Fprintf(&b, "%s: %s (%s, %d bytes, sha256:%s, gen:%d)\n",
			label, a.Filename, a.MIME, a.Size, a.SHA256[:8], a.Generation)
	}
	b.WriteString("\n")
	body := p.BodyText
	if len(p.Attachments) > 0 {
		body = renderPreviewBody(p.BodyText)
	}
	b.WriteString(body)
	if !strings.HasSuffix(body, "\n") {
		b.WriteString("\n")
	}
	return b.String(), nil
}

func renderPreviewBody(body string) string {
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if name, ok, _ := attach.InlineMarker(line); ok {
			lines[i] = fmt.Sprintf("[inline photo: %s]", name)
		}
	}
	return strings.Join(lines, "\n")
}

// AllowedHeaders is the whole list of headers RenderMIME writes. Nothing else
// (no Bcc, no Reply-To, no custom header) ever appears.
var AllowedHeaders = []string{
	"Content-Transfer-Encoding", "Content-Type", "Date", "From", "In-Reply-To", "Message-Id",
	"Mime-Version", "References", "Subject", "To", "Cc",
	// X-Context-Outbox is written only by the dispatcher (RenderMIMEFor): the
	// draft id, the contingency join key if a server rewrites the Message-ID.
	OutboxHeader,
}

// OutboxHeader is the one private header (canonical net/mail spelling).
const OutboxHeader = "X-Context-Outbox"

var draftIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// RenderMIME builds the message for the dispatcher. messageID is the write-ahead
// Message-ID chosen before the send (<local@domain>) and date the send time.
func RenderMIME(targetJSON, payloadJSON json.RawMessage, messageID string, date time.Time) ([]byte, error) {
	return RenderMIMEFor(targetJSON, payloadJSON, messageID, date, "")
}

// RenderMIMEFor is RenderMIME plus the private X-Context-Outbox: <draft id>
// header when draftID is not empty (the dispatcher always passes it). Plain-text
// drafts keep byte-identical output; drafts with attachments require
// RenderMIMEWithParts.
func RenderMIMEFor(targetJSON, payloadJSON json.RawMessage, messageID string, date time.Time, draftID string) ([]byte, error) {
	return RenderMIMEWithParts(targetJSON, payloadJSON, nil, messageID, date, draftID)
}

// RenderMIMEWithParts builds the RFC 5322 / MIME message for plain-text drafts
// (byte-identical to RenderMIMEFor) and attachment/inline drafts (MS-08c).
// parts maps staging_id to the verified raw bytes fetched from GCS.
func RenderMIMEWithParts(targetJSON, payloadJSON json.RawMessage, parts map[string][]byte, messageID string, date time.Time, draftID string) ([]byte, error) {
	if draftID != "" && !draftIDRe.MatchString(draftID) {
		return nil, bad("draft id")
	}
	var t Target
	var p Payload
	if err := decodeStrict(targetJSON, &t); err != nil {
		return nil, bad("target")
	}
	if err := decodeStrict(payloadJSON, &p); err != nil {
		return nil, bad("payload")
	}
	if err := Validate(t, p); err != nil {
		return nil, err
	}
	if !validMsgID(messageID) {
		return nil, bad("message id")
	}
	if len(p.Attachments) == 0 {
		return renderPlainMIME(t, p, messageID, date, draftID)
	}
	// Verify every part's bytes before writing any MIME byte.
	partBytes := make(map[string][]byte, len(p.Attachments))
	var inlines, attachments []Part
	for _, part := range p.Attachments {
		rawBytes, ok := parts[part.StagingID]
		if !ok {
			return nil, fmt.Errorf("%w: missing part bytes", attach.ErrAttachmentChanged)
		}
		if err := attach.VerifyBytes(part, rawBytes); err != nil {
			return nil, err
		}
		partBytes[part.StagingID] = rawBytes
		if part.Disposition == attach.DispositionInline {
			inlines = append(inlines, part)
		} else {
			attachments = append(attachments, part)
		}
	}
	return renderMultipartMIME(t, p, inlines, attachments, partBytes, messageID, date, draftID)
}

func baseMailHeader(t Target, p Payload, messageID string, date time.Time, draftID string) gomail.Header {
	var h gomail.Header
	h.SetDate(date.UTC())
	h.SetAddressList("From", []*gomail.Address{{Address: t.From}})
	h.SetAddressList("To", toAddrs(t.To))
	if len(t.Cc) > 0 {
		h.SetAddressList("Cc", toAddrs(t.Cc))
	}
	h.SetSubject(p.Subject)
	h.SetMessageID(strings.Trim(messageID, "<>"))
	if p.InReplyTo != "" {
		h.SetMsgIDList("In-Reply-To", trimIDs([]string{p.InReplyTo}))
	}
	if len(p.References) > 0 {
		h.SetMsgIDList("References", trimIDs(p.References))
	}
	if draftID != "" {
		h.Set(OutboxHeader, draftID)
	}
	return h
}

func renderPlainMIME(t Target, p Payload, messageID string, date time.Time, draftID string) ([]byte, error) {
	h := baseMailHeader(t, p, messageID, date, draftID)
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Content-Transfer-Encoding", "quoted-printable")
	var buf bytes.Buffer
	w, err := gomail.CreateSingleInlineWriter(&buf, h)
	if err != nil {
		return nil, bad("render")
	}
	if _, err := w.Write([]byte(strings.ReplaceAll(p.BodyText, "\n", "\r\n"))); err != nil {
		return nil, bad("render")
	}
	if err := w.Close(); err != nil {
		return nil, bad("render")
	}
	return buf.Bytes(), nil
}

func renderMultipartMIME(t Target, p Payload, inlines, attachments []Part, partBytes map[string][]byte, messageID string, date time.Time, draftID string) ([]byte, error) {
	h := baseMailHeader(t, p, messageID, date, draftID)
	h.Set("MIME-Version", "1.0")

	var buf bytes.Buffer
	switch {
	case len(inlines) == 0 && len(attachments) > 0:
		// Attachments only: multipart/mixed{ text/plain, attachments... }.
		h.SetContentType("multipart/mixed", nil)
		mw, err := message.CreateWriter(&buf, h.Header)
		if err != nil {
			return nil, bad("render mixed")
		}
		if err := writeTextPart(mw, "text/plain", strings.ReplaceAll(p.BodyText, "\n", "\r\n")); err != nil {
			return nil, err
		}
		for _, a := range attachments {
			if err := writeAttachmentPart(mw, a, partBytes[a.StagingID]); err != nil {
				return nil, err
			}
		}
		if err := mw.Close(); err != nil {
			return nil, bad("render mixed close")
		}
	case len(inlines) > 0 && len(attachments) == 0:
		// Inline only (no attachments): drop outer multipart/mixed.
		// multipart/related{ multipart/alternative{ text/plain, text/html }, inlines... }.
		h.SetContentType("multipart/related", map[string]string{"type": "multipart/alternative"})
		rw, err := message.CreateWriter(&buf, h.Header)
		if err != nil {
			return nil, bad("render related")
		}
		if err := writeRelatedBodyAndInlines(rw, p.BodyText, inlines, partBytes); err != nil {
			return nil, err
		}
		if err := rw.Close(); err != nil {
			return nil, bad("render related close")
		}
	default:
		// Both inline and attachment parts:
		// multipart/mixed{ multipart/related{ multipart/alternative{ text/plain, text/html }, inlines... }, attachments... }.
		h.SetContentType("multipart/mixed", nil)
		mw, err := message.CreateWriter(&buf, h.Header)
		if err != nil {
			return nil, bad("render mixed")
		}
		var relHdr message.Header
		relHdr.SetContentType("multipart/related", map[string]string{"type": "multipart/alternative"})
		rw, err := mw.CreatePart(relHdr)
		if err != nil {
			return nil, bad("render related part")
		}
		if err := writeRelatedBodyAndInlines(rw, p.BodyText, inlines, partBytes); err != nil {
			return nil, err
		}
		if err := rw.Close(); err != nil {
			return nil, bad("render related close")
		}
		for _, a := range attachments {
			if err := writeAttachmentPart(mw, a, partBytes[a.StagingID]); err != nil {
				return nil, err
			}
		}
		if err := mw.Close(); err != nil {
			return nil, bad("render mixed close")
		}
	}
	return buf.Bytes(), nil
}

func writeRelatedBodyAndInlines(rw *message.Writer, body string, inlines []Part, partBytes map[string][]byte) error {
	var altHdr message.Header
	altHdr.SetContentType("multipart/alternative", nil)
	aw, err := rw.CreatePart(altHdr)
	if err != nil {
		return bad("render alternative")
	}
	plain := renderPlainWithMarkers(body)
	if err := writeTextPart(aw, "text/plain", strings.ReplaceAll(plain, "\n", "\r\n")); err != nil {
		return err
	}
	htmlBody, err := RenderInlineHTML(body, inlines)
	if err != nil {
		return err
	}
	if err := writeTextPart(aw, "text/html", strings.ReplaceAll(htmlBody, "\n", "\r\n")); err != nil {
		return err
	}
	if err := aw.Close(); err != nil {
		return bad("render alternative close")
	}
	for _, inl := range inlines {
		if err := writeInlinePart(rw, inl, partBytes[inl.StagingID]); err != nil {
			return err
		}
	}
	return nil
}

func writeTextPart(parent *message.Writer, mediaType, content string) error {
	var ph message.Header
	ph.SetContentType(mediaType, map[string]string{"charset": "utf-8"})
	ph.Set("Content-Transfer-Encoding", "quoted-printable")
	pw, err := parent.CreatePart(ph)
	if err != nil {
		return bad("render text part")
	}
	if _, err := io.WriteString(pw, content); err != nil {
		return bad("render text write")
	}
	if err := pw.Close(); err != nil {
		return bad("render text close")
	}
	return nil
}

func writeInlinePart(parent *message.Writer, p Part, raw []byte) error {
	var ph message.Header
	ph.SetContentType(p.MIME, nil)
	ph.Set("Content-Disposition", mime.FormatMediaType(attach.DispositionInline, map[string]string{"filename": p.Filename}))
	ph.Set("Content-ID", "<"+p.CID+">")
	ph.Set("Content-Transfer-Encoding", "base64")
	pw, err := parent.CreatePart(ph)
	if err != nil {
		return bad("render inline part")
	}
	if _, err := pw.Write(raw); err != nil {
		return bad("render inline write")
	}
	if err := pw.Close(); err != nil {
		return bad("render inline close")
	}
	return nil
}

func writeAttachmentPart(parent *message.Writer, p Part, raw []byte) error {
	var ph message.Header
	if p.MIME == "text/plain" || p.MIME == "text/csv" {
		ph.SetContentType(p.MIME, map[string]string{"charset": "utf-8"})
		ph.Set("Content-Transfer-Encoding", "quoted-printable")
	} else {
		ph.SetContentType(p.MIME, nil)
		ph.Set("Content-Transfer-Encoding", "base64")
	}
	ph.Set("Content-Disposition", mime.FormatMediaType(attach.DispositionAttachment, map[string]string{"filename": p.Filename}))
	pw, err := parent.CreatePart(ph)
	if err != nil {
		return bad("render attachment part")
	}
	if _, err := pw.Write(raw); err != nil {
		return bad("render attachment write")
	}
	if err := pw.Close(); err != nil {
		return bad("render attachment close")
	}
	return nil
}

func renderPlainWithMarkers(body string) string {
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if name, ok, _ := attach.InlineMarker(line); ok {
			lines[i] = fmt.Sprintf("[image: %s]", name)
		}
	}
	return strings.Join(lines, "\n")
}

// RenderInlineHTML generates the server-only HTML part from the plain body and
// validated inline parts (Security Reviewer S-AC2, S-AC3, S-AC4). Every user and agent
// string (text lines and filenames) is escaped with html.EscapeString. No raw
// HTML, markdown, links, remote URLs, or style attributes are ever emitted.
func RenderInlineHTML(body string, inlines []Part) (string, error) {
	byName := make(map[string]Part, len(inlines))
	for _, p := range inlines {
		if p.Disposition != attach.DispositionInline || !attach.ValidCID(p.CID) {
			return "", fmt.Errorf("%w: inline cid", attach.ErrInlineInvalid)
		}
		if _, dup := byName[p.Filename]; dup {
			return "", fmt.Errorf("%w: duplicate inline name", attach.ErrInlineInvalid)
		}
		byName[p.Filename] = p
	}
	var b strings.Builder
	b.WriteString("<!DOCTYPE html>\n<html><body>\n")
	var para []string
	flushPara := func() {
		if len(para) == 0 {
			return
		}
		b.WriteString("<p>")
		b.WriteString(strings.Join(para, "<br>"))
		b.WriteString("</p>\n")
		para = para[:0]
	}
	used := map[string]int{}
	for _, line := range strings.Split(body, "\n") {
		name, ok, malformed := attach.InlineMarker(line)
		if malformed {
			return "", fmt.Errorf("%w: malformed marker", attach.ErrInlineInvalid)
		}
		if ok {
			p, exists := byName[name]
			if !exists {
				return "", fmt.Errorf("%w: unknown inline", attach.ErrInlineInvalid)
			}
			used[name]++
			if used[name] > 1 {
				return "", fmt.Errorf("%w: duplicate marker", attach.ErrInlineInvalid)
			}
			flushPara()
			// Security Reviewer S-AC3: emit width/height-free <img> with cid: src and escaped alt only (no style attribute).
			b.WriteString(`<p><img src="cid:`)
			b.WriteString(p.CID)
			b.WriteString(`" alt="`)
			b.WriteString(html.EscapeString(p.Filename))
			b.WriteString(`"></p>`)
			b.WriteByte('\n')
			continue
		}
		if line == "" {
			flushPara()
			continue
		}
		para = append(para, html.EscapeString(line))
	}
	flushPara()
	for name := range byName {
		if used[name] != 1 {
			return "", fmt.Errorf("%w: unused inline", attach.ErrInlineInvalid)
		}
	}
	b.WriteString("</body></html>\n")
	return b.String(), nil
}

func toAddrs(in []string) []*gomail.Address {
	out := make([]*gomail.Address, 0, len(in))
	for _, a := range in {
		out = append(out, &gomail.Address{Address: a})
	}
	return out
}

func trimIDs(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, strings.Trim(s, "<>"))
	}
	return out
}

// VerifyMIME is the check the dispatcher runs on the exact bytes it is about to
// send: they must parse with net/mail, carry only AllowedHeaders, have the fixed
// From, and have To plus Cc equal to the hashed target (no extra, no missing, no
// Bcc, no second From). It returns nil or an error that names no address.
func VerifyMIME(raw []byte, targetJSON json.RawMessage) error {
	var t Target
	if err := decodeStrict(targetJSON, &t); err != nil {
		return bad("target")
	}
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return bad("mime parse")
	}
	allowed := map[string]bool{}
	for _, k := range AllowedHeaders {
		allowed[k] = true
	}
	for k, v := range msg.Header {
		if !allowed[k] {
			return bad("header %s", safeHeaderName(k))
		}
		if len(v) != 1 {
			return bad("repeated header %s", safeHeaderName(k))
		}
	}
	from, err := msg.Header.AddressList("From")
	if err != nil || len(from) != 1 || strings.ToLower(from[0].Address) != t.From {
		return bad("from")
	}
	var got []string
	for _, k := range []string{"To", "Cc"} {
		if msg.Header.Get(k) == "" {
			continue
		}
		l, err := msg.Header.AddressList(k)
		if err != nil {
			return bad("recipients")
		}
		for _, a := range l {
			got = append(got, strings.ToLower(a.Address))
		}
	}
	want := t.Recipients()
	sort.Strings(got)
	wantSorted := append([]string{}, want...)
	sort.Strings(wantSorted)
	if len(got) != len(wantSorted) {
		return bad("recipient set")
	}
	for i := range got {
		if got[i] != wantSorted[i] {
			return bad("recipient set")
		}
	}
	return nil
}

// VerifyMIMEFor is the dispatcher's check on the exact bytes it will submit:
// VerifyMIME, plus the Message-ID is the write-ahead id the outbox holds and the
// private header names this draft. A message that fails it is never sent.
func VerifyMIMEFor(raw []byte, targetJSON json.RawMessage, messageID, draftID string) error {
	if err := VerifyMIME(raw, targetJSON); err != nil {
		return err
	}
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return bad("mime parse")
	}
	if got := strings.TrimSpace(msg.Header.Get("Message-Id")); got != messageID {
		return bad("message id")
	}
	if ref := msg.Header.Get(OutboxHeader); ref != draftID {
		return bad("outbox header")
	}
	return nil
}

type verifiedPart struct {
	mediaType   string
	disposition string
	cid         string
	sha256      string
	size        int64
}

var (
	imgSrcRe  = regexp.MustCompile(`(?i)\bsrc\s*=\s*"([^"]*)"`)
	badHTMLRe = regexp.MustCompile(`(?i)(<\s*(script|iframe|object|embed|link|style)\b|\b(srcset|href)\s*=|\bstyle\s*=|url\s*\()`)
)

// VerifyMIMEForPayload runs VerifyMIMEFor and, when payload carries staged
// parts, parses the MIME tree with go-message and verifies that every part's
// content-type, disposition, Content-ID, decoded byte length and SHA-256 match
// the payload, with no extra parts and strict 1:1 CID resolution in text/html.
func VerifyMIMEForPayload(raw []byte, targetJSON, payloadJSON json.RawMessage, messageID, draftID string) error {
	if err := VerifyMIMEFor(raw, targetJSON, messageID, draftID); err != nil {
		return err
	}
	var p Payload
	if err := decodeStrict(payloadJSON, &p); err != nil {
		return bad("payload")
	}
	if len(p.Attachments) == 0 {
		return nil
	}
	ent, err := message.Read(bytes.NewReader(raw))
	if err != nil {
		return bad("mime tree parse")
	}
	var (
		plainCount int
		htmlBodies []string
		gotParts   []verifiedPart
	)
	if err := walkEntity(ent, &plainCount, &htmlBodies, &gotParts); err != nil {
		return err
	}
	if plainCount != 1 {
		return bad("plain body count")
	}
	wantInlines := []Part{}
	wantAttachments := []Part{}
	for _, a := range p.Attachments {
		if a.Disposition == attach.DispositionInline {
			wantInlines = append(wantInlines, a)
		} else {
			wantAttachments = append(wantAttachments, a)
		}
	}
	if len(wantInlines) == 0 {
		if len(htmlBodies) != 0 {
			return bad("unexpected html part")
		}
	} else {
		if len(htmlBodies) != 1 {
			return bad("html part count")
		}
	}
	if len(gotParts) != len(p.Attachments) {
		return bad("part count")
	}
	// Expected order in the MIME tree: inline parts first (inside multipart/related),
	// followed by attachment parts (inside multipart/mixed).
	ordered := append(append([]Part{}, wantInlines...), wantAttachments...)
	inlineCIDs := map[string]int{}
	for i, want := range ordered {
		got := gotParts[i]
		if got.mediaType != want.MIME || got.disposition != want.Disposition ||
			got.size != want.Size || got.sha256 != want.SHA256 {
			return bad("part mismatch")
		}
		if want.Disposition == attach.DispositionInline {
			if got.cid != want.CID {
				return bad("inline cid mismatch")
			}
			inlineCIDs[want.CID] = 0
		} else if got.cid != "" {
			return bad("unexpected attachment cid")
		}
	}
	if len(wantInlines) > 0 {
		h := htmlBodies[0]
		if badHTMLRe.MatchString(h) {
			return bad("html forbidden construct")
		}
		matches := imgSrcRe.FindAllStringSubmatch(h, -1)
		for _, m := range matches {
			val := m[1]
			if !strings.HasPrefix(val, "cid:") {
				return bad("non-cid src")
			}
			cid := strings.TrimPrefix(val, "cid:")
			if _, ok := inlineCIDs[cid]; !ok {
				return fmt.Errorf("%w: cid not inline", attach.ErrInlineInvalid)
			}
			inlineCIDs[cid]++
		}
		for _, count := range inlineCIDs {
			if count != 1 {
				return fmt.Errorf("%w: inline cid count", attach.ErrInlineInvalid)
			}
		}
	}
	return nil
}

func walkEntity(ent *message.Entity, plainCount *int, htmlBodies *[]string, parts *[]verifiedPart) error {
	if mr := ent.MultipartReader(); mr != nil {
		for {
			sub, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return bad("multipart read")
			}
			if err := walkEntity(sub, plainCount, htmlBodies, parts); err != nil {
				return err
			}
		}
		return nil
	}
	mediaType, _, err := ent.Header.ContentType()
	if err != nil {
		return bad("part content-type")
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	disp, _, _ := ent.Header.ContentDisposition()
	disp = strings.ToLower(strings.TrimSpace(disp))

	data, err := io.ReadAll(io.LimitReader(ent.Body, attach.MaxPartBytes+1))
	if err != nil {
		return bad("part read")
	}
	if disp == "" && mediaType == "text/plain" {
		*plainCount++
		return nil
	}
	if disp == "" && mediaType == "text/html" {
		*htmlBodies = append(*htmlBodies, string(data))
		return nil
	}
	if disp != attach.DispositionAttachment && disp != attach.DispositionInline {
		return bad("part disposition")
	}
	sum := sha256.Sum256(data)
	cid := strings.TrimSpace(ent.Header.Get("Content-ID"))
	if cid != "" {
		cid = strings.TrimPrefix(cid, "<")
		cid = strings.TrimSuffix(cid, ">")
	}
	*parts = append(*parts, verifiedPart{
		mediaType:   mediaType,
		disposition: disp,
		cid:         cid,
		sha256:      hex.EncodeToString(sum[:]),
		size:        int64(len(data)),
	})
	return nil
}

func safeHeaderName(k string) string {
	if len(k) > 40 || hasControlOrBidi(k, false) {
		return "?"
	}
	return k
}
