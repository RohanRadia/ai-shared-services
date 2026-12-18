package maildispatch_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/mailcompose"
	"github.com/example-org/ai-context-layer/internal/maildispatch"
	"github.com/example-org/ai-context-layer/internal/mailfake"
	"github.com/example-org/ai-context-layer/internal/smtpsend"
	"github.com/example-org/ai-context-layer/internal/sources/imap"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// Everything here is fake: example.invalid addresses, a fake CA, loopback
// servers that live and die inside the test. No test dials a real mail server.

const (
	smtpHost  = "smtp.test.invalid"
	sender    = "owner@example.invalid"
	rcpt      = "friend@example.invalid"
	smtpPass  = "fake-smtp-app-password"
	bodyText  = "FAKE-BODY-9c1e please ignore"
	subjectTx = "Fake subject 9c1e"
)

// allEligible: these tests are about the dispatcher, not eligibility (AC13 has
// its own tests in internal/identityjoin).
type allEligible struct{}

func (allEligible) ClassAEligibleIdentity(context.Context, string, string) (bool, string) {
	return true, "test"
}

type env struct {
	t     *testing.T
	adm   *store.Store
	mcp   *store.Store
	own   *store.Store
	disp  *store.Store
	smtp  *mailfake.SMTPServer
	imap  *mailfake.IMAPServer
	src   *imap.Source
	d     *maildispatch.Dispatcher
	creds atomic.Int32 // times the credential was read
	n     int
}

func ctx() context.Context { return context.Background() }

func setup(t *testing.T, mutate func(*mailfake.SMTPOptions)) *env {
	t.Helper()
	adm := testutil.Store(t)
	e := &env{t: t, adm: adm,
		mcp:  testutil.OpenRole(t, "context_mcp", 3),
		own:  testutil.OpenRole(t, "context_owner", 2),
		disp: testutil.OpenRole(t, "context_dispatcher", 3)}
	e.disp.SetClassAEligibility(allEligible{})
	if _, err := e.own.ClassAGateSet(ctx(), true, "owner_cli", "test_open"); err != nil {
		t.Fatal(err)
	}
	ca, err := mailfake.NewCA(smtpHost)
	if err != nil {
		t.Fatal(err)
	}
	o := mailfake.SMTPOptions{CA: ca, Username: sender, Password: smtpPass}
	if mutate != nil {
		mutate(&o)
	}
	if e.smtp, err = mailfake.StartSMTP(o); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.smtp.Close)
	if e.imap, err = mailfake.StartIMAP(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.imap.Close)
	e.src = e.imapSource()
	e.d = &maildispatch.Dispatcher{
		DB: e.disp, Breaker: e.src, From: sender, AppendSent: true,
		Mail: maildispatch.IMAPMailbox{Src: e.src, Fallback: mailfake.Sent},
		SMTP: smtpsend.Config{Host: smtpHost, Addr: e.smtp.Addr(), RootCAs: ca.Pool, Timeout: 5 * time.Second, EHLO: "[203.0.113.10]"},
		Creds: func(context.Context) (string, string, error) {
			e.creds.Add(1)
			return sender, smtpPass, nil
		},
		SentWait: 100 * time.Millisecond, SentPoll: 20 * time.Millisecond, AppendAfter: time.Millisecond,
		Lease: 30 * time.Second,
		// Midday UTC tomorrow: always after Postgres now() used for sent_at. A
		// frozen "today 12:00" falls behind the wall clock after midday and
		// Reconcile will not append. (No quiet hours since Round 104.)
		Now: func() time.Time {
			n := time.Now().UTC().Add(24 * time.Hour)
			return time.Date(n.Year(), n.Month(), n.Day(), 12, 0, 0, 0, time.UTC)
		},
	}
	return e
}

func (e *env) imapSource() *imap.Source {
	host, port := splitAddr(e.imap.Addr())
	return &imap.Source{Host: host, Port: port, TLS: false, AllowPlaintext: true,
		Username: mailfake.IMAPUser, Password: mailfake.IMAPPass,
		Mailboxes: []string{mailfake.Inbox, mailfake.Sent}, Batch: 50}
}

