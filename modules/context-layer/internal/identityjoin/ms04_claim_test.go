package identityjoin

import (
	"context"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// MS-04, the WhatsApp half of AC13: an approved class A WhatsApp draft is not a
// lasting right to send. The claim repeats the gate and re-asks the exact-handle
// eligibility of the chat. Real SQL, the real ClassAEligibleIdentity (a corpus
// reading role behind the dispatcher), a counter standing in for the provider
// that only a successful claim can reach. WhatsApp class A is owner_confirmed_at
// or 90-day outbound history to that exact handle, never the email CardDAV route.

func (c *claimEnv) approvedWhatsApp(t *testing.T, key, chat string) store.OutboxDraft {
	t.Helper()
	ctx := context.Background()
	if _, err := c.own.ControlEnable(ctx, "whatsapp", "owner_cli", "test_enable"); err != nil {
		t.Fatal(err)
	}
	d, err := c.mcp.CreateDraft(ctx, "grokbot-drafter", key, "whatsapp", "message", "A",
		mustJSON(map[string]any{"chat_jid": chat, "is_group": false}),
		mustJSON(map[string]any{"text": "Fake body for a fake test."}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := testutil.ApproveTokenForTest(t, c.mcp, d.ID, d.ContentSHA256, "owner-approver"); err != nil || !r.OK {
		t.Fatalf("approve: %+v %v", r, err)
	}
	return d
}

func (c *claimEnv) claimWA(t *testing.T, id string) store.OutboxClaimRow {
	t.Helper()
	row, err := c.disp.OutboxClaim(context.Background(), "whatsapp", id, 5*time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if row.Code == "ok" {
		c.provider++
	}
	return row
}

func TestMS04WhatsAppClaimRechecksEligibilityAndTheGate(t *testing.T) {
	ctx := context.Background()
	const chat = lidA // a LID chat: the exact handle is whatsapp_lid

	t.Run("not_eligible_means_no_provider_call", func(t *testing.T) {
		c := newClaimEnv(t)
		c.openGate(t)
		d := c.approvedWhatsApp(t, "k-ne", jidAlice)
		row := c.claimWA(t, "3EB0CLAIMCASE00000001")
		if row.Code != "class_a_not_eligible" || c.provider != 0 {
			t.Fatalf("claim %+v provider %d", row, c.provider)
		}
		if st, res := c.state(t, d.ID); st != "failed" || res != "class_a_not_eligible" {
			t.Fatalf("%s %s", st, res)
		}
	})

	t.Run("confirmed_then_unconfirmed_after_approval", func(t *testing.T) {
		c := newClaimEnv(t)
		c.openGate(t)
		// A live identity row for the exact JID, confirmed by the owner.
		c.wa(groupMsg(lidA, "", "", "friend"))
		c.drain(c.p)
		id, err := c.own.ConfirmIdentity(ctx, "whatsapp_lid", chat)
		if err != nil {
			t.Fatal(err)
		}
		d := c.approvedWhatsApp(t, "k-ok", chat)
		if err := c.own.UnconfirmIdentityByID(ctx, id); err != nil { // revoked after approval
			t.Fatal(err)
		}
		row := c.claimWA(t, "3EB0CLAIMCASE00000002")
		if row.Code != "class_a_not_eligible" || c.provider != 0 {
			t.Fatalf("claim %+v provider %d", row, c.provider)
		}
		if st, _ := c.state(t, d.ID); st != "failed" {
			t.Fatalf("state %s", st)
		}
		// Confirmed (and still approved): the same shape of draft does claim.
		if err := c.own.ConfirmIdentityByID(ctx, id); err != nil {
			t.Fatal(err)
		}
		c.approvedWhatsApp(t, "k-ok2", chat)
		if row := c.claimWA(t, "3EB0CLAIMCASE00000003"); row.Code != "ok" || c.provider != 1 {
			t.Fatalf("claim %+v provider %d", row, c.provider)
		}
	})

	t.Run("gate_closed_after_approval", func(t *testing.T) {
		c := newClaimEnv(t)
		c.openGate(t)
		c.wa(groupMsg(lidA, "", "", "friend"))
		c.drain(c.p)
		if _, err := c.own.ConfirmIdentity(ctx, "whatsapp_lid", chat); err != nil {
			t.Fatal(err)
		}
		d := c.approvedWhatsApp(t, "k-gate", chat)
		if _, err := c.own.ClassAGateSet(ctx, false, "owner_cli", "test_close"); err != nil {
			t.Fatal(err)
		}
		row := c.claimWA(t, "3EB0CLAIMCASE00000004")
		if row.Code != "class_a_gate_closed" || c.provider != 0 {
			t.Fatalf("claim %+v provider %d", row, c.provider)
		}
		if st, _ := c.state(t, d.ID); st != "cancelled" {
			t.Fatalf("state %s", st)
		}
	})

	t.Run("a_contact_card_is_not_whatsapp_eligibility", func(t *testing.T) {
		// The email CardDAV route never applies to WhatsApp: a card that lists
		// the number does not make the JID eligible.
		c := newClaimEnv(t)
		c.openGate(t)
		c.aliceContact()
		d := c.approvedWhatsApp(t, "k-card", jidAlice)
		row := c.claimWA(t, "3EB0CLAIMCASE00000005")
		if row.Code != "class_a_not_eligible" || c.provider != 0 {
			t.Fatalf("claim %+v provider %d", row, c.provider)
		}
		if st, _ := c.state(t, d.ID); st != "failed" {
			t.Fatalf("state %s", st)
		}
	})
}
