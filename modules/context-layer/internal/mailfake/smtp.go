// Package mailfake holds the in-process mail servers the MS-03 tests use: a
// submission (SMTP) server with STARTTLS and a test CA, and a small IMAP server
// with a Sent folder that supports APPEND and SEARCH HEADER. Both listen on the
// loopback interface only and use obviously fake data. Nothing here dials out;
// no test may reach Apple or any real mail server.
package mailfake

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"io"
	"math/big"
	"net"
	"net/textproto"
	"strings"
	"sync"
	"time"
)

// CA is a throwaway certificate authority and a server certificate it signed.
type CA struct {
	Pool *x509.CertPool
	cert tls.Certificate
}

// NewCA makes a CA and a server certificate for the given DNS names.
func NewCA(names ...string) (*CA, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "mailfake test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	caCert, _ := x509.ParseCertificate(caDER)
	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "mailfake server"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: names, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return &CA{Pool: pool, cert: tls.Certificate{Certificate: [][]byte{srvDER}, PrivateKey: srvKey}}, nil
}

// SMTPOptions are the behaviours a test can switch on.
type SMTPOptions struct {
	CA *CA
	// Username and Password are the only login accepted.
	Username, Password string
	// NoSTARTTLS stops the server advertising STARTTLS.
	NoSTARTTLS bool
	// MaxTLSVersion, when set, caps the TLS version the server speaks.
	MaxTLSVersion uint16
	// RejectAuth answers every AUTH with 535.
	RejectAuth bool
	// RejectRcpt answers RCPT with this code (for example 550).
	RejectRcpt int
	// DataFinalReply is the reply to the finished message (default 250). 451 or
	// 554 simulate a refusal.
	DataFinalReply int
	// DropAfterData closes the connection after the message is received and
	// before any reply: the sender cannot know whether it was accepted.
	DropAfterData bool
	// OnConnect runs when a client connects, before the greeting.
	OnConnect func()
	// OnData runs with the received message before the final reply.
	OnData func(raw []byte)
}

// SMTPServer is a loopback submission server.
type SMTPServer struct {
	opts SMTPOptions
	ln   net.Listener
	wg   sync.WaitGroup

	mu        sync.Mutex
	conns     int
	dataCount int
	messages  [][]byte
	envelopes []Envelope
	authTries int
	sawAuthIn []bool // whether each AUTH arrived over TLS
	ehlos     []string
}

// Envelope is the MAIL FROM and RCPT TO of one received message.
type Envelope struct {
	From string
	To   []string
}

// StartSMTP starts a server on 127.0.0.1 and stops it with Close.
func StartSMTP(opts SMTPOptions) (*SMTPServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &SMTPServer{opts: opts, ln: ln}
	s.wg.Add(1)
	go s.serve()
	return s, nil
}

// Addr is the host:port to dial.
func (s *SMTPServer) Addr() string { return s.ln.Addr().String() }

// Close stops the server.
func (s *SMTPServer) Close() {
	_ = s.ln.Close()
	s.wg.Wait()
}

// Data is the number of messages whose DATA command was received.
func (s *SMTPServer) Data() int { s.mu.Lock(); defer s.mu.Unlock(); return s.dataCount }

// Connections is the number of TCP connections accepted.
func (s *SMTPServer) Connections() int { s.mu.Lock(); defer s.mu.Unlock(); return s.conns }

// EHLONames returns the client names received in EHLO or HELO, in order.
func (s *SMTPServer) EHLONames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ehlos...)
}

// AuthTries is the number of AUTH commands received.
func (s *SMTPServer) AuthTries() int { s.mu.Lock(); defer s.mu.Unlock(); return s.authTries }

// AuthOverTLS reports whether every AUTH arrived on an encrypted connection.
func (s *SMTPServer) AuthOverTLS() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.sawAuthIn {
		if !t {
			return false
		}
	}
	return true
}

// Messages returns the received messages.
func (s *SMTPServer) Messages() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]byte(nil), s.messages...)
}

// Envelopes returns the received envelopes.
func (s *SMTPServer) Envelopes() []Envelope {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Envelope(nil), s.envelopes...)
}

func (s *SMTPServer) serve() {
	defer s.wg.Done()
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns++
		s.mu.Unlock()
		s.wg.Add(1)
		go func() { defer s.wg.Done(); s.handle(c) }()
	}
}

