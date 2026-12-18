// Package smtpsend is the one SMTP submission client (MS-03, C-06). It is
// deliberately small and strict: STARTTLS on the submission port is mandatory
// (no plaintext AUTH, ever), the certificate is verified against the expected
// host name, TLS is 1.2 or newer, and there is no way to switch any of that off.
// It sends exactly the bytes it is given, once.
//
// Nothing here decides whether a send is allowed. The mail dispatcher
// (internal/maildispatch) calls it only after the outbox claim, the write-ahead
// Message-ID and bytes, VerifyMIME and the kill-switch re-check. Tests run it
// against an in-process fake server with a test CA (internal/mailfake); no test
// and no default configuration reaches a real mail server.
//
// Errors are classified so the caller can tell "definitely not delivered" (no
// DATA byte was committed, or the server refused the finished message) from
// "unknown" (the connection died after the message body started). Only the
// first kind may be recorded as failed; the second is never retried.
package smtpsend

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"net/textproto"
	"strconv"
	"time"
)

// MaxMessageBytes is the largest message submitted (Apple allows 20 MB; this
// system's drafts are text of at most 4,000 characters).
const MaxMessageBytes = 10 << 20

// Kinds of failure. They match the outbox result codes the dispatcher writes.
const (
	KindTLS     = "tls_failure"
	KindAuth    = "auth_failed"
	Kind4xx     = "smtp_4xx"
	Kind5xx     = "smtp_5xx"
	KindConn    = "connection_lost"
	KindTimeout = "smtp_timeout"
	KindTooBig  = "message_too_large"
	KindRefused = "send_failed"
)

// Fault points, for crash injection in tests. A nil Fault costs nothing.
const (
	PointBeforeData = "smtp_before_data" // envelope accepted, DATA not yet issued
	PointAfterBody  = "smtp_after_body"  // body written, final "." not yet sent
	PointAfterAck   = "smtp_after_ack"   // server answered 250, caller not yet told
)

// Error is a classified submission failure. It never carries an address, a
// server banner or message text: only the phase, the kind and the reply code.
type Error struct {
	Kind  string
	Phase string // connect, tls, auth, envelope or data
	Code  int    // SMTP reply code, 0 when there was none
	// Definite is true when the message certainly was not accepted: nothing of
	// it was committed, or the server answered the finished message with 4xx/5xx.
	// False means the outcome is unknown.
	Definite bool
	Err      error
}

func (e *Error) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("smtp %s: %s (%d)", e.Phase, e.Kind, e.Code)
	}
	return fmt.Sprintf("smtp %s: %s", e.Phase, e.Kind)
}

func (e *Error) Unwrap() error { return e.Err }

// ErrNoSTARTTLS means the server did not offer STARTTLS. No credential was sent.
var ErrNoSTARTTLS = errors.New("smtp: server does not offer STARTTLS; refusing to authenticate")

// Config is the submission endpoint. There is no field to disable TLS or
// certificate verification.
type Config struct {
	Host string // verified against the certificate (default smtp.mail.me.com)
	Port int    // default 587
	// Addr overrides the dialled address (tests use a loopback listener while
	// the certificate is checked against Host).
	Addr string
	// RootCAs replaces the system roots (tests trust their own CA).
	RootCAs *x509.CertPool
	// EHLO is the client name sent in EHLO. It must be an IPv4 address literal
	// ("[x.x.x.x]", ValidateEHLO), normally read from SMTP_EHLO; Send refuses
	// anything else before dialling. There is no default.
	EHLO string
	// Timeout bounds each phase (default 30s).
	Timeout time.Duration
	// Fault, when set, is called at the named points. Tests panic from it to
	// simulate a process death at that exact instant.
	Fault func(point string)
}

// DefaultHost and DefaultPort are Apple's submission endpoint.
const (
	DefaultHost = "smtp.mail.me.com"
	DefaultPort = 587
)

func (c Config) host() string {
	if c.Host == "" {
		return DefaultHost
	}
	return c.Host
}

func (c Config) addr() string {
	if c.Addr != "" {
		return c.Addr
	}
	port := c.Port
	if port == 0 {
		port = DefaultPort
	}
	return net.JoinHostPort(c.host(), strconv.Itoa(port))
}

func (c Config) timeout() time.Duration {
	if c.Timeout <= 0 {
		return 30 * time.Second
	}
	return c.Timeout
}

func (c Config) fault(point string) {
	if c.Fault != nil {
		c.Fault(point)
	}
}

// tlsConfig is the only TLS configuration this package uses.
func (c Config) tlsConfig() *tls.Config {
	return &tls.Config{ServerName: c.host(), MinVersion: tls.VersionTLS12, RootCAs: c.RootCAs}
}

