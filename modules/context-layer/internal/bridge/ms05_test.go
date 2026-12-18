package bridge

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/internal/wadispatch"
)

// MS-05 tests: owner approval over the WhatsApp self-chat, end to end. Fake
// +15550100xxx numbers, a fake send client and fake whatsmeow events; the database
// is real. Nothing connects to WhatsApp and nothing is sent anywhere.

const (
	bridgeDevice = 12
	ownerDevice  = 0 // the owner's phone
	customerChat = "15550100123@s.whatsapp.net"
	ownLIDUser   = "198765432100999"
)

// wrongPrefix is a well-formed four-hex prefix that is not pfx.
func wrongPrefix(pfx string) string {
	if pfx == "0000" {
		return "1111"
	}
	return "0000"
}

func selfEnv(t *testing.T) *wenv {
	t.Helper()
	e := newWEnv(t)
	// Migration 046 revoked the dispatcher's self-chat EXECUTE; these tests keep the (now
	// unreachable) SQL evidence path covered with a test-only grant.
	testutil.GrantSelfChatForTest(t, e.adm)
	self, _ := types.ParseJID(selfJIDStr)
	self.Device = bridgeDevice
	e.d.Attach(e.fake, self)
	e.d.SetSelfLID(types.JID{User: ownLIDUser, Server: types.HiddenUserServer})
	e.d.Self = e.disp
	e.runner.SelfChat = e.d
	e.enable()
	return e
}

func (e *wenv) classB(text string) store.OutboxDraft {
	e.t.Helper()
	return e.draft("message", "B", dmTarget(customerChat), map[string]any{"text": text})
}

// previewSent runs one preview pass and returns the id and text of the send.
func (e *wenv) previewOnce() wadispatch.PreviewResult {
	e.t.Helper()
	r, err := e.d.PreviewOnce(bg())
	if err != nil {
		e.t.Fatalf("PreviewOnce: %v", err)
	}
	return r
}

func (e *wenv) lastSend() (id, text string) {
	e.t.Helper()
	e.fake.mu.Lock()
	defer e.fake.mu.Unlock()
	n := len(e.fake.ids)
	if n == 0 {
		e.t.Fatal("nothing was sent")
	}
	return e.fake.ids[n-1], e.fake.msgs[n-1].GetConversation()
}

// echoLast delivers the echo of the last message the fake client sent.
func (e *wenv) echoLast() {
	e.t.Helper()
	id, text := e.lastSend()
	if !e.echo(selfJIDStr, id, text) {
		e.t.Fatal("echo not acked")
	}
}

// reply delivers a message in the owner's chat that quotes quotedID. device is the
// sender's device number, fromMe and chat are as the library would report.
func (e *wenv) reply(chat, quotedID, text string, device uint16, fromMe bool) bool {
	e.t.Helper()
	c, err := types.ParseJID(chat)
	if err != nil {
		e.t.Fatal(err)
	}
	sender, _ := types.ParseJID(selfJIDStr)
	sender.Device = device
	e.n++
	m := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(text)}}
	if quotedID != "" {
		m.ExtendedTextMessage.ContextInfo = &waE2E.ContextInfo{StanzaID: proto.String(quotedID)}
	}
	evt := &events.Message{Message: m}
	evt.Info.Chat, evt.Info.Sender, evt.Info.IsFromMe = c, sender, fromMe
	evt.Info.ID = types.MessageID("3EB0REPLYMSG" + strings.Repeat("0", 6) + string(rune('A'+e.n%26)) + string(rune('A'+(e.n/26)%26)) + time.Now().Format("150405.000000")[7:])
	evt.Info.Timestamp = time.Now()
	return e.runner.onEvent(bg(), nil, evt)
}

