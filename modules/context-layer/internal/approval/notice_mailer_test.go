package approval_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/approvalmail"
	"github.com/example-org/ai-context-layer/internal/mailfake"
	"github.com/example-org/ai-context-layer/internal/noticeto"
	"github.com/example-org/ai-context-layer/internal/smtpsend"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// R post-send notice mailer (migration 038). Everything is fake: example.invalid sender
// addresses and the in-process mailfake SMTP server. Nothing is sent anywhere real. The
// recipient is the allowlisted notice address (Round 80), the only To the mailer accepts.

const (
	noticeTo   = noticeto.Address
	noticeFrom = "notices@example.invalid"
	noticeHost = "smtp.example.invalid"
	noticeUser = "notices@example.invalid"
	noticePass = "fake-notice-password"
)

func (e *env) smtp() (*mailfake.SMTPServer, smtpsend.Config) {
	e.t.Helper()
	ca, err := mailfake.NewCA(noticeHost)
	if err != nil {
		e.t.Fatal(err)
	}
	s, err := mailfake.StartSMTP(mailfake.SMTPOptions{CA: ca, Username: noticeUser, Password: noticePass})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(s.Close)
	return s, smtpsend.Config{Host: noticeHost, Addr: s.Addr(), RootCAs: ca.Pool, Timeout: 5 * time.Second, EHLO: "[203.0.113.10]"}
}

func (e *env) mailer(cfg smtpsend.Config, mutate func(*approvalmail.Config)) *approvalmail.Mailer {
	c := approvalmail.Config{
		Enabled: true, To: noticeTo, From: noticeFrom, SMTP: cfg,
		Creds:       smtpsend.Creds{Username: noticeUser, Password: noticePass},
		MaxAttempts: 4, Sleep: func(context.Context, time.Duration) {},
	}
	if mutate != nil {
		mutate(&c)
	}
	return approvalmail.New(e.approval, c)
}

// rSent runs one R draft to the claim (which queues its notice) and returns its id.
func (e *env) rSent(body, mid string) store.OutboxDraft {
	e.t.Helper()
	d, l, err := e.rRequest(body)
	if err != nil {
		e.t.Fatal(err)
	}
	if c, cd := e.tap(l, l.nonce); c != 200 {
		e.t.Fatalf("tap %d %s", c, cd)
	}
	e.replica(`UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE draft_id = '` + d.ID + `'::uuid`)
	c, err := e.dispatch.OutboxClaim(bg(), "email", mid, 5*time.Minute)
	if err != nil || c.Code != "ok" || c.ID != d.ID {
		e.t.Fatalf("claim: %+v %v", c, err)
	}
	return d
}

func (e *env) setItemState(id, state string) {
	e.t.Helper()
	e.replica(`UPDATE outbox.items SET state = '` + state + `' WHERE id = '` + id + `'::uuid`)
}

func (e *env) queued() int {
	return e.count(`SELECT count(*) FROM outbox.send_notices WHERE state = 'queued'`)
}

