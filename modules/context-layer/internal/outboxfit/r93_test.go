package outboxfit

// Round 93: end-to-end dispatch of the three t422u slots against a fake SMTP
// and a fake WhatsApp bridge. The worker's RunOnce is used as-is (same claim
// arguments, same append and notice-queued-in-claim behaviour). The approval
// notice mailer is not started; its effect on the next claim is reproduced by
// marking queued send_notices unconfirmed, which is what smtp_accepted does.

import (
	"bytes"
	"context"
	"fmt"
	netmail "net/mail"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/maildispatch"
	"github.com/example-org/ai-context-layer/internal/mailfake"
	"github.com/example-org/ai-context-layer/internal/smtpsend"
	"github.com/example-org/ai-context-layer/internal/sources/imap"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/internal/wadispatch"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

const (
	r93SMTPHost = "smtp.test.invalid"
	r93SMTPUser = "owner@example.invalid"
	r93SMTPPass = "fake-smtp-app-password"
)

type fakeWA struct {
	ids []string
}

func (f *fakeWA) IsConnected() bool { return true }
func (f *fakeWA) SendPresence(context.Context, types.Presence) error {
	return nil
}
func (f *fakeWA) SendChatPresence(context.Context, types.JID, types.ChatPresence, types.ChatPresenceMedia) error {
	return nil
}
func (f *fakeWA) MarkRead(context.Context, []types.MessageID, time.Time, types.JID, types.JID, ...types.ReceiptType) error {
	return nil
}
func (f *fakeWA) SendMessage(_ context.Context, _ types.JID, _ *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	id := ""
	if len(extra) > 0 {
		id = string(extra[0].ID)
	}
	f.ids = append(f.ids, id)
	return whatsmeow.SendResponse{ID: types.MessageID(id), Timestamp: time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)}, nil
}

