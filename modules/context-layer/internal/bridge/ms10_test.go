package bridge

import (
	"testing"

	"github.com/example-org/ai-context-layer/internal/selfchat"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// MS-10 AC2: with self-chat approval off (the default: the dispatcher has no self-chat
// surface, Self nil, and the bridge hook is not attached), a valid-looking reply from the
// owner's own phone in the owner's own chat, quoting a real preview with the right hash
// prefix, creates no approval row and moves no draft. The MS-05 code stays in the tree;
// TestMS05_* cover it when it is switched on.
func TestMS10_SelfChatOffCannotCreateAnApproval(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	e := newWEnv(t) // Self nil, runner.SelfChat nil: the default wiring
	e.enable()
	d := e.classB(bodyOne)
	pfx := d.ContentSHA256[:4]
	// A real approval_preview row bound to the draft, as MS-05 would have made.
	const pid = "3EB0PREVIEWMS10AAAA"
	if _, err := e.adm.Pool.Exec(bg(), `INSERT INTO outbox.items (channel, kind, created_by, idempotency_key, risk_class, target, payload,
	      content_sha256, provider_id, preview_for, expires_at)
	    SELECT channel, 'approval_preview', 'dispatcher', $2, 'B', '{}', jsonb_build_object('hash', content_sha256), repeat('a', 64), $2, id,
	           now() + interval '1 hour' FROM outbox.items WHERE id = $1::uuid`, d.ID, pid); err != nil {
		t.Fatal(err)
	}
	// Through the bridge: the reply lands (as suppressed evidence) and nothing acts on it.
	e.reply(selfJIDStr, pid, "YES "+pfx, ownerDevice, true)
	// Straight into the handler: a nil surface ignores it.
	err := e.d.HandleSelfChat(bg(), selfchat.Message{
		Text: "YES " + pfx, QuotedID: pid, FromMe: true, InSelfChat: true, SenderDevice: ownerDevice, BridgeDevice: bridgeDevice,
	})
	if err != nil {
		t.Fatal(err)
	}
	if r, err := e.d.PreviewOnce(bg()); err != nil || r.Code != wadispatchSelfChatOff {
		t.Fatalf("PreviewOnce with self-chat off: %+v %v", r, err)
	}
	if e.draftState(d.ID) != "draft" {
		t.Fatalf("the draft moved to %s", e.draftState(d.ID))
	}
	if n := e.count(`SELECT count(*) FROM outbox.approvals`); n != 0 {
		t.Fatalf("%d approval rows", n)
	}
	if n := e.count(`SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'approved'`, d.ID); n != 0 {
		t.Fatalf("%d approved audit events", n)
	}
	if n := e.count(`SELECT count(*) FROM outbox.selfchat_evidence`); n != 0 {
		t.Fatalf("%d evidence rows burned", n)
	}
	testutil.AssertNoIdentifiers(t, "logs", logs.String(), "15550100123", "15550100999")
}

const wadispatchSelfChatOff = "self_chat_off"
