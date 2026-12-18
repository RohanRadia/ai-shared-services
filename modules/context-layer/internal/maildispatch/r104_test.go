package maildispatch_test

import (
	"bufio"
	"bytes"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/maildispatch"
	"github.com/example-org/ai-context-layer/internal/mailfake"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// Round 104: after a successful SMTP send the exact submitted bytes are APPENDed
// to the \Sent folder through an IMAP login with the SMTP credential (never the
// puller's), on a private breaker, and nothing about that copy can change the
// row, the channel or the shared breaker.

// sentCopyEnv is the dispatcher env with the Round 104 copier wired as the worker
// wires it. The fake IMAP server accepts only the SMTP credential; the puller's
// login (mailfake.IMAPUser / IMAPPass, which e.src and e.d.Mail use) is refused,
// so a regression to the shared imap.Source shows up as a failed copy.
func sentCopyEnv(t *testing.T) (*env, *maildispatch.LoginMailbox) {
	t.Helper()
	e := setup(t, nil)
	e.imap.SetLogin(sender, smtpPass)
	host, port := splitAddr(e.imap.Addr())
	lm := maildispatch.NewLoginMailbox(host, port, false)
	lm.AllowPlaintext = true // loopback fake only
	lm.Timeout = 3 * time.Second
	e.d.SentCopy = lm
	return e, lm
}

func (e *env) sendOne() maildispatch.Result {
	e.t.Helper()
	r, err := e.d.RunOnce(ctx())
	if err != nil || r.Code != maildispatch.CodeSent {
		e.t.Fatalf("RunOnce %+v %v", r, err)
	}
	return r
}

// The row is sent, one DATA, the channel still enabled, the shared breaker
// untouched: whatever the Sent copy did.
func (e *env) assertSentUntouched(id string, cb *countBreaker) {
	e.t.Helper()
	if row := e.row(id); row.state != "sent" {
		e.t.Fatalf("row %+v", row)
	}
	if e.smtp.Data() != 1 {
		e.t.Fatalf("DATA count %d: the SMTP send was retried", e.smtp.Data())
	}
	if c, err := e.own.ControlGet(ctx(), "email"); err != nil || !c.Enabled || c.TrippedCode != "" {
		e.t.Fatalf("control %+v %v: the Sent copy tripped the channel", c, err)
	}
	if open, _ := e.src.BreakerOpen(); open {
		e.t.Fatal("the shared breaker is open")
	}
	if cb != nil && cb.rejected != 0 {
		e.t.Fatalf("SMTPRejected called %d times for a Sent copy", cb.rejected)
	}
}

func TestR104SentCopyAppendsTheExactBytesToTheFlaggedSentFolder(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*env)
		folder string
	}{
		{"special_use_default_name", func(*env) {}, mailfake.Sent},
		{"special_use_other_name", func(e *env) {
			e.imap.SetMailboxAttrs(mailfake.Sent) // no longer flagged
			e.imap.AddMailbox("Gesendete Objekte", `\Sent`)
		}, "Gesendete Objekte"},
		{"fallback_no_flag", func(e *env) { e.imap.SetMailboxAttrs(mailfake.Sent) }, mailfake.Sent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := sentCopyEnv(t)
			tc.mutate(e)
			e.enable()
			d := e.approved()
			r := e.sendOne()
			if r.SentCopy != string(maildispatch.SentCopyAppended) {
				t.Fatalf("SentCopy %q", r.SentCopy)
			}
			row := e.row(d.ID)
			if e.imap.Appends() != 1 || e.imap.CountCommand("APPEND") != 1 || e.imap.Count(tc.folder) != 1 {
				t.Fatalf("appends %d cmds %d in %q: %d", e.imap.Appends(), e.imap.CountCommand("APPEND"), tc.folder, e.imap.Count(tc.folder))
			}
			if tc.folder != mailfake.Sent && e.imap.Count(mailfake.Sent) != 0 {
				t.Fatal("appended to the unflagged default folder")
			}
			if got := e.imap.Raw(tc.folder, 1); !bytes.Equal(got, row.raw) {
				t.Fatalf("appended bytes are not the submitted bytes:\n%q\n%q", got, row.raw)
			}
			if fl, _ := e.imap.Flags(tc.folder, 1); len(fl) != 1 || fl[0] != `\Seen` {
				t.Fatalf("flags %v", fl)
			}
			// It logged in with the SMTP credential only (the fake refuses the
			// puller's), once.
			if e.imap.Logins() != 1 {
				t.Fatalf("IMAP logins %d", e.imap.Logins())
			}
			e.assertSentUntouched(d.ID, nil)
		})
	}
}