// Creds is the submission login: the full address and the dedicated app password.
type Creds struct {
	Username string
	Password string
}

// Send submits raw from from to rcpts. It returns nil only after the server
// answered 250 to the finished message.
func Send(ctx context.Context, cfg Config, creds Creds, from string, rcpts []string, raw []byte) error {
	if len(raw) == 0 || len(raw) > MaxMessageBytes {
		return &Error{Kind: KindTooBig, Phase: "connect", Definite: true, Err: errors.New("message size")}
	}
	if len(rcpts) == 0 || from == "" {
		return &Error{Kind: KindRefused, Phase: "envelope", Definite: true, Err: errors.New("no envelope")}
	}
	// No connection without a valid EHLO literal: every caller (worker, notice mailer,
	// self-test) goes through this check, so they cannot drift.
	if err := ValidateEHLO(cfg.EHLO); err != nil {
		return &Error{Kind: KindRefused, Phase: "connect", Definite: true, Err: err}
	}
	d := net.Dialer{Timeout: cfg.timeout(), KeepAlive: 30 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", cfg.addr())
	if err != nil {
		return &Error{Kind: classify(err), Phase: "connect", Definite: true, Err: err}
	}
	// Closing the connection on cancellation unblocks any read or write.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stop:
		}
	}()
	defer func() { _ = conn.Close() }()
	step := func() { _ = conn.SetDeadline(time.Now().Add(cfg.timeout())) }

	step()
	c, err := smtp.NewClient(conn, cfg.host())
	if err != nil {
		return &Error{Kind: classify(err), Phase: "connect", Definite: true, Err: err}
	}
	if err := c.Hello(cfg.EHLO); err != nil {
		return wrap(err, "connect", true)
	}
	// STARTTLS is mandatory. Without it nothing is sent, least of all a password.
	if ok, _ := c.Extension("STARTTLS"); !ok {
		return &Error{Kind: KindTLS, Phase: "tls", Definite: true, Err: ErrNoSTARTTLS}
	}
	step()
	if err := c.StartTLS(cfg.tlsConfig()); err != nil {
		return &Error{Kind: KindTLS, Phase: "tls", Definite: true, Err: err}
	}
	if st, ok := c.TLSConnectionState(); !ok || !st.HandshakeComplete || st.Version < tls.VersionTLS12 {
		return &Error{Kind: KindTLS, Phase: "tls", Definite: true, Err: errors.New("smtp: TLS 1.2 or newer is required")}
	}
	step()
	if err := c.Auth(smtp.PlainAuth("", creds.Username, creds.Password, cfg.host())); err != nil {
		e := wrap(err, "auth", true)
		if e.Code >= 400 || e.Kind == Kind4xx || e.Kind == Kind5xx {
			e.Kind = KindAuth
		}
		return e
	}
	step()
	if err := c.Mail(from); err != nil {
		return wrap(err, "envelope", true)
	}
	for _, r := range rcpts {
		if err := c.Rcpt(r); err != nil {
			return wrap(err, "envelope", true)
		}
	}
	cfg.fault(PointBeforeData)
	step()
	w, err := c.Data()
	if err != nil {
		// The server refused DATA (no 354): nothing of the message was sent.
		return wrap(err, "data", true)
	}
	if _, err := w.Write(raw); err != nil {
		// Part of the body may have reached the server. It cannot accept a
		// message that was never terminated, but the outcome is not provable.
		return &Error{Kind: classify(err), Phase: "data", Definite: false, Err: err}
	}
	cfg.fault(PointAfterBody)
	step()
	if err := w.Close(); err != nil {
		var te *textproto.Error
		if errors.As(err, &te) {
			// The server answered the finished message: a refusal is definite.
			return wrap(err, "data", true)
		}
		return &Error{Kind: classify(err), Phase: "data", Definite: false, Err: err}
	}
	cfg.fault(PointAfterAck)
	_ = c.Quit()
	return nil
}

func classify(err error) string {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return KindTimeout
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return KindTimeout
	}
	return KindConn
}

// wrap classifies an error from a command. A server reply (textproto.Error)
// becomes smtp_4xx or smtp_5xx; anything else is a connection fault.
func wrap(err error, phase string, definiteOnReply bool) *Error {
	var te *textproto.Error
	if errors.As(err, &te) {
		kind := Kind5xx
		if te.Code >= 400 && te.Code < 500 {
			kind = Kind4xx
		}
		return &Error{Kind: kind, Phase: phase, Code: te.Code, Definite: definiteOnReply, Err: err}
	}
	// A transport fault before DATA committed nothing.
	return &Error{Kind: classify(err), Phase: phase, Definite: phase != "data", Err: err}
}