func TestNoticeMailer_SendsOnceAndMarksUnconfirmed(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	e := newEnv(t)
	e.openR()
	srv, cfg := e.smtp()
	d := e.rSent("first R body "+"secret-body-text", "mid-00000101@example.invalid")
	m := e.mailer(cfg, nil)
	// The send is still in flight: the notice waits rather than saying "sent" or "not sent".
	if n := m.Tick(bg()); n != 0 || srv.Data() != 0 || e.queued() != 1 {
		t.Fatalf("in flight: sent %d data %d queued %d", n, srv.Data(), e.queued())
	}
	e.setItemState(d.ID, "sent")
	if n := m.Tick(bg()); n != 1 {
		t.Fatalf("first tick sent %d", n)
	}
	if srv.Data() != 1 || e.queued() != 0 {
		t.Fatalf("data %d queued %d", srv.Data(), e.queued())
	}
	raw := string(srv.Messages()[0])
	env := srv.Envelopes()[0]
	if len(env.To) != 1 || !strings.Contains(env.To[0], noticeTo) {
		t.Errorf("envelope %+v", env)
	}
	hp := e.canonHashSQL(d)[:8]
	var toAddr string
	e.scan(`SELECT target->'to'->>0 FROM outbox.items WHERE id = $1::uuid`, d.ID, &toAddr)
	if len(env.From) == 0 || env.From != noticeFrom {
		t.Errorf("envelope MAIL FROM %q, want the bare address", env.From)
	}
	// Round 76: From carries the display name; no X- header; EHLO is the address literal.
	if !strings.HasPrefix(raw, "From: Context Owner <"+noticeFrom+">\r\n") {
		t.Errorf("From header: %q", strings.SplitN(raw, "\r\n", 2)[0])
	}
	if head, _, _ := strings.Cut(raw, "\r\n\r\n"); strings.Contains("\r\n"+strings.ToLower(head), "\r\nx-") {
		t.Error("notice carries an X- header")
	}
	for _, n := range srv.EHLONames() {
		if n != "[203.0.113.10]" {
			t.Errorf("EHLO %q", n)
		}
	}
	// The identifiable notice subject and body are kept (not naturalized).
	for _, want := range []string{"Subject: A email message was sent as you (" + e.canonHashSQL(d)[:8] + "): sent",
		"This is the post-send notice for a card-tap (Option R) approval"} {
		if !strings.Contains(strings.ReplaceAll(raw, "=\r\n", ""), want) {
			t.Errorf("notice lacks %q", want)
		}
	}
	for _, want := range []string{"To: " + noticeTo, "Channel: email", hp, "State: sent", "Message-ID: <notice-",
		"Recipient(s) To: " + toAddr, "Subject: Complaint"} {
		if !strings.Contains(raw, want) {
			t.Errorf("notice lacks %q", want)
		}
	}
	// The recipient and subject are there; the body, the names in it and the draft's Message-ID
	// (the claim's provider id) are not.
	for _, bad := range []string{"secret-body-text", "first R body", "mid-0000", "Dear Sir"} {
		if strings.Contains(raw, bad) {
			t.Errorf("notice carries %q", bad)
		}
	}
	// A second tick, and a second mailer, send nothing more.
	if n := m.Tick(bg()); n != 0 {
		t.Errorf("second tick sent %d", n)
	}
	if n := e.mailer(cfg, nil).Tick(bg()); n != 0 || srv.Data() != 1 {
		t.Errorf("second mailer sent %d, data %d", n, srv.Data())
	}
	if s := logs.String(); strings.Contains(s, "example.invalid") || strings.Contains(s, noticeTo) || strings.Contains(s, "Complaint") || strings.Contains(s, noticePass) {
		t.Errorf("logs carry an address, subject or password: %s", s)
	}
	// 044: an SMTP 250 is accepted for submission, delivery unconfirmed. The row is
	// 'unconfirmed' (never 'sent'), with exactly one notice_unconfirmed / smtp_accepted audit row
	// and no notice_sent, and nothing in it names a recipient or subject.
	var rowState string
	e.scan(`SELECT state FROM outbox.send_notices WHERE draft_id = $1::uuid`, d.ID, &rowState)
	if rowState != "unconfirmed" {
		t.Errorf("notice row state = %q, want unconfirmed", rowState)
	}
	if n := e.count(`SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'notice_unconfirmed' AND actor_class = 'approval_service'`, d.ID); n != 1 {
		t.Errorf("notice_unconfirmed audit rows = %d, want 1", n)
	}
	if n := e.count(`SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'notice_sent'`, d.ID); n != 0 {
		t.Errorf("notice_sent audit rows = %d, want 0", n)
	}
	var detail string
	e.scan(`SELECT detail::text FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'notice_unconfirmed'`, d.ID, &detail)
	if strings.Contains(detail, "example.invalid") || strings.Contains(detail, "Complaint") || !strings.Contains(detail, `"smtp_accepted"`) {
		t.Errorf("audit detail: %s", detail)
	}
	if res, err := e.owner.AuditVerify(bg(), nil); err != nil || !res.OK {
		t.Errorf("audit chain after notice_unconfirmed: %+v %v", res, err)
	}
	if s := logs.String(); !strings.Contains(s, "approval.notice.smtp_accepted") || strings.Contains(s, "delivered") {
		t.Errorf("logs must say smtp_accepted and never delivered: %s", s)
	}
	// A direct second mark is a no-op and appends nothing.
	if ns, _ := e.approval.NoticePending(bg(), 10); len(ns) != 0 {
		t.Errorf("still pending: %d", len(ns))
	}
}

