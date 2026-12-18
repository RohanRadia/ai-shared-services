package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/bridge"
	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// MS-05: the daily cross-check of self-chat evidence against the landed raw row.
// Fake numbers only; nothing sends.

type ownerAll struct{}

func (ownerAll) ClassAEligibleIdentity(context.Context, string, string) (bool, string) {
	return true, "t"
}

func TestSelfChatEvidenceCheck(t *testing.T) {
	ctx := context.Background()
	admin := testutil.Store(t)
	// Migration 046 revoked this grant; the daily cross-check still has to be tested.
	testutil.GrantSelfChatForTest(t, admin)
	mcp := testutil.OpenRole(t, "context_mcp", 2)
	disp := testutil.OpenRole(t, "context_dispatcher", 2)
	own := testutil.OpenRole(t, "context_owner", 2)
	writer := testutil.OpenRole(t, "context_writer", 2)
	ret := testutil.OpenRole(t, "context_retention", 2)
	disp.SetClassAEligibility(ownerAll{})
	if _, err := own.ControlEnable(ctx, "whatsapp", "owner_cli", "test_enable"); err != nil {
		t.Fatal(err)
	}
	const selfChat = "15550100999@s.whatsapp.net"
	if _, err := disp.RecordSelf(ctx, "15550100999"); err != nil {
		t.Fatal(err)
	}
	n := 0
	// approve lands a reply with the given payload tweaks and approves a fresh draft with it.
	approve := func(tweak func(*payload.WhatsApp)) {
		n++
		tg, _ := json.Marshal(map[string]any{"chat_jid": "15550100123@s.whatsapp.net", "handle": "15550100123@s.whatsapp.net", "is_group": false})
		pl, _ := json.Marshal(map[string]any{"text": fmt.Sprintf("FAKE-BODY-%d", n)})
		d, err := mcp.CreateDraft(ctx, "grokbot-drafter", fmt.Sprintf("k-%d", n), "whatsapp", "message", "B", tg, pl, nil)
		if err != nil {
			t.Fatal(err)
		}
		pid := fmt.Sprintf("3EB0CHECKPREVIEW%04d", n)
		if r, err := disp.PreviewCreate(ctx, d.ID, pid, d.ContentSHA256, selfChat); err != nil || !r.OK {
			t.Fatalf("preview %+v %v", r, err)
		}
		msg := payload.WhatsApp{ChatJID: selfChat, SenderJID: "15550100999@s.whatsapp.net", MessageID: fmt.Sprintf("3EB0CHECKREPLY%05d", n),
			Timestamp: time.Now(), FromMe: true, Suppressed: true, QuotedID: pid}
		tweak(&msg)
		if err := bridge.Land(ctx, writer, msg); err != nil {
			t.Fatal(err)
		}
		rawID, ok, err := writer.RawItemID(ctx, "whatsapp", msg.SourceID())
		if err != nil || !ok {
			t.Fatalf("raw id %v %v", ok, err)
		}
		ev := store.SelfChatEvidence{Decision: "YES", HashPrefix: d.ContentSHA256[:4], FromMe: true, InSelfChat: true, SenderDevice: 0,
			BridgeDevice: 12, QuotedPreviewID: pid, EvidenceRawItemID: rawID, MessageAt: time.Now()}
		if r, err := disp.ApproveSelfChat(ctx, d.ID, d.ContentSHA256, ev); err != nil || !r.OK {
			t.Fatalf("approve %+v %v", r, err)
		}
	}
	logs := captureSlog(t)
	approve(func(*payload.WhatsApp) {})
	approve(func(m *payload.WhatsApp) { m.SenderJID = "15550100999:0@s.whatsapp.net" })
	if err := selfChatEvidenceCheck(ctx, ret); err != nil {
		t.Fatalf("genuine evidence flagged: %v", err)
	}
	if !strings.Contains(logs.String(), "mismatched=0") {
		t.Fatalf("log:\n%s", logs.String())
	}
	_ = admin

	bad := map[string]func(*payload.WhatsApp){
		"not from the owner":   func(m *payload.WhatsApp) { m.FromMe = false },
		"in another chat":      func(m *payload.WhatsApp) { m.ChatJID = "15550100123@s.whatsapp.net" },
		"sent by someone else": func(m *payload.WhatsApp) { m.SenderJID = "15550100123@s.whatsapp.net" },
		"not suppressed":       func(m *payload.WhatsApp) { m.Suppressed = false },
		"quotes another":       func(m *payload.WhatsApp) { m.QuotedID = "3EB0SOMETHINGELSE000" },
		"a group":              func(m *payload.WhatsApp) { m.IsGroup = true },
		"older than the draft": func(m *payload.WhatsApp) { m.Timestamp = time.Now().Add(-48 * time.Hour) },
	}
	for name, tw := range bad {
		// Each case on its own clean evidence set: the earlier approvals are aged out.
		tx, err := admin.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE outbox.selfchat_evidence SET used_at = now() - interval '3 days'`); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		approve(tw)
		err = selfChatEvidenceCheck(ctx, ret)
		if err == nil {
			t.Errorf("%s: not flagged", name)
		}
	}
	if out := logs.String(); !strings.Contains(out, "selfchat.evidence.mismatch") || strings.Contains(out, "447700900") || strings.Contains(out, "3EB0") || strings.Contains(out, "@") {
		t.Fatalf("log lines:\n%s", out)
	}
}