// The fake accepts only the puller's credential: the copy (SMTP credential)
// fails at login, proving it never borrowed the puller's login.
func TestR104SentCopyLogsInWithTheSMTPCredentialNotThePullers(t *testing.T) {
	e, _ := sentCopyEnv(t)
	e.imap.SetLogin(mailfake.IMAPUser, mailfake.IMAPPass)
	e.enable()
	d := e.approved()
	if r := e.sendOne(); r.SentCopy != string(maildispatch.SentCopyFailed) {
		t.Fatalf("SentCopy %q", r.SentCopy)
	}
	if e.imap.Appends() != 0 {
		t.Fatal("appended with a credential the server should have refused")
	}
	e.assertSentUntouched(d.ID, nil)
}

// Round 106: the send-time Sent copy never issues SELECT or EXAMINE (iCloud
// rejects SELECT/EXAMINE with extra args, and APPEND does not require a
// selected mailbox). It APPENDs directly without calling HasMessageID (which
// stays on the Reconcile path only).
func TestR104SendTimeNeverSelectsOrExamines(t *testing.T) {
	e, _ := sentCopyEnv(t)
	e.enable()
	d := e.approved()
	if r := e.sendOne(); r.SentCopy != string(maildispatch.SentCopyAppended) {
		t.Fatalf("SentCopy %q", r.SentCopy)
	}
	if e.imap.CountCommand("SELECT") != 0 || e.imap.CountCommand("EXAMINE") != 0 || e.imap.CountCommand("UID SEARCH") != 0 {
		t.Fatalf("send-time copy issued read/select commands: SELECT=%d EXAMINE=%d UID_SEARCH=%d",
			e.imap.CountCommand("SELECT"), e.imap.CountCommand("EXAMINE"), e.imap.CountCommand("UID SEARCH"))
	}
	if e.imap.Appends() != 1 || e.imap.Count(mailfake.Sent) != 1 {
		t.Fatalf("appends %d sent %d", e.imap.Appends(), e.imap.Count(mailfake.Sent))
	}
	e.assertSentUntouched(d.ID, nil)
}

func TestR104EverySentCopyFailureLeavesTheRowSent(t *testing.T) {
	for _, tc := range []struct {
		name, class string
		mutate      func(*env, *maildispatch.LoginMailbox)
	}{
		{"login_rejected", maildispatch.SentCopyClassLogin, func(e *env, _ *maildispatch.LoginMailbox) { e.imap.SetLoginRejected(true) }},
		{"list_error_and_append_no", maildispatch.SentCopyClassAppend, func(e *env, _ *maildispatch.LoginMailbox) { e.imap.SetFailures(true, true, false) }},
		{"no_sent_folder", maildispatch.SentCopyClassAppend, func(e *env, _ *maildispatch.LoginMailbox) { e.imap.RemoveMailbox(mailfake.Sent) }},
		{"append_no", maildispatch.SentCopyClassAppend, func(e *env, _ *maildispatch.LoginMailbox) { e.imap.SetFailures(false, true, false) }},
		{"append_bad", maildispatch.SentCopyClassAppend, func(e *env, lm *maildispatch.LoginMailbox) {
			lm.Host, lm.Port = splitAddr(scriptedIMAP(e.t, false))
		}},
		{"connection_dropped", maildispatch.SentCopyClassAppend, func(e *env, _ *maildispatch.LoginMailbox) { e.imap.DropOn("APPEND") }},
		{"connection_refused", maildispatch.SentCopyClassConn, func(e *env, lm *maildispatch.LoginMailbox) {
			lm.Host, lm.Port = splitAddr(closedAddr(e.t))
		}},
		{"timeout", maildispatch.SentCopyClassTimeout, func(e *env, lm *maildispatch.LoginMailbox) {
			lm.Host, lm.Port = splitAddr(scriptedIMAP(e.t, true))
			lm.Timeout = 300 * time.Millisecond
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := testutil.CaptureLogs(t)
			e, lm := sentCopyEnv(t)
			cb := &countBreaker{inner: e.src}
			e.d.Breaker = cb
			tc.mutate(e, lm)
			e.enable()
			d := e.approved()
			start := time.Now()
			r, err := e.d.RunOnce(ctx())
			if err != nil || r.Code != maildispatch.CodeSent || r.ID != d.ID {
				t.Fatalf("RunOnce %+v %v", r, err)
			}
			if r.SentCopy != string(maildispatch.SentCopyFailed) {
				t.Fatalf("SentCopy %q", r.SentCopy)
			}
			if time.Since(start) > 10*time.Second {
				t.Fatalf("RunOnce took %s", time.Since(start))
			}
			e.assertSentUntouched(d.ID, cb)
			if cb.accepted != 1 {
				t.Fatalf("SMTPAccepted %d", cb.accepted)
			}
			if e.imap.CountCommand("APPEND") > 1 {
				t.Fatal("the APPEND was retried")
			}
			// A drop after the literal may leave the server's copy in place
			// (the client cannot know); every other failure files nothing.
			if tc.name != "connection_dropped" && e.imap.Count(mailfake.Sent) != 0 {
				t.Fatal("a failed copy is in Sent")
			}
			found := false
			for _, l := range logs.Lines(t) {
				if l["msg"] == "sent copy" {
					found = true
					if l["result"] != "failed" || l["class"] != tc.class {
						t.Fatalf("log %v, want class %s", l, tc.class)
					}
				}
			}
			if !found {
				t.Fatal("no sent copy log line")
			}
			// Nothing further happens on the next tick: no resend.
			if r, _ := e.d.RunOnce(ctx()); r.Code != "none" || e.smtp.Data() != 1 {
				t.Fatalf("next tick %+v data %d", r, e.smtp.Data())
			}
		})
	}
}

