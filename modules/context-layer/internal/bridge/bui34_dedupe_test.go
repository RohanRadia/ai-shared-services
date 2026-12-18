package bridge

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/internal/wadispatch"
)

// BUI-34 (Security Reviewer 34-r0 MF1 & MF4): end-to-end WhatsApp dispatcher tests for
// resolved group/1:1 drafts (owner_words class B group dispatch) and the new
// duplicate_body (same chat, 10 min) + broadcast_body (3rd distinct chat, 24 h)
// policy refusal rules. Fake +15550100xxx / 1203630000000000xx@g.us handles
// only; fake whatsmeow client; nothing sends.

func TestBUI34_MF1_MF4_GroupDispatchAndDedupeAntiBroadcast(t *testing.T) {
	e := newWEnv(t)
	e.enable()
	testutil.OpenRGateForTest(t, e.own)
	execSQL := func(q string) {
		t.Helper()
		if _, err := e.adm.Pool.Exec(bg(), q); err != nil {
			t.Fatal(err)
		}
	}

	// 1. MF1: A group message draft (same target shape produced by thread_id /
	// reply_to_document_id resolution: {"chat_jid", "is_group": true}) approved
	// with owner_words (class B) is parsed and dispatched cleanly by wadispatch.
	const grpJID = "120363000000000088@g.us"
	grpTarget, _ := json.Marshal(map[string]any{"chat_jid": grpJID, "is_group": true})
	grpPayload, _ := json.Marshal(map[string]any{"text": "Hello Family Group fake group!"})
	dGrp, err := e.mcp.CreateDraft(bg(), "primary-bot-drafter", "bui34-grp-1", "whatsapp", "message", "B", grpTarget, grpPayload, nil)
	if err != nil {
		t.Fatalf("create group draft: %v", err)
	}
	nowTS := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
	owRes, err := e.mcp.ApproveOwnerWords(bg(), dGrp.ID, dGrp.ContentSHA256, "primary-bot-drafter", store.OwnerWordsEvidence{
		AshPosition: 9801, Timestamp: nowTS, ExactWords: "Send to Family Group",
	}, nowTS)
	if err != nil || !owRes.OK {
		t.Fatalf("approve group draft: %+v %v", owRes, err)
	}
	r, err := e.d.RunOnce(bg())
	if err != nil || r.Code != wadispatch.CodeSent || r.ID != dGrp.ID {
		t.Fatalf("group dispatch: %+v %v", r, err)
	}
	if e.fake.sendCount() != 1 {
		t.Fatalf("sendCount = %d, want 1", e.fake.sendCount())
	}

	// 2. MF4: same folded body (24+ chars) to 2nd chat 6h later sends; 3rd distinct
	// chat within 24h fails with broadcast_body; same chat within 10m fails with
	// duplicate_body; same chat after 10m sends; <24 chars never refused.
	const (
		chat1 = "15550100881@s.whatsapp.net"
		chat2 = "15550100882@s.whatsapp.net"
		chat3 = "15550100883@s.whatsapp.net"
		long  = "BUI-34 test message body that is longer than 24 characters."
		short = "Ok see you soon!"
	)
	e.approvedA(chat1, long)
	if r, err := e.d.RunOnce(bg()); err != nil || r.Code != wadispatch.CodeSent {
		t.Fatalf("chat1 first send: %+v %v", r, err)
	}

	// Same chat within 10 min -> duplicate_body, no trip.
	dDup := e.approvedA(chat1, "  "+strings.ToUpper(long)+"\n")
	if r, err := e.d.RunOnce(bg()); err != nil || r.Code != wadispatch.CodeFailed {
		t.Fatalf("same chat within 10m: %+v %v", r, err)
	}
	if got := e.row(dDup.ID); got.state != "failed" || got.result != "duplicate_body" {
		t.Fatalf("same chat row: %+v", got)
	}
	if on, _ := e.disp.ControlEnabled(bg(), "whatsapp"); !on {
		t.Fatal("duplicate_body tripped channel")
	}

	// Backdate chat1 send by 6 hours -> same chat after 10m sends, and 2nd chat 6h later sends.
	execSQL(`UPDATE outbox.items SET claimed_at = now() - interval '6 hours' WHERE state = 'sent'`)
	e.approvedA(chat2, long)
	if r, err := e.d.RunOnce(bg()); err != nil || r.Code != wadispatch.CodeSent {
		t.Fatalf("2nd chat 6h later: %+v %v", r, err)
	}

	// Same chat (chat1) after 10 min -> sends (still only 2 distinct chats total).
	e.approvedA(chat1, long)
	if r, err := e.d.RunOnce(bg()); err != nil || r.Code != wadispatch.CodeSent {
		t.Fatalf("chat1 after 10m: %+v %v", r, err)
	}

	// Clear 10-min rate cap while keeping all sends inside 24 h.
	execSQL(`UPDATE outbox.items SET claimed_at = now() - interval '2 hours' WHERE state = 'sent'`)

	// 3rd distinct chat within 24 h -> broadcast_body, no trip.
	dBcast := e.approvedA(chat3, long)
	if r, err := e.d.RunOnce(bg()); err != nil || r.Code != wadispatch.CodeFailed {
		t.Fatalf("3rd chat within 24h: %+v %v", r, err)
	}
	if got := e.row(dBcast.ID); got.state != "failed" || got.result != "broadcast_body" {
		t.Fatalf("3rd chat row: %+v", got)
	}
	if on, _ := e.disp.ControlEnabled(bg(), "whatsapp"); !on {
		t.Fatal("broadcast_body tripped channel")
	}

	// Short body (<24 chars) to same chat and 3 distinct chats -> always sends.
	execSQL(`UPDATE outbox.items SET claimed_at = now() - interval '2 days' WHERE claimed_at IS NOT NULL`)
	for i, ch := range []string{chat1, chat1, chat2, chat3} {
		if i == 3 {
			execSQL(`UPDATE outbox.items SET claimed_at = now() - interval '15 minutes' WHERE claimed_at > now() - interval '1 hour'`)
		}
		e.approvedA(ch, short)
		if r, err := e.d.RunOnce(bg()); err != nil || r.Code != wadispatch.CodeSent {
			t.Fatalf("short body %d (%s): %+v %v", i, ch, r, err)
		}
	}
}