func TestR93_ThreeSlotsDispatchAppendAndThread(t *testing.T) {
	e := setup(t)
	testutil.EnforceTestWindow(t, e.admin)
	ok, reason, err := e.migrator.T422uSlotPreapprove(ctx(t), "context_migrator", r84Verified)
	if err != nil || !ok || reason != "preapproved" {
		t.Fatalf("048: ok=%v reason=%s err=%v", ok, reason, err)
	}
	ok, reason, err = e.migrator.T422uSlotRearm(ctx(t), "context_migrator", r84Verified)
	if err != nil || !ok || (reason != "rearmed" && reason != "already_done") {
		t.Fatalf("049: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if _, err := e.owner.RGateSet(ctx(t), true, "test fixture, not an owner acceptance", "owner_cli"); err != nil {
		t.Fatalf("open R: %v", err)
	}

	// A claim before the hold expires is not ok (none or held). This is the
	// same path the worker takes.
	held, err := e.dispatcher.OutboxClaim(ctx(t), "email", "<fresh-claim@example.com>", 5*time.Minute)
	if err != nil || held.Code == "ok" {
		t.Fatalf("claim during hold: %+v %v", held, err)
	}

	e.replica(t, `UPDATE outbox.approvals SET hold_until = now() - interval '1 second', approved_at = now() - interval '3 minutes'`)

	ca, err := mailfake.NewCA(r93SMTPHost)
	if err != nil {
		t.Fatal(err)
	}
	smtp, err := mailfake.StartSMTP(mailfake.SMTPOptions{CA: ca, Username: r93SMTPUser, Password: r93SMTPPass})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(smtp.Close)
	im, err := mailfake.StartIMAP()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(im.Close)
	imapHost, imapPort := splitHostPort(im.Addr())
	src := &imap.Source{Host: imapHost, Port: imapPort, TLS: false, AllowPlaintext: true,
		Username: mailfake.IMAPUser, Password: mailfake.IMAPPass,
		Mailboxes: []string{mailfake.Inbox, mailfake.Sent}, Batch: 50}
	mail := &maildispatch.Dispatcher{
		DB: e.dispatcher, Breaker: src, From: r88From, AppendSent: true,
		Mail: maildispatch.IMAPMailbox{Src: src, Fallback: mailfake.Sent},
		SMTP: smtpsend.Config{Host: r93SMTPHost, Addr: smtp.Addr(), RootCAs: ca.Pool, Timeout: 5 * time.Second, EHLO: "[203.0.113.10]"},
		Creds: func(context.Context) (string, string, error) {
			return r93SMTPUser, r93SMTPPass, nil
		},
		SentWait: 100 * time.Millisecond, SentPoll: 20 * time.Millisecond, AppendAfter: time.Millisecond,
		Lease: 30 * time.Second,
		Now: func() time.Time {
			n := time.Now().UTC().Add(24 * time.Hour)
			return time.Date(n.Year(), n.Month(), n.Day(), 12, 0, 0, 0, time.UTC)
		},
	}

	waFake := &fakeWA{}
	wa := &wadispatch.Dispatcher{
		DB: e.dispatcher, Land: e.writer,
		Lease: 30 * time.Second,
		Sleep: func(context.Context, time.Duration) bool { return true },
		Rand:  func() float64 { return 0 },
		Now: func() time.Time {
			n := time.Now().UTC().Add(24 * time.Hour)
			return time.Date(n.Year(), n.Month(), n.Day(), 12, 0, 0, 0, time.UTC)
		},
	}
	wa.Attach(waFake, types.NewJID("15555550100", types.DefaultUserServer))

	// Alternate channels the way the two worker loops would, draining the
	// global notice_unsent gate after each successful claim (the Option R
	// mailer marks the row unconfirmed after SMTP 250).
	var mailCodes, waCodes []string
	for i := 0; i < 8; i++ {
		wr, err := wa.RunOnce(ctx(t))
		if err != nil {
			t.Fatalf("wa RunOnce: %v", err)
		}
		waCodes = append(waCodes, wr.Code)
		if wr.Code == "ok" || wr.Code == wadispatch.CodeSent || wr.Code == wadispatch.CodeFailed || wr.Code == wadispatch.CodeUnknown {
			e.drainNotices(t)
		}
		mr, err := mail.RunOnce(ctx(t))
		if err != nil {
			t.Fatalf("mail RunOnce: %v", err)
		}
		mailCodes = append(mailCodes, mr.Code)
		if mr.Code == "ok" || mr.Code == maildispatch.CodeSent || mr.Code == maildispatch.CodeFailed || mr.Code == maildispatch.CodeUnknown {
			e.drainNotices(t)
		}
		if smtp.Data() == 2 && len(waFake.ids) == 1 && im.Appends() == 2 {
			break
		}
	}

	if smtp.Data() != 2 {
		t.Fatalf("smtp data=%d envelopes=%d mail codes=%v wa codes=%v", smtp.Data(), len(smtp.Envelopes()), mailCodes, waCodes)
	}
	if len(waFake.ids) != 1 {
		t.Fatalf("whatsapp sends=%d ids=%v mail codes=%v wa codes=%v", len(waFake.ids), waFake.ids, mailCodes, waCodes)
	}
	if im.Appends() != 2 || im.Count(mailfake.Sent) != 2 {
		t.Fatalf("appends=%d sent=%d", im.Appends(), im.Count(mailfake.Sent))
	}

	var mid2 string
	if err := e.admin.Pool.QueryRow(ctx(t), `
		SELECT provider_id FROM outbox.items
		WHERE created_by IN ('t422u_preapprove', 't422u_rearm') AND channel = 'email' AND kind = 'email_new'
		ORDER BY created_at DESC LIMIT 1`).Scan(&mid2); err != nil {
		t.Fatalf("slot 2 mid: %v", err)
	}
	if mid2 == "" {
		t.Fatal("slot 2 provider_id empty")
	}

	msgs := smtp.Messages()
	if len(msgs) != 2 {
		t.Fatalf("smtp messages=%d", len(msgs))
	}
	var newMsg, replyMsg *netmail.Message
	for _, raw := range msgs {
		m, err := netmail.ReadMessage(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("parse smtp mime: %v", err)
		}
		gotMID := strings.TrimSpace(m.Header.Get("Message-ID"))
		if gotMID == mid2 {
			newMsg = m
			if !mimeEqual(raw, im.Raw(mailfake.Sent, 1)) && !mimeEqual(raw, im.Raw(mailfake.Sent, 2)) {
				t.Errorf("APPEND bytes do not match the SMTP payload for %s", mid2)
			}
		} else if strings.EqualFold(m.Header.Get("In-Reply-To"), mid2) || strings.Contains(m.Header.Get("References"), mid2) {
			replyMsg = m
		}
	}
	if newMsg == nil {
		t.Fatalf("no SMTP message used the write-ahead Message-ID %q; got %q and %q", mid2,
			headerID(msgs, 0), headerID(msgs, 1))
	}
	if replyMsg == nil {
		t.Fatalf("slot 3 did not thread on the write-ahead Message-ID %q; got In-Reply-To %q / %q", mid2,
			headerIRT(msgs, 0), headerIRT(msgs, 1))
	}

	for uid := uint32(1); uid <= 2; uid++ {
		fl, ok := im.Flags(mailfake.Sent, uid)
		if !ok {
			t.Fatalf("missing sent uid %d", uid)
		}
		seen := false
		for _, f := range fl {
			if strings.EqualFold(f, `\Seen`) || strings.EqualFold(f, "\\Seen") {
				seen = true
			}
		}
		if !seen {
			t.Errorf("sent uid %d flags %v missing \\Seen", uid, fl)
		}
		raw := im.Raw(mailfake.Sent, uid)
		matched := false
		for _, m := range msgs {
			if mimeEqual(m, raw) {
				matched = true
			}
		}
		if !matched {
			t.Errorf("sent uid %d APPEND bytes are not one of the SMTP payloads", uid)
		}
	}

	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE created_by IN ('t422u_preapprove','t422u_rearm') AND state = 'sent'`); n != 3 {
		t.Fatalf("sent items=%d (mail codes=%v wa codes=%v)", n, mailCodes, waCodes)
	}

	// 049 must refuse a later re-arm once any slot was claimed (here: all three sent).
	ok, reason, err = e.migrator.T422uSlotRearm(ctx(t), "context_migrator", r84Verified)
	if ok || code(err) != "slot_claimed" {
		t.Fatalf("049 after send: ok=%v reason=%s err=%v", ok, reason, err)
	}
}

func (e *env) drainNotices(t *testing.T) {
	t.Helper()
	e.replica(t, `UPDATE outbox.send_notices SET state = 'unconfirmed', sent_at = now() WHERE state = 'queued'`)
}

func splitHostPort(a string) (string, int) {
	i := strings.LastIndex(a, ":")
	var p int
	_, _ = fmt.Sscanf(a[i+1:], "%d", &p)
	return a[:i], p
}

func mimeEqual(smtp, imap []byte) bool {
	return bytes.Equal(bytes.TrimRight(smtp, "\r\n"), bytes.TrimRight(imap, "\r\n"))
}

func headerID(msgs [][]byte, i int) string {
	if i < 0 || i >= len(msgs) {
		return ""
	}
	m, err := netmail.ReadMessage(bytes.NewReader(msgs[i]))
	if err != nil {
		return ""
	}
	return m.Header.Get("Message-ID")
}

func headerIRT(msgs [][]byte, i int) string {
	if i < 0 || i >= len(msgs) {
		return ""
	}
	m, err := netmail.ReadMessage(bytes.NewReader(msgs[i]))
	if err != nil {
		return ""
	}
	return m.Header.Get("In-Reply-To")
}

// silence unused store import guard if helpers already use it
var _ = store.OutboxClaimRow{}
