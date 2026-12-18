package bridge

import (
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// MS-09 (Architect 61-r1 S1 and S2): the self-chat YES re-checks class A, and a
// forwarded message is never approval evidence. Fake +15550100xxx numbers, a fake
// client and a real database. Nothing is sent anywhere.

// replyCtx is reply with a caller-built ContextInfo (the stanza id is set here).
func (e *wenv) replyCtx(quotedID, text string, mod func(*waE2E.ContextInfo)) bool {
	e.t.Helper()
	c, _ := types.ParseJID(selfJIDStr)
	sender, _ := types.ParseJID(selfJIDStr)
	sender.Device = ownerDevice
	e.n++
	ci := &waE2E.ContextInfo{StanzaID: proto.String(quotedID)}
	if mod != nil {
		mod(ci)
	}
	m := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(text), ContextInfo: ci}}
	evt := &events.Message{Message: m}
	evt.Info.Chat, evt.Info.Sender, evt.Info.IsFromMe = c, sender, true
	evt.Info.ID = types.MessageID("3EB0FWDREPLY" + strings.Repeat("0", 6) + string(rune('A'+e.n%26)) + string(rune('A'+(e.n/26)%26)) + time.Now().Format("150405.000000")[7:])
	evt.Info.Timestamp = time.Now()
	return e.runner.onEvent(bg(), nil, evt)
}

func (e *wenv) classAPreview(text string) (draftID, pfx, previewID string) {
	e.t.Helper()
	d := e.draft("message", "A", dmTarget(customerChat), map[string]any{"text": text})
	if r := e.previewOnce(); r.Sent != 1 {
		e.t.Fatalf("preview: %+v", r)
	}
	pid, _ := e.lastSend()
	e.echoLast()
	return d.ID, d.ContentSHA256[:4], pid
}

// S1: the owner closes the class A gate after the draft exists. A YES in the
// self-chat is refused in SQL: the draft stays a draft, the refusal is audited, and
// the owner is told why.
func TestMS09_S1_ClosedGateRefusesTheSelfChatYes(t *testing.T) {
	e := selfEnv(t)
	id, pfx, pid := e.classAPreview("FAKE-WA-BODY-A1 class A body")
	if _, err := e.own.ClassAGateSet(bg(), false, "owner_cli", "test_close"); err != nil {
		t.Fatal(err)
	}
	before := e.fake.sendCount()
	e.reply(selfJIDStr, pid, "YES "+pfx, ownerDevice, true)
	if st := e.draftState(id); st != "draft" {
		t.Fatalf("a class A draft moved to %s with the gate closed", st)
	}
	if e.auditCount(id, "approved") != 0 {
		t.Fatal("an approval was audited")
	}
	if n := e.count(`SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'policy_denied' AND detail->>'code' = 'class_a_gate_closed'`, id); n != 1 {
		t.Fatalf("policy_denied class_a_gate_closed rows = %d, want 1", n)
	}
	if got := e.fake.sendCount() - before; got != 1 {
		t.Fatalf("%d messages after the refused YES, want 1 (the acknowledgement to the owner)", got)
	}
	if _, ack := e.lastSend(); !strings.Contains(ack, "class_a_gate_closed") || strings.Contains(ack, "Approved") {
		t.Fatalf("ack %q", ack)
	}
	// The evidence was not burned: after the owner reopens the gate, a new reply
	// quoting the same preview approves.
	e.echoLast()
	if _, err := e.own.ClassAGateSet(bg(), true, "owner_cli", "test_open"); err != nil {
		t.Fatal(err)
	}
	e.reply(selfJIDStr, pid, "YES "+pfx, ownerDevice, true)
	if st := e.draftState(id); st != "approved" {
		t.Fatalf("state %s after reopening", st)
	}
}

