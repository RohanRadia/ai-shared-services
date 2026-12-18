package worker

import (
	"bytes"
	"context"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func mailGate(srv *httptest.Server, env func(string) string) MailDispatchGate {
	return MailDispatchGate{Getenv: env, URL: srv.URL + "/computeMetadata/v1/instance/attributes/" + MailDispatchMetadataKey, Timeout: 200 * time.Millisecond}
}

func waGate(srv *httptest.Server, env func(string) string) WhatsAppDispatchGate {
	return WhatsAppDispatchGate{Getenv: env, URL: srv.URL + "/computeMetadata/v1/instance/attributes/" + WhatsAppDispatchMetadataKey, Timeout: 200 * time.Millisecond}
}

func fromGate(srv *httptest.Server, env func(string) string) SendFromGate {
	return SendFromGate{Getenv: env, URL: srv.URL + "/computeMetadata/v1/instance/attributes/" + SendFromMetadataKey, Timeout: 200 * time.Millisecond}
}

func TestMailDispatchGateMetadataDecides(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"true", 200, "true", true},
		{"false", 200, "false", false},
		{"key not set (404)", 404, "", false},
		{"server error", 500, "true", false},
		{"not exactly true", 200, "TRUE-ish", false},
		{"timeout", 0, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, hits := metadataServer(t, c.status, c.body)
			if got := mailGate(srv, vmEnv(nil)).Enabled(context.Background()); got != c.want {
				t.Fatalf("Enabled = %v, want %v", got, c.want)
			}
			if *hits != 1 {
				t.Fatalf("metadata asked %d times, want 1", *hits)
			}
		})
	}
}

func TestWhatsAppDispatchGateMetadataDecides(t *testing.T) {
	srv, _ := metadataServer(t, 200, "true")
	if !waGate(srv, vmEnv(nil)).Enabled(context.Background()) {
		t.Fatal("metadata true did not enable WhatsApp dispatch")
	}
	off, _ := metadataServer(t, 200, "false")
	if waGate(off, vmEnv(nil)).Enabled(context.Background()) {
		t.Fatal("metadata false enabled WhatsApp dispatch")
	}
}

func TestMailDispatchGateEnvOverride(t *testing.T) {
	on, hitsOn := metadataServer(t, 200, "true")
	if mailGate(on, vmEnv(map[string]string{MailDispatchEnabledEnv: "false"})).Enabled(context.Background()) {
		t.Fatal("MAIL_DISPATCH_ENABLED=false must override metadata true")
	}
	off, hitsOff := metadataServer(t, 404, "")
	if !mailGate(off, vmEnv(map[string]string{MailDispatchEnabledEnv: "true"})).Enabled(context.Background()) {
		t.Fatal("MAIL_DISPATCH_ENABLED=true must override a missing metadata key")
	}
	if *hitsOn+*hitsOff != 0 {
		t.Fatal("metadata server was asked although MAIL_DISPATCH_ENABLED was set")
	}
}

func TestMailDispatchGateMetadataOnlyOnGCE(t *testing.T) {
	srv, hits := metadataServer(t, 200, "true")
	local := func(string) string { return "" }
	if mailGate(srv, local).Enabled(context.Background()) || *hits != 0 {
		t.Fatalf("local run asked the metadata server (hits=%d)", *hits)
	}
}

func TestDispatchGatesReadTheTerraformKeys(t *testing.T) {
	if !strings.HasSuffix(MailDispatchMetadataURL, "/computeMetadata/v1/instance/attributes/context-mail-dispatch-enabled") ||
		!strings.HasPrefix(MailDispatchMetadataURL, "http://metadata.google.internal/") {
		t.Fatalf("MailDispatchMetadataURL = %s", MailDispatchMetadataURL)
	}
	if !strings.HasSuffix(WhatsAppDispatchMetadataURL, "/computeMetadata/v1/instance/attributes/context-whatsapp-dispatch-enabled") {
		t.Fatalf("WhatsAppDispatchMetadataURL = %s", WhatsAppDispatchMetadataURL)
	}
	if !strings.HasSuffix(SendFromMetadataURL, "/computeMetadata/v1/instance/attributes/context-send-from-address") {
		t.Fatalf("SendFromMetadataURL = %s", SendFromMetadataURL)
	}
	if !strings.HasSuffix(ExternalIPMetadataURL, "/computeMetadata/v1/instance/network-interfaces/0/access-configs/0/external-ip") ||
		!strings.HasPrefix(ExternalIPMetadataURL, "http://metadata.google.internal/") {
		t.Fatalf("ExternalIPMetadataURL = %s", ExternalIPMetadataURL)
	}
}

