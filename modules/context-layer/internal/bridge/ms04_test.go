package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/normalize"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/internal/wadispatch"
)

// MS-04 tests. Everything is fake: +15550100xxx numbers, a fake send client that
// records calls, and a real Postgres. No test connects to WhatsApp.

const (
	selfJIDStr = "15550100999@s.whatsapp.net"
	lidChatStr = "198765432100123@lid"
	bodyOne    = "FAKE-WA-BODY-7f3a please ignore this test message"
)

type allEligible struct{}

func (allEligible) ClassAEligibleIdentity(context.Context, string, string) (bool, string) {
	return true, "test"
}

type noneEligible struct{}

func (noneEligible) ClassAEligibleIdentity(context.Context, string, string) (bool, string) {
	return false, ""
}

// fakeWA is the fake send client. calls is the ordered record of everything the
// dispatcher asked it to do (the dispatcher's sleep goes in the same list).
type fakeWA struct {
	mu        sync.Mutex
	calls     []string
	sends     int
	ids       []string
	msgs      []*waE2E.Message
	connected bool
	sendErr   error
	onSend    func(id string)
}

func newFake() *fakeWA { return &fakeWA{connected: true} }

func (f *fakeWA) rec(s string) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.mu.Unlock()
}
func (f *fakeWA) IsConnected() bool { return f.connected }
func (f *fakeWA) SendPresence(_ context.Context, s types.Presence) error {
	f.rec("presence:" + string(s))
	return nil
}
func (f *fakeWA) SendChatPresence(_ context.Context, _ types.JID, s types.ChatPresence, _ types.ChatPresenceMedia) error {
	f.rec("chat:" + string(s))
	return nil
}
func (f *fakeWA) MarkRead(_ context.Context, ids []types.MessageID, _ time.Time, _, _ types.JID, _ ...types.ReceiptType) error {
	f.rec("markread:" + string(ids[0]))
	return nil
}
func (f *fakeWA) SendMessage(_ context.Context, to types.JID, m *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	f.mu.Lock()
	f.sends++
	f.calls = append(f.calls, "send")
	id := ""
	if len(extra) == 1 {
		id = string(extra[0].ID)
	}
	f.ids = append(f.ids, id)
	f.msgs = append(f.msgs, m)
	hook, err := f.onSend, f.sendErr
	f.mu.Unlock()
	if hook != nil {
		hook(id)
	}
	if err != nil {
		return whatsmeow.SendResponse{}, err
	}
	return whatsmeow.SendResponse{ID: types.MessageID(id), Timestamp: time.Date(2026, 11, 30, 12, 0, 1, 0, time.UTC), Chat: to}, nil
}
func (f *fakeWA) sendCount() int { f.mu.Lock(); defer f.mu.Unlock(); return f.sends }
func (f *fakeWA) order() string  { f.mu.Lock(); defer f.mu.Unlock(); return strings.Join(f.calls, ",") }

type wenv struct {
	t       *testing.T
	adm     *store.Store
	mcp     *store.Store
	own     *store.Store
	disp    *store.Store
	writer  *store.Store
	proc    *store.Store
	fake    *fakeWA
	d       *wadispatch.Dispatcher
	runner  *Runner
	pr      *ingest.Processor
	n       int
	sleeps  []time.Duration
	fixedID string
}

func bg() context.Context { return context.Background() }

func newWEnv(t *testing.T) *wenv {
	t.Helper()
	adm := testutil.Store(t)
	e := &wenv{t: t, adm: adm,
		mcp:    testutil.OpenRole(t, "context_mcp", 3),
		own:    testutil.OpenRole(t, "context_owner", 2),
		disp:   testutil.OpenRole(t, "context_dispatcher", 3),
		writer: testutil.OpenRole(t, "context_writer", 3),
		proc:   testutil.OpenRole(t, "context_processor", 3),
		fake:   newFake()}
	e.disp.SetClassAEligibility(allEligible{})
	if _, err := e.own.ClassAGateSet(bg(), true, "owner_cli", "test_open"); err != nil {
		t.Fatal(err)
	}
	e.d = &wadispatch.Dispatcher{
		DB: e.disp, Land: e.writer, Lease: 30 * time.Second,
		Now:  func() time.Time { return time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC) }, // 12:00 London
		Rand: func() float64 { return 0.5 },
		Sleep: func(_ context.Context, d time.Duration) bool {
			e.sleeps = append(e.sleeps, d)
			e.fake.rec(fmt.Sprintf("sleep:%d", int(d/time.Second)))
			return true
		},
	}
	self, _ := types.ParseJID(selfJIDStr)
	e.d.Attach(e.fake, self)
	e.runner = &Runner{Store: e.writer, SessionDir: t.TempDir()}
	e.pr = &ingest.Processor{Store: e.proc, Embedder: embed.Hash{}, Normalizers: map[string]ingest.Normalizer{"whatsapp": normalize.WhatsApp{}}}
	return e
}

func (e *wenv) enable() {
	e.t.Helper()
	if _, err := e.own.ControlEnable(bg(), "whatsapp", "owner_cli", "test_enable"); err != nil {
		e.t.Fatal(err)
	}
}