// R on with P off: the mailer needs only the context_approval store, never the HTTP server.
func TestNoticeMailer_RunsWithPOff(t *testing.T) {
	e := newEnv(t)
	e.openR()
	srv, cfg := e.smtp()
	d := e.rSent("body", "mid-00000107@example.invalid")
	e.srv.Enabled = false // the HTTP surface is off; the mailer never touches it
	e.setItemState(d.ID, "sent")
	if n := e.mailer(cfg, nil).Tick(bg()); n != 1 || srv.Data() != 1 {
		t.Fatalf("P off: sent %d data %d", n, srv.Data())
	}
}

// fakeQueue serves fixed notices and records marks, so shapes the database never produces
// (a WhatsApp notice, a target with no recipient) can be exercised.
type fakeQueue struct {
	ns    []store.Notice
	marks []string
}

func (q *fakeQueue) NoticePending(context.Context, int) ([]store.Notice, error) { return q.ns, nil }
func (q *fakeQueue) NoticeMarkUnconfirmed(_ context.Context, id string) (bool, error) {
	q.marks = append(q.marks, id)
	return true, nil
}

func fakeMailer(t *testing.T, q approvalmail.Queue) (*approvalmail.Mailer, *[]string) {
	t.Helper()
	var sent []string
	return approvalmail.New(q, approvalmail.Config{
		Enabled: true, To: noticeTo, From: noticeFrom, MaxAttempts: 1, Sleep: func(context.Context, time.Duration) {},
		EHLO:  "[203.0.113.10]",
		Creds: smtpsend.Creds{Username: noticeUser, Password: noticePass},
		Send: func(_ context.Context, _ smtpsend.Config, _ smtpsend.Creds, _ string, _ []string, raw []byte) error {
			sent = append(sent, string(raw))
			return nil
		},
	}), &sent
}

const noticeUUID = "11111111-2222-3333-4444-555555555555"

func waNotice(target string) store.Notice {
	return store.Notice{ID: noticeUUID, DraftID: noticeUUID, Channel: "whatsapp", HashPrefix: "abcdef01",
		Target: json.RawMessage(target), QueuedAt: time.Unix(1700000000, 0), ItemState: "sent"}
}

func TestNoticeMailer_WhatsAppCarriesTheHandleNotTheBody(t *testing.T) {
	q := &fakeQueue{ns: []store.Notice{waNotice(`{"chat_jid":"15550100123@s.whatsapp.net","is_group":false,"handle":"15550100123@s.whatsapp.net","text":"secret-body-text"}`)}}
	m, sent := fakeMailer(t, q)
	if n := m.Tick(bg()); n != 1 || len(*sent) != 1 {
		t.Fatalf("sent %d", n)
	}
	raw := (*sent)[0]
	for _, want := range []string{"Channel: whatsapp", "Recipient: 15550100123@s.whatsapp.net", "abcdef01", "State: sent"} {
		if !strings.Contains(raw, want) {
			t.Errorf("notice lacks %q", want)
		}
	}
	if strings.Contains(raw, "secret-body-text") {
		t.Error("notice carries a body")
	}
	// chat_jid alone is enough.
	q2 := &fakeQueue{ns: []store.Notice{waNotice(`{"chat_jid":"120363000000000000@g.us"}`)}}
	m2, sent2 := fakeMailer(t, q2)
	if n := m2.Tick(bg()); n != 1 || !strings.Contains((*sent2)[0], "Recipient: 120363000000000000@g.us") {
		t.Fatal("chat_jid fallback")
	}
}

