package maildispatch

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/example-org/ai-context-layer/internal/sources/imap"
	"github.com/example-org/ai-context-layer/internal/sources/imap/sentcopy"
)

// This file is the only importer of sentcopy (TestMS11AppendIsIsolated): every
// APPEND the program makes is reached from here.

// IMAPMailbox is the Sent folder reached through the same imap.Source the IDLE
// puller uses, so the login breaker, the credential refresh and the transport
// security checks are the ones already in place. Since Round 104 the worker no
// longer wires it for the send-time copy (LoginMailbox does that); it remains the
// Reconcile path and the path used when Dispatcher.SentCopy is nil.
type IMAPMailbox struct {
	Src *imap.Source
	// Fallback is the folder name tried when the server flags none as \Sent.
	Fallback string
}

func (m IMAPMailbox) Has(ctx context.Context, messageID string) (bool, error) {
	c, err := m.Src.Open(ctx)
	if err != nil {
		return false, fmt.Errorf("imap open: %w", err)
	}
	defer func() { _ = c.Logout() }()
	box, err := imap.SentMailbox(c, m.Fallback)
	if err != nil {
		return false, err
	}
	return imap.HasMessageID(c, box, messageID)
}

func (m IMAPMailbox) Append(ctx context.Context, raw []byte, at time.Time) error {
	c, err := m.Src.Open(ctx)
	if err != nil {
		return fmt.Errorf("imap open: %w", err)
	}
	defer func() { _ = c.Logout() }()
	box, err := imap.SentMailbox(c, m.Fallback)
	if err != nil {
		return err
	}
	return sentcopy.AppendSent(c, box, raw, at)
}

// SentCopyResult is the outcome of one send-time Sent copy (Round 104).
type SentCopyResult string

const (
	SentCopyAppended       SentCopyResult = "appended"
	SentCopyAlreadyPresent SentCopyResult = "already_present"
	SentCopyFailed         SentCopyResult = "failed"
)

// Error classes of a failed Sent copy. Only the class is ever logged.
const (
	SentCopyClassLogin   = "login"
	SentCopyClassList    = "list"
	SentCopyClassAppend  = "append"
	SentCopyClassTimeout = "timeout"
	SentCopyClassTLS     = "tls"
	SentCopyClassConn    = "conn"
)

// SentCopyError carries the class of a failed Sent copy. Err is never logged
// (it can quote a folder name or server text).
type SentCopyError struct {
	Class string
	Err   error
}

func (e *SentCopyError) Error() string { return "sent copy: " + e.Class }
func (e *SentCopyError) Unwrap() error { return e.Err }

// SentCopyClass returns the class of err (conn for an unclassified error).
func SentCopyClass(err error) string {
	var se *SentCopyError
	if errors.As(err, &se) && se.Class != "" {
		return se.Class
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return SentCopyClassTimeout
	}
	return SentCopyClassConn
}

// SentCopier files the exact bytes just submitted over SMTP in the account's
// Sent folder, logging in with the same credential SMTP just used.
type SentCopier interface {
	AppendCopy(ctx context.Context, user, pass, messageID string, raw []byte, at time.Time) (SentCopyResult, error)
}

// Defaults of the send-time Sent copy login.
const (
	DefaultSentCopyHost    = "imap.mail.me.com"
	DefaultSentCopyPort    = 993
	DefaultSentCopyTimeout = 30 * time.Second
)