// A rejected APPEND login counts only on the copier's own breaker: the shared
// breaker (puller and SMTP) stays closed, SMTP sends go on, and after three
// rejections the copier stops sending its LOGIN.
func TestR104SentCopyBreakerIsPrivate(t *testing.T) {
	e, _ := sentCopyEnv(t)
	e.imap.SetLoginRejected(true)
	e.enable()
	for i := 0; i < 4; i++ {
		d := e.approved() // the SQL email cap is 5 an hour: four sends fit
		r := e.sendOne()
		if r.SentCopy != string(maildispatch.SentCopyFailed) || r.ID != d.ID {
			t.Fatalf("send %d: %+v", i, r)
		}
		if open, _ := e.src.BreakerOpen(); open {
			t.Fatalf("send %d: the shared breaker opened", i)
		}
		if ok, _ := e.src.SMTPAllow(sender, smtpPass); !ok {
			t.Fatalf("send %d: SMTP refused by the shared breaker", i)
		}
	}
	if e.smtp.Data() != 4 {
		t.Fatalf("DATA %d", e.smtp.Data())
	}
	if e.imap.Logins() != 3 {
		t.Fatalf("IMAP logins %d, want 3 (the private breaker refuses the fourth)", e.imap.Logins())
	}
}

func TestR104AppendSentOffMeansNoIMAP(t *testing.T) {
	e, _ := sentCopyEnv(t)
	e.d.AppendSent = false
	e.enable()
	e.approved()
	if r := e.sendOne(); r.SentCopy != "" {
		t.Fatalf("SentCopy %q", r.SentCopy)
	}
	if e.imap.Logins() != 0 || e.imap.Appends() != 0 {
		t.Fatalf("logins %d appends %d with ICLOUD_APPEND_SENT off", e.imap.Logins(), e.imap.Appends())
	}
}

// A row that was not sent never reaches IMAP: a definite SMTP refusal (failed)
// and a drop after DATA (unknown).
func TestR104UnsentRowsNeverTouchIMAP(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		mutate     func(*mailfake.SMTPOptions)
	}{
		{"failed", maildispatch.CodeFailed, func(o *mailfake.SMTPOptions) { o.RejectRcpt = 550 }},
		{"unknown", maildispatch.CodeUnknown, func(o *mailfake.SMTPOptions) { o.DropAfterData = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t, tc.mutate)
			e.imap.SetLogin(sender, smtpPass)
			host, port := splitAddr(e.imap.Addr())
			lm := maildispatch.NewLoginMailbox(host, port, false)
			lm.AllowPlaintext = true
			e.d.SentCopy = lm
			e.enable()
			e.approved()
			r, err := e.d.RunOnce(ctx())
			if err != nil || r.Code != tc.want || r.SentCopy != "" {
				t.Fatalf("%+v %v", r, err)
			}
			if e.imap.Logins() != 0 || e.imap.Appends() != 0 {
				t.Fatalf("logins %d appends %d for an unsent row", e.imap.Logins(), e.imap.Appends())
			}
		})
	}
}

// The log line carries the result and a class only: no address, Message-ID,
// password, subject or body.
func TestR104SentCopyLogLineCarriesNoIdentifiers(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	e, _ := sentCopyEnv(t)
	e.enable()
	d := e.approved()
	e.sendOne()
	e2 := e.approved()
	e.imap.SetFailures(false, true, false)
	e.sendOne()
	mid := strings.Trim(e.row(d.ID).provider, "<>")
	mid2 := strings.Trim(e.row(e2.ID).provider, "<>")
	if !logs.Has(t, "sent copy") {
		t.Fatal("no sent copy log line")
	}
	var results []string
	for _, l := range logs.Lines(t) {
		if l["msg"] == "sent copy" {
			results = append(results, l["result"].(string))
		}
	}
	if strings.Join(results, ",") != "appended,failed" {
		t.Fatalf("results %v", results)
	}
	testutil.AssertNoIdentifiers(t, "sent copy logs", logs.String(), rcpt, sender, smtpPass, bodyText, subjectTx,
		mid, mid2, strings.Split(mid, "@")[0], "example.invalid", mailfake.Sent)
}