// An email subject is carried even when it is not ASCII, and an unreadable target, no
// recipient, no handle or no subject sends nothing, leaves the row queued and logs a reason that
// is not an address or text.
func TestNoticeMailer_FailsClosedOnAnUnreadableTarget(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	em := func(target, subject string) store.Notice {
		n := waNotice(target)
		n.Channel, n.Subject = "email", subject
		return n
	}
	for name, n := range map[string]store.Notice{
		"email no recipient": em(`{"to":[],"cc":[]}`, "Complaint"),
		"email bad address":  em(`{"to":["a@example.invalid\r\nBcc: x@example.invalid"]}`, "Complaint"),
		"email bad cc":       em(`{"to":["a@example.invalid"],"cc":["not an address"]}`, "Complaint"),
		"email bad bcc":      em(`{"to":["a@example.invalid"],"bcc":["not an address"]}`, "Complaint"),
		"email no subject":   em(`{"to":["a@example.invalid"]}`, ""),
		"email crlf subject": em(`{"to":["a@example.invalid"]}`, "x\r\nBcc: y@example.invalid"),
		"email bad json":     em(`[1,2`, "Complaint"),
		"wa no handle":       waNotice(`{"is_group":false}`),
		"wa bad handle":      waNotice(`{"handle":"4477 009\r\n@s.whatsapp.net"}`),
	} {
		q := &fakeQueue{ns: []store.Notice{n}}
		m, sent := fakeMailer(t, q)
		if got := m.Tick(bg()); got != 0 || len(*sent) != 0 || len(q.marks) != 0 {
			t.Errorf("%s: sent %d marks %d", name, got, len(q.marks))
		}
	}
	s := logs.String()
	if !strings.Contains(s, "approval.notice.send_failed") {
		t.Error("no alert")
	}
	for _, bad := range []string{"example.invalid", "whatsapp.net", "Bcc", "Complaint"} {
		if strings.Contains(s, bad) {
			t.Errorf("logs carry %q: %s", bad, s)
		}
	}
	// And the good email shape sends, with a non-ASCII subject intact.
	q := &fakeQueue{ns: []store.Notice{em(`{"to":["a@example.invalid"],"cc":["b@example.invalid"]}`, "Réclamation")}}
	m, sent := fakeMailer(t, q)
	if n := m.Tick(bg()); n != 1 || !strings.Contains((*sent)[0], "Recipient(s) Cc: b@example.invalid") {
		t.Fatalf("good shape: %d", n)
	}
}

// Security Reviewer 71-r1: the notice must name Bcc recipients too, never the body, before R is enabled.
// MCP still refuses creating a Bcc draft; this exercises a target that already has bcc.
func TestNoticeMailer_CarriesBccAndNeverTheBody(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	q := &fakeQueue{ns: []store.Notice{{
		ID: noticeUUID, DraftID: noticeUUID, Channel: "email", HashPrefix: "abcdef01",
		Subject: "Complaint", ItemState: "sent", QueuedAt: time.Unix(1700000000, 0),
		Target: json.RawMessage(`{"to":["to@example.invalid"],"cc":["cc@example.invalid"],"bcc":["bcc@example.invalid"],"body_text":"secret-body-text"}`),
	}}}
	m, sent := fakeMailer(t, q)
	if n := m.Tick(bg()); n != 1 || len(*sent) != 1 {
		t.Fatalf("sent %d", n)
	}
	raw := (*sent)[0]
	for _, want := range []string{
		"Recipient(s) To: to@example.invalid",
		"Recipient(s) Cc: cc@example.invalid",
		"Recipient(s) Bcc: bcc@example.invalid",
		"Subject: Complaint",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("notice lacks %q", want)
		}
	}
	if strings.Contains(raw, "secret-body-text") {
		t.Error("notice carries a body")
	}
	if s := logs.String(); strings.Contains(s, "example.invalid") || strings.Contains(s, "Complaint") || strings.Contains(s, "secret-body-text") {
		t.Errorf("logs carry an address, subject or body: %s", s)
	}
}

func TestNoticeMailer_NotSentStateIsStated(t *testing.T) {
	e := newEnv(t)
	e.openR()
	srv, cfg := e.smtp()
	d := e.rSent("body", "mid-00000102@example.invalid")
	e.setItemState(d.ID, "failed")
	if n := e.mailer(cfg, nil).Tick(bg()); n != 1 {
		t.Fatal("not sent")
	}
	if !strings.Contains(string(srv.Messages()[0]), "State: NOT sent") {
		t.Error("a refused draft was reported as sent")
	}
}