func (e *wenv) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.adm.Pool.QueryRow(bg(), q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// draft creates (and, for class A, approves) a WhatsApp message to a 1:1 chat.
func (e *wenv) draft(kind, class string, target, pl map[string]any) store.OutboxDraft {
	e.t.Helper()
	e.n++
	tb, _ := json.Marshal(target)
	pb, _ := json.Marshal(pl)
	d, err := e.mcp.CreateDraft(bg(), "grokbot-drafter", fmt.Sprintf("wa-%d", e.n), "whatsapp", kind, class, tb, pb, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	return d
}

func dmTarget(chat string) map[string]any {
	return map[string]any{"chat_jid": chat, "handle_kind": "whatsapp_jid", "handle": chat, "is_group": false}
}

func (e *wenv) approvedA(chat, text string) store.OutboxDraft {
	e.t.Helper()
	d := e.draft("message", "A", dmTarget(chat), map[string]any{"text": text})
	if r, err := testutil.ApproveTokenForTest(e.t, e.mcp, d.ID, d.ContentSHA256, "owner-approver"); err != nil || !r.OK {
		e.t.Fatalf("approve %+v %v", r, err)
	}
	return d
}

// forceApprove puts a class B, E or G draft into approved the way MS-05's
// self-chat YES eventually will. It is test setup only (superuser, triggers
// bypassed): no code path here approves anything.
func (e *wenv) forceApprove(id string) {
	e.t.Helper()
	tx, err := e.adm.Pool.Begin(bg())
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(bg()) }()
	for _, q := range []string{
		`SET LOCAL session_replication_role = replica`,
		`UPDATE outbox.items SET state = 'approved', approved_by = 'owner-approver', approval_path = 'owner_selfchat',
			approved_at = now(), approved_expires_at = now() + interval '1 hour' WHERE id = '` + id + `'::uuid`,
	} {
		if _, err := tx.Exec(bg(), q); err != nil {
			e.t.Fatal(err)
		}
	}
	if err := tx.Commit(bg()); err != nil {
		e.t.Fatal(err)
	}
}

type orow struct {
	state, result, provider, chat string
	rawLinked, docLinked          bool
}

func (e *wenv) row(id string) orow {
	e.t.Helper()
	var r orow
	var res, pid, chat *string
	var raw, doc *string
	if err := e.adm.Pool.QueryRow(bg(), `SELECT state, result_code, provider_id, provider_chat_jid, raw_item_id::text, document_id::text
		FROM outbox.items WHERE id = $1::uuid`, id).Scan(&r.state, &res, &pid, &chat, &raw, &doc); err != nil {
		e.t.Fatal(err)
	}
	if res != nil {
		r.result = *res
	}
	if pid != nil {
		r.provider = *pid
	}
	if chat != nil {
		r.chat = *chat
	}
	r.rawLinked, r.docLinked = raw != nil, doc != nil
	return r
}

func (e *wenv) process() {
	e.t.Helper()
	for i := 0; i < 4; i++ {
		if _, err := e.pr.Once(bg()); err != nil {
			e.t.Fatalf("process: %v", err)
		}
	}
}

// echo delivers the message to the bridge's receive path exactly as the library
// would: a from-me events.Message. chat is the form the echo carries.
func (e *wenv) echo(chat, id, text string) bool {
	e.t.Helper()
	c, err := types.ParseJID(chat)
	if err != nil {
		e.t.Fatal(err)
	}
	self, _ := types.ParseJID(selfJIDStr)
	evt := &events.Message{Message: &waE2E.Message{Conversation: proto.String(text)}}
	evt.Info.Chat, evt.Info.Sender, evt.Info.IsFromMe = c, self, true
	evt.Info.ID, evt.Info.Timestamp, evt.Info.PushName = types.MessageID(id), time.Date(2026, 11, 30, 12, 0, 3, 0, time.UTC), "Fake Owner"
	return e.runner.onEvent(bg(), nil, evt)
}

func (e *wenv) waRaws() int {
	return e.count(`SELECT count(*) FROM raw_items WHERE source = 'whatsapp'`)
}
func (e *wenv) waDocs() int {
	return e.count(`SELECT count(*) FROM documents WHERE source = 'whatsapp'`)
}

func (e *wenv) assertOneEverything(id string) {
	e.t.Helper()
	e.process()
	r := e.row(id)
	if r.state != "sent" || !r.rawLinked || !r.docLinked {
		e.t.Fatalf("outbox row %+v", r)
	}
	if e.waRaws() != 1 || e.waDocs() != 1 || e.fake.sendCount() != 1 {
		e.t.Fatalf("raws %d docs %d sends %d", e.waRaws(), e.waDocs(), e.fake.sendCount())
	}
}

// --- FF-DD-WA-1, WA-2: every order of write-ahead, echo and send return ---------------

func TestFFDDWA1_EchoAndSendReturnInEveryOrder(t *testing.T) {
	cases := []struct {
		name string
		run  func(e *wenv, id string)
	}{
		{"echo_lands_before_the_write_ahead", func(e *wenv, id string) {
			if !e.echo(testutil.PhoneJID, id, bodyOne) {
				t.Fatal("echo not acked")
			}
			e.dispatchOK()
		}},
		{"echo_lands_before_SendMessage_returns", func(e *wenv, id string) { // WA-2: the barrier
			e.fake.onSend = func(mid string) {
				if !e.echo(testutil.PhoneJID, mid, bodyOne) {
					t.Error("echo not acked")
				}
			}
			e.dispatchOK()
		}},
		{"echo_lands_between_ack_and_mark", func(e *wenv, id string) {
			e.d.Fault = func(p string) {
				if p == wadispatch.PointAfterSend {
					e.echo(testutil.PhoneJID, id, bodyOne)
				}
			}
			e.dispatchOK()
		}},
		{"echo_lands_after_the_mark", func(e *wenv, id string) {
			e.dispatchOK()
			e.echo(testutil.PhoneJID, id, bodyOne)
		}},
		{"echo_lands_after_processing", func(e *wenv, id string) {
			e.dispatchOK()
			e.process()
			e.echo(testutil.PhoneJID, id, bodyOne)
		}},
		{"echo_is_redelivered", func(e *wenv, id string) {
			e.dispatchOK()
			e.echo(testutil.PhoneJID, id, bodyOne)
			e.echo(testutil.PhoneJID, id, bodyOne)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newWEnv(t)
			e.enable()
			d := e.approvedA(testutil.PhoneJID, bodyOne)
			const id = "3EB0FIXEDWRITEAHEAD0001"
			e.d.ID = func() string { return id }
			tc.run(e, id)
			if got := e.row(d.ID).provider; got != id {
				t.Fatalf("provider id %q", got)
			}
			e.assertOneEverything(d.ID)
			if e.fake.ids[0] != id {
				t.Fatal("SendMessage did not use the write-ahead id from the claimed row")
			}
		})
	}
}

func (e *wenv) dispatchOK() {
	e.t.Helper()
	r, err := e.d.RunOnce(bg())
	if err != nil || r.Code != wadispatch.CodeSent {
		e.t.Fatalf("RunOnce %+v %v", r, err)
	}
}

// --- FF-DD-WA-3: the echo carries the LID form of the chat -----------------------------

func TestFFDDWA3_EchoUnderTheLIDFormIsOneDocument(t *testing.T) {
	e := newWEnv(t)
	e.enable()
	d := e.approvedA(testutil.PhoneJID, bodyOne)
	e.d.ID = func() string { return "3EB0LIDFORMCASE000001" }
	e.d.Fault = func(p string) {
		if p == wadispatch.PointAfterSend {
			e.echo(lidChatStr, "3EB0LIDFORMCASE000001", bodyOne)
		}
	}
	e.dispatchOK()
	e.echo(lidChatStr, "3EB0LIDFORMCASE000001", bodyOne) // and once more, after the mark
	e.assertOneEverything(d.ID)
	if got := e.row(d.ID).chat; got != testutil.PhoneJID {
		t.Fatalf("canonical chat %q", got)
	}
	if n := e.count(`SELECT count(*) FROM raw_items WHERE source = 'whatsapp' AND source_id LIKE '%@lid/%'`); n != 0 {
		t.Fatal("a row landed under the LID form of the chat")
	}
}

// --- FF-DD-WA-4: the same message arrives again in a history blob ----------------------

func TestFFDDWA4_HistorySyncRedeliveryChangesNothing(t *testing.T) {
	e := newWEnv(t)
	e.enable()
	d := e.approvedA(testutil.PhoneJID, bodyOne)
	e.d.ID = func() string { return "3EB0HISTORYCASE00001" }
	e.dispatchOK()
	e.echo(testutil.PhoneJID, "3EB0HISTORYCASE00001", bodyOne)
	e.process()
	var hash1, status1 string
	var landed1 time.Time
	q := `SELECT content_hash, process_status, landed_at FROM raw_items WHERE source = 'whatsapp'`
	if err := e.adm.Pool.QueryRow(bg(), q).Scan(&hash1, &status1, &landed1); err != nil {
		t.Fatal(err)
	}
	c, _ := types.ParseJID(testutil.PhoneJID)
	self, _ := types.ParseJID(selfJIDStr)
	evt := &events.Message{Message: &waE2E.Message{Conversation: proto.String(bodyOne)}}
	evt.Info.Chat, evt.Info.Sender, evt.Info.IsFromMe = c, self, true
	evt.Info.ID, evt.Info.Timestamp = "3EB0HISTORYCASE00001", time.Date(2026, 11, 30, 12, 0, 59, 0, time.UTC)
	msg := inbound(evt, true, "")
	if err := e.runner.landInbound(bg(), evt, msg, store.PriorityWhatsAppHistory); err != nil {
		t.Fatal(err)
	}
	var hash2, status2 string
	var landed2 time.Time
	if err := e.adm.Pool.QueryRow(bg(), q).Scan(&hash2, &status2, &landed2); err != nil {
		t.Fatal(err)
	}
	if hash1 != hash2 || status1 != "done" || status2 != "done" || !landed1.Equal(landed2) {
		t.Fatalf("history redelivery changed the row: %s/%s -> %s/%s", hash1, status1, hash2, status2)
	}
	e.assertOneEverything(d.ID)
}

// --- FF-DD-WA-5: crash after the provider ack and before the mark ----------------------

func TestFFDDWA5_CrashAfterAckNeverResendsAndTheEchoSettlesIt(t *testing.T) {
	e := newWEnv(t)
	e.enable()
	d := e.approvedA(testutil.PhoneJID, bodyOne)
	e.d.ID = func() string { return "3EB0CRASHCASE0000001" }
	e.d.Fault = func(p string) {
		if p == wadispatch.PointAfterSend {
			panic("injected crash after the provider ack")
		}
	}
	func() {
		defer func() { _ = recover() }()
		_, _ = e.d.RunOnce(bg())
	}()
	if e.fake.sendCount() != 1 || e.row(d.ID).state != "sending" {
		t.Fatalf("sends %d state %s", e.fake.sendCount(), e.row(d.ID).state)
	}
	// Restart: a fresh dispatcher. Nothing is approved, so nothing is claimed, and
	// the sending row is not claimable again.
	e2 := &wadispatch.Dispatcher{DB: e.disp, Land: e.writer, Lease: time.Minute,
		Now: e.d.Now, Sleep: e.d.Sleep, Rand: e.d.Rand}
	self, _ := types.ParseJID(selfJIDStr)
	e2.Attach(e.fake, self)
	if r, err := e2.RunOnce(bg()); err != nil || r.Code != "none" {
		t.Fatalf("restart RunOnce %+v %v", r, err)
	}
	// The echo arrives and links the raw row; the reconciler turns the row to sent.
	e.echo(testutil.PhoneJID, "3EB0CRASHCASE0000001", bodyOne)
	if n, err := e2.Reconcile(bg()); err != nil || n != 1 {
		t.Fatalf("reconcile %d %v", n, err)
	}
	e.assertOneEverything(d.ID)
}

func TestFFDDWA5_CrashWithNoEchoBecomesUnknownAndIsNeverRetried(t *testing.T) {
	e := newWEnv(t)
	e.enable()
	d := e.approvedA(testutil.PhoneJID, bodyOne)
	e.d.Fault = func(p string) {
		if p == wadispatch.PointAfterSend {
			panic("injected crash after the provider ack")
		}
	}
	func() {
		defer func() { _ = recover() }()
		_, _ = e.d.RunOnce(bg())
	}()
	// The lease runs out with no echo.
	if _, err := e.adm.Pool.Exec(bg(), `UPDATE outbox.items SET lease_until = now() - interval '1 minute' WHERE id = $1::uuid`, d.ID); err != nil {
		t.Fatal(err)
	}
	e.d.Fault = nil
	if _, err := e.d.Reconcile(bg()); err != nil {
		t.Fatal(err)
	}
	if st := e.row(d.ID).state; st != "unknown" {
		t.Fatalf("state %s", st)
	}
	for i := 0; i < 3; i++ {
		if r, _ := e.d.RunOnce(bg()); r.Code == wadispatch.CodeSent {
			t.Fatal("an unknown row was retried")
		}
	}
	if e.fake.sendCount() != 1 {
		t.Fatalf("SendMessage called %d times", e.fake.sendCount())
	}
	// Late evidence: the echo lands and the next reconcile settles it.
	e.echo(testutil.PhoneJID, e.row(d.ID).provider, bodyOne)
	if _, err := e.d.Reconcile(bg()); err != nil {
		t.Fatal(err)
	}
	if st := e.row(d.ID).state; st != "sent" {
		t.Fatalf("state %s", st)
	}
}

// --- FF-DD-WA-7, WA-8: previews and reactions -----------------------------------------

// insertOwnRow creates a row of the given kind with a provider id, the way MS-05's
// preview sender or a reaction send leaves one (test setup, superuser).
func (e *wenv) insertOwnRow(kind, class, providerID string, target, pl map[string]any) string {
	e.t.Helper()
	tb, _ := json.Marshal(target)
	pb, _ := json.Marshal(pl)
	var id string
	e.n++
	err := e.adm.Pool.QueryRow(bg(), `INSERT INTO outbox.items (channel, kind, created_by, idempotency_key, risk_class, target, payload,
		content_sha256, provider_id, expires_at) VALUES ('whatsapp', $1, 'grokbot-drafter', $2, $3, $4::jsonb, $5::jsonb, repeat('a', 64), $6,
		now() + interval '1 day') RETURNING id::text`, kind, fmt.Sprintf("own-%d", e.n), class, string(tb), string(pb), providerID).Scan(&id)
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

func TestFFDDWA7_ApprovalPreviewEchoIsLinkedAndMakesNoDocument(t *testing.T) {
	e := newWEnv(t)
	id := e.insertOwnRow("approval_preview", "A", "3EB0PREVIEWCASE000001", map[string]any{"chat_jid": selfJIDStr}, map[string]any{"text": "preview"})
	if !e.echo(selfJIDStr, "3EB0PREVIEWCASE000001", "Draft for approval: FAKE-PREVIEW-BODY-5d2c reply YES 1a2b") {
		t.Fatal("echo not acked")
	}
	e.process()
	r := e.row(id)
	if !r.rawLinked {
		t.Fatal("the preview echo was not linked to its outbox row")
	}
	if e.waDocs() != 0 {
		t.Fatal("a preview echo created a searchable document")
	}
	if e.waRaws() != 1 {
		t.Fatal("raw row missing")
	}
	// The preview text is not stored at all, so a bot cannot read it from raw rows.
	if n := e.count(`SELECT count(*) FROM raw_items WHERE payload::text LIKE '%FAKE-PREVIEW-BODY-5d2c%'`); n != 0 {
		t.Fatal("approval preview text was stored")
	}
	if n := e.count(`SELECT count(*) FROM raw_items WHERE process_status = 'done'`); n != 1 {
		t.Fatal("the preview raw row is not marked done")
	}
}

func TestFFDDWA8_EchoedReactionIsLinkedAndMakesNoEmptyDocument(t *testing.T) {
	e := newWEnv(t)
	id := e.insertOwnRow("reaction", "G", "3EB0REACTIONCASE0001", dmTarget(testutil.PhoneJID), map[string]any{"emoji": "👍"})
	c, _ := types.ParseJID(testutil.PhoneJID)
	self, _ := types.ParseJID(selfJIDStr)
	evt := &events.Message{Message: &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("👍")}}}
	evt.Message.ReactionMessage.Key = nil
	evt.Info.Chat, evt.Info.Sender, evt.Info.IsFromMe = c, self, true
	evt.Info.ID, evt.Info.Timestamp = "3EB0REACTIONCASE0001", time.Now()
	if !e.runner.onEvent(bg(), nil, evt) {
		t.Fatal("echo not acked")
	}
	e.process()
	if r := e.row(id); !r.rawLinked {
		t.Fatalf("not linked: %+v", r)
	}
	if e.waDocs() != 0 {
		t.Fatal("an echoed reaction created a document")
	}
}