func TestSendFromGateMetadataValidationAndPin(t *testing.T) {
	const testFrom = "owner@example.com"
	ok, _ := metadataServer(t, 200, testFrom)
	if got := fromGate(ok, vmEnv(nil)).Address(context.Background()); got != testFrom {
		t.Fatalf("Address = %q, want %q", got, testFrom)
	}
	// When OWNER_SEND_FROM_EMAIL is set, only that exact address is accepted.
	pinned := vmEnv(map[string]string{OwnerSendFromEmailEnv: testFrom})
	if got := fromGate(ok, pinned).Address(context.Background()); got != testFrom {
		t.Fatalf("pinned Address = %q, want %q", got, testFrom)
	}
	other, _ := metadataServer(t, 200, "alerts@example.com")
	if got := fromGate(other, pinned).Address(context.Background()); got != "" {
		t.Fatalf("non-pinned metadata address must fail closed, got %q", got)
	}
	// Malformed or uppercase addresses always fail closed.
	for _, raw := range []string{"", "not-an-email", "Owner <owner@example.com>", "OWNER@example.com", "a@b.com\r\nBcc: x@y.com"} {
		bad, _ := metadataServer(t, 200, raw)
		if got := fromGate(bad, vmEnv(nil)).Address(context.Background()); got != "" {
			t.Fatalf("invalid metadata %q must fail closed, got %q", raw, got)
		}
	}
	missing, _ := metadataServer(t, 404, "")
	if got := fromGate(missing, vmEnv(nil)).Address(context.Background()); got != "" {
		t.Fatalf("missing key must be empty, got %q", got)
	}
}

func TestSendFromGateEnvOverride(t *testing.T) {
	srv, hits := metadataServer(t, 200, "owner@example.com")
	if got := fromGate(srv, vmEnv(map[string]string{SendFromAddressEnv: "dev@example.com"})).Address(context.Background()); got != "dev@example.com" {
		t.Fatalf("env override = %q", got)
	}
	if *hits != 0 {
		t.Fatal("metadata server was asked although SEND_FROM_ADDRESS was set")
	}
}

func TestDispatchGatesLogNoValues(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	srv, _ := metadataServer(t, 200, "true-but-secret-shaped-xyz")
	mailGate(srv, vmEnv(nil)).Enabled(context.Background())
	fromGate(srv, vmEnv(nil)).Address(context.Background())
	ehloGate(srv, vmEnv(nil)).Literal(context.Background())
	out := buf.String()
	if strings.Contains(out, "true-but-secret-shaped-xyz") || strings.Contains(out, "owner@example.com") {
		t.Fatalf("log leaked a value: %s", out)
	}
	if !strings.Contains(out, "mail_dispatch_gate") || !strings.Contains(out, "send_from_gate") || !strings.Contains(out, "smtp_ehlo_gate") {
		t.Fatalf("missing event names: %s", out)
	}
}

func ehloGate(srv *httptest.Server, env func(string) string) SMTPEhloGate {
	g := SMTPEhloGate{Getenv: env}
	if srv != nil {
		g.Client, g.URL, g.Timeout = srv.Client(), srv.URL, time.Second
	}
	return g
}

func TestSMTPEhloGateUsesPublicNICAddress(t *testing.T) {
	srv, _ := metadataServer(t, 200, "35.246.50.131")
	if got := ehloGate(srv, vmEnv(nil)).Literal(context.Background()); got != "[35.246.50.131]" {
		t.Fatalf("Literal = %q", got)
	}
	priv, _ := metadataServer(t, 200, "10.8.0.9")
	if got := ehloGate(priv, vmEnv(nil)).Literal(context.Background()); got != "" {
		t.Fatalf("private NIC IP must fail closed, got %q", got)
	}
	missing, _ := metadataServer(t, 404, "")
	if got := ehloGate(missing, vmEnv(nil)).Literal(context.Background()); got != "" {
		t.Fatalf("missing NIC IP must be empty, got %q", got)
	}
}

func TestSMTPEhloGateEnvWinsAndInvalidEnvFailsClosed(t *testing.T) {
	srv, hits := metadataServer(t, 200, "35.246.50.131")
	if got := ehloGate(srv, vmEnv(map[string]string{"SMTP_EHLO": "[203.0.113.10]"})).Literal(context.Background()); got != "[203.0.113.10]" {
		t.Fatalf("env override = %q", got)
	}
	if *hits != 0 {
		t.Fatal("metadata server was asked although SMTP_EHLO was set")
	}
	if got := ehloGate(srv, vmEnv(map[string]string{"SMTP_EHLO": "smtp.mail.me.com"})).Literal(context.Background()); got != "" {
		t.Fatalf("invalid env must fail closed, not fall through, got %q", got)
	}
	if *hits != 0 {
		t.Fatal("invalid env must not ask the metadata server")
	}
}

func TestSMTPEhloGateLogNoAddress(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	srv, _ := metadataServer(t, 200, "35.246.50.131")
	ehloGate(srv, vmEnv(nil)).Literal(context.Background())
	out := buf.String()
	if strings.Contains(out, "35.246.50.131") {
		t.Fatalf("log leaked the EHLO address: %s", out)
	}
	if !strings.Contains(out, "smtp_ehlo_gate") || !strings.Contains(out, `"from":"nic"`) {
		t.Fatalf("missing event: %s", out)
	}
}