func TestNoticeMailer_RetriesWithBackoffThenSucceeds(t *testing.T) {
	e := newEnv(t)
	e.openR()
	srv, cfg := e.smtp()
	d := e.rSent("body", "mid-00000103@example.invalid")
	e.setItemState(d.ID, "sent")
	var sleeps []time.Duration
	calls := 0
	m := e.mailer(cfg, func(c *approvalmail.Config) {
		c.Sleep = func(_ context.Context, d time.Duration) { sleeps = append(sleeps, d) }
		c.Send = func(ctx context.Context, cf smtpsend.Config, cr smtpsend.Creds, from string, rc []string, raw []byte) error {
			calls++
			if calls <= 2 {
				return &smtpsend.Error{Kind: smtpsend.KindConn, Phase: "connect", Definite: true}
			}
			return smtpsend.Send(ctx, cf, cr, from, rc, raw)
		}
	})
	if n := m.Tick(bg()); n != 1 || calls != 3 || srv.Data() != 1 {
		t.Fatalf("sent %d calls %d data %d", n, calls, srv.Data())
	}
	if len(sleeps) != 2 || sleeps[0] != time.Second || sleeps[1] != 2*time.Second {
		t.Errorf("backoff %v", sleeps)
	}
}

func TestNoticeMailer_LastingFailureAlertsAndStaysQueued(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	e := newEnv(t)
	e.openR()
	_, cfg := e.smtp()
	d := e.rSent("body", "mid-00000104@example.invalid")
	e.setItemState(d.ID, "sent")
	m := e.mailer(cfg, func(c *approvalmail.Config) {
		c.Send = func(context.Context, smtpsend.Config, smtpsend.Creds, string, []string, []byte) error {
			return &smtpsend.Error{Kind: smtpsend.KindTLS, Phase: "tls", Definite: true}
		}
	})
	if n := m.Tick(bg()); n != 0 {
		t.Fatal("sent")
	}
	s := logs.String()
	if !strings.Contains(s, "approval.notice.send_failed") || !strings.Contains(s, `"level":"ERROR"`) {
		t.Errorf("no alert: %s", s)
	}
	if strings.Contains(s, "example.invalid") || strings.Contains(s, noticePass) {
		t.Errorf("alert carries an address or password: %s", s)
	}
	if e.queued() != 1 {
		t.Fatal("the notice left the queue")
	}
}

func TestNoticeMailer_MissingRecipientFailsClosed(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	e := newEnv(t)
	e.openR()
	srv, cfg := e.smtp()
	d := e.rSent("body", "mid-00000105@example.invalid")
	e.setItemState(d.ID, "sent")
	// Round 80: only the exact allowlisted address; the iCloud sender, lists, display names,
	// other case, padding and header injection are all refused, and the row stays queued.
	for _, to := range []string{"", "not an address", "a@example.invalid\r\nBcc: x@example.invalid",
		"owner@example.com", noticeFrom, "owner-notice@example.invalid", strings.ToUpper(noticeTo), " " + noticeTo, noticeTo + " ",
		noticeTo + ",owner@example.com", "the owner <" + noticeTo + ">", "<" + noticeTo + ">", noticeTo + "\r\nBcc: x@example.invalid"} {
		m := e.mailer(cfg, func(c *approvalmail.Config) { c.To = to })
		if n := m.Tick(bg()); n != 0 || srv.Data() != 0 || e.queued() != 1 {
			t.Fatalf("to=%q sent %d data %d queued %d", to, n, srv.Data(), e.queued())
		}
	}
	if !strings.Contains(logs.String(), "approval.notice.send_failed") {
		t.Error("no alert for a missing recipient")
	}
	if s := logs.String(); !strings.Contains(s, "recipient_not_allowed") || strings.Contains(s, "icloud") || strings.Contains(s, noticeTo) {
		t.Errorf("refusal log: want the reason code and no address: %s", s)
	}
	// And the queued notice blocks the next R send (below).
}

func TestNoticeMailer_FlagOffSendsNothing(t *testing.T) {
	e := newEnv(t)
	e.openR()
	srv, cfg := e.smtp()
	d := e.rSent("body", "mid-00000106@example.invalid")
	e.setItemState(d.ID, "sent")
	m := e.mailer(cfg, func(c *approvalmail.Config) { c.Enabled = false })
	if n := m.Tick(bg()); n != 0 || srv.Data() != 0 || srv.Connections() != 0 || e.queued() != 1 {
		t.Fatalf("flag off: sent %d data %d conns %d", n, srv.Data(), srv.Connections())
	}
}