// LoginMailbox is the send-time SentCopier (Round 104). Each AppendCopy builds
// its own imap.Source with the SMTP login it is given (icloud-smtp-app-password,
// read by the dispatcher through worker.SMTPCredentials; never the puller's
// icloud-username / icloud-app-password), so a send is filed in Sent even when
// the puller's login is failing. The login breaker is private to this value: a
// rejected APPEND login never counts on, or is refused by, the one breaker the
// puller and SMTP share. The transport rules are imap.Source's own:
// implicit TLS (TLS 1.2+) or STARTTLS, then AUTH=PLAIN or AUTH=LOGIN must be
// advertised (requireSecure), and plaintext only for a loopback test server.
//
// The worker VM reaches imap.mail.me.com:993 through the existing egress rule
// context-bridge-egress-apple (17.0.0.0/8 tcp 993 and 443), the rule the IMAP
// puller uses; disabling it stops this and the puller together.
type LoginMailbox struct {
	Host string
	Port int
	// TLS is implicit TLS (IMAP_TLS, default true). When false, STARTTLS is
	// required by requireSecure.
	TLS bool
	// Fallback is the folder tried first when no folder is flagged \Sent.
	Fallback string
	// Timeout bounds one AppendCopy (default 30 s).
	Timeout time.Duration
	// TLSConfig and AllowPlaintext are test seams. AllowPlaintext is honoured by
	// imap.Source only for a loopback IP; the worker never sets either.
	TLSConfig      *tls.Config
	AllowPlaintext bool

	brk imap.Source // holds the private login breaker only (it is concurrency safe)
}

// NewLoginMailbox returns the send-time Sent copier for host:port (empty and 0
// mean imap.mail.me.com:993). implicitTLS is IMAP_TLS.
func NewLoginMailbox(host string, port int, implicitTLS bool) *LoginMailbox {
	if host == "" {
		host = DefaultSentCopyHost
	}
	if port == 0 {
		port = DefaultSentCopyPort
	}
	return &LoginMailbox{Host: host, Port: port, TLS: implicitTLS, Fallback: imap.SentFolderFallback}
}

func (m *LoginMailbox) timeout() time.Duration {
	if m.Timeout > 0 {
		return m.Timeout
	}
	return DefaultSentCopyTimeout
}

// AppendCopy logs in with user/pass, finds the Sent folder via a plain
// `LIST "" "*"` (\Sent attribute, else fallback / usual names, falling back
// straight to "Sent Messages" if LIST fails or returns nothing usable),
// APPENDs exactly raw dated at, flagged (\Seen) without ever issuing SELECT,
// EXAMINE, or CREATE, and logs out. One attempt, bounded by Timeout. On any
// step failure it logs one scrubbed `sent copy step` line; the caller logs
// the final `sent copy` result/class line.
func (m *LoginMailbox) AppendCopy(ctx context.Context, user, pass, messageID string, raw []byte, at time.Time) (SentCopyResult, error) {
	if user == "" || pass == "" {
		err := errors.New("no credential")
		logSentCopyStep("login", SentCopyClassLogin, err, user, pass, messageID, m.Fallback)
		return SentCopyFailed, &SentCopyError{Class: SentCopyClassLogin, Err: err}
	}
	ctx, cancel := context.WithTimeout(ctx, m.timeout())
	defer cancel()

	// The dial and TLS handshake follow ctx; once logged in, every command has
	// the remaining time as its deadline (client.Timeout). The greeting and the
	// LOGIN have no deadline of their own in go-imap, so the attempt runs in a
	// goroutine and the caller gets "timeout" at the deadline whatever the server
	// does; a late session is then logged out with no further command.
	type out struct {
		r   SentCopyResult
		err error
	}
	ch := make(chan out, 1)
	go func() {
		r, err := m.appendCopy(ctx, user, pass, messageID, raw, at)
		ch <- out{r, err}
	}()
	select {
	case o := <-ch:
		return o.r, o.err
	case <-ctx.Done():
		logSentCopyStep("connect", SentCopyClassTimeout, ctx.Err(), user, pass, messageID, m.Fallback)
		return SentCopyFailed, &SentCopyError{Class: SentCopyClassTimeout, Err: ctx.Err()}
	}
}