// --- an ordinary message is landed exactly as before (AC5) ----------------------------

func TestAC5_NonOutboxMessagesLandAsBefore(t *testing.T) {
	e := newWEnv(t)
	c, _ := types.ParseJID(testutil.PhoneJID)
	evt := &events.Message{Message: &waE2E.Message{Conversation: proto.String("see you at the loft")}}
	evt.Info.Chat, evt.Info.Sender = c, c
	evt.Info.ID, evt.Info.Timestamp = "3EB0NOTOURS0000000001", time.Now()
	if !e.runner.onEvent(bg(), nil, evt) {
		t.Fatal("not acked")
	}
	e.process()
	var plain string
	if err := e.adm.Pool.QueryRow(bg(), `SELECT payload::text FROM raw_items WHERE source = 'whatsapp'`).Scan(&plain); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"reaction_", "quoted_", "suppressed", "media_"} {
		if strings.Contains(plain, k) {
			t.Fatalf("an ordinary payload carries %s: %s", k, plain)
		}
	}
	if e.waDocs() != 1 {
		t.Fatal("ordinary message has no document")
	}
}

// --- dispatcher: inert, caps, gates, claim-time re-check ------------------------------

func TestInertWhenTheControlRowIsDisabled(t *testing.T) {
	e := newWEnv(t)
	e.enable()
	d := e.approvedA(testutil.PhoneJID, bodyOne)
	if _, err := e.own.ControlDisable(bg(), "whatsapp", "owner_cli", "test_disable"); err != nil {
		t.Fatal(err)
	}
	e.d.Announce(bg())
	r, err := e.d.RunOnce(bg())
	if err != nil || r.Code != wadispatch.CodeDisabled {
		t.Fatalf("%+v %v", r, err)
	}
	if e.fake.order() != "" {
		t.Fatalf("a disabled channel made a call: %s", e.fake.order())
	}
	if st := e.row(d.ID).state; st != "approved" {
		t.Fatalf("state %s", st)
	}
}

