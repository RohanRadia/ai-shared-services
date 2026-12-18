package identityjoin

import (
	"context"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// MS-03 AC13 (Security Reviewer 53-r1 / SA-RPT-30 R53-F1, claim-time half): an approved
// class A email draft is not a lasting right to send. The claim repeats the gate
// and the exact-handle eligibility. Every test here asserts that the claim is
// refused AND that nothing reached the provider: the "provider" is a counter the
// test would have to call after a successful claim, and the row never gets there.

type claimEnv struct {
	*classAEnv
	provider int // calls a dispatcher would have made after a good claim
}

func newClaimEnv(t *testing.T) *claimEnv {
	t.Helper()
	c := &claimEnv{classAEnv: newClassAEnv(t)}
	c.disp.SetClassAEligibility(c.mcp) // a role that can read the corpus
	return c
}

// approvedClassA opens the gate (done by the caller), drafts to the carded
// address and approves, exactly as the token path does.
func (c *claimEnv) approvedClassA(t *testing.T, key string) store.OutboxDraft {
	t.Helper()
	ctx := context.Background()
	if _, err := c.own.ControlEnable(ctx, "email", "owner_cli", "test_enable"); err != nil {
		t.Fatal(err)
	}
	d, err := c.mcp.CreateDraft(ctx, "grokbot-drafter", key, "email", "email_new", "A",
		mustJSON(map[string]any{"mode": "new", "from": "owner@example.invalid", "to": []string{cardAddr}, "cc": []string{}}),
		mustJSON(map[string]any{"subject": "Hello", "body_text": "Fake body for a fake test."}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := testutil.ApproveTokenForTest(t, c.mcp, d.ID, d.ContentSHA256, "owner-approver"); err != nil || !r.OK {
		t.Fatalf("approve: %+v %v", r, err)
	}
	return d
}

func (c *claimEnv) claim(t *testing.T, mid string) store.OutboxClaimRow {
	t.Helper()
	row, err := c.disp.OutboxClaim(context.Background(), "email", mid, 5*time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if row.Code == "ok" {
		c.provider++ // only a successful claim can lead to a provider call
	}
	return row
}

func (c *claimEnv) state(t *testing.T, id string) (state, result string) {
	t.Helper()
	var res *string
	if err := c.adm.Pool.QueryRow(context.Background(), `SELECT state, result_code FROM outbox.items WHERE id = $1::uuid`, id).Scan(&state, &res); err != nil {
		t.Fatal(err)
	}
	if res != nil {
		result = *res
	}
	return state, result
}

func (c *claimEnv) errorCount(t *testing.T) int {
	t.Helper()
	ctrl, err := c.own.ControlGet(context.Background(), "email")
	if err != nil {
		t.Fatal(err)
	}
	return ctrl.ConsecutiveErrors
}

func TestMS03AC13ClosedGateRefusesClaimOfApprovedClassA(t *testing.T) {
	c := newClaimEnv(t)
	c.openGate(t)
	c.card(cardAddr)
	d := c.approvedClassA(t, "ac13-gate")
	// the owner closes the gate after approval.
	if _, err := c.own.ClassAGateSet(context.Background(), false, "owner_cli", "test_close"); err != nil {
		t.Fatal(err)
	}
	row := c.claim(t, "<ac13-gate-0001@example.invalid>")
	if row.Code != "class_a_gate_closed" || row.ID != "" || c.provider != 0 {
		t.Fatalf("claim %+v provider calls %d", row, c.provider)
	}
	if st, res := c.state(t, d.ID); st != "cancelled" || res != "class_a_gate_closed" {
		t.Fatalf("row %s/%s", st, res)
	}
	if n := c.count(`SELECT count(*) FROM outbox.items WHERE provider_id IS NOT NULL AND id = $1::uuid`, d.ID); n != 0 {
		t.Fatal("a provider id was written for a refused claim")
	}
}

func TestMS03AC13TombstonedCardRefusesClaimAndIsNotASendError(t *testing.T) {
	c := newClaimEnv(t)
	c.openGate(t)
	c.card(cardAddr)
	d := c.approvedClassA(t, "ac13-card")
	// The claim works while the card is live (control: the same row, same gate).
	w := testutil.OpenRole(t, "context_writer", 2)
	if found, err := w.TombstoneSourceItem(context.Background(), "contacts", cardUID); err != nil || !found {
		t.Fatalf("tombstone: %v %v", found, err)
	}
	row := c.claim(t, "<ac13-card-0001@example.invalid>")
	if row.Code != "class_a_not_eligible" || row.ID != "" || len(row.Target) != 0 || c.provider != 0 {
		t.Fatalf("claim %+v provider calls %d", row, c.provider)
	}
	if st, res := c.state(t, d.ID); st != "failed" || res != "class_a_not_eligible" {
		t.Fatalf("row %s/%s", st, res)
	}
	if n := c.errorCount(t); n != 0 {
		t.Fatalf("a policy refusal counted as %d send errors", n)
	}
	if n := c.count(`SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'policy_denied'`, d.ID); n != 1 {
		t.Fatalf("policy_denied audit rows = %d", n)
	}
	if n := c.count(`SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'provider_ack'`, d.ID); n != 0 {
		t.Fatal("an ack was recorded")
	}
}

func TestMS03AC13LiveCardAndOpenGateStillClaim(t *testing.T) {
	c := newClaimEnv(t)
	c.openGate(t)
	c.card(cardAddr)
	d := c.approvedClassA(t, "ac13-ok")
	row := c.claim(t, "<ac13-ok-0001@example.invalid>")
	if row.Code != "ok" || row.ID != d.ID {
		t.Fatalf("claim %+v", row)
	}
	if st, _ := c.state(t, d.ID); st != "sending" {
		t.Fatalf("state %s", st)
	}
}

func TestMS03AC13NoCheckerFailsClosed(t *testing.T) {
	c := newClaimEnv(t)
	c.disp.SetClassAEligibility(nil)
	c.openGate(t)
	c.card(cardAddr)
	d := c.approvedClassA(t, "ac13-nochecker")
	row := c.claim(t, "<ac13-nochecker-0001@example.invalid>")
	if row.Code != "class_a_not_eligible" || c.provider != 0 {
		t.Fatalf("claim %+v", row)
	}
	if st, _ := c.state(t, d.ID); st != "failed" {
		t.Fatalf("state %s", st)
	}
}

// The refusal function cannot be used to end any other row.
func TestMS03AC13RefuseFunctionOnlyEndsAClaimedClassARow(t *testing.T) {
	c := newClaimEnv(t)
	c.openGate(t)
	c.card(cardAddr)
	d := c.approvedClassA(t, "ac13-refuse")
	var ended bool
	if err := c.disp.Pool.QueryRow(context.Background(), `SELECT outbox.outbox_claim_refuse_class_a($1::uuid)`, d.ID).Scan(&ended); err != nil || ended {
		t.Fatalf("an approved (unclaimed) row was ended: %v %v", ended, err)
	}
	if st, _ := c.state(t, d.ID); st != "approved" {
		t.Fatalf("state %s", st)
	}
}
