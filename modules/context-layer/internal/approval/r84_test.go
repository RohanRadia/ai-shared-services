package approval_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/approval"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// Round 84 / t422u (migration 046): the three test-window slots go through the whole Option R
// path. A slot is not an approval: each send still needs its own card tap bound to its hash, waits
// out the 120-second hold, queues the post-send notice in the claim transaction, stops at the kill
// switch, and counts toward r_daily_cap. Nothing is sent: the dispatcher role claims and marks.

const (
	r84LID    = "10000000000000@lid"
	r84Gmail  = "owner-alerts@example.com"
	r84WABody = "Test from the owner's assistant, please ignore"
	r84Slot2  = "<r84-slot2-0000@example.invalid>"
)

func (e *env) r84Draft(channel, kind string, target, payload map[string]any) store.OutboxDraft {
	e.t.Helper()
	e.seq++
	tg, _ := json.Marshal(target)
	pl, _ := json.Marshal(payload)
	d, err := e.mcp.CreateDraft(bg(), "grokbot-drafter", fmt.Sprintf("r84-%d", e.seq), channel, kind, "A", tg, pl, nil)
	if err != nil {
		e.t.Fatalf("draft: %v", err)
	}
	return d
}

func r84WA() (map[string]any, map[string]any) {
	return map[string]any{"chat_jid": r84LID, "is_group": false, "handle_kind": "whatsapp_lid", "handle": r84LID},
		map[string]any{"text": r84WABody}
}

func r84Mail(mode string) map[string]any {
	return map[string]any{"mode": mode, "from": "owner@example.invalid", "to": []string{r84Gmail}, "cc": []string{}}
}

// tapped makes an R request for d and taps it; the hold has not elapsed yet.
func (e *env) tapped(d store.OutboxDraft) {
	e.t.Helper()
	l, err := e.req.CreateWith(bg(), "grokbot-drafter", d.ID, "R")
	if err != nil {
		e.t.Fatalf("R request: %v", err)
	}
	u := strings.SplitN(l.URL, "#", 2)
	lk := link{id: l.RequestID, nonce: u[1], path: strings.TrimPrefix(u[0], origin), l: l}
	if c, cd := e.tap(lk, lk.nonce); c != 200 {
		e.t.Fatalf("tap: %d %s", c, cd)
	}
}

func (e *env) endHold(d store.OutboxDraft) {
	e.t.Helper()
	e.replica(`UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE draft_id = '` + d.ID + `'::uuid`)
}

// settle marks a claimed row sent and the queued notice accepted (the mailer's step), so the
// next R row is claimable (038).
func (e *env) settle(c store.OutboxClaimRow) {
	e.t.Helper()
	if err := e.dispatch.MarkSent(bg(), c.ID, ""); err != nil {
		e.t.Fatal(err)
	}
	ns, err := e.approval.NoticePending(bg(), 10)
	if err != nil || len(ns) != 1 || ns[0].DraftID != c.ID {
		e.t.Fatalf("notice for the send: %+v %v", ns, err)
	}
	if ok, err := e.approval.NoticeMarkUnconfirmed(bg(), ns[0].ID); err != nil || !ok {
		e.t.Fatalf("mark notice: %v %v", ok, err)
	}
}

func (e *env) slotConsumed(slot int, draftID string) bool {
	return e.count(`SELECT count(*) FROM outbox.test_window_slots WHERE slot = $1 AND draft_id = $2::uuid AND consumed_at IS NOT NULL`, slot, draftID) == 1
}