func splitAddr(a string) (string, int) {
	i := strings.LastIndex(a, ":")
	var p int
	_, _ = fmt.Sscanf(a[i+1:], "%d", &p)
	return a[:i], p
}

func (e *env) enable() {
	e.t.Helper()
	if _, err := e.own.ControlEnable(ctx(), "email", "owner_cli", "test_enable"); err != nil {
		e.t.Fatal(err)
	}
}

// approved drafts and approves one class A email.
func (e *env) approved() store.OutboxDraft {
	e.t.Helper()
	e.n++
	target, _ := json.Marshal(map[string]any{"mode": "new", "from": sender, "to": []string{rcpt}, "cc": []string{}})
	pl, _ := json.Marshal(map[string]any{"subject": subjectTx, "body_text": bodyText})
	d, err := e.mcp.CreateDraft(ctx(), "grokbot-drafter", fmt.Sprintf("md-%d", e.n), "email", "email_new", "A", target, pl, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	if r, err := testutil.ApproveTokenForTest(e.t, e.mcp, d.ID, d.ContentSHA256, "owner-approver"); err != nil || !r.OK {
		e.t.Fatalf("approve %+v %v", r, err)
	}
	return d
}

type rowInfo struct {
	state, result, provider string
	raw                     []byte
}

func (e *env) row(id string) rowInfo {
	e.t.Helper()
	var r rowInfo
	var res, pid *string
	if err := e.adm.Pool.QueryRow(ctx(), `SELECT state, result_code, provider_id, raw_mime FROM outbox.items WHERE id = $1::uuid`, id).Scan(&r.state, &res, &pid, &r.raw); err != nil {
		e.t.Fatal(err)
	}
	if res != nil {
		r.result = *res
	}
	if pid != nil {
		r.provider = *pid
	}
	return r
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.adm.Pool.QueryRow(ctx(), q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func norm(b []byte) string {
	return strings.TrimRight(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
}

// --- inert by default -----------------------------------------------------------

func TestInertWhenTheControlRowIsDisabled(t *testing.T) {
	e := setup(t, nil)
	e.enable()
	d := e.approved() // approval needs the channel enabled
	if _, err := e.own.ControlDisable(ctx(), "email", "owner_cli", "test_disable"); err != nil {
		t.Fatal(err)
	}
	r, err := e.d.RunOnce(ctx())
	if err != nil || r.Code != maildispatch.CodeDisabled {
		t.Fatalf("%+v %v", r, err)
	}
	if e.creds.Load() != 0 || e.smtp.Connections() != 0 || e.imap.Logins() != 0 {
		t.Fatal("a disabled channel read the credential or opened a connection")
	}
	if st := e.row(d.ID).state; st != "approved" {
		t.Fatalf("state %s", st)
	}
}

func TestInertWithoutARealSecret(t *testing.T) {
	e := setup(t, nil)
	e.enable()
	d := e.approved()
	e.d.Creds = func(context.Context) (string, string, error) { e.creds.Add(1); return "", "", ingest.ErrNotConfigured }
	r, err := e.d.RunOnce(ctx())
	if err != nil || r.Code != maildispatch.CodeNotConfigured {
		t.Fatalf("%+v %v", r, err)
	}
	if e.smtp.Connections() != 0 {
		t.Fatal("connected without a credential")
	}
	// S2: the credential is read after the claim, so the row is failed (never
	// left in sending) and the channel is tripped; nothing was sent.
	if row := e.row(d.ID); row.state != "failed" || row.result != "auth_failed" {
		t.Fatalf("row %+v", row)
	}
	if c, _ := e.own.ControlGet(ctx(), "email"); c.Enabled {
		t.Fatal("channel still enabled after a missing credential")
	}
	if r, _ := e.d.RunOnce(ctx()); r.Code != maildispatch.CodeDisabled || e.creds.Load() != 1 {
		t.Fatalf("after trip %+v creds %d", r, e.creds.Load())
	}
}

// S2: an enabled channel with nothing approved does not read the secret.
func TestIdleTickReadsNoCredential(t *testing.T) {
	e := setup(t, nil)
	e.enable()
	if r, err := e.d.RunOnce(ctx()); err != nil || r.Code == maildispatch.CodeSent {
		t.Fatalf("%+v %v", r, err)
	}
	if e.creds.Load() != 0 || e.smtp.Connections() != 0 {
		t.Fatalf("idle tick read the credential (%d) or connected", e.creds.Load())
	}
}

// Round 104 (the owner t299u): there are no quiet hours. An approved row is claimed
// and sent at any hour, including the hours that used to be held (23:00 to 08:00
// Europe/London).
func TestNoQuietHoursAnApprovedRowIsSentAtNight(t *testing.T) {
	e := setup(t, nil)
	e.enable()
	for i, h := range []int{23, 0, 3, 7} {
		d := e.approved()
		hh := h
		e.d.Now = func() time.Time { return time.Date(2026, 12, 1, hh, 30, 0, 0, time.UTC) } // winter: UTC == London
		r, err := e.d.RunOnce(ctx())
		if err != nil || r.Code != maildispatch.CodeSent || r.ID != d.ID {
			t.Fatalf("%02d:30 London: %+v %v", h, r, err)
		}
		if st := e.row(d.ID).state; st != "sent" {
			t.Fatalf("%02d:30 London: state %s", h, st)
		}
		if e.smtp.Data() != i+1 {
			t.Fatalf("%02d:30 London: DATA count %d", h, e.smtp.Data())
		}
	}
}

// --- the send ------------------------------------------------------------------

func TestSendWritesAheadAndSubmitsTheStoredBytesOnce(t *testing.T) {
	e := setup(t, nil)
	e.enable()
	d := e.approved()
	var midAtData string
	// Message-ID is in the outbox before the first SMTP byte (FF-DD-ML-1).
	e.d.SMTP.Fault = func(p string) {
		if p == smtpsend.PointBeforeData {
			midAtData = e.row(d.ID).provider
			if e.row(d.ID).raw == nil {
				t.Error("bytes were not stored before DATA")
			}
		}
	}
	r, err := e.d.RunOnce(ctx())
	if err != nil || r.Code != maildispatch.CodeSent || r.ID != d.ID {
		t.Fatalf("%+v %v", r, err)
	}
	if e.smtp.Data() != 1 {
		t.Fatalf("DATA count %d", e.smtp.Data())
	}
	row := e.row(d.ID)
	if row.state != "sent" || !strings.HasPrefix(row.provider, "<") || midAtData != row.provider {
		t.Fatalf("row %+v / %q", row, midAtData)
	}
	// The bytes on the wire are the bytes in the outbox, and they pass the verifier.
	got := e.smtp.Messages()[0]
	if norm(got) != norm(row.raw) {
		t.Fatalf("submitted bytes differ from the stored bytes:\n%q\n%q", got, row.raw)
	}
	target, _ := json.Marshal(map[string]any{"mode": "new", "from": sender, "to": []string{rcpt}, "cc": []string{}})
	if err := mailcompose.VerifyMIMEFor(row.raw, target, row.provider, d.ID); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !e.smtp.AuthOverTLS() {
		t.Fatal("AUTH was not over TLS")
	}
	if env := e.smtp.Envelopes()[0]; env.From != sender || len(env.To) != 1 || env.To[0] != rcpt {
		t.Fatalf("envelope %+v", env)
	}
	// No server copy appeared, so ours was APPENDed once, same bytes (ICLOUD_APPEND_SENT).
	if e.imap.Appends() != 1 || e.imap.Count(mailfake.Sent) != 1 {
		t.Fatalf("appends %d sent %d", e.imap.Appends(), e.imap.Count(mailfake.Sent))
	}
	// Audit: claimed and provider_ack once each; no body or address anywhere.
	if n := e.count(`SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event IN ('claimed','provider_ack')`, d.ID); n != 2 {
		t.Fatalf("audit rows %d", n)
	}
	if n := e.count(`SELECT count(*) FROM send_audit.events WHERE detail::text ~* $1`, "friend@|FAKE-BODY|example.invalid"); n != 0 {
		t.Fatal("audit carries an address or body")
	}
	// A second pass has nothing to do and sends nothing.
	if r, _ := e.d.RunOnce(ctx()); r.Code != "none" || e.smtp.Data() != 1 {
		t.Fatalf("second pass %+v data %d", r, e.smtp.Data())
	}
}

func TestServerFiledCopySuppressesAppend(t *testing.T) { // FF-DD-ML-4
	e := setup(t, func(o *mailfake.SMTPOptions) {})
	e.enable()
	e.approved()
	// The server files its own copy as soon as it accepts the message.
	e.d.SMTP.Fault = func(p string) {
		if p == smtpsend.PointAfterAck {
			e.imap.Deliver(mailfake.Sent, e.smtp.Messages()[0], time.Now())
		}
	}
	if r, err := e.d.RunOnce(ctx()); err != nil || r.Code != maildispatch.CodeSent {
		t.Fatalf("%+v %v", r, err)
	}
	if e.imap.Appends() != 0 || e.imap.Count(mailfake.Sent) != 1 {
		t.Fatalf("appends %d sent %d", e.imap.Appends(), e.imap.Count(mailfake.Sent))
	}
}

func TestAppendSentOffFilesNothing(t *testing.T) {
	e := setup(t, nil)
	e.d.AppendSent = false
	e.enable()
	e.approved()
	if r, err := e.d.RunOnce(ctx()); err != nil || r.Code != maildispatch.CodeSent {
		t.Fatalf("%+v %v", r, err)
	}
	if e.imap.Appends() != 0 {
		t.Fatal("appended with ICLOUD_APPEND_SENT off")
	}
}

// --- fail closed ---------------------------------------------------------------

// AC6: a kill between the claim and the send produces 0 provider calls.
func TestKillBetweenClaimAndSendMakesNoProviderCall(t *testing.T) {
	for _, point := range []string{maildispatch.PointAfterClaim, maildispatch.PointAfterStore} {
		t.Run(point, func(t *testing.T) {
			e := setup(t, nil)
			e.enable()
			d := e.approved()
			e.d.Fault = func(p string) {
				if p == point {
					if _, err := e.own.ControlDisable(ctx(), "email", "owner_cli", "test_kill"); err != nil {
						t.Error(err)
					}
				}
			}
			r, err := e.d.RunOnce(ctx())
			if err != nil || r.Code != maildispatch.CodeFailed {
				t.Fatalf("%+v %v", r, err)
			}
			if e.smtp.Connections() != 0 || e.smtp.Data() != 0 {
				t.Fatalf("provider reached: conns %d data %d", e.smtp.Connections(), e.smtp.Data())
			}
			if row := e.row(d.ID); row.state != "failed" || row.result != "channel_disabled" {
				t.Fatalf("row %+v", row)
			}
		})
	}
}

// Rendering or verification fails: never sent.
func TestUnrenderableTargetIsNeverSent(t *testing.T) {
	e := setup(t, nil)
	e.enable()
	e.n++
	target, _ := json.Marshal(map[string]any{"mode": "new", "from": sender, "to": []string{"not an address"}, "cc": []string{}})
	pl, _ := json.Marshal(map[string]any{"subject": "s", "body_text": "b"})
	d, err := e.mcp.CreateDraft(ctx(), "grokbot-drafter", "bad-target", "email", "email_new", "A", target, pl, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := testutil.ApproveTokenForTest(t, e.mcp, d.ID, d.ContentSHA256, "owner-approver"); err != nil || !r.OK {
		t.Fatal(r, err)
	}
	r, err := e.d.RunOnce(ctx())
	if err != nil || r.Code != maildispatch.CodeFailed {
		t.Fatalf("%+v %v", r, err)
	}
	if e.smtp.Connections() != 0 {
		t.Fatal("connected for an unrenderable message")
	}
	if row := e.row(d.ID); row.state != "failed" || row.result != "render_failed" || row.raw != nil {
		t.Fatalf("row %+v", row)
	}
}

// AC5: an SMTP auth failure opens the shared breaker and trips the channel.
type countBreaker struct {
	rejected, accepted int
	inner              maildispatch.Breaker
}

func (b *countBreaker) BreakerOpen() (bool, time.Duration)          { return b.inner.BreakerOpen() }
func (b *countBreaker) SMTPAllow(u, p string) (bool, time.Duration) { return b.inner.SMTPAllow(u, p) }
func (b *countBreaker) SMTPRejected(u, p string)                    { b.rejected++; b.inner.SMTPRejected(u, p) }
func (b *countBreaker) SMTPAccepted()                               { b.accepted++; b.inner.SMTPAccepted() }

func TestAuthFailureCountsOnTheBreakerAndTripsTheChannel(t *testing.T) {
	e := setup(t, func(o *mailfake.SMTPOptions) { o.RejectAuth = true })
	cb := &countBreaker{inner: e.src}
	e.d.Breaker = cb
	e.enable()
	d := e.approved()
	r, err := e.d.RunOnce(ctx())
	if err != nil || r.Code != maildispatch.CodeFailed {
		t.Fatalf("%+v %v", r, err)
	}
	if cb.rejected != 1 || e.smtp.Data() != 0 {
		t.Fatalf("rejected %d data %d", cb.rejected, e.smtp.Data())
	}
	if row := e.row(d.ID); row.state != "failed" || row.result != "auth_failed" {
		t.Fatalf("row %+v", row)
	}
	c, err := e.own.ControlGet(ctx(), "email")
	if err != nil || c.Enabled || c.TrippedCode != "auth_failed" {
		t.Fatalf("control %+v %v", c, err)
	}
	// And the next pass does nothing (disabled).
	if r, _ := e.d.RunOnce(ctx()); r.Code != maildispatch.CodeDisabled {
		t.Fatalf("after trip %+v", r)
	}
}

func TestTLSFailureTripsTheChannel(t *testing.T) {
	e := setup(t, func(o *mailfake.SMTPOptions) { o.NoSTARTTLS = true })
	e.enable()
	d := e.approved()
	if r, err := e.d.RunOnce(ctx()); err != nil || r.Code != maildispatch.CodeFailed {
		t.Fatalf("%+v %v", r, err)
	}
	if e.smtp.AuthTries() != 0 || e.smtp.Data() != 0 {
		t.Fatal("a credential or a message was sent without STARTTLS")
	}
	if row := e.row(d.ID); row.result != "tls_failure" {
		t.Fatalf("row %+v", row)
	}
	if c, _ := e.own.ControlGet(ctx(), "email"); c.Enabled || c.TrippedCode != "tls_failure" {
		t.Fatalf("control %+v", c)
	}
}

func TestSharedBreakerClosedMeansNothingIsClaimed(t *testing.T) {
	e := setup(t, nil)
	e.enable()
	d := e.approved()
	// Three rejected SMTP logins (any mix of IMAP and SMTP) open the breaker.
	for i := 0; i < 3; i++ {
		e.src.SMTPRejected(sender, "stale-password-that-was-rejected")
	}
	if r, err := e.d.RunOnce(ctx()); err != nil || r.Code != maildispatch.CodeBreakerOpen {
		t.Fatalf("%+v %v", r, err)
	}
	if e.creds.Load() != 0 || e.smtp.Connections() != 0 || e.row(d.ID).state != "approved" {
		t.Fatal("breaker open but a claim or connection happened")
	}
}

func TestRecipientRefusalIsFailedNotUnknown(t *testing.T) {
	e := setup(t, func(o *mailfake.SMTPOptions) { o.RejectRcpt = 550 })
	e.enable()
	d := e.approved()
	if r, _ := e.d.RunOnce(ctx()); r.Code != maildispatch.CodeFailed {
		t.Fatalf("%+v", r)
	}
	if row := e.row(d.ID); row.state != "failed" || row.result != "smtp_5xx" || e.smtp.Data() != 0 {
		t.Fatalf("row %+v data %d", row, e.smtp.Data())
	}
}

// --- AC3: DATA count under every injected crash ----------------------------------

type crash struct{ point string }

func (e *env) runCrashing(point string) {
	e.t.Helper()
	fault := func(p string) {
		if p == point {
			panic(crash{p})
		}
	}
	e.d.Fault = fault
	e.d.SMTP.Fault = fault
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(crash); !ok {
					panic(r)
				}
			}
		}()
		_, _ = e.d.RunOnce(ctx())
	}()
	e.d.Fault, e.d.SMTP.Fault = nil, nil
}

// expire makes the lease of every sending row lapse, as it would after a real
// crash and a restart.
func (e *env) expireLease() {
	e.t.Helper()
	tx, err := e.adm.Pool.Begin(ctx())
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx()) }()
	for _, q := range []string{`SET LOCAL session_replication_role = replica`,
		`UPDATE outbox.items SET lease_until = now() - interval '1 minute' WHERE state = 'sending'`} {
		if _, err := tx.Exec(ctx(), q); err != nil {
			e.t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx()); err != nil {
		e.t.Fatal(err)
	}
}

func TestSMTPDataCountIsNeverMoreThanOneUnderAnyCrash(t *testing.T) {
	points := []struct {
		name     string
		wantData int
	}{
		{maildispatch.PointAfterClaim, 0}, {maildispatch.PointAfterStore, 0}, {maildispatch.PointBeforeSend, 0},
		{smtpsend.PointBeforeData, 0}, {smtpsend.PointAfterBody, 1}, {smtpsend.PointAfterAck, 1},
		{maildispatch.PointAfterSMTP, 1}, {maildispatch.PointAfterMark, 1},
	}
	for _, p := range points {
		t.Run(p.name, func(t *testing.T) {
			e := setup(t, nil)
			e.enable()
			d := e.approved()
			e.runCrashing(p.name)
			if e.smtp.Data() != p.wantData {
				t.Fatalf("DATA count after the crash = %d, want %d", e.smtp.Data(), p.wantData)
			}
			// Restart: a new process reaps the lease and reconciles, then runs again.
			e.expireLease()
			e.d.Creds = func(context.Context) (string, string, error) { return sender, smtpPass, nil }
			if _, _, err := e.d.Reconcile(ctx()); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 3; i++ {
				if _, err := e.d.RunOnce(ctx()); err != nil {
					t.Fatal(err)
				}
			}
			if got := e.smtp.Data(); got != p.wantData {
				t.Fatalf("DATA count after restart = %d, want %d: the message was sent again", got, p.wantData)
			}
			st := e.row(d.ID).state
			if p.name == maildispatch.PointAfterMark {
				if st != "sent" {
					t.Fatalf("state %s", st)
				}
				return
			}
			if st != "unknown" {
				t.Fatalf("state %s, want unknown (never retried, never failed without proof)", st)
			}
		})
	}
}

// FF-DD-ML-6: a crash between 250 and the mark resolves from the Sent folder,
// never from a second send.
func TestUnknownResolvesToSentOnlyWhenTheSentFolderHoldsTheMessage(t *testing.T) {
	for _, filed := range []bool{true, false} {
		t.Run(fmt.Sprintf("server_filed_copy=%v", filed), func(t *testing.T) {
			e := setup(t, nil)
			e.enable()
			d := e.approved()
			e.d.SMTP.Fault = func(p string) {
				if p == smtpsend.PointAfterAck && filed {
					e.imap.Deliver(mailfake.Sent, e.smtp.Messages()[0], time.Now())
				}
			}
			e.runCrashingAfterSMTP()
			e.expireLease()
			resolved, appended, err := e.d.Reconcile(ctx())
			if err != nil {
				t.Fatal(err)
			}
			st := e.row(d.ID).state
			switch {
			case filed && (st != "sent" || resolved != 1):
				t.Fatalf("filed copy: state %s resolved %d", st, resolved)
			case !filed && (st != "unknown" || resolved != 0 || appended != 0):
				t.Fatalf("no copy: state %s resolved %d appended %d (must not fabricate a Sent copy)", st, resolved, appended)
			}
			if e.smtp.Data() != 1 || e.imap.Appends() != 0 {
				t.Fatalf("data %d appends %d", e.smtp.Data(), e.imap.Appends())
			}
		})
	}
}

func (e *env) runCrashingAfterSMTP() {
	prev := e.d.SMTP.Fault
	e.d.Fault = func(p string) {
		if p == maildispatch.PointAfterSMTP {
			panic(crash{p})
		}
	}
	e.d.SMTP.Fault = prev
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(crash); !ok {
					panic(r)
				}
			}
		}()
		_, _ = e.d.RunOnce(ctx())
	}()
	e.d.Fault = nil
}

