package fit

import (
	"go/ast"
	"go/token"
	"strconv"
	"strings"
	"testing"
)

// Round 104: (1) the outbound dispatchers have no quiet hours (the owner t299u);
// (2) the mail dispatcher files the exact sent bytes in iCloud Sent with the SMTP
// login after MarkSent, on its own breaker, and that never touches the row.
// Behaviour is tested in internal/maildispatch/r104_test.go,
// internal/maildispatch/dispatch_test.go (TestNoQuietHours...),
// internal/bridge/ms04_test.go (TestAC11_NoQuietHours...) and
// internal/bridge/ms05_test.go (TestMS05_AC8_NoQuietHours).

// TestR104NoQuietHoursInTheDispatchers fails if a quiet-hours gate comes back:
// an identifier Quiet or CodeQuiet, or the literal "channel_quiet", anywhere in
// the production Go of either dispatcher.
func TestR104NoQuietHoursInTheDispatchers(t *testing.T) {
	seen := 0
	for _, sf := range productionGo(t) {
		if !strings.HasPrefix(sf.rel, "internal/maildispatch/") && !strings.HasPrefix(sf.rel, "internal/wadispatch/") {
			continue
		}
		seen++
		ast.Inspect(sf.file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				if x.Name == "Quiet" || x.Name == "CodeQuiet" {
					t.Errorf("%s: identifier %s (quiet hours were removed in Round 104)", sf.rel, x.Name)
				}
			case *ast.BasicLit:
				if x.Kind == token.STRING {
					if v, err := strconv.Unquote(x.Value); err == nil && strings.Contains(strings.ToLower(v), "channel_quiet") {
						t.Errorf("%s: literal %q (quiet hours were removed in Round 104)", sf.rel, v)
					}
				}
			}
			return true
		})
	}
	if seen < 3 {
		t.Fatalf("scanned %d dispatcher files", seen)
	}
}

// TestR104EveryOtherRunOnceGateIsStillThere: removing quiet hours removed nothing
// else. Mail: control row, shared breaker, claim, credential and SMTPAllow, in
// that order. WhatsApp: control row, halt flag, connected client, claim.
func TestR104EveryOtherRunOnceGateIsStillThere(t *testing.T) {
	inOrder := func(where string, fd *ast.FuncDecl, methods ...string) {
		t.Helper()
		last := token.NoPos
		for _, m := range methods {
			ps := callPositions(fd, m)
			if len(ps) == 0 {
				t.Errorf("%s: RunOnce no longer calls %s", where, m)
				return
			}
			if ps[0] < last {
				t.Errorf("%s: RunOnce calls %s out of order", where, m)
			}
			last = ps[0]
		}
	}
	mail := funcDecl(ms05File(t, "internal/maildispatch/dispatch.go"), "RunOnce")
	if mail == nil {
		t.Fatal("maildispatch RunOnce missing")
	}
	inOrder("maildispatch", mail, "ControlEnabled", "BreakerOpen", "OutboxClaim", "Creds", "SMTPAllow", "send")
	if n := len(callPositions(mail, "OutboxClaim")); n != 1 {
		t.Errorf("maildispatch RunOnce claims %d times", n)
	}
	wa := funcDecl(ms05File(t, "internal/wadispatch/dispatch.go"), "RunOnce")
	if wa == nil {
		t.Fatal("wadispatch RunOnce missing")
	}
	inOrder("wadispatch", wa, "ControlEnabled", "Load", "IsConnected", "OutboxClaim", "send")
	// Inside the mail send: the kill switch is re-read before the one SMTP call.
	send := funcDecl(ms05File(t, "internal/maildispatch/dispatch.go"), "send")
	inOrder("maildispatch send", send, "StoreRawMIME", "ControlEnabled", "Send", "MarkSent", "sentCopy")
}

// TestR104SentCopyNeverTouchesTheRow: the send-time Sent copy runs only after
// MarkSent, and its helper can change no state: no mark, no trip, no breaker
// count, no fail. AppendCopy is called from sentCopy only.
func TestR104SentCopyNeverTouchesTheRow(t *testing.T) {
	f := ms05File(t, "internal/maildispatch/dispatch.go")
	sc := funcDecl(f, "sentCopy")
	if sc == nil {
		t.Fatal("sentCopy missing")
	}
	for _, m := range []string{"MarkSent", "MarkFailed", "MarkUnknown", "ControlTrip", "SMTPRejected", "SMTPAccepted", "fail", "failTrip", "outcome", "Send"} {
		if len(callPositions(sc, m)) > 0 {
			t.Errorf("sentCopy calls %s; a Sent copy must never change the row, the channel or the breaker", m)
		}
	}
	if len(callPositions(sc, "AppendCopy")) != 1 {
		t.Error("sentCopy must make exactly one AppendCopy call")
	}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Name.Name == "sentCopy" {
			continue
		}
		if len(callPositions(fd, "AppendCopy")) > 0 {
			t.Errorf("%s calls AppendCopy; only sentCopy may", fd.Name.Name)
		}
	}
	// The copier: its own imap.Source with the credential it is handed and a
	// private breaker. Never the shared iCloudAuth, never a Credentials hook (the
	// puller's icloud-username / icloud-app-password).
	box := read(t, "internal/maildispatch/imapbox.go")
	mustContain(t, "imapbox.go", box, "src.ShareBreaker(&m.brk)", "Username: user, Password: pass", "sentcopy.AppendSent(c, box, raw, at)", "imap.SentMailbox(c, m.Fallback)")
	mustNotContain(t, "imapbox.go", box, "iCloudAuth", "ICloudCredentials", "RefreshICloud", "Credentials:")
	w := read(t, "cmd/context/worker_mail.go")
	mustContain(t, "worker_mail.go", w, "SentCopy: maildispatch.NewLoginMailbox(cfg.IMAPHost, cfg.IMAPPort, cfg.IMAPTLS)",
		"AppendSent: cfg.SMTPAppendSent", "worker.SMTPCredentials(ctx, cfg.SendFromAddress)")
}

// TestR104SentCopyEgressDependency documents, for a reviewer, that the send-time
// Sent copy reaches imap.mail.me.com:993 through the existing Apple egress rule
// (the one the IMAP puller uses). That rule is not gated by
// mail_smtp_egress_enabled; disabling it stops the Sent copy and the puller
// together. Round 104 adds no firewall rule and changes no Terraform.
func TestR104SentCopyEgressDependency(t *testing.T) {
	tf := read(t, "infra/terraform/network.tf")
	i := strings.Index(tf, `resource "google_compute_firewall" "egress_apple" {`)
	if i < 0 {
		t.Fatal("egress_apple rule missing: the Sent copy (and the IMAP puller) would have no route to port 993")
	}
	rule := tf[i:]
	rule = rule[:strings.Index(rule, "\n}\n")]
	mustContain(t, "egress_apple", rule, `"context-bridge-egress-apple"`, `"17.0.0.0/8"`, `"993"`, `"context-bridge"`)
	mustNotContain(t, "egress_apple", rule, "mail_smtp_egress_enabled", "disabled")
}