func (m *LoginMailbox) appendCopy(ctx context.Context, user, pass, messageID string, raw []byte, at time.Time) (SentCopyResult, error) {
	fallback := m.Fallback
	if fallback == "" {
		fallback = imap.SentFolderFallback
	}
	src := &imap.Source{
		Host: m.Host, Port: m.Port, TLS: m.TLS,
		Username: user, Password: pass,
		TLSConfig: m.TLSConfig, AllowPlaintext: m.AllowPlaintext,
	}
	src.ShareBreaker(&m.brk) // this value's own breaker, never the shared one

	c, err := src.Open(ctx)
	if err != nil {
		cls := connectClass(ctx, err)
		step := "connect"
		if cls == SentCopyClassLogin {
			step = "login"
		}
		logSentCopyStep(step, cls, err, user, pass, messageID, fallback)
		return SentCopyFailed, &SentCopyError{Class: cls, Err: err}
	}
	c.ErrorLog = log.New(io.Discard, "", 0) // go-imap would print socket addresses to stderr
	c.Timeout = time.Millisecond
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) > c.Timeout {
		c.Timeout = time.Until(dl)
	}
	box := fallback
	loggedOut := false
	defer func() {
		if !loggedOut {
			if lerr := c.Logout(); lerr != nil && ctx.Err() == nil {
				logSentCopyStep("logout", SentCopyClassConn, lerr, user, pass, messageID, fallback, box)
			}
		}
	}()
	if ctx.Err() != nil {
		logSentCopyStep("connect", SentCopyClassTimeout, ctx.Err(), user, pass, messageID, fallback)
		return SentCopyFailed, &SentCopyError{Class: SentCopyClassTimeout, Err: ctx.Err()}
	}

	// Best-effort post-login CAPABILITY check (read-only). Regardless of
	// whether SPECIAL-USE is advertised, folder discovery always uses a plain
	// RFC 3501 `LIST "" "*"` (never LIST-EXTENDED / RETURN (SPECIAL-USE)).
	if _, capErr := c.Capability(); capErr != nil {
		if ctx.Err() != nil {
			logSentCopyStep("capability", SentCopyClassTimeout, capErr, user, pass, messageID, fallback)
			return SentCopyFailed, &SentCopyError{Class: SentCopyClassTimeout, Err: capErr}
		}
		logSentCopyStep("capability", SentCopyClassList, capErr, user, pass, messageID, fallback)
	}

	// Discover the Sent folder with plain `LIST "" "*"`. If LIST fails or
	// returns nothing usable, log one scrubbed diagnostic line and fall back
	// to APPENDing straight to fallback ("Sent Messages"). Never SELECT,
	// EXAMINE, or CREATE.
	if discovered, err := imap.SentMailbox(c, fallback); err != nil {
		if ctx.Err() != nil {
			logSentCopyStep("list", SentCopyClassTimeout, err, user, pass, messageID, fallback)
			return SentCopyFailed, &SentCopyError{Class: SentCopyClassTimeout, Err: err}
		}
		logSentCopyStep("list", SentCopyClassList, err, user, pass, messageID, fallback)
		box = fallback
	} else {
		box = discovered
	}

	if err := sentcopy.AppendSent(c, box, raw, at); err != nil {
		cls := phaseClass(ctx, SentCopyClassAppend)
		logSentCopyStep("append", cls, err, user, pass, messageID, fallback, box)
		return SentCopyFailed, &SentCopyError{Class: cls, Err: err}
	}

	loggedOut = true
	if lerr := c.Logout(); lerr != nil && ctx.Err() == nil {
		logSentCopyStep("logout", SentCopyClassConn, lerr, user, pass, messageID, fallback, box)
	}
	return SentCopyAppended, nil
}