// A sent row whose copy never appeared gets the stored bytes APPENDed once.
func TestReconcileAppendsAMissingCopyOnceForASentRow(t *testing.T) {
	e := setup(t, nil)
	e.enable()
	d := e.approved()
	e.runCrashing(maildispatch.PointAfterMark)
	if e.imap.Appends() != 0 {
		t.Fatal("setup")
	}
	for i := 0; i < 2; i++ {
		if _, _, err := e.d.Reconcile(ctx()); err != nil {
			t.Fatal(err)
		}
	}
	// The first pass appended; the second finds it (no linked raw yet, but the
	// folder holds the Message-ID) and appends nothing.
	if e.imap.Appends() != 1 {
		t.Fatalf("appends %d", e.imap.Appends())
	}
	if norm(e.imap.Raw(mailfake.Sent, 1)) != norm(e.row(d.ID).raw) {
		t.Fatal("appended bytes differ from the submitted bytes")
	}
}

// Nothing the dispatcher logs may carry an address, a body or the password.
func TestLogsCarryNoAddressBodyOrSecret(t *testing.T) {
	cap := testutil.CaptureLogs(t)
	e := setup(t, func(o *mailfake.SMTPOptions) { o.RejectRcpt = 550 })
	e.enable()
	e.approved()
	_, _ = e.d.RunOnce(ctx())
	e.runCrashing(maildispatch.PointAfterClaim)
	testutil.AssertNoIdentifiers(t, "dispatcher logs", cap.String(), rcpt, sender, bodyText, subjectTx, smtpPass, "example.invalid")
}