func TestR84_ThreeSlotsNeedTapHoldNoticeAndCountTowardTheCap(t *testing.T) {
	e := newEnv(t)
	e.openR()
	e.enableChannel("whatsapp")
	testutil.EnforceTestWindow(t, e.admin)

	// Slot 1: WhatsApp, the exact body, 1:1 to the LID.
	tg, pl := r84WA()
	wa := e.r84Draft("whatsapp", "message", tg, pl)
	// Bound, but no tap yet: an unapproved draft is never claimable.
	if c, _ := e.dispatch.OutboxClaim(bg(), "whatsapp", "3EB0R84SLOT1000", 5*time.Minute); c.Code != "none" {
		t.Fatalf("claim before the tap: %+v", c)
	}
	e.tapped(wa)
	// Under BUI-33 / 067 card_tap has zero hold; simulate a remaining hold to verify outbox_claim still enforces hold_until.
	var hold time.Time
	_ = e.admin.Pool.QueryRow(bg(), `SELECT hold_until FROM outbox.approvals WHERE draft_id = $1::uuid`, wa.ID).Scan(&hold)
	if s := time.Until(hold).Seconds(); s < -30 || s > 5 {
		t.Fatalf("hold %.0f s, want ~0 (BUI-33 / 067)", s)
	}
	e.replica(`UPDATE outbox.approvals SET hold_until = now() + interval '10 seconds' WHERE draft_id = '` + wa.ID + `'::uuid`)
	if c, _ := e.dispatch.OutboxClaim(bg(), "whatsapp", "3EB0R84SLOT1001", 5*time.Minute); c.Code != "none" {
		t.Fatalf("claim during the hold: %+v", c)
	}
	e.endHold(wa)
	// The kill switch still stops it.
	if _, err := e.owner.ControlDisable(bg(), "whatsapp", "owner_cli", "test_disable"); err != nil {
		t.Fatal(err)
	}
	if c, _ := e.dispatch.OutboxClaim(bg(), "whatsapp", "3EB0R84SLOT1002", 5*time.Minute); c.Code != "channel_disabled" {
		t.Fatalf("claim with the kill switch on: %+v", c)
	}
	e.enableChannel("whatsapp")
	c1, err := e.dispatch.OutboxClaim(bg(), "whatsapp", "3EB0R84SLOT1003", 5*time.Minute)
	if err != nil || c1.Code != "ok" || c1.ID != wa.ID || !e.slotConsumed(1, wa.ID) {
		t.Fatalf("slot 1 claim: %+v %v", c1, err)
	}
	e.settle(c1)

	// Slot 2: a new mail to the Gmail address.
	m := e.r84Draft("email", "email_new", r84Mail("new"), map[string]any{"subject": "Test", "body_text": "Test from the owner's assistant, please ignore"})
	e.tapped(m)
	e.endHold(m)
	c2, err := e.dispatch.OutboxClaim(bg(), "email", r84Slot2, 5*time.Minute)
	if err != nil || c2.Code != "ok" || c2.ID != m.ID || !e.slotConsumed(2, m.ID) {
		t.Fatalf("slot 2 claim: %+v %v", c2, err)
	}
	e.settle(c2)

	// Slot 3: a threaded reply (In-Reply-To set, References naming slot 2's Message-ID).
	r := e.r84Draft("email", "email_reply", r84Mail("reply"), map[string]any{"subject": "Re: Test", "body_text": "Reply test, please ignore",
		"in_reply_to": "<reply-from-gmail@mail.gmail.com>", "references": []string{r84Slot2, "<reply-from-gmail@mail.gmail.com>"}})
	e.tapped(r)
	e.endHold(r)
	c3, err := e.dispatch.OutboxClaim(bg(), "email", "<r84-slot3-0000@example.invalid>", 5*time.Minute)
	if err != nil || c3.Code != "ok" || c3.ID != r.ID || !e.slotConsumed(3, r.ID) {
		t.Fatalf("slot 3 claim: %+v %v", c3, err)
	}
	e.settle(c3)

	// Each slot send consumed its own R approval: they count toward r_daily_cap.
	if n := e.count(`SELECT count(*) FROM outbox.approvals WHERE evidence_type = 'R' AND consumed_at IS NOT NULL`); n != 3 {
		t.Fatalf("consumed R approvals = %d, want 3", n)
	}

	// A fourth send to the same allowlisted address, tapped and past its hold, has no slot.
	f := e.r84Draft("email", "email_new", r84Mail("new"), map[string]any{"subject": "Test 4", "body_text": "a fourth"})
	e.tapped(f)
	e.endHold(f)
	if c4, _ := e.dispatch.OutboxClaim(bg(), "email", "<r84-fourth-000@example.invalid>", 5*time.Minute); c4.Code != "test_slot_missing" {
		t.Fatalf("fourth send: %+v", c4)
	}
	if e.state(f.ID) != "cancelled" || e.count(`SELECT count(*) FROM outbox.send_notices WHERE draft_id = $1::uuid`, f.ID) != 0 {
		t.Fatal("the fourth send was claimed or noticed")
	}
	if n := e.count(`SELECT count(*) FROM outbox.approvals WHERE evidence_type = 'R' AND consumed_at IS NOT NULL`); n != 3 {
		t.Fatalf("the fourth consumed an approval (%d)", n)
	}

	// The cap still applies, and the slot sends are inside it: with the window off (as the
	// superuser, triggers off; no runtime role can) only 5 R requests a day are accepted in
	// total, the slot sends included.
	e.replica(`UPDATE outbox.test_window SET enforced = false`)
	used := e.count(`SELECT count(*) FROM outbox.approval_requests WHERE method = 'R' AND state IN ('pending', 'approved', 'consumed')`)
	if used < 3 || used > 5 {
		t.Fatalf("R requests so far = %d", used)
	}
	for i := used; i < 5; i++ {
		if _, _, err := e.rRequest(fmt.Sprintf("%s %d", complaintBody, i)); err != nil {
			t.Fatalf("R request %d of 5: %v", i+1, err)
		}
	}
	if _, _, err := e.rRequest("one too many"); err == nil || err.(*approval.RefusedError).Code != "r_daily_cap" {
		t.Fatalf("sixth R request: %v", err)
	}
}

// A slot never replaces the card tap: a slot-bound draft approved any other way is refused at
// claim and nothing is consumed.
func TestR84_SlotWithoutTheCardTapIsRefused(t *testing.T) {
	e := newEnv(t)
	e.openR()
	testutil.EnforceTestWindow(t, e.admin)
	m := e.r84Draft("email", "email_new", r84Mail("new"), map[string]any{"subject": "Test", "body_text": "b"})
	if n := e.count(`SELECT count(*) FROM outbox.test_window_slots WHERE slot = 2 AND draft_id = $1::uuid`, m.ID); n != 1 {
		t.Fatal("slot 2 not bound")
	}
	if r, err := testutil.ApproveTokenForTest(t, e.mcp, m.ID, m.ContentSHA256, "owner-approver"); err != nil || !r.OK {
		t.Fatalf("token approve: %+v %v", r, err)
	}
	if c, _ := e.dispatch.OutboxClaim(bg(), "email", "<r84-token-000@example.invalid>", 5*time.Minute); c.Code != "test_slot_needs_r" {
		t.Fatalf("token-approved slot draft: %+v", c)
	}
	if n := e.count(`SELECT count(*) FROM outbox.test_window_slots WHERE consumed_at IS NOT NULL`); n != 0 {
		t.Fatal("a slot was consumed")
	}
}
