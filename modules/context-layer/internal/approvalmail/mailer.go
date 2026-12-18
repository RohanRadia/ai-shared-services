// Package approvalmail is the post-send notice mailer for Option R (MS-10).
//
// After every R send the claim transaction queues one outbox.send_notices row. This package
// emails the owner about it, from the approval service (`approval-serve`), as context_approval
// only. It consumes the queue through outbox_notice_pending and, after the SMTP server answered
// 250 to the finished message, marks the row through outbox_notice_mark_unconfirmed (044): a
// 250 is acceptance for submission, not inbox delivery (round 74: Apple accepted, then bounced
// 550 5.7.1 [CS101]), so the row is recorded 'unconfirmed' / smtp_accepted, never 'sent'. That
// still clears 038's notice_unsent gate; a definite refusal leaves the row queued. It never writes the
// table, never claims or sends a draft, and imports neither the mail dispatcher nor the
// WhatsApp dispatcher. A bot cannot suppress it: no bot role can reach the queue or the
// mark, and while a notice stays queued outbox_claim refuses the next R send (038).
//
// Headers and EHLO are shared with the notice self-test through smtpsend so the two cannot
// drift: From is smtpsend.FromHeader (`Context Owner <address>`; the envelope stays the bare
// address), no X- header (smtpsend.RefuseCustomHeaders), and EHLO is SMTP_EHLO, the IPv4
// address literal of the reserved NAT IP (smtpsend.ValidateEHLO; empty or a host name fails
// closed and nothing is sent). The subject and body stay the clearly identifiable notice.
//
// This is a notice TO the owner about a send that already happened. It is not a send as the owner
// and never replaces the per-message approval.
//
// The notice tells the owner who the draft went to (email: To and Cc, and the subject; WhatsApp:
// the handle), the channel, the 8-hex hash prefix and the state. It never carries the draft
// body, the raw MIME, the draft's Message-ID or any other payload field: the store hands the
// mailer only the target and the subject. A row whose recipient, handle or subject cannot be
// read is not sent (it stays queued, which blocks the next R send).
//
// Nothing here logs the recipient, the sender, a subject, a body or a credential.
package approvalmail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/example-org/ai-context-layer/internal/attach"
	"github.com/example-org/ai-context-layer/internal/mailcompose"
	"github.com/example-org/ai-context-layer/internal/noticeto"
	"github.com/example-org/ai-context-layer/internal/smtpsend"
	"github.com/example-org/ai-context-layer/internal/store"
)

// SendFailedMsg is the fixed log message for an alert on a notice that could not be sent.
const SendFailedMsg = "approval.notice.send_failed"

// Queue is the narrow database surface (store.Store satisfies it as context_approval).
type Queue interface {
	NoticePending(ctx context.Context, limit int) ([]store.Notice, error)
	NoticeMarkUnconfirmed(ctx context.Context, id string) (bool, error)
}

// Config is the mailer's settings. To is the owner's own address (APPROVAL_NOTICE_TO); it is
// never taken from a draft or any request field, and it must be exactly noticeto.Address (the
// same allowlist as the self-test, Round 80). From and the SMTP login are separate (the iCloud
// submission account) and are not required to equal To.
type Config struct {
	// Enabled mirrors APPROVAL_R_ENABLED. When false, Tick does nothing at all.
	Enabled bool
	To      string
	From    string
	// Host and Port name the submission endpoint (default smtp.mail.me.com:587); the caller
	// never needs to import the SMTP client. SMTP, when its Addr or RootCAs is set, replaces
	// them (tests point it at mailfake).
	Host     string
	Port     int
	Username string
	Password string
	// EHLO is SMTP_EHLO, the IPv4 address literal of the NAT source IP ("[x.x.x.x]"). It is
	// copied into SMTP.EHLO when that is empty. There is no default: an empty or invalid value
	// means nothing is sent (Tick and smtpsend.Send both refuse it).
	EHLO  string
	SMTP  smtpsend.Config
	Creds smtpsend.Creds

	Interval    time.Duration // between ticks (default 30s)
	MaxAttempts int           // sends per notice per tick (default 4)
	Backoff     time.Duration // first wait (default 1s), doubled, capped at MaxBackoff
	MaxBackoff  time.Duration // default 30s
	// Sleep waits d or returns early on cancel (tests replace it).
	Sleep func(ctx context.Context, d time.Duration)
	// Send is the submission call (tests may replace it; the default is smtpsend.Send).
	Send func(ctx context.Context, cfg smtpsend.Config, creds smtpsend.Creds, from string, rcpts []string, raw []byte) error
}