func (s *SMTPServer) handle(raw net.Conn) {
	defer func() { _ = raw.Close() }()
	_ = raw.SetDeadline(time.Now().Add(20 * time.Second))
	if s.opts.OnConnect != nil {
		s.opts.OnConnect()
	}
	var conn net.Conn = raw
	tp := textproto.NewConn(conn)
	reply := func(format string, args ...any) { _ = tp.PrintfLine(format, args...) }
	reply("220 smtp.fake.invalid ESMTP ready")
	tlsOn := false
	authed := false
	var env Envelope
	for {
		line, err := tp.ReadLine()
		if err != nil {
			return
		}
		verb := strings.ToUpper(strings.SplitN(line, " ", 2)[0])
		switch verb {
		case "EHLO", "HELO":
			name := ""
			if p := strings.SplitN(line, " ", 2); len(p) == 2 {
				name = p[1]
			}
			s.mu.Lock()
			s.ehlos = append(s.ehlos, name)
			s.mu.Unlock()
			_ = tp.PrintfLine("250-smtp.fake.invalid")
			if !s.opts.NoSTARTTLS && !tlsOn {
				_ = tp.PrintfLine("250-STARTTLS")
			}
			if tlsOn || s.opts.NoSTARTTLS {
				_ = tp.PrintfLine("250-AUTH PLAIN")
			}
			reply("250 8BITMIME")
		case "STARTTLS":
			if s.opts.NoSTARTTLS || tlsOn || s.opts.CA == nil {
				reply("502 not available")
				continue
			}
			reply("220 go ahead")
			cfg := &tls.Config{Certificates: []tls.Certificate{s.opts.CA.cert}}
			if s.opts.MaxTLSVersion != 0 {
				cfg.MinVersion = tls.VersionTLS10
				cfg.MaxVersion = s.opts.MaxTLSVersion
			}
			tc := tls.Server(raw, cfg)
			if err := tc.Handshake(); err != nil {
				return
			}
			conn = tc
			tp = textproto.NewConn(conn)
			tlsOn = true
		case "AUTH":
			s.mu.Lock()
			s.authTries++
			s.sawAuthIn = append(s.sawAuthIn, tlsOn)
			s.mu.Unlock()
			parts := strings.Fields(line)
			if len(parts) < 3 || strings.ToUpper(parts[1]) != "PLAIN" || s.opts.RejectAuth {
				reply("535 5.7.8 authentication failed")
				continue
			}
			b, err := base64.StdEncoding.DecodeString(parts[2])
			f := strings.Split(string(b), "\x00")
			if err != nil || len(f) != 3 || f[1] != s.opts.Username || f[2] != s.opts.Password {
				reply("535 5.7.8 authentication failed")
				continue
			}
			authed = true
			reply("235 2.7.0 ok")
		case "MAIL":
			if !authed {
				reply("530 5.7.0 authentication required")
				continue
			}
			env = Envelope{From: angle(line)}
			reply("250 ok")
		case "RCPT":
			if s.opts.RejectRcpt != 0 {
				reply("%d recipient refused", s.opts.RejectRcpt)
				continue
			}
			env.To = append(env.To, angle(line))
			reply("250 ok")
		case "DATA":
			s.mu.Lock()
			s.dataCount++
			s.mu.Unlock()
			reply("354 end with <CRLF>.<CRLF>")
			body, err := readData(tp.R)
			if err != nil {
				return
			}
			s.mu.Lock()
			s.messages = append(s.messages, body)
			s.envelopes = append(s.envelopes, env)
			s.mu.Unlock()
			if s.opts.OnData != nil {
				s.opts.OnData(body)
			}
			if s.opts.DropAfterData {
				return
			}
			code := s.opts.DataFinalReply
			if code == 0 {
				code = 250
			}
			reply("%d done", code)
		case "QUIT":
			reply("221 bye")
			return
		case "RSET", "NOOP":
			reply("250 ok")
		default:
			reply("502 unknown")
		}
	}
}

func angle(line string) string {
	i, j := strings.Index(line, "<"), strings.LastIndex(line, ">")
	if i < 0 || j < i {
		return ""
	}
	return line[i+1 : j]
}

// readData reads until the lone "." line and removes dot-stuffing.
func readData(r *bufio.Reader) ([]byte, error) {
	var out []byte
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, err
			}
			return nil, err
		}
		if line == ".\r\n" {
			return out, nil
		}
		if strings.HasPrefix(line, "..") {
			line = line[1:]
		}
		out = append(out, line...)
	}
}
