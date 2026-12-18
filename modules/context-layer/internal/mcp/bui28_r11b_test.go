package mcp

import (
	"context"
	"testing"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

// BUI-28 r11b (Security Reviewer ruling (b) on SA-RPT-127, migration 062): primary bot may draft a note to
// the owner's own chat; the response and the stored warnings carry owner_self (decided by
// the database, which alone knows the owner's numbers). Only approve_with_owner_words can
// approve it; every other client gets 403. Fake +15550100xxx numbers; nothing sends.

const (
	r11bOwnPhone = "15550100999"
	r11bOwnLID   = "198765432100999"
)

func TestBUI28R11b_AshDraftToOwnChatCarriesOwnerSelf(t *testing.T) {
	e := newMCPEnv(t)
	e.r11Setup()
	e.enableWA()
	disp := testutil.OpenRole(t, "context_dispatcher", 1)
	for _, u := range []string{r11bOwnPhone, r11bOwnLID} {
		if _, err := disp.RecordSelf(context.Background(), u); err != nil {
			t.Fatal(err)
		}
	}
	wa := func(client string, rcpt map[string]any) toolResp {
		return e.call(e.urlA, client, "draft_whatsapp_message", map[string]any{
			"text": "Fake note to self.", "idempotency_key": key(), "recipient": rcpt})
	}
	for _, rcpt := range []map[string]any{
		{"phone_e164": "+" + r11bOwnPhone},
		{"chat_jid": r11bOwnPhone + "@s.whatsapp.net"},
		{"chat_jid": r11bOwnLID + "@lid"},
	} {
		d := wa(AshOwnerClient, rcpt)
		if d.IsError || !hasWarning(d, "owner_self") {
			t.Fatalf("primary-bot draft to own chat %v: %s", rcpt, d.Raw)
		}
		if ws, _ := d.Body["warnings"].([]any); len(ws) == 0 || ws[0] != "owner_self" {
			t.Fatalf("owner_self not first: %s", d.Raw)
		}
		// Only the primary bot's own owner-words tool may approve it.
		for _, c := range []string{"grokbot-drafter", "owner-approver", "wa-drafter"} {
			if r := e.ownerWords(c, d); r.Status != 403 {
				t.Errorf("%s: status %d (%s), want 403", c, r.Status, r.Raw)
			}
		}
		r := e.ownerWords(AshOwnerClient, d)
		if r.IsError || r.str("channel") != "whatsapp" || !hasWarning(r, "owner_self") {
			t.Fatalf("owner words on a note to self: %s", r.Raw)
		}
		_ = e.call(e.urlA, AshOwnerClient, "cancel_draft", map[string]any{"draft_id": d.str("draft_id")})
	}
	// Another chat: no owner_self.
	if d := wa(AshOwnerClient, map[string]any{"chat_jid": "15550100123@s.whatsapp.net"}); d.IsError || hasWarning(d, "owner_self") {
		t.Fatalf("primary-bot draft to another chat: %s", d.Raw)
	} else {
		_ = e.call(e.urlA, AshOwnerClient, "cancel_draft", map[string]any{"draft_id": d.str("draft_id")})
	}
	// Any other drafter is still refused (MS-05 AC3).
	if d := wa("wa-drafter", map[string]any{"chat_jid": r11bOwnPhone + "@s.whatsapp.net"}); !d.IsError || d.str("error") != "policy_blocked" {
		t.Fatalf("wa-drafter draft to own chat: %s", d.Raw)
	}
}