// Mailer drains the notice queue.
type Mailer struct {
	q   Queue
	cfg Config
}

// New returns a mailer over the queue.
func New(q Queue, cfg Config) *Mailer {
	if cfg.Interval <= 0 {
		cfg.Interval = 30 * time.Second
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 4
	}
	if cfg.Backoff <= 0 {
		cfg.Backoff = time.Second
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = 30 * time.Second
	}
	if cfg.Sleep == nil {
		cfg.Sleep = func(ctx context.Context, d time.Duration) {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
			case <-t.C:
			}
		}
	}
	if cfg.SMTP.Host == "" {
		cfg.SMTP.Host, cfg.SMTP.Port = cfg.Host, cfg.Port
	}
	if cfg.SMTP.EHLO == "" {
		cfg.SMTP.EHLO = cfg.EHLO
	}
	if cfg.Creds.Username == "" {
		cfg.Creds = smtpsend.Creds{Username: cfg.Username, Password: cfg.Password}
	}
	if cfg.Send == nil {
		cfg.Send = smtpsend.Send
	}
	return &Mailer{q: q, cfg: cfg}
}

// Run ticks until ctx is cancelled.
func (m *Mailer) Run(ctx context.Context) {
	if !m.cfg.Enabled {
		return
	}
	t := time.NewTicker(m.cfg.Interval)
	defer t.Stop()
	for {
		m.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

var (
	prefixRe = regexp.MustCompile(`^[0-9a-f]{8}$`)
	uuidRe   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

func addrOK(a string) bool {
	if a == "" || strings.ContainsAny(a, "\r\n\x00<>\" ,;") {
		return false
	}
	p, err := mail.ParseAddress(a)
	return err == nil && p.Address == a
}

// AcceptedMsg is the fixed log message for a notice the submission server accepted (SMTP 250).
// It says nothing about delivery.
const AcceptedMsg = "approval.notice.smtp_accepted"

// Tick processes the queued notices once. It returns the number accepted for submission
// (recorded unconfirmed); none of them is known to have reached the inbox.
func (m *Mailer) Tick(ctx context.Context) int {
	if !m.cfg.Enabled || ctx.Err() != nil {
		return 0
	}
	ns, err := m.q.NoticePending(ctx, 10)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error(SendFailedMsg, "reason", "queue_read")
		}
		return 0
	}
	if len(ns) == 0 {
		return 0
	}
	// Fail closed: with no usable destination or login nothing is sent and the rows stay
	// queued, which blocks the next R send (038) and trips approval.notice.stale.
	if m.cfg.To == "" {
		slog.Error(SendFailedMsg, "reason", "no_recipient", "queued", len(ns))
		return 0
	}
	// Exact match with the shared allowlist (no trim, no case-fold); the iCloud address or
	// any other value is refused and nothing is sent.
	if noticeto.Check(m.cfg.To) != nil || !addrOK(m.cfg.To) {
		slog.Error(SendFailedMsg, "reason", "recipient_not_allowed", "queued", len(ns))
		return 0
	}
	if !addrOK(m.cfg.From) || m.cfg.Creds.Username == "" || m.cfg.Creds.Password == "" {
		slog.Error(SendFailedMsg, "reason", "no_sender_config", "queued", len(ns))
		return 0
	}
	if smtpsend.ValidateEHLO(m.cfg.SMTP.EHLO) != nil {
		slog.Error(SendFailedMsg, "reason", "bad_ehlo", "queued", len(ns))
		return 0
	}
	sent := 0
	for _, n := range ns {
		if ctx.Err() != nil {
			return sent
		}
		// A send still in flight is neither "sent" nor "not sent" yet: look again next tick.
		if n.ItemState == "sending" {
			continue
		}
		raw, err := m.render(n)
		if err != nil {
			// err is a fixed reason code, never an address, a subject or text.
			slog.Error(SendFailedMsg, "reason", err.Error(), "notice", n.ID)
			continue
		}
		if kind := m.sendWithRetry(ctx, raw); kind != "" {
			slog.Error(SendFailedMsg, "reason", kind, "notice", n.ID, "attempts", m.cfg.MaxAttempts)
			if ctx.Err() != nil {
				return sent
			}
			continue
		}
		// The server answered 250: accepted for submission, delivery unconfirmed (a bounce can
		// still follow). If the mark fails the next tick re-sends the same Message-ID, which a
		// mail client shows once.
		if _, err := m.q.NoticeMarkUnconfirmed(ctx, n.ID); err != nil {
			slog.Error(SendFailedMsg, "reason", "mark_unconfirmed", "notice", n.ID)
			continue
		}
		slog.Info(AcceptedMsg, "notice", n.ID, "delivery", "unconfirmed")
		sent++
	}
	return sent
}

// sendWithRetry returns "" on success, or a short failure code (never an address or text).
func (m *Mailer) sendWithRetry(ctx context.Context, raw []byte) string {
	wait := m.cfg.Backoff
	kind := "send_failed"
	for attempt := 1; attempt <= m.cfg.MaxAttempts; attempt++ {
		err := m.cfg.Send(ctx, m.cfg.SMTP, m.cfg.Creds, m.cfg.From, []string{m.cfg.To}, raw)
		if err == nil {
			return ""
		}
		var se *smtpsend.Error
		if errors.As(err, &se) {
			kind = se.Kind
		} else {
			kind = "send_failed"
		}
		if ctx.Err() != nil || attempt == m.cfg.MaxAttempts {
			break
		}
		m.cfg.Sleep(ctx, wait)
		if wait *= 2; wait > m.cfg.MaxBackoff {
			wait = m.cfg.MaxBackoff
		}
	}
	return kind
}

// noticeTarget reads the "who" from a draft target. Unknown keys are ignored, never copied.
type noticeTarget struct {
	To      []string `json:"to"`
	Cc      []string `json:"cc"`
	Bcc     []string `json:"bcc"`
	ChatJID string   `json:"chat_jid"`
	Handle  string   `json:"handle"`
}

// whoLines returns the "To:"-style description lines for the notice body, or an error code
// (a short reason, never an address) when the target cannot be used.
func whoLines(n store.Notice) (string, error) {
	var t noticeTarget
	if err := json.Unmarshal(n.Target, &t); err != nil {
		return "", errors.New("target_unreadable")
	}
	var b strings.Builder
	switch n.Channel {
	case "email":
		if len(t.To) == 0 || len(t.To)+len(t.Cc)+len(t.Bcc) > 20 {
			return "", errors.New("no_draft_recipient")
		}
		for _, a := range append(append(append([]string{}, t.To...), t.Cc...), t.Bcc...) {
			if !addrOK(a) {
				return "", errors.New("bad_draft_recipient")
			}
		}
		if mailcompose.CheckSubject(n.Subject) != nil {
			return "", errors.New("no_subject")
		}
		fmt.Fprintf(&b, "Recipient(s) To: %s\r\n", strings.Join(t.To, ", "))
		if len(t.Cc) > 0 {
			fmt.Fprintf(&b, "Recipient(s) Cc: %s\r\n", strings.Join(t.Cc, ", "))
		}
		if len(t.Bcc) > 0 {
			fmt.Fprintf(&b, "Recipient(s) Bcc: %s\r\n", strings.Join(t.Bcc, ", "))
		}
		fmt.Fprintf(&b, "Subject: %s\r\n", n.Subject)
	case "whatsapp":
		h := t.Handle
		if h == "" {
			h = t.ChatJID
		}
		if h == "" || len(h) > 128 || strings.ContainsAny(h, "\r\n\x00<>\" ,;") || !strings.Contains(h, "@") {
			return "", errors.New("no_draft_handle")
		}
		for _, r := range h {
			if r < 0x21 || r > 0x7e {
				return "", errors.New("no_draft_handle")
			}
		}
		fmt.Fprintf(&b, "Recipient: %s\r\n", h)
	default:
		return "", errors.New("notice shape")
	}
	return b.String(), nil
}

// render builds the notice. The only message addresses are From and To (the owner); the body names
// the draft's recipient(s) (To, Cc and Bcc) and subject (email) or handle (WhatsApp), the channel, the 8-hex hash
// prefix and whether the draft went out; nothing else. The error is a short reason code.
func (m *Mailer) render(n store.Notice) ([]byte, error) {
	if !uuidRe.MatchString(n.ID) || !prefixRe.MatchString(n.HashPrefix) || (n.Channel != "whatsapp" && n.Channel != "email") {
		return nil, errors.New("notice_shape")
	}
	who, err := whoLines(n)
	if err != nil {
		return nil, err
	}
	var attBlock string
	if n.Channel == "email" && len(n.Attachments) > 0 {
		attBlock, err = attachmentNoticeLines(n.Attachments, n.PreviewText)
		if err != nil {
			return nil, err
		}
	}
	state := "NOT sent"
	if n.ItemState == "sent" {
		state = "sent"
	}
	domain := "notice.invalid"
	if i := strings.LastIndex(m.cfg.From, "@"); i >= 0 {
		domain = m.cfg.From[i+1:]
	}
	var qp bytes.Buffer
	w := quotedprintable.NewWriter(&qp)
	_, _ = fmt.Fprintf(w, "Channel: %s\r\n%sApproved draft hash starts: %s\r\nState: %s\r\n", n.Channel, who, n.HashPrefix, state)
	if attBlock != "" {
		_, _ = w.Write([]byte(attBlock))
		_, _ = w.Write([]byte("\r\nThis is the post-send notice for a card-tap (Option R) approval. If you did not expect it, disable the channel with `context outbox-control disable`.\r\n"))
	} else {
		_, _ = w.Write([]byte("\r\nThis is the post-send notice for a card-tap (Option R) approval. The message text is not included. If you did not expect it, disable the channel with `context outbox-control disable`.\r\n"))
	}
	_ = w.Close()
	// A stable Message-ID per notice: a crash between SMTP success and mark_sent re-sends the
	// same message, not a new one.
	from, err := smtpsend.FromHeader(m.cfg.From)
	if err != nil {
		return nil, errors.New("no_sender_config")
	}
	var b strings.Builder
	h := func(k, v string) { b.WriteString(k + ": " + v + "\r\n") }
	h("From", from)
	h("To", m.cfg.To)
	h("Subject", mime.QEncoding.Encode("utf-8", fmt.Sprintf("A %s message was sent as you (%s): %s", n.Channel, n.HashPrefix, state)))
	h("Date", n.QueuedAt.UTC().Format(time.RFC1123Z))
	h("Message-ID", "<notice-"+n.ID+"@"+domain+">")
	h("MIME-Version", "1.0")
	h("Content-Type", "text/plain; charset=utf-8")
	h("Content-Transfer-Encoding", "quoted-printable")
	b.WriteString("\r\n")
	b.Write(qp.Bytes())
	raw := []byte(b.String())
	if smtpsend.RefuseCustomHeaders(raw) != nil {
		return nil, errors.New("custom_header")
	}
	return raw, nil
}

// attachmentNoticeLines formats every stored attachment and inline part plus
// the full HTML-escaped body (with {{inline:name}} markers visible) for class F
// email notices (Security Reviewer S-IAM / S-AC1). Uses stored draft metadata only; never
// reads GCS and never echoes errors containing filenames or body text.
func attachmentNoticeLines(rawParts json.RawMessage, bodyText string) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(rawParts))
	dec.DisallowUnknownFields()
	var parts []attach.Part
	if err := dec.Decode(&parts); err != nil || len(parts) == 0 {
		return "", errors.New("bad_attachments")
	}
	if _, err := mailcompose.CheckBody(bodyText); err != nil {
		return "", errors.New("bad_body")
	}
	if err := attach.ValidatePartsAndMarkers(bodyText, parts, true); err != nil {
		return "", errors.New("bad_attachments")
	}
	var b strings.Builder
	for _, p := range parts {
		label := "Attachment"
		if p.Disposition == attach.DispositionInline {
			label = "Inline"
		}
		fmt.Fprintf(&b, "%s: %s (%s, %d bytes, sha256:%s, gen:%d)\r\n",
			label, html.EscapeString(p.Filename), p.MIME, p.Size, p.SHA256[:16], p.Generation)
	}
	fmt.Fprintf(&b, "\r\nBody:\r\n%s\r\n", strings.ReplaceAll(html.EscapeString(bodyText), "\n", "\r\n"))
	return b.String(), nil
}