// S1: the gate is open but the exact handle is no longer eligible (a revoked
// confirmation, a removed card). The YES is refused by the dispatcher before the
// approve function is called; nothing moves and nothing is claimed.
func TestMS09_S1_IneligibleHandleRefusesTheSelfChatYes(t *testing.T) {
	e := selfEnv(t)
	id, pfx, pid := e.classAPreview("FAKE-WA-BODY-A2 class A body")
	e.disp.SetClassAEligibility(noneEligible{})
	before := e.fake.sendCount()
	e.reply(selfJIDStr, pid, "YES "+pfx, ownerDevice, true)
	if st := e.draftState(id); st != "draft" {
		t.Fatalf("an ineligible class A draft moved to %s", st)
	}
	if e.auditCount(id, "approved") != 0 {
		t.Fatal("an approval was audited")
	}
	if got := e.fake.sendCount() - before; got != 1 {
		t.Fatalf("%d messages, want 1 (the acknowledgement)", got)
	}
	if _, ack := e.lastSend(); !strings.Contains(ack, "class_a_not_eligible") {
		t.Fatalf("ack %q", ack)
	}
	// No checker at all is also a refusal.
	e.echoLast()
	e.disp.SetClassAEligibility(nil)
	e.reply(selfJIDStr, pid, "YES "+pfx, ownerDevice, true)
	if st := e.draftState(id); st != "draft" {
		t.Fatalf("no checker: draft moved to %s", st)
	}
	// Eligible again: the same preview approves (the evidence was never burned).
	e.echoLast()
	e.disp.SetClassAEligibility(allEligible{})
	e.reply(selfJIDStr, pid, "YES "+pfx, ownerDevice, true)
	if st := e.draftState(id); st != "approved" {
		t.Fatalf("state %s", st)
	}
	e.process()
	if e.waDocs() != 0 {
		t.Fatal("a document was created")
	}
}

// S1 must not touch the NO direction or a class B draft: neither depends on
// eligibility.
func TestMS09_S1_NoAndClassBDoNotNeedEligibility(t *testing.T) {
	e := selfEnv(t)
	e.disp.SetClassAEligibility(noneEligible{})
	b := e.classB("FAKE-WA-BODY-B1 class B body")
	e.previewOnce()
	bpid, _ := e.lastSend()
	e.echoLast()
	e.reply(selfJIDStr, bpid, "YES "+b.ContentSHA256[:4], ownerDevice, true)
	if st := e.draftState(b.ID); st != "approved" {
		t.Fatalf("class B: state %s", st)
	}
	id, pfx, pid := e.classAPreview("FAKE-WA-BODY-A3 class A body")
	if _, err := e.own.ClassAGateSet(bg(), false, "owner_cli", "test_close"); err != nil {
		t.Fatal(err)
	}
	e.reply(selfJIDStr, pid, "NO "+pfx, ownerDevice, true)
	if st := e.draftState(id); st != "cancelled" && st != "rejected" {
		t.Fatalf("a NO on a class A draft with the gate closed left it %s", st)
	}
}

// S2: a forwarded YES (flag or score, on the reply or on the message it quotes)
// approves nothing and is not acknowledged; an ordinary YES still works afterwards.
func TestMS09_S2_ForwardedMessagesAreNotApprovalEvidence(t *testing.T) {
	e := selfEnv(t)
	d := e.classB("FAKE-WA-BODY-F1 forwarded test")
	pfx := d.ContentSHA256[:4]
	e.previewOnce()
	pid, _ := e.lastSend()
	e.echoLast()
	sends := e.fake.sendCount()

	cases := []struct {
		name string
		mod  func(*waE2E.ContextInfo)
	}{
		{"forwarded flag on the reply", func(c *waE2E.ContextInfo) { c.IsForwarded = proto.Bool(true) }},
		{"forwarding score on the reply", func(c *waE2E.ContextInfo) { c.ForwardingScore = proto.Uint32(2) }},
		{"forwarded quoted message", func(c *waE2E.ContextInfo) {
			c.QuotedMessage = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
				ContextInfo: &waE2E.ContextInfo{IsForwarded: proto.Bool(true)}}}
		}},
	}
	for _, tc := range cases {
		e.replyCtx(pid, "YES "+pfx, tc.mod)
		if st := e.draftState(d.ID); st != "draft" {
			t.Fatalf("%s: draft moved to %s", tc.name, st)
		}
	}
	if e.auditCount(d.ID, "approved") != 0 {
		t.Fatal("an approval was audited")
	}
	if e.fake.sendCount() != sends {
		t.Fatal("a forwarded reply was acknowledged")
	}
	// The forwarded replies burned no evidence: a genuine reply approves.
	e.replyCtx(pid, "YES "+pfx, nil)
	if st := e.draftState(d.ID); st != "approved" {
		t.Fatalf("state %s after the genuine reply", st)
	}
}