func TestStoredBytesAreImmutable(t *testing.T) {
	e := setup(t, nil)
	e.enable()
	d := e.approved()
	if r, err := e.d.RunOnce(ctx()); err != nil || r.Code != maildispatch.CodeSent {
		t.Fatal(r, err)
	}
	if ok, err := e.disp.StoreRawMIME(ctx(), d.ID, bytes.Repeat([]byte("x"), 10)); err != nil || ok {
		t.Fatalf("stored again: %v %v", ok, err)
	}
}

// BUI-29: if the claimed row is no longer in 'sending' when the pre-send
// row-locked re-check runs (after StoreRawMIME, right before SMTP), no SMTP
// byte is sent, the outcome is logged as dispatch_recheck_<state>, and the row
// is not overwritten.
func TestBUI29_DispatchRecheckAbortsSMTPWhenStateNotSending(t *testing.T) {
	e := setup(t, nil)
	e.enable()
	d := e.approved()
	logs := testutil.CaptureLogs(t)
	e.d.Fault = func(point string) {
		if point != maildispatch.PointAfterStore {
			return
		}
		tx, err := e.adm.Pool.Begin(ctx())
		if err != nil {
			t.Fatalf("begin replica tx: %v", err)
		}
		if _, err := tx.Exec(ctx(), `SET LOCAL session_replication_role = replica`); err != nil {
			_ = tx.Rollback(ctx())
			t.Fatalf("replica: %v", err)
		}
		if _, err := tx.Exec(ctx(), `UPDATE outbox.items SET state = 'cancelled' WHERE id = $1::uuid`, d.ID); err != nil {
			_ = tx.Rollback(ctx())
			t.Fatalf("set cancelled: %v", err)
		}
		if err := tx.Commit(ctx()); err != nil {
			t.Fatalf("commit replica tx: %v", err)
		}
	}
	res, err := e.d.RunOnce(ctx())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if res.Code != "dispatch_recheck_cancelled" || res.ID != d.ID {
		t.Fatalf("RunOnce result = %+v, want code=dispatch_recheck_cancelled id=%s", res, d.ID)
	}
	if e.smtp.Data() != 0 {
		t.Fatalf("SMTP DATA count = %d, want 0 (no SMTP byte sent)", e.smtp.Data())
	}
	if got := e.row(d.ID).state; got != "cancelled" {
		t.Fatalf("row state = %q, want cancelled", got)
	}
	text := logs.String()
	if !strings.Contains(text, "dispatch_recheck_cancelled") {
		t.Fatalf("logs missing dispatch_recheck_cancelled: %s", text)
	}
	testutil.AssertNoIdentifiers(t, "recheck log", text, rcpt, sender, bodyText, subjectTx, smtpPass, "example.invalid")
}
