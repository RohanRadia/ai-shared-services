package smtpsend_test

import (
	"errors"
	"testing"

	"github.com/example-org/ai-context-layer/internal/smtpsend"
)

// Round 76 (SA-RPT-83): EHLO is only ever an IPv4 address literal of a public address.
func TestValidateEHLO(t *testing.T) {
	for _, ok := range []string{"[203.0.113.10]", "[34.89.1.2]", "[8.8.8.8]"} {
		if err := smtpsend.ValidateEHLO(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", " ", "localhost", "context-ops", "context-ops.europe-west2.run.app", "context-approval",
		"smtp.mail.me.com", "icloud.com", "203.0.113.10", "[203.0.113.10", "203.0.113.10]",
		" [203.0.113.10]", "[203.0.113.10] ", "[203.0.113.10]\r\n", "[ 203.0.113.10]",
		"[203.0.113]", "[203.0.113.10.1]", "[203.0.113.256]", "[203.0.113.010]", "[0203.0.113.10]",
		"[IPv6:2001:db8::1]", "[2001:db8::1]", "[::ffff:203.0.113.10]", "[context.example]",
		"[0.0.0.0]", "[127.0.0.1]", "[10.8.0.2]", "[172.16.0.1]", "[192.168.1.1]", "[169.254.1.1]",
		"[224.0.0.1]", "[255.255.255.255]", "[100.64.0.1]", "[0.1.2.3]", "[1.2.3.4]x",
	} {
		if err := smtpsend.ValidateEHLO(bad); !errors.Is(err, smtpsend.ErrBadEHLO) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestEHLOFromEnv(t *testing.T) {
	env := map[string]string{}
	get := func(k string) string { return env[k] }
	if _, err := smtpsend.EHLOFromEnv(get); err == nil {
		t.Fatal("unset SMTP_EHLO accepted")
	}
	env["SMTP_EHLO"] = "context-ops.europe-west2.run.app"
	if _, err := smtpsend.EHLOFromEnv(get); err == nil {
		t.Fatal("host name accepted")
	}
	env["SMTP_EHLO"] = "[203.0.113.10]"
	if v, err := smtpsend.EHLOFromEnv(get); err != nil || v != "[203.0.113.10]" {
		t.Fatalf("got %q, %v", v, err)
	}
}

// Send itself refuses a missing or non-literal EHLO before dialling.
func TestSendRefusesBadEHLOWithoutConnecting(t *testing.T) {
	for _, ehlo := range []string{"", "localhost", "context-ops.europe-west2.run.app", "203.0.113.10", "[10.0.0.1]"} {
		s, cfg := start(t, nil)
		cfg.EHLO = ehlo
		err := send(cfg)
		se := asErr(t, err)
		if !se.Definite || se.Kind != smtpsend.KindRefused || !errors.Is(err, smtpsend.ErrBadEHLO) {
			t.Errorf("%q: %+v", ehlo, se)
		}
		if s.Connections() != 0 {
			t.Errorf("%q: %d connections, want 0", ehlo, s.Connections())
		}
	}
}

func TestSendEHLOsAsTheLiteral(t *testing.T) {
	s, cfg := start(t, nil)
	if err := send(cfg); err != nil {
		t.Fatal(err)
	}
	names := s.EHLONames()
	if len(names) == 0 {
		t.Fatal("no EHLO")
	}
	for _, n := range names {
		if n != cfg.EHLO {
			t.Fatalf("EHLO names %q", names)
		}
	}
}

func TestFromHeader(t *testing.T) {
	got, err := smtpsend.FromHeader("owner@example.com")
	if err != nil || got != "Context Owner <owner@example.com>" {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, bad := range []string{"", "Owner <a@example.invalid>", "a@example.invalid, b@example.invalid",
		"a@example.invalid\r\nBcc: b@example.invalid", "<a@example.invalid>", "a b@example.invalid", "\"a\"@example.invalid"} {
		if _, err := smtpsend.FromHeader(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestRefuseCustomHeaders(t *testing.T) {
	if err := smtpsend.RefuseCustomHeaders([]byte("From: a\r\nTo: b\r\n\r\nX-Not-A-Header: body text\r\n")); err != nil {
		t.Fatalf("body line treated as header: %v", err)
	}
	for _, raw := range []string{"From: a\r\nX-Context-Test: 1\r\n\r\nbody", "x-mailer: y\r\nFrom: a\r\n\r\n"} {
		if err := smtpsend.RefuseCustomHeaders([]byte(raw)); !errors.Is(err, smtpsend.ErrCustomHeader) {
			t.Errorf("%q accepted", raw)
		}
	}
}