var (
	reLiteralPayload = regexp.MustCompile(`\{[0-9]+\+?\}[\s\S]*`)
	reAngleToken     = regexp.MustCompile(`<[^<>\s]{1,256}>`)
	reDoubleQuoted   = regexp.MustCompile(`"([^"\\]|\\.)*"`)
	reDoubleUnclosed = regexp.MustCompile(`"[^"]*$`)
	reSingleQuoted   = regexp.MustCompile(`'([^'\\]|\\.)*'`)
	reEmailLike      = regexp.MustCompile(`[^\s<>@"'()\[\],;:]+@[^\s<>@"'()\[\],;:]+`)
	reKnownMailbox   = regexp.MustCompile(`(?i)\b(sent messages|sent items|sent mail|deleted messages)\b`)
	reLongToken      = regexp.MustCompile(`\S{41,}`)
	reMultiSpace     = regexp.MustCompile(`\s+`)
)

// ScrubSentCopyErr removes email addresses, quoted strings, literal `{N}`
// payloads, mailbox names, explicit sensitive tokens (credentials, Message-IDs,
// mailbox names), and any token longer than 40 characters from err, flattens
// it to a single line, and truncates it to at most 200 bytes.
func ScrubSentCopyErr(err error, extras ...string) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\r' || r == '\n' || r == '\t':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f:
			// drop control characters
		default:
			b.WriteRune(r)
		}
	}
	s = b.String()
	s = reLiteralPayload.ReplaceAllString(s, "{literal}")
	for _, ex := range extras {
		if ex == "" {
			continue
		}
		s = replaceCaseInsensitive(s, ex, "<redacted>")
		if trimmed := strings.Trim(ex, "<>"); trimmed != "" && trimmed != ex {
			s = replaceCaseInsensitive(s, trimmed, "<redacted>")
		}
	}
	s = reAngleToken.ReplaceAllString(s, "<redacted>")
	s = reDoubleQuoted.ReplaceAllString(s, "<quoted>")
	s = reDoubleUnclosed.ReplaceAllString(s, "<quoted>")
	s = reSingleQuoted.ReplaceAllString(s, "<quoted>")
	s = reEmailLike.ReplaceAllString(s, "<redacted>")
	s = reKnownMailbox.ReplaceAllString(s, "<mailbox>")
	s = reLongToken.ReplaceAllString(s, "<redacted>")
	s = strings.TrimSpace(reMultiSpace.ReplaceAllString(s, " "))
	if len(s) > 200 {
		s = s[:200]
		for len(s) > 0 && !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s
}

func replaceCaseInsensitive(s, target, repl string) string {
	if target == "" {
		return s
	}
	re := regexp.MustCompile("(?i)" + regexp.QuoteMeta(target))
	return re.ReplaceAllString(s, repl)
}

func logSentCopyStep(step, class string, err error, extras ...string) {
	slog.Warn("sent copy step", "step", step, "class", class, "err", ScrubSentCopyErr(err, extras...))
}

func phaseClass(ctx context.Context, class string) string {
	if ctx.Err() != nil {
		return SentCopyClassTimeout
	}
	return class
}

// connectClass sorts a dial / TLS / login failure into a class.
func connectClass(ctx context.Context, err error) string {
	if ctx.Err() != nil {
		return SentCopyClassTimeout
	}
	if imap.IsAuthError(err) {
		return SentCopyClassLogin
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return SentCopyClassTimeout
	}
	var (
		rh  tls.RecordHeaderError
		ua  x509.UnknownAuthorityError
		hn  x509.HostnameError
		ci  x509.CertificateInvalidError
		tae tls.AlertError
	)
	if errors.Is(err, imap.ErrPlaintextAuth) || errors.As(err, &rh) || errors.As(err, &ua) ||
		errors.As(err, &hn) || errors.As(err, &ci) || errors.As(err, &tae) {
		return SentCopyClassTLS
	}
	s := err.Error()
	if strings.Contains(s, "imap tls") || strings.Contains(s, "starttls") || strings.Contains(s, "AUTH=PLAIN") {
		return SentCopyClassTLS
	}
	return SentCopyClassConn
}
