package smtpsend_test

import (
	"context"
	"crypto/tls"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/mailfake"
	"github.com/example-org/ai-context-layer/internal/smtpsend"
)

const (
	host = "smtp.test.invalid"
	user = "owner@example.invalid"
	pass = "fake-smtp-app-password"
)

var msg = []byte("From: owner@example.invalid\r\nTo: friend@example.invalid\r\nSubject: hi\r\nMessage-Id: <a1b2c3d4@example.invalid>\r\n\r\n.leading dot line\r\nbody\r\n")

func start(t *testing.T, mutate func(*mailfake.SMTPOptions)) (*mailfake.SMTPServer, smtpsend.Config) {
	t.Helper()
	ca, err := mailfake.NewCA(host)
	if err != nil {
		t.Fatal(err)
	}
	o := mailfake.SMTPOptions{CA: ca, Username: user, Password: pass}
	if mutate != nil {
		mutate(&o)
	}
	s, err := mailfake.StartSMTP(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, smtpsend.Config{Host: host, Addr: s.Addr(), RootCAs: ca.Pool, Timeout: 5 * time.Second, EHLO: "[203.0.113.10]"}
}

func send(cfg smtpsend.Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return smtpsend.Send(ctx, cfg, smtpsend.Creds{Username: user, Password: pass}, user, []string{"friend@example.invalid"}, msg)
}

func asErr(t *testing.T, err error) *smtpsend.Error {
	t.Helper()
	var se *smtpsend.Error
	if !errors.As(err, &se) {
		t.Fatalf("want *smtpsend.Error, got %v", err)
	}
	return se
}

func TestSendOverVerifiedSTARTTLS(t *testing.T) {
	s, cfg := start(t, nil)
	if err := send(cfg); err != nil {
		t.Fatalf("send: %v", err)
	}
	if s.Data() != 1 || len(s.Messages()) != 1 {
		t.Fatalf("data=%d", s.Data())
	}
	if got := string(s.Messages()[0]); got != string(msg) {
		t.Fatalf("server received different bytes:\n%q", got)
	}
	if !s.AuthOverTLS() || s.AuthTries() != 1 {
		t.Fatal("the password must only ever be sent after STARTTLS")
	}
	env := s.Envelopes()[0]
	if env.From != user || len(env.To) != 1 || env.To[0] != "friend@example.invalid" {
		t.Fatalf("envelope %+v", env)
	}
}

func TestNoSTARTTLSFailsClosedBeforeAnyCredential(t *testing.T) {
	s, cfg := start(t, func(o *mailfake.SMTPOptions) { o.NoSTARTTLS = true })
	err := send(cfg)
	se := asErr(t, err)
	if se.Kind != smtpsend.KindTLS || !se.Definite || !errors.Is(err, smtpsend.ErrNoSTARTTLS) {
		t.Fatalf("got %+v", se)
	}
	if s.AuthTries() != 0 || s.Data() != 0 {
		t.Fatalf("auth=%d data=%d: nothing may be sent without TLS", s.AuthTries(), s.Data())
	}
}

func TestWrongHostnameIsRefused(t *testing.T) {
	s, cfg := start(t, nil)
	cfg.Host = "other.test.invalid" // certificate is for smtp.test.invalid
	se := asErr(t, send(cfg))
	if se.Kind != smtpsend.KindTLS || s.AuthTries() != 0 || s.Data() != 0 {
		t.Fatalf("got %+v auth=%d data=%d", se, s.AuthTries(), s.Data())
	}
}

func TestUntrustedCertificateIsRefused(t *testing.T) {
	s, cfg := start(t, nil)
	other, _ := mailfake.NewCA(host)
	cfg.RootCAs = other.Pool
	se := asErr(t, send(cfg))
	if se.Kind != smtpsend.KindTLS || s.AuthTries() != 0 {
		t.Fatalf("got %+v", se)
	}
}

func TestTLSOlderThan12IsRefused(t *testing.T) {
	s, cfg := start(t, func(o *mailfake.SMTPOptions) { o.MaxTLSVersion = tls.VersionTLS11 })
	err := send(cfg)
	if err == nil {
		t.Fatal("a TLS 1.1 server must be refused")
	}
	if se := asErr(t, err); se.Kind != smtpsend.KindTLS || s.AuthTries() != 0 {
		t.Fatalf("got %+v auth=%d", se, s.AuthTries())
	}
}

func TestAuthRejectionIsClassifiedAndDefinite(t *testing.T) {
	s, cfg := start(t, func(o *mailfake.SMTPOptions) { o.RejectAuth = true })
	se := asErr(t, send(cfg))
	if se.Kind != smtpsend.KindAuth || !se.Definite || se.Code != 535 || s.Data() != 0 {
		t.Fatalf("got %+v", se)
	}
}

func TestRecipientRefusalIsDefinite(t *testing.T) {
	s, cfg := start(t, func(o *mailfake.SMTPOptions) { o.RejectRcpt = 550 })
	se := asErr(t, send(cfg))
	if se.Kind != smtpsend.Kind5xx || !se.Definite || s.Data() != 0 {
		t.Fatalf("got %+v", se)
	}
}

func TestRefusalOfTheFinishedMessageIsDefinite(t *testing.T) {
	for code, kind := range map[int]string{451: smtpsend.Kind4xx, 554: smtpsend.Kind5xx} {
		s, cfg := start(t, func(o *mailfake.SMTPOptions) { o.DataFinalReply = code })
		se := asErr(t, send(cfg))
		if se.Kind != kind || !se.Definite || se.Code != code || s.Data() != 1 {
			t.Fatalf("%d: got %+v", code, se)
		}
	}
}

func TestConnectionDroppedAfterDataIsUnknown(t *testing.T) {
	s, cfg := start(t, func(o *mailfake.SMTPOptions) { o.DropAfterData = true })
	se := asErr(t, send(cfg))
	if se.Definite || se.Phase != "data" || s.Data() != 1 {
		t.Fatalf("a drop after the body is not provably undelivered: %+v data=%d", se, s.Data())
	}
}

func TestOversizeAndEmptyEnvelopeNeverDial(t *testing.T) {
	s, cfg := start(t, nil)
	ctx := context.Background()
	big := make([]byte, smtpsend.MaxMessageBytes+1)
	if se := asErr(t, smtpsend.Send(ctx, cfg, smtpsend.Creds{Username: user, Password: pass}, user, []string{"a@example.invalid"}, big)); se.Kind != smtpsend.KindTooBig {
		t.Fatalf("got %+v", se)
	}
	if err := smtpsend.Send(ctx, cfg, smtpsend.Creds{Username: user, Password: pass}, user, nil, msg); err == nil {
		t.Fatal("no recipients must be refused")
	}
	if s.Connections() != 0 {
		t.Fatalf("%d connections: a refused request must not dial", s.Connections())
	}
}

// C-06 static test: nothing in this repository turns certificate verification
// off or lowers the TLS version. The fake servers are test code and set
// MinVersion on the server side only.
func TestNoInsecureSkipVerifyAnywhere(t *testing.T) {
	root, _ := filepath.Abs("../..")
	var hits []string
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() && (info.Name() == ".git" || info.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if info.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, _ := os.ReadFile(p)
		for _, bad := range []string{"InsecureSkipVerify", "VersionTLS10", "VersionTLS11", "VersionSSL30"} {
			if strings.Contains(string(b), bad) {
				rel, _ := filepath.Rel(root, p)
				hits = append(hits, rel+": "+bad)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		// The fake server may speak old TLS to prove the client refuses it.
		if strings.HasPrefix(h, "internal/mailfake/smtp.go: VersionTLS1") {
			continue
		}
		t.Errorf("%s", h)
	}
}