// A queued notice blocks the next R claim with a distinct code and changes nothing about the
// waiting draft; after mark_sent the next R claim goes through. A P claim is never blocked.
func TestNoticeUnsentBlocksTheNextRClaim(t *testing.T) {
	e := ready0(t)
	d1 := e.rSent("one", "mid-00000111@example.invalid")
	// A second R draft, fully approved and past its hold.
	d2, l2, err := e.rRequest("two")
	if err != nil {
		t.Fatal(err)
	}
	if c, cd := e.tap(l2, l2.nonce); c != 200 {
		t.Fatalf("tap %d %s", c, cd)
	}
	e.replica(`UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE draft_id = '` + d2.ID + `'::uuid`)
	c, err := e.dispatch.OutboxClaim(bg(), "email", "mid-00000112@example.invalid", 5*time.Minute)
	if err != nil || c.Code != "notice_unsent" || c.ID != "" {
		t.Fatalf("claim with a queued notice: %+v %v", c, err)
	}
	if e.state(d2.ID) != "approved" || e.count(`SELECT count(*) FROM outbox.approvals WHERE draft_id = $1::uuid AND consumed_at IS NULL`, d2.ID) != 1 {
		t.Fatal("the waiting draft was cancelled or its approval consumed")
	}
	// A P draft (class A; migration 063 restricts P claims to A/F) is not blocked.
	dp, lp := e.fresh("A", complaintBody)
	if w := e.approve(lp, e.auth, testutil.Tweak{}); w.Code != 200 {
		t.Fatalf("P approve: %d %s", w.Code, w.Body.String())
	}
	cp, err := e.dispatch.OutboxClaim(bg(), "email", "mid-00000113@example.invalid", 5*time.Minute)
	if err != nil || cp.Code != "ok" || cp.ID != dp.ID {
		t.Fatalf("P claim while a notice is queued: %+v %v", cp, err)
	}
	// Still blocked for R.
	if c, _ := e.dispatch.OutboxClaim(bg(), "email", "mid-00000114@example.invalid", 5*time.Minute); c.Code != "notice_unsent" {
		t.Fatalf("still queued: %+v", c)
	}
	// No bot role can lift it.
	for name, st := range map[string]*store.Store{"mcp": e.mcp, "dispatcher": e.dispatch, "retention": e.retention} {
		if ok, err := st.NoticeMarkUnconfirmed(bg(), "00000000-0000-0000-0000-000000000000"); err == nil || ok {
			t.Errorf("%s could call notice_mark_unconfirmed", name)
		}
	}
	// The mailer's mark clears it.
	ns, err := e.approval.NoticePending(bg(), 10)
	if err != nil || len(ns) < 1 {
		t.Fatalf("pending %v %v", ns, err)
	}
	for _, n := range ns {
		if ok, err := e.approval.NoticeMarkUnconfirmed(bg(), n.ID); err != nil || !ok {
			t.Fatalf("mark: %v %v", ok, err)
		}
	}
	if ok, _ := e.approval.NoticeMarkUnconfirmed(bg(), ns[0].ID); ok {
		t.Error("a second mark succeeded")
	}
	_ = d1
	c, err = e.dispatch.OutboxClaim(bg(), "email", "mid-00000115@example.invalid", 5*time.Minute)
	if err != nil || c.Code != "ok" || c.ID != d2.ID {
		t.Fatalf("claim after the notice was sent: %+v %v", c, err)
	}
}

func ready0(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.openR()
	e.enrol(e.auth)
	return e
}