// NewLoginMailbox defaults to iCloud's implicit-TLS IMAP endpoint.
func TestR104LoginMailboxDefaults(t *testing.T) {
	lm := maildispatch.NewLoginMailbox("", 0, true)
	if lm.Host != "imap.mail.me.com" || lm.Port != 993 || !lm.TLS || lm.AllowPlaintext || lm.TLSConfig != nil || lm.Fallback != "Sent Messages" {
		t.Fatalf("%+v", lm)
	}
	if _, err := lm.AppendCopy(ctx(), "", "", "<x@y>", []byte("x"), time.Now()); maildispatch.SentCopyClass(err) != maildispatch.SentCopyClassLogin {
		t.Fatalf("empty credential: %v", err)
	}
}

// A non-loopback server without TLS is refused before any credential is sent,
// even with AllowPlaintext set (imap.Source honours it for a loopback IP only).
func TestR104SentCopyNeverAuthenticatesInTheClear(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var mu sync.Mutex
	var gotLogin bool
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = c.Write([]byte("* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN] ready\r\n"))
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					f := strings.Fields(line)
					if len(f) < 2 {
						continue
					}
					switch strings.ToUpper(f[1]) {
					case "LOGIN", "AUTHENTICATE":
						mu.Lock()
						gotLogin = true
						mu.Unlock()
						_, _ = c.Write([]byte(f[0] + " NO no\r\n"))
					case "CAPABILITY":
						_, _ = c.Write([]byte("* CAPABILITY IMAP4rev1 AUTH=PLAIN\r\n" + f[0] + " OK done\r\n"))
					default:
						_, _ = c.Write([]byte(f[0] + " BAD no\r\n"))
					}
				}
			}(c)
		}
	}()
	_, port := splitAddr(ln.Addr().String())
	// "localhost" is a loopback name but not an IP literal, so plaintext is not
	// allowed and STARTTLS is required: the server offers none.
	lm := maildispatch.NewLoginMailbox("localhost", port, false)
	lm.AllowPlaintext = true
	lm.Timeout = 3 * time.Second
	_, err = lm.AppendCopy(ctx(), sender, smtpPass, "<x@y>", []byte("x"), time.Now())
	if c := maildispatch.SentCopyClass(err); c != maildispatch.SentCopyClassTLS {
		t.Fatalf("class %s (%v)", c, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotLogin {
		t.Fatal("a credential was sent on an unencrypted connection")
	}
}

// scriptedIMAP is a minimal loopback IMAP server: it answers APPEND with BAD
// (silent: it never sends a greeting, to model a hung server).
func scriptedIMAP(t *testing.T, silent bool) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			if silent {
				continue
			}
			go serveScripted(c)
		}
	}()
	return ln.Addr().String()
}

func serveScripted(c net.Conn) {
	defer c.Close()
	w := func(s string) { _, _ = c.Write([]byte(s)) }
	w("* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN] ready\r\n")
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		tag, verb := f[0], strings.ToUpper(f[1])
		if verb == "UID" && len(f) > 2 {
			verb += " " + strings.ToUpper(f[2])
		}
		switch verb {
		case "CAPABILITY":
			w("* CAPABILITY IMAP4rev1 AUTH=PLAIN\r\n" + tag + " OK done\r\n")
		case "LOGIN":
			w(tag + " OK logged in\r\n")
		case "LIST":
			w(`* LIST (\Sent) "/" "Sent Messages"` + "\r\n" + tag + " OK done\r\n")
		case "EXAMINE", "SELECT":
			w("* 0 EXISTS\r\n* 0 RECENT\r\n* OK [UIDVALIDITY 1] ok\r\n" + tag + " OK [READ-ONLY] done\r\n")
		case "UID SEARCH", "SEARCH":
			w("* SEARCH\r\n" + tag + " OK done\r\n")
		case "APPEND":
			w(tag + " BAD append not understood\r\n")
		case "LOGOUT":
			w("* BYE bye\r\n" + tag + " OK done\r\n")
			return
		default:
			w(tag + " BAD unknown\r\n")
		}
	}
}

// closedAddr is a loopback address with nothing listening.
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := ln.Addr().String()
	_ = ln.Close()
	return a
}