func TestKillSwitchDefaultIsDisabled(t *testing.T) {
	e := newWEnv(t)
	r, err := e.d.RunOnce(bg())
	if err != nil || r.Code != wadispatch.CodeDisabled || e.fake.order() != "" {
		t.Fatalf("%+v %v %s", r, err, e.fake.order())
	}
}

// AC3 / FF-MS-03: a kill between the claim and the provider call is zero calls.
func TestFFMS03_KillBetweenClaimAndSendIsZeroProviderCalls(t *testing.T) {
	e := newWEnv(t)
	e.enable()
	d := e.approvedA(testutil.PhoneJID, bodyOne)
	e.d.Fault = func(p string) {
		if p == wadispatch.PointAfterClaim {
			if _, err := e.own.ControlDisable(bg(), "whatsapp", "owner_cli", "test_kill"); err != nil {
				t.Error(err)
			}
		}
	}
	r, err := e.d.RunOnce(bg())
	if err != nil || r.Code != wadispatch.CodeFailed {
		t.Fatalf("%+v %v", r, err)
	}
	if e.fake.sendCount() != 0 {
		t.Fatal("a provider call was made after the kill")
	}
	if got := e.row(d.ID); got.state != "failed" || got.result != "channel_disabled" {
		t.Fatalf("%+v", got)
	}
}