// Grant matrix: no login role has a table privilege on send_notices, update and delete
// attempts fail, and only context_approval can run the two notice functions.
func TestNoticeTableAndFunctionGrants(t *testing.T) {
	e := newEnv(t)
	e.openR()
	d := e.rSent("body", "mid-00000121@example.invalid")
	for _, role := range []string{"context_mcp", "context_dispatcher", "context_retention", "context_approval", "context_owner", "context_writer", "context_processor", "context_notes"} {
		var any bool
		if err := e.admin.Pool.QueryRow(bg(), `SELECT has_table_privilege($1, 'outbox.send_notices', 'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER')`, role).Scan(&any); err != nil {
			t.Fatal(err)
		}
		if any {
			t.Errorf("%s has a table privilege on outbox.send_notices", role)
		}
	}
	for name, st := range map[string]*store.Store{"mcp": e.mcp, "dispatcher": e.dispatch, "retention": e.retention, "approval": e.approval, "owner": e.owner} {
		for _, q := range []string{
			`UPDATE outbox.send_notices SET state = 'sent'`,
			`UPDATE outbox.send_notices SET state = 'unconfirmed'`,
			`DELETE FROM outbox.send_notices`,
			`TRUNCATE outbox.send_notices`,
			`INSERT INTO outbox.send_notices (draft_id, channel, hash_prefix) VALUES (gen_random_uuid(), 'email', 'abcdef01')`,
			`SELECT * FROM outbox.send_notices`,
		} {
			if _, err := st.Pool.Exec(bg(), q); err == nil {
				t.Errorf("%s ran %q", name, q)
			}
		}
	}
	can := func(role, fn string) bool {
		var ok bool
		_ = e.admin.Pool.QueryRow(bg(), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, fn).Scan(&ok)
		return ok
	}
	// 044: no login role can record a notice as delivered any more.
	for _, role := range []string{"context_approval", "context_mcp", "context_dispatcher", "context_retention", "context_owner", "context_writer", "context_processor", "context_ops", "context_r_gate"} {
		if can(role, "outbox.outbox_notice_mark_sent(uuid)") {
			t.Errorf("%s can execute outbox_notice_mark_sent", role)
		}
	}
	for _, fn := range []string{"outbox.outbox_notice_pending(integer)", "outbox.outbox_notice_mark_unconfirmed(uuid)"} {
		for _, role := range []string{"context_mcp", "context_dispatcher", "context_retention", "context_owner", "context_writer", "context_processor"} {
			if can(role, fn) {
				t.Errorf("%s can execute %s", role, fn)
			}
		}
		if !can("context_approval", fn) {
			t.Errorf("context_approval cannot execute %s", fn)
		}
	}
	if _, err := e.dispatch.NoticePending(bg(), 10); err == nil {
		t.Error("the dispatcher listed notices")
	}
	if _, err := e.mcp.NoticePending(bg(), 10); err == nil {
		t.Error("the bot role listed notices")
	}
	if ns, err := e.approval.NoticePending(bg(), 10); err != nil || len(ns) != 1 || ns[0].DraftID != d.ID {
		t.Errorf("approval pending: %+v %v", ns, err)
	}
}

func (e *env) scan(q string, arg any, dst *string) {
	e.t.Helper()
	if err := e.admin.Pool.QueryRow(bg(), q, arg).Scan(dst); err != nil {
		e.t.Fatalf("%v\n%s", err, q)
	}
}

// Round 76 (SA-RPT-83): with SMTP_EHLO missing or not an IPv4 address literal the mailer sends
// nothing, makes no connection and leaves the notice queued (so the next R send stays blocked).
func TestNoticeMailer_BadEHLOFailsClosed(t *testing.T) {
	for _, ehlo := range []string{"", "context-approval", "context-ops.europe-west2.run.app", "203.0.113.10", "[10.8.0.3]", "[IPv6:2001:db8::1]"} {
		q := &fakeQueue{ns: []store.Notice{waNotice(`{"chat_jid":"15550100123@s.whatsapp.net","handle":"15550100123@s.whatsapp.net"}`)}}
		calls := 0
		m := approvalmail.New(q, approvalmail.Config{
			Enabled: true, To: noticeTo, From: noticeFrom, MaxAttempts: 1, Sleep: func(context.Context, time.Duration) {},
			Creds: smtpsend.Creds{Username: noticeUser, Password: noticePass}, EHLO: ehlo,
			Send: func(context.Context, smtpsend.Config, smtpsend.Creds, string, []string, []byte) error {
				calls++
				return nil
			},
		})
		if n := m.Tick(bg()); n != 0 || calls != 0 || len(q.marks) != 0 {
			t.Errorf("EHLO %q: sent %d calls %d marks %d", ehlo, n, calls, len(q.marks))
		}
	}
	// And through the real client: Send refuses before dialling.
	e := newEnv(t)
	e.openR()
	srv, cfg := e.smtp()
	d := e.rSent("body", "mid-00000131@example.invalid")
	e.setItemState(d.ID, "sent")
	cfg.EHLO = "context-approval"
	if n := e.mailer(cfg, nil).Tick(bg()); n != 0 || srv.Connections() != 0 || e.queued() != 1 {
		t.Fatalf("bad EHLO: sent %d connections %d queued %d", n, srv.Connections(), e.queued())
	}
}