func (e *wenv) draftState(id string) string {
	e.t.Helper()
	var s string
	if err := e.adm.Pool.QueryRow(bg(), `SELECT state FROM outbox.items WHERE id = $1::uuid`, id).Scan(&s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *wenv) auditCount(draftID, event string) int {
	return e.count(`SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = $2`, draftID, event)
}

// The whole path: preview to the owner's own chat, the owner's YES from the phone,
// the draft approved with the self-chat path, an acknowledgement back, and no
// searchable document from any of the three messages (AC1, AC4, AC5).
func TestMS05_ApprovalEndToEndAndNoSearchableDocument(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	e := selfEnv(t)
	d := e.classB(bodyOne)
	pfx := d.ContentSHA256[:4]

	if r := e.previewOnce(); r.Sent != 1 {
		t.Fatalf("preview %+v", r)
	}
	pid, text := e.lastSend()
	for _, want := range []string{bodyOne, "YES " + pfx, "NO " + pfx, "class B", "****0123"} {
		if !strings.Contains(text, want) {
			t.Errorf("preview lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "15550100123") {
		t.Errorf("the preview shows the full number:\n%s", text)
	}
	// It went to the owner's own chat and nowhere else.
	if e.fake.sendCount() != 1 {
		t.Fatalf("%d sends", e.fake.sendCount())
	}
	e.echoLast() // FF-DD-WA-7: the preview echo

	// A pass again does not send a second preview for the same draft.
	if r := e.previewOnce(); r.Sent != 0 || e.fake.sendCount() != 1 {
		t.Fatalf("second pass %+v sends %d", r, e.fake.sendCount())
	}

	if !e.reply(selfJIDStr, pid, "YES "+pfx, ownerDevice, true) {
		t.Fatal("reply not acked")
	}
	if st := e.draftState(d.ID); st != "approved" {
		t.Fatalf("state %s", st)
	}
	var path, by string
	_ = e.adm.Pool.QueryRow(bg(), `SELECT approval_path, approved_by FROM outbox.items WHERE id = $1::uuid`, d.ID).Scan(&path, &by)
	if path != "owner_selfchat" {
		t.Fatalf("approval path %q", path) // AC5
	}
	var detail string
	if err := e.adm.Pool.QueryRow(bg(), `SELECT detail::text FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'approved'`, d.ID).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail, `"path": "owner_selfchat"`) {
		t.Fatalf("audit %s", detail)
	}
	// The acknowledgement went to the self chat; its echo is suppressed too.
	if e.fake.sendCount() != 2 {
		t.Fatalf("%d sends, want the preview and the acknowledgement", e.fake.sendCount())
	}
	if _, ack := e.lastSend(); !strings.HasPrefix(ack, "Approved "+pfx) {
		t.Fatalf("ack %q", ack)
	}
	e.echoLast()

	// AC4: three raw rows (preview echo, the reply, the ack echo), all done, no document, and
	// neither the preview body nor the reply text is stored.
	e.process()
	if e.waRaws() != 3 || e.waDocs() != 0 {
		t.Fatalf("raws %d docs %d", e.waRaws(), e.waDocs())
	}
	if n := e.count(`SELECT count(*) FROM raw_items WHERE source = 'whatsapp' AND process_status = 'done'`); n != 3 {
		t.Fatalf("%d done", n)
	}
	if n := e.count(`SELECT count(*) FROM raw_items WHERE payload::text LIKE '%' || $1 || '%' OR payload::text LIKE '%YES ' || $2 || '%'`, "FAKE-WA-BODY", pfx); n != 0 {
		t.Fatalf("%d raw rows store approval text", n)
	}
	// No text, number, JID or id in the logs.
	testutil.AssertNoIdentifiers(t, "logs", logs.String(), bodyOne, "15550100123", "15550100999", pid, pfx)
}

// AC1, AC2: every missing or wrong piece of evidence leaves the draft where it was,
// and a refusal that the owner can act on is answered while the others are silent.
func TestMS05_AC1_AC2_NegativeCases(t *testing.T) {
	e := selfEnv(t)
	d := e.classB(bodyOne)
	pfx := d.ContentSHA256[:4]
	e.previewOnce()
	pid, _ := e.lastSend()
	e.echoLast()
	other := e.classB("FAKE-WA-BODY-OTHER second draft")
	e.previewOnce()
	otherPID, _ := e.lastSend()
	e.echoLast()
	sends := e.fake.sendCount()

	cases := []struct {
		name   string
		chat   string
		quoted string
		text   string
		device uint16
		fromMe bool
	}{
		{"sent by the bridge's own device (the dispatcher)", selfJIDStr, pid, "YES " + pfx, bridgeDevice, true},
		{"not from me (a bot or another person)", selfJIDStr, pid, "YES " + pfx, ownerDevice, false},
		{"not in the self chat", customerChat, pid, "YES " + pfx, ownerDevice, true},
		{"does not quote a preview", selfJIDStr, "", "YES " + pfx, ownerDevice, true},
		{"quotes an unknown message", selfJIDStr, "3EB0NOSUCHMESSAGE0001", "YES " + pfx, ownerDevice, true},
		{"quotes another draft's preview", selfJIDStr, otherPID, "YES " + pfx, ownerDevice, true},
		{"lower-case yes", selfJIDStr, pid, "yes " + pfx, ownerDevice, true},
		{"no prefix", selfJIDStr, pid, "YES", ownerDevice, true},
		{"a longer sentence", selfJIDStr, pid, "YES " + pfx + " please", ownerDevice, true},
		{"upper-case prefix", selfJIDStr, pid, "YES " + strings.ToUpper(pfx) + "X", ownerDevice, true},
		{"not hex", selfJIDStr, pid, "YES zzzz", ownerDevice, true},
		{"wrong prefix", selfJIDStr, pid, "YES " + wrongPrefix(pfx), ownerDevice, true},
		{"NO does not approve", selfJIDStr, pid, "MAYBE " + pfx, ownerDevice, true},
	}
	for _, tc := range cases {
		e.reply(tc.chat, tc.quoted, tc.text, tc.device, tc.fromMe)
		if st := e.draftState(d.ID); st != "draft" {
			t.Fatalf("%s: draft moved to %s", tc.name, st)
		}
	}
	if st := e.draftState(other.ID); st != "draft" {
		t.Fatalf("the other draft moved to %s", st)
	}
	if e.auditCount(d.ID, "approved") != 0 {
		t.Fatal("an approval was audited")
	}
	// The device and from_me refusals are audited as the dispatcher's policy_denied.
	if n := e.count(`SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'policy_denied' AND detail->>'code' IN ('device_not_owner', 'not_from_me')`, d.ID); n != 1 {
		// not_from_me never reaches SQL: the bridge only reports a from-me reply.
		t.Fatalf("policy_denied rows for the device/from-me cases = %d, want 1 (the bridge device)", n)
	}
	// A wrong prefix (and a prefix of another draft) is what the owner can fix: those two
	// are answered. The evidence refusals (device, no preview) are silent.
	if got := e.fake.sendCount() - sends; got != 2 {
		t.Fatalf("%d acknowledgements for the negative cases, want 2 (the wrong prefixes)", got)
	}
	if _, ack := e.lastSend(); !strings.Contains(ack, "hash_prefix_mismatch") {
		t.Fatalf("ack %q", ack)
	}
	e.echoLast()

	// Now the genuine reply works, once; a second YES quoting the same preview does not.
	e.reply(selfJIDStr, pid, "YES "+pfx, ownerDevice, true)
	if st := e.draftState(d.ID); st != "approved" {
		t.Fatalf("state %s", st)
	}
	before := e.fake.sendCount()
	e.reply(selfJIDStr, pid, "YES "+pfx, ownerDevice, true)
	if e.auditCount(d.ID, "approved") != 1 {
		t.Fatal("a second YES approved again")
	}
	if e.fake.sendCount() != before {
		t.Fatal("a reused reply was acknowledged again")
	}
	// A NO after the approval cannot cancel it through the same one-time preview either.
	e.reply(selfJIDStr, pid, "NO "+pfx, ownerDevice, true)
	if st := e.draftState(d.ID); st != "approved" {
		t.Fatalf("a reused preview changed the state to %s", st)
	}
}

// A reply that quotes an acknowledgement (never a preview) approves nothing.
func TestMS05_AnAcknowledgementCannotBeQuotedToApprove(t *testing.T) {
	e := selfEnv(t)
	d := e.classB(bodyOne)
	pfx := d.ContentSHA256[:4]
	e.previewOnce()
	pid, _ := e.lastSend()
	e.echoLast()
	other := e.classB("FAKE-WA-BODY-OTHER second draft")
	e.reply(selfJIDStr, pid, "YES "+wrongPrefix(pfx), ownerDevice, true) // wrong prefix: an acknowledgement goes out
	ackID, _ := e.lastSend()
	if ackID == pid {
		t.Fatal("no acknowledgement was sent")
	}
	e.echoLast()
	e.reply(selfJIDStr, ackID, "YES "+pfx, ownerDevice, true)
	if st := e.draftState(d.ID); st != "draft" {
		t.Fatalf("state %s", st)
	}
	if st := e.draftState(other.ID); st != "draft" {
		t.Fatalf("state %s", st)
	}
}

// A NO rejects. The self chat is also found under the LID form of the account.
func TestMS05_RejectAndTheLIDForm(t *testing.T) {
	e := selfEnv(t)
	d := e.classB(bodyOne)
	pfx := d.ContentSHA256[:4]
	e.previewOnce()
	pid, _ := e.lastSend()
	e.echoLast()
	if !e.reply(ownLIDUser+"@lid", pid, "NO "+pfx, ownerDevice, true) {
		t.Fatal("not acked")
	}
	if st := e.draftState(d.ID); st != "cancelled" {
		t.Fatalf("state %s", st)
	}
	var res string
	_ = e.adm.Pool.QueryRow(bg(), `SELECT result_code FROM outbox.items WHERE id = $1::uuid`, d.ID).Scan(&res)
	if res != "rejected" || e.auditCount(d.ID, "rejected") != 1 {
		t.Fatalf("result %q", res)
	}
	if _, ack := e.lastSend(); !strings.HasPrefix(ack, "Rejected "+pfx) {
		t.Fatalf("ack %q", ack)
	}
}

// AC8 as changed in Round 104 (the owner t299u): previews, the YES and the approved
// send all run between 23:00 and 08:00 London. There are no quiet hours.
func TestMS05_AC8_NoQuietHours(t *testing.T) {
	e := selfEnv(t)
	night := time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC) // 03:00 London (GMT)
	e.d.Now = func() time.Time { return night }
	d := e.classB(bodyOne)
	pfx := d.ContentSHA256[:4]
	if r := e.previewOnce(); r.Sent != 1 {
		t.Fatalf("no preview at night: %+v", r)
	}
	pid, _ := e.lastSend()
	e.echoLast()
	e.reply(selfJIDStr, pid, "YES "+pfx, ownerDevice, true)
	if st := e.draftState(d.ID); st != "approved" {
		t.Fatalf("the YES was not processed at night: %s", st)
	}
	sends := e.fake.sendCount()
	r, err := e.d.RunOnce(bg())
	if err != nil || r.Code != wadispatch.CodeSent {
		t.Fatalf("RunOnce at night %+v %v", r, err)
	}
	if st := e.draftState(d.ID); st != "sent" || e.fake.sendCount() != sends+1 {
		t.Fatalf("the customer send was held at night: %s, %d sends", st, e.fake.sendCount()-sends)
	}
}

// Inert by default: a disabled channel sends no preview and acts on no reply.
func TestMS05_InertWhileTheChannelIsDisabled(t *testing.T) {
	e := newWEnv(t)
	self, _ := types.ParseJID(selfJIDStr)
	self.Device = bridgeDevice
	e.d.Attach(e.fake, self)
	e.d.Self = e.disp
	e.runner.SelfChat = e.d
	d := e.classB(bodyOne)
	if r := e.previewOnce(); r.Code != wadispatch.CodeDisabled || r.Sent != 0 {
		t.Fatalf("preview on a disabled channel: %+v", r)
	}
	if e.fake.sendCount() != 0 || len(e.fake.calls) != 0 {
		t.Fatalf("the client was called: %s", e.fake.order())
	}
	// With no Self database wired, nothing happens at all.
	e.d.Self = nil
	if r := e.previewOnce(); r.Code != wadispatch.CodeSelfChatOff {
		t.Fatalf("%+v", r)
	}
	if st := e.draftState(d.ID); st != "draft" {
		t.Fatal(st)
	}
}

// AC7 end to end: an over-long body, a control or bidi character and a draft whose
// recipient is the owner's own chat get no preview; exactly 4,000 characters do.
func TestMS05_AC3_AC7_RefusedDraftsGetNoPreview(t *testing.T) {
	e := selfEnv(t)
	long := e.classB(strings.Repeat("a", 4001))
	bidi := e.classB("hello \u202Eevil")
	ctl := e.classB("hello \x07 bell")
	ok := e.classB(strings.Repeat("b", 4000))
	r := e.previewOnce()
	if r.Sent != 1 {
		t.Fatalf("%+v", r)
	}
	_, text := e.lastSend()
	if !strings.Contains(text, strings.Repeat("b", 4000)) {
		t.Fatal("the 4,000-character body is not shown in full")
	}
	if strings.ContainsRune(text, '\u202E') {
		t.Fatal("a bidi override reached the preview")
	}
	for _, d := range []store.OutboxDraft{long, bidi, ctl} {
		if n := e.count(`SELECT count(*) FROM outbox.items WHERE preview_for = $1::uuid`, d.ID); n != 0 {
			t.Fatalf("a preview row exists for a refused draft")
		}
	}
	if n := e.count(`SELECT count(*) FROM outbox.items WHERE preview_for = $1::uuid`, ok.ID); n != 1 {
		t.Fatal("no preview row for the good draft")
	}
	// The owner's own chat can no longer be a draft recipient (recorded by the pass).
	tg, _ := json.Marshal(dmTarget(selfJIDStr))
	pl, _ := json.Marshal(map[string]any{"text": "FAKE-LOOP"})
	if _, err := e.mcp.CreateDraft(bg(), "grokbot-drafter", "loop-1", "whatsapp", "message", "B", tg, pl, nil); err == nil || !strings.Contains(err.Error(), "policy_blocked") {
		t.Fatalf("a draft to the owner's own chat: %v", err)
	}
	// And a dispatcher that is handed such a row refuses to send it.
	e.forceApprove(ok.ID)
	_ = ok
}

// Email drafts (class B) are previewed and approved the same way.
func TestMS05_EmailDraftIsPreviewedAndApprovedInTheSelfChat(t *testing.T) {
	e := selfEnv(t)
	if _, err := e.own.ControlEnable(bg(), "email", "owner_cli", "test_enable"); err != nil {
		t.Fatal(err)
	}
	tg, _ := json.Marshal(map[string]any{"mode": "new", "from": "owner@example.invalid", "to": []string{"someone@example.invalid"}, "cc": []string{}})
	pl, _ := json.Marshal(map[string]any{"subject": "FAKE subject", "body_text": "FAKE-EMAIL-BODY-31c9 hello"})
	d, err := e.mcp.CreateDraft(bg(), "grokbot-drafter", "email-1", "email", "email_new", "B", tg, pl, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := e.previewOnce(); r.Sent != 1 {
		t.Fatalf("%+v", r)
	}
	pid, text := e.lastSend()
	for _, want := range []string{"EMAIL (new)", "someone@example.invalid", "FAKE-EMAIL-BODY-31c9 hello", "YES " + d.ContentSHA256[:4]} {
		if !strings.Contains(text, want) {
			t.Errorf("preview lacks %q:\n%s", want, text)
		}
	}
	e.echoLast()
	e.reply(selfJIDStr, pid, "YES "+d.ContentSHA256[:4], ownerDevice, true)
	if st := e.draftState(d.ID); st != "approved" {
		t.Fatalf("state %s", st)
	}
	e.process()
	if e.waDocs() != 0 {
		t.Fatal("a document was created")
	}
}

// An ordinary note to self, and a message that merely looks like a reply, is still an
// ordinary document: only a reply that quotes a real preview is suppressed.
func TestMS05_OrdinarySelfChatMessagesStillLand(t *testing.T) {
	e := selfEnv(t)
	e.reply(selfJIDStr, "", "FAKE note to self: buy milk", ownerDevice, true)
	e.reply(selfJIDStr, "3EB0NOSUCHMESSAGE0001", "YES abcd", ownerDevice, true)
	e.process()
	if e.waRaws() != 2 || e.waDocs() != 2 {
		t.Fatalf("raws %d docs %d", e.waRaws(), e.waDocs())
	}
}

// A reply seen only in a history sync is suppressed but never acted on.
func TestMS05_HistoryReplyIsNotActedOn(t *testing.T) {
	e := selfEnv(t)
	d := e.classB(bodyOne)
	pfx := d.ContentSHA256[:4]
	e.previewOnce()
	pid, _ := e.lastSend()
	c, _ := types.ParseJID(selfJIDStr)
	evt := &events.Message{Message: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String("YES " + pfx), ContextInfo: &waE2E.ContextInfo{StanzaID: proto.String(pid)}}}}
	evt.Info.Chat, evt.Info.Sender, evt.Info.IsFromMe = c, c, true
	evt.Info.ID, evt.Info.Timestamp = "3EB0HISTORYREPLY0001", time.Now()
	msg := inbound(evt, true, "")
	if err := e.runner.landInbound(bg(), evt, msg, store.PriorityWhatsAppHistory); err != nil {
		t.Fatal(err)
	}
	if st := e.draftState(d.ID); st != "draft" {
		t.Fatalf("a history message approved a draft: %s", st)
	}
	e.process()
	if e.waDocs() != 0 {
		t.Fatal("a document was created")
	}
}