// AC3: a row whose stored hash no longer matches its content is never sent.
func TestFFMS03_HashMismatchIsNeverSent(t *testing.T) {
	e := newWEnv(t)
	e.enable()
	d := e.approvedA(testutil.PhoneJID, bodyOne)
	tx, err := e.adm.Pool.Begin(bg())
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`SET LOCAL session_replication_role = replica`,
		`UPDATE outbox.items SET payload = '{"text": "a different body that was never approved"}' WHERE id = '` + d.ID + `'::uuid`} {
		if _, err := tx.Exec(bg(), q); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(bg()); err != nil {
		t.Fatal(err)
	}
	r, _ := e.d.RunOnce(bg())
	if r.Code != "hash_mismatch" || e.fake.sendCount() != 0 {
		t.Fatalf("%+v sends %d", r, e.fake.sendCount())
	}
}

// AC13-style claim-time re-check for WhatsApp: a closed gate or a revoked
// eligibility, after approval, means no provider call.
func TestClaimTimeRecheckClosedGateAndRevokedEligibility(t *testing.T) {
	t.Run("gate_closed_after_approval", func(t *testing.T) {
		e := newWEnv(t)
		e.enable()
		d := e.approvedA(testutil.PhoneJID, bodyOne)
		if _, err := e.own.ClassAGateSet(bg(), false, "owner_cli", "test_close"); err != nil {
			t.Fatal(err)
		}
		r, _ := e.d.RunOnce(bg())
		if r.Code != "class_a_gate_closed" || e.fake.sendCount() != 0 || e.fake.order() != "" {
			t.Fatalf("%+v calls %q", r, e.fake.order())
		}
		if st := e.row(d.ID).state; st != "cancelled" {
			t.Fatalf("state %s", st)
		}
	})
	t.Run("eligibility_revoked_after_approval", func(t *testing.T) {
		e := newWEnv(t)
		e.enable()
		d := e.approvedA(testutil.PhoneJID, bodyOne)
		e.disp.SetClassAEligibility(noneEligible{})
		r, _ := e.d.RunOnce(bg())
		if r.Code != "class_a_not_eligible" || e.fake.sendCount() != 0 || e.fake.order() != "" {
			t.Fatalf("%+v calls %q", r, e.fake.order())
		}
		if got := e.row(d.ID); got.state != "failed" || got.result != "class_a_not_eligible" {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("no_checker_is_a_refusal", func(t *testing.T) {
		e := newWEnv(t)
		e.enable()
		e.approvedA(testutil.PhoneJID, bodyOne)
		e.disp.SetClassAEligibility(nil)
		if r, _ := e.d.RunOnce(bg()); r.Code != "class_a_not_eligible" || e.fake.sendCount() != 0 {
			t.Fatalf("%+v", r)
		}
	})
	t.Run("a_handle_that_is_not_the_chat_is_refused", func(t *testing.T) {
		e := newWEnv(t)
		e.enable()
		tg := dmTarget(testutil.PhoneJID)
		tg["handle"] = "15550100555@s.whatsapp.net"
		d := e.draft("message", "A", tg, map[string]any{"text": bodyOne})
		if r, err := testutil.ApproveTokenForTest(t, e.mcp, d.ID, d.ContentSHA256, "owner-approver"); err != nil || !r.OK {
			t.Fatal(r, err)
		}
		if r, _ := e.d.RunOnce(bg()); r.Code != "class_a_not_eligible" || e.fake.sendCount() != 0 {
			t.Fatalf("%+v", r)
		}
	})
}

// AC6: class C is refused. No row can hold it (the table CHECK), and a row of an
// unsendable class that somehow got here is failed policy_blocked, not sent.
func TestAC6_ClassCIsRefused(t *testing.T) {
	e := newWEnv(t)
	e.enable()
	tb, _ := json.Marshal(dmTarget(testutil.PhoneJID))
	pb, _ := json.Marshal(map[string]any{"text": bodyOne})
	if _, err := e.mcp.CreateDraft(bg(), "grokbot-drafter", "wa-c", "whatsapp", "message", "C", tb, pb, nil); err == nil {
		t.Fatal("a class C draft was created")
	} else if oe := (*store.OutboxError)(nil); !errors.As(err, &oe) || oe.Code != "policy_blocked" {
		t.Fatalf("class C: %v", err)
	}
	// Defence in depth: a row of a class the dispatcher does not send (here F,
	// forced in by the superuser: the draft function refuses it) is failed.
	d := e.draft("message", "B", dmTarget(testutil.PhoneJID), map[string]any{"text": bodyOne})
	e.forceApprove(d.ID)
	if _, err := e.adm.Pool.Exec(bg(), `ALTER TABLE outbox.items DISABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	_, err := e.adm.Pool.Exec(bg(), `UPDATE outbox.items SET risk_class = 'F' WHERE id = $1::uuid`, d.ID)
	_, _ = e.adm.Pool.Exec(bg(), `ALTER TABLE outbox.items ENABLE TRIGGER USER`)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := e.d.RunOnce(bg())
	if r.Code != wadispatch.CodeFailed || e.fake.sendCount() != 0 {
		t.Fatalf("%+v", r)
	}
	if got := e.row(d.ID); got.result != "policy_blocked" {
		t.Fatalf("%+v", got)
	}
}

// AC8, AC9, AC10: presence, typing, jitter, mark read before a reply only.
func TestAC8to10_HumanPathOrderAndJitter(t *testing.T) {
	t.Run("message", func(t *testing.T) {
		e := newWEnv(t)
		e.enable()
		e.approvedA(testutil.PhoneJID, bodyOne)
		e.dispatchOK()
		want := "presence:available,chat:composing,sleep:2,chat:paused,send"
		if len(bodyOne) < 2000/45 { // short body: the floor
			want = "presence:available,chat:composing,sleep:2,chat:paused,send"
		}
		got := e.fake.order()
		if !strings.HasPrefix(got, "presence:available,chat:composing,sleep:") || !strings.HasSuffix(got, ",chat:paused,send") {
			t.Fatalf("order %s", got)
		}
		if strings.Contains(got, "markread") {
			t.Fatal("a plain message marked something read")
		}
		_ = want
	})
	t.Run("reply_marks_the_source_read_first", func(t *testing.T) {
		e := newWEnv(t)
		e.enable()
		tg := dmTarget(testutil.PhoneJID)
		tg["quote"] = map[string]any{"message_id": "3EB0SOURCEMESSAGE0001", "sender_jid": testutil.PhoneJID}
		d := e.draft("reply", "A", tg, map[string]any{"text": bodyOne})
		if r, err := testutil.ApproveTokenForTest(t, e.mcp, d.ID, d.ContentSHA256, "owner-approver"); err != nil || !r.OK {
			t.Fatal(r, err)
		}
		e.dispatchOK()
		got := e.fake.order()
		if !strings.HasPrefix(got, "presence:available,markread:3EB0SOURCEMESSAGE0001,chat:composing,sleep:") {
			t.Fatalf("order %s", got)
		}
		ci := e.fake.msgs[0].GetExtendedTextMessage().GetContextInfo()
		if ci.GetStanzaID() != "3EB0SOURCEMESSAGE0001" {
			t.Fatal("the reply does not quote its source")
		}
	})
	t.Run("reaction_has_no_typing_and_no_mark_read", func(t *testing.T) {
		e := newWEnv(t)
		e.enable()
		tg := dmTarget(testutil.PhoneJID)
		tg["quote"] = map[string]any{"message_id": "3EB0SOURCEMESSAGE0002", "sender_jid": testutil.PhoneJID}
		d := e.draft("reaction", "G", tg, map[string]any{"emoji": "👍"})
		e.forceApprove(d.ID)
		e.dispatchOK()
		got := e.fake.order()
		if strings.Contains(got, "composing") || strings.Contains(got, "markread") || !strings.HasSuffix(got, "send") {
			t.Fatalf("order %s", got)
		}
		if e.fake.msgs[0].GetReactionMessage().GetText() != "👍" {
			t.Fatal("reaction not built")
		}
	})
	t.Run("delay_scales_and_is_clamped_2_to_8s", func(t *testing.T) {
		for _, tc := range []struct {
			n    int
			r    float64
			want time.Duration
		}{{0, 0.5, 2 * time.Second}, {10, 0.5, 2 * time.Second}, {100, 0, 3 * time.Second}, {100, 0.999, 5990 * time.Millisecond},
			{150, 0.5, 6750 * time.Millisecond}, {4000, 1, 8 * time.Second}, {500, 0.5, 8 * time.Second}} {
			got := wadispatch.Delay(tc.n, tc.r)
			if tc.r == 0.999 {
				if got < 5900*time.Millisecond || got > 6000*time.Millisecond {
					t.Errorf("Delay(%d) = %v", tc.n, got)
				}
				continue
			}
			if got != tc.want {
				t.Errorf("Delay(%d, %v) = %v, want %v", tc.n, tc.r, got, tc.want)
			}
		}
	})
}

// AC10: no parallel sends. Two goroutines call RunOnce; the fake sees the sends one
// after the other, never overlapping.
func TestAC10_NoParallelSends(t *testing.T) {
	e := newWEnv(t)
	e.enable()
	e.approvedA(testutil.PhoneJID, bodyOne)
	e.approvedA("15550100124@s.whatsapp.net", "FAKE-WA-BODY-second distinct text for the other chat")
	var inflight, maxInflight int
	var mu sync.Mutex
	e.fake.onSend = func(string) {
		mu.Lock()
		inflight++
		if inflight > maxInflight {
			maxInflight = inflight
		}
		mu.Unlock()
		time.Sleep(50 * time.Millisecond)
		mu.Lock()
		inflight--
		mu.Unlock()
	}
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = e.d.RunOnce(bg()) }()
	}
	wg.Wait()
	if maxInflight != 1 || e.fake.sendCount() != 2 {
		t.Fatalf("max in flight %d, sends %d", maxInflight, e.fake.sendCount())
	}
}

// AC10: caps are the SQL ones: the 4th send in ten minutes is rate_limited with no
// provider call (3 per 10 minutes), and the 7th in an hour is too (6/hour).
func TestAC10_BurstAndHourlyCapsInSQL(t *testing.T) {
	e := newWEnv(t)
	e.enable()
	for i := 0; i < 4; i++ {
		e.approvedA(fmt.Sprintf("44770090020%d@s.whatsapp.net", i), fmt.Sprintf("FAKE-WA-BODY distinct text number %d for cap test", i))
	}
	for i := 0; i < 3; i++ {
		e.dispatchOK()
	}
	r, err := e.d.RunOnce(bg())
	if err != nil || r.Code != "rate_limited" || e.fake.sendCount() != 3 {
		t.Fatalf("%+v %v sends %d", r, err, e.fake.sendCount())
	}
	var lim string
	if err := e.adm.Pool.QueryRow(bg(), `SELECT string_agg(name || '=' || value::text, ',' ORDER BY name) FROM outbox.limits WHERE name LIKE 'whatsapp_%'`).Scan(&lim); err != nil {
		t.Fatal(err)
	}
	if lim != "whatsapp_per_10min=3,whatsapp_per_day=30,whatsapp_per_hour=6" {
		t.Fatalf("limits %s", lim)
	}
}

// AC10 (updated BUI-34 / migration 068 / Security Reviewer 34-r0 Q5b): an identical
// folded body (24+ chars) to the SAME chat within 10 minutes is refused as
// duplicate_body, a 2nd distinct chat is allowed, and a 3rd distinct chat
// within 24 hours is refused as broadcast_body (neither counts toward the trip).
func TestAC10_IdenticalBodyToAnotherChatIsRefused(t *testing.T) {
	e := newWEnv(t)
	e.enable()
	e.approvedA(testutil.PhoneJID, bodyOne)
	e.dispatchOK()

	// Same text to the same chat within 10 min -> refused duplicate_body, no trip.
	dSame := e.approvedA(testutil.PhoneJID, "  "+strings.ToUpper(bodyOne)+"\n")
	r, err := e.d.RunOnce(bg())
	if err != nil || r.Code != wadispatch.CodeFailed {
		t.Fatalf("same chat within 10 min: %+v %v", r, err)
	}
	if got := e.row(dSame.ID); got.state != "failed" || got.result != "duplicate_body" {
		t.Fatalf("same chat row: %+v", got)
	}
	if e.fake.sendCount() != 1 {
		t.Fatalf("sends %d, want 1", e.fake.sendCount())
	}
	if on, _ := e.disp.ControlEnabled(bg(), "whatsapp"); !on {
		t.Fatal("a duplicate-body refusal tripped the channel")
	}

	// Same text to a 2nd distinct chat within 24 h -> sends.
	e.approvedA("15550100124@s.whatsapp.net", "  "+strings.ToUpper(bodyOne)+"\n")
	if r, err := e.d.RunOnce(bg()); err != nil || r.Code != wadispatch.CodeSent {
		t.Fatalf("2nd distinct chat: %+v %v", r, err)
	}
	if e.fake.sendCount() != 2 {
		t.Fatalf("sends %d, want 2", e.fake.sendCount())
	}

	// Reset per-10-min cap by backdating claimed_at by 1 hour (still well within 24 h)
	// so the 3rd distinct chat is tested against broadcast_body rather than whatsapp_per_10min.
	if _, err := e.adm.Pool.Exec(bg(), `UPDATE outbox.items SET claimed_at = now() - interval '1 hour' WHERE state = 'sent'`); err != nil {
		t.Fatal(err)
	}

	// Same text to a 3rd distinct chat within 24 h -> refused broadcast_body, no trip.
	d3 := e.approvedA("15550100125@s.whatsapp.net", bodyOne)
	r, err = e.d.RunOnce(bg())
	if err != nil || r.Code != wadispatch.CodeFailed {
		t.Fatalf("3rd distinct chat: %+v %v", r, err)
	}
	if got := e.row(d3.ID); got.state != "failed" || got.result != "broadcast_body" {
		t.Fatalf("3rd distinct chat row: %+v", got)
	}
	if e.fake.sendCount() != 2 {
		t.Fatalf("sends %d, want 2", e.fake.sendCount())
	}
	if on, _ := e.disp.ControlEnabled(bg(), "whatsapp"); !on {
		t.Fatal("a broadcast-body refusal tripped the channel")
	}
}

// AC11 as changed in Round 104 (the owner t299u): there are no quiet hours. An
// approved row is claimed and sent at 23:30, 00:30, 03:30 and 07:30 London, in
// winter (GMT) and in summer (BST). One env per time: the SQL caps (3 per 10
// minutes) would otherwise refuse the fourth send, which is not what this tests.
func TestAC11_NoQuietHoursAnApprovedSendGoesAtNight(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   time.Time
	}{
		{"winter_2330", time.Date(2026, 11, 30, 23, 30, 0, 0, time.UTC)},
		{"winter_0030", time.Date(2026, 11, 30, 0, 30, 0, 0, time.UTC)},
		{"winter_0330", time.Date(2026, 11, 30, 3, 30, 0, 0, time.UTC)},
		{"winter_0730", time.Date(2026, 11, 30, 7, 30, 0, 0, time.UTC)},
		{"summer_2330", time.Date(2026, 7, 1, 22, 30, 0, 0, time.UTC)}, // 23:30 BST
		{"summer_0730", time.Date(2026, 7, 1, 6, 30, 0, 0, time.UTC)},  // 07:30 BST
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newWEnv(t)
			e.enable()
			d := e.approvedA(testutil.PhoneJID, bodyOne)
			at := tc.at
			e.d.Now = func() time.Time { return at }
			e.dispatchOK()
			if e.fake.sendCount() != 1 || e.row(d.ID).state != "sent" {
				t.Fatalf("not sent at night: %d sends, state %s", e.fake.sendCount(), e.row(d.ID).state)
			}
		})
	}
}

// A disconnected client is not claimed against; one that drops mid-send is a
// definite non-send, not an unknown.
func TestNotConnectedIsNotClaimedAndADropBeforeSendIsFailed(t *testing.T) {
	e := newWEnv(t)
	e.enable()
	d := e.approvedA(testutil.PhoneJID, bodyOne)
	e.fake.connected = false
	if r, _ := e.d.RunOnce(bg()); r.Code != wadispatch.CodeNotConnected || e.row(d.ID).state != "approved" {
		t.Fatalf("%+v", r)
	}
	e.fake.connected = true
	e.fake.sendErr = whatsmeow.ErrNotConnected
	if r, _ := e.d.RunOnce(bg()); r.Code != wadispatch.CodeFailed {
		t.Fatalf("%+v", r)
	}
	if got := e.row(d.ID); got.state != "failed" || got.result != "not_connected" {
		t.Fatalf("%+v", got)
	}
}

// A send that may have reached the server is unknown and is never retried.
func TestAmbiguousSendErrorIsUnknownAndNotRetried(t *testing.T) {
	e := newWEnv(t)
	e.enable()
	d := e.approvedA(testutil.PhoneJID, bodyOne)
	e.fake.sendErr = whatsmeow.ErrMessageTimedOut
	r, _ := e.d.RunOnce(bg())
	if r.Code != wadispatch.CodeUnknown {
		t.Fatalf("%+v", r)
	}
	e.fake.sendErr = nil
	for i := 0; i < 2; i++ {
		_, _ = e.d.RunOnce(bg())
	}
	if e.fake.sendCount() != 1 || e.row(d.ID).state != "unknown" {
		t.Fatalf("sends %d state %s", e.fake.sendCount(), e.row(d.ID).state)
	}
}

// Self chat and unsupported chats are refused before any call.
func TestOwnChatAndNonChatJIDsAreRefused(t *testing.T) {
	for _, chat := range []string{selfJIDStr, "status@broadcast", "120363000000000@newsletter"} {
		t.Run(strings.SplitN(chat, "@", 2)[1], func(t *testing.T) {
			e := newWEnv(t)
			e.enable()
			d := e.draft("message", "B", map[string]any{"chat_jid": chat, "handle_kind": "whatsapp_jid", "handle": chat}, map[string]any{"text": bodyOne})
			e.forceApprove(d.ID)
			r, _ := e.d.RunOnce(bg())
			if r.Code != wadispatch.CodeFailed || e.fake.sendCount() != 0 {
				t.Fatalf("%s: %+v", chat, r)
			}
		})
	}
}

// A group reply (class B) is sent to the group with the quoted sender as participant.
func TestGroupReplyQuotesTheSender(t *testing.T) {
	e := newWEnv(t)
	e.enable()
	tg := map[string]any{"chat_jid": testutil.GroupJID, "handle_kind": "whatsapp_jid", "handle": testutil.GroupJID, "is_group": true,
		"quote": map[string]any{"message_id": "3EB0GROUPSOURCE000001", "sender_jid": testutil.PhoneJID}}
	d := e.draft("reply", "B", tg, map[string]any{"text": bodyOne})
	e.forceApprove(d.ID)
	e.dispatchOK()
	ci := e.fake.msgs[0].GetExtendedTextMessage().GetContextInfo()
	if ci.GetParticipant() != testutil.PhoneJID || !strings.Contains(e.fake.order(), "markread:3EB0GROUPSOURCE000001") {
		t.Fatalf("participant %q order %s", ci.GetParticipant(), e.fake.order())
	}
}

// Logs carry no JID, text or message id.
func TestDispatcherLogsCarryNoIdentifiers(t *testing.T) {
	e := newWEnv(t)
	e.enable()
	logs := testutil.CaptureLogs(t)
	e.approvedA(testutil.PhoneJID, bodyOne)
	e.fake.sendErr = whatsmeow.ErrMessageTimedOut
	_, _ = e.d.RunOnce(bg())
	e.fake.sendErr = whatsmeow.ErrNotConnected
	e.approvedA("15550100124@s.whatsapp.net", "FAKE-WA-BODY a different text for the log check")
	_, _ = e.d.RunOnce(bg())
	e.d.Guard(bg(), "temporary_ban")
	testutil.AssertNoIdentifiers(t, "slog output", logs.String(), testutil.PhoneJID, "15550100123", "15550100124", selfJIDStr, bodyOne, "3EB0")
}

// --- AC2: ban and disconnect signals -----------------------------------------------

func TestAC2_EverySignalTripsTheKillSwitchAndStopsSending(t *testing.T) {
	for _, kind := range []string{SignalTemporaryBan, SignalLoggedOut, SignalClientOutdate, SignalStreamReplace, SignalBadUserAgent} {
		t.Run(kind, func(t *testing.T) {
			e := newWEnv(t)
			e.enable()
			d := e.approvedA(testutil.PhoneJID, bodyOne)
			e.d.Guard(bg(), kind)
			var code string
			var en bool
			if err := e.adm.Pool.QueryRow(bg(), `SELECT enabled, COALESCE(tripped_code, '') FROM outbox.control WHERE channel = 'whatsapp'`).Scan(&en, &code); err != nil {
				t.Fatal(err)
			}
			if en || code != kind {
				t.Fatalf("enabled=%v code=%q", en, code)
			}
			if !e.d.Halted() {
				t.Fatal("not halted")
			}
			if r, _ := e.d.RunOnce(bg()); r.Code != wadispatch.CodeDisabled || e.fake.sendCount() != 0 || e.row(d.ID).state != "approved" {
				t.Fatalf("%+v", r)
			}
			// Even if the owner enables the row again, this process stays halted
			// until it restarts: no send follows a ban without a restart and a look.
			e.enable()
			if r, _ := e.d.RunOnce(bg()); r.Code != wadispatch.CodeHalted || e.fake.sendCount() != 0 {
				t.Fatalf("after re-enable: %+v", r)
			}
		})
	}
	t.Run("unknown_kind_does_nothing", func(t *testing.T) {
		e := newWEnv(t)
		e.enable()
		e.d.Guard(bg(), "disconnected")
		if e.d.Halted() {
			t.Fatal("a plain disconnect halted the dispatcher")
		}
	})
}

func TestAC2_LibraryEventsMapToSignalsAndStopReconnect(t *testing.T) {
	cases := []struct {
		evt  any
		kind string
	}{
		{&events.TemporaryBan{Code: events.TempBanSentToTooManyPeople, Expire: time.Hour}, SignalTemporaryBan},
		{&events.LoggedOut{Reason: events.ConnectFailureLoggedOut}, SignalLoggedOut},
		{&events.ClientOutdated{}, SignalClientOutdate},
		{&events.StreamReplaced{}, SignalStreamReplace},
		{&events.ConnectFailure{Reason: events.ConnectFailureBadUserAgent}, SignalBadUserAgent},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			st := testutil.Store(t)
			var got []Signal
			r := &Runner{Store: st, SessionDir: t.TempDir(), Signals: func(_ context.Context, s Signal) { got = append(got, s) }}
			logs := testutil.CaptureLogs(t)
			if !r.onEvent(bg(), nil, tc.evt) {
				t.Fatal("event not handled")
			}
			if len(got) != 1 || got[0].Kind != tc.kind {
				t.Fatalf("signals %+v", got)
			}
			if !r.noReconnect.Load() {
				t.Fatal("no-reconnect flag not set")
			}
			if !logs.Has(t, "whatsapp_channel_signal") {
				t.Fatalf("no alert line: %s", logs)
			}
			// Our hook refuses to reconnect from now on, whatever the failure count.
			hook := r.reconnectHook(bg(), func() int { return 1 }, func(context.Context, time.Duration) bool { return true })
			if hook(errors.New("x")) {
				t.Fatal("reconnect allowed after a fatal signal")
			}
		})
	}
	// ConnectFailure with another reason is the library's to retry.
	if _, ok := onSignalEvent(&events.ConnectFailure{Reason: events.ConnectFailureServiceUnavailable}); ok {
		t.Fatal("a 503 is not a fatal signal")
	}
}

// BUI-29: if the claimed WhatsApp row is no longer in 'sending' when the
// pre-send row-locked re-check runs, no SendMessage happens, the outcome is
// logged as dispatch_recheck_<state>, and the row stays unchanged.
func TestBUI29_WhatsAppDispatchRecheckAbortsSendWhenStateNotSending(t *testing.T) {
	e := newWEnv(t)
	e.enable()
	d := e.approvedA("15550100123@s.whatsapp.net", bodyOne)
	logs := testutil.CaptureLogs(t)
	e.d.Fault = func(point string) {
		if point != wadispatch.PointAfterClaim {
			return
		}
		tx, err := e.adm.Pool.Begin(bg())
		if err != nil {
			t.Fatalf("begin replica tx: %v", err)
		}
		if _, err := tx.Exec(bg(), `SET LOCAL session_replication_role = replica`); err != nil {
			_ = tx.Rollback(bg())
			t.Fatalf("replica: %v", err)
		}
		if _, err := tx.Exec(bg(), `UPDATE outbox.items SET state = 'cancelled' WHERE id = $1::uuid`, d.ID); err != nil {
			_ = tx.Rollback(bg())
			t.Fatalf("set cancelled: %v", err)
		}
		if err := tx.Commit(bg()); err != nil {
			t.Fatalf("commit replica tx: %v", err)
		}
	}
	res, err := e.d.RunOnce(bg())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if res.Code != "dispatch_recheck_cancelled" || res.ID != d.ID {
		t.Fatalf("RunOnce result = %+v, want code=dispatch_recheck_cancelled id=%s", res, d.ID)
	}
	if e.fake.sendCount() != 0 {
		t.Fatalf("WhatsApp SendMessage count = %d, want 0", e.fake.sendCount())
	}
	if got := e.row(d.ID).state; got != "cancelled" {
		t.Fatalf("row state = %q, want cancelled", got)
	}
	text := logs.String()
	if !strings.Contains(text, "dispatch_recheck_cancelled") {
		t.Fatalf("logs missing dispatch_recheck_cancelled: %s", text)
	}
	testutil.AssertNoIdentifiers(t, "wa recheck log", text, "15550100123", bodyOne)
}
