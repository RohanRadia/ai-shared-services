package outboxfit

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
)

// BUI-33 (migration 067): delete the post-approval send hold for per-draft owner
// approvals (card_tap and owner_words) on both email and WhatsApp, keep the 30 s
// floor and 120 s hold for migrate_hook pre-approvals, return already_dispatched
// when cancelling sending/sent/unknown rows, and keep outbox_dispatch_check
// intact (mail and WhatsApp dispatcher re-check abort tests live in
// internal/maildispatch/dispatch_test.go:TestBUI29_DispatchRecheckAbortsSMTPWhenStateNotSending
// and internal/bridge/ms04_test.go:TestBUI29_WhatsAppDispatchRecheckAbortsSendWhenStateNotSending).

func (e *env) bui33ClaimWA(t *testing.T) store.OutboxClaimRow {
	t.Helper()
	seq++
	c, err := e.dispatcher.OutboxClaim(ctx(t), "whatsapp", fmt.Sprintf("3EB0BUI33%08d", seq), 5*time.Minute)
	if err != nil {
		t.Fatalf("claim whatsapp: %v", err)
	}
	return c
}

func TestBUI33_ZeroHoldAndImmediateClaimForOwnerWordsAndCardTap(t *testing.T) {
	e, appr := bui28Env(t)
	e.enable(t, "whatsapp")

	// 1. Email owner_words: hold_until - approved_at == 0, audit hold == 0, immediate claim returns ok.
	emOW := e.ashDraft(t, "A", "email_new")
	ev1 := nextEvidence(9301)
	r1, err := e.mcp.ApproveOwnerWords(ctx(t), emOW.ID, emOW.ContentSHA256, ashOwnerActor, ev1, ev1.Timestamp)
	if err != nil || !r1.OK || r1.HoldUntil == nil {
		t.Fatalf("email owner_words approve: %+v %v", r1, err)
	}
	if delta := e.bui29HoldDelta(t, emOW.ID); delta != 0 {
		t.Fatalf("email owner_words hold_until - approved_at = %.3fs, want 0", delta)
	}
	if _, det := e.r11ApprovedDetail(t, emOW.ID); det["hold"] != float64(0) {
		t.Fatalf("email owner_words audit hold = %v, want 0", det["hold"])
	}
	if c := e.bui28Claim(t); c.Code != "ok" || c.ID != emOW.ID {
		t.Fatalf("email owner_words immediate claim = %+v, want ok for %s", c, emOW.ID)
	}

	// 2. WhatsApp owner_words: hold_until - approved_at == 0, audit hold == 0, immediate claim returns ok.
	waOW := e.bui29WADraft(t, ashOwnerActor, "A")
	ev2 := nextEvidence(9302)
	r2, err := e.mcp.ApproveOwnerWords(ctx(t), waOW.ID, waOW.ContentSHA256, ashOwnerActor, ev2, ev2.Timestamp)
	if err != nil || !r2.OK || r2.HoldUntil == nil {
		t.Fatalf("whatsapp owner_words approve: %+v %v", r2, err)
	}
	if delta := e.bui29HoldDelta(t, waOW.ID); delta != 0 {
		t.Fatalf("whatsapp owner_words hold_until - approved_at = %.3fs, want 0", delta)
	}
	if _, det := e.r11ApprovedDetail(t, waOW.ID); det["hold"] != float64(0) {
		t.Fatalf("whatsapp owner_words audit hold = %v, want 0", det["hold"])
	}
	if c := e.bui33ClaimWA(t); c.Code != "ok" || c.ID != waOW.ID {
		t.Fatalf("whatsapp owner_words immediate claim = %+v, want ok for %s", c, waOW.ID)
	}

	// 3. Email card_tap: hold_until - approved_at == 0, audit hold == 0, immediate claim returns ok.
	emTap := e.bui28Draft(t, "A", "email_new", bui28Friend)
	if _, tap := e.bui28Tap(t, appr, emTap); !tap.OK || tap.HoldUntil == nil {
		t.Fatalf("email card_tap approve: %+v", tap)
	}
	if delta := e.bui29HoldDelta(t, emTap.ID); delta != 0 {
		t.Fatalf("email card_tap hold_until - approved_at = %.3fs, want 0", delta)
	}
	if _, det := e.r11ApprovedDetail(t, emTap.ID); det["hold"] != float64(0) {
		t.Fatalf("email card_tap audit hold = %v, want 0", det["hold"])
	}
	if c := e.bui28Claim(t); c.Code != "ok" || c.ID != emTap.ID {
		t.Fatalf("email card_tap immediate claim = %+v, want ok for %s", c, emTap.ID)
	}

	// 4. WhatsApp card_tap: hold_until - approved_at == 0, audit hold == 0, immediate claim returns ok.
	waTap := e.bui29WADraft(t, "grokbot-drafter", "A")
	if _, tap := e.bui28Tap(t, appr, waTap); !tap.OK || tap.HoldUntil == nil {
		t.Fatalf("whatsapp card_tap approve: %+v", tap)
	}
	if delta := e.bui29HoldDelta(t, waTap.ID); delta != 0 {
		t.Fatalf("whatsapp card_tap hold_until - approved_at = %.3fs, want 0", delta)
	}
	if _, det := e.r11ApprovedDetail(t, waTap.ID); det["hold"] != float64(0) {
		t.Fatalf("whatsapp card_tap audit hold = %v, want 0", det["hold"])
	}
	if c := e.bui33ClaimWA(t); c.Code != "ok" || c.ID != waTap.ID {
		t.Fatalf("whatsapp card_tap immediate claim = %+v, want ok for %s", c, waTap.ID)
	}
}

func TestBUI33_CancelBeforeApprovalAndAlreadyDispatched(t *testing.T) {
	e, _ := bui28Env(t)

	// 1. Cancel before approval succeeds (state cancelled).
	dDraft := e.ashDraft(t, "A", "email_new")
	canDraft, err := e.mcp.CancelDraft(ctx(t), dDraft.ID, ashOwnerActor)
	if err != nil || !canDraft.OK || canDraft.Code != "ok" || canDraft.State != "cancelled" {
		t.Fatalf("cancel before approval: %+v %v, want ok state=cancelled", canDraft, err)
	}
	// Cancelling an already-cancelled draft stays already_terminal.
	canAgain, err := e.mcp.CancelDraft(ctx(t), dDraft.ID, ashOwnerActor)
	if err != nil || canAgain.OK || canAgain.Code != "already_terminal" || canAgain.State != "cancelled" {
		t.Fatalf("cancel already cancelled: %+v %v, want ok=false code=already_terminal state=cancelled", canAgain, err)
	}

	// 2. Cancel after claim (sending) -> already_dispatched (state sending), audited as policy_denied.
	dSent := e.ashDraft(t, "A", "email_new")
	ev1 := nextEvidence(9311)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), dSent.ID, dSent.ContentSHA256, ashOwnerActor, ev1, ev1.Timestamp); err != nil || !r.OK {
		t.Fatalf("approve dSent: %+v %v", r, err)
	}
	if c := e.bui28Claim(t); c.Code != "ok" || c.ID != dSent.ID {
		t.Fatalf("claim dSent: %+v", c)
	}
	canSending, err := e.mcp.CancelDraft(ctx(t), dSent.ID, ashOwnerActor)
	if err != nil || canSending.OK || canSending.Code != "already_dispatched" || canSending.State != "sending" {
		t.Fatalf("cancel while sending: %+v %v, want ok=false code=already_dispatched state=sending", canSending, err)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'policy_denied' AND from_state = 'sending' AND detail->>'code' = 'already_dispatched'`, dSent.ID); n != 1 {
		t.Fatalf("policy_denied audit for sending = %d, want 1", n)
	}

	// 3. Cancel after MarkSent (sent) -> already_dispatched (state sent), audited as policy_denied.
	if err := e.dispatcher.MarkSent(ctx(t), dSent.ID, ""); err != nil {
		t.Fatalf("mark sent: %v", err)
	}
	canSent, err := e.mcp.CancelDraft(ctx(t), dSent.ID, ashOwnerActor)
	if err != nil || canSent.OK || canSent.Code != "already_dispatched" || canSent.State != "sent" {
		t.Fatalf("cancel after sent: %+v %v, want ok=false code=already_dispatched state=sent", canSent, err)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'policy_denied' AND from_state = 'sent' AND detail->>'code' = 'already_dispatched'`, dSent.ID); n != 1 {
		t.Fatalf("policy_denied audit for sent = %d, want 1", n)
	}

	// 4. Cancel in unknown state -> already_dispatched (state unknown).
	dUnk := e.ashDraft(t, "A", "email_new")
	ev2 := nextEvidence(9312)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), dUnk.ID, dUnk.ContentSHA256, ashOwnerActor, ev2, ev2.Timestamp); err != nil || !r.OK {
		t.Fatalf("approve dUnk: %+v %v", r, err)
	}
	if c := e.bui28Claim(t); c.Code != "ok" || c.ID != dUnk.ID {
		t.Fatalf("claim dUnk: %+v", c)
	}
	if err := e.dispatcher.MarkUnknown(ctx(t), dUnk.ID, "smtp_timeout"); err != nil {
		t.Fatalf("mark unknown: %v", err)
	}
	canUnk, err := e.mcp.CancelDraft(ctx(t), dUnk.ID, ashOwnerActor)
	if err != nil || canUnk.OK || canUnk.Code != "already_dispatched" || canUnk.State != "unknown" {
		t.Fatalf("cancel while unknown: %+v %v, want ok=false code=already_dispatched state=unknown", canUnk, err)
	}
}

func TestBUI33_FloorTriggerAndHoldSecondsUnchanged(t *testing.T) {
	e, _ := bui28Env(t)

	d := e.bui28Draft(t, "A", "email_new", bui28Friend)
	seq++
	nh := fmt.Sprintf("%064x", seq)
	lh := fmt.Sprintf("%063x3", seq)
	req, err := e.mcp.ApprovalRequestCreate(ctx(t), d.ID, "grokbot-drafter", d.ContentSHA256, nh, lh, "R", 15*time.Minute)
	if err != nil || !req.OK {
		t.Fatalf("request: %+v %v", req, err)
	}

	// 1. Direct R insert with auth_method='card_tap' and hold_until=now() succeeds (rolled back).
	tx, err := e.admin.Pool.Begin(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx(t),
		`INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash,
		   credential_ref, evidence_type, auth_method, approval_channel, sign_count, approved_at, hold_until)
		 SELECT r.id, r.draft_id, r.draft_digest, r.content_hash, r.nonce_hash,
		   NULL, 'R', 'card_tap', 'grok_app_link', 0, now(), now()
		 FROM outbox.approval_requests r WHERE r.id = $1::uuid`, req.ID); err != nil {
		_ = tx.Rollback(context.Background())
		t.Fatalf("direct R card_tap insert with hold_until=now() failed: %v", err)
	}
	_ = tx.Rollback(context.Background())

	// 2. Direct R insert with auth_method='card_tap' and hold_until=NULL still raises hold_below_floor.
	_, err = e.admin.Pool.Exec(ctx(t),
		`INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash,
		   credential_ref, evidence_type, auth_method, approval_channel, sign_count, hold_until)
		 SELECT r.id, r.draft_id, r.draft_digest, r.content_hash, r.nonce_hash,
		   NULL, 'R', 'card_tap', 'grok_app_link', 0, NULL
		 FROM outbox.approval_requests r WHERE r.id = $1::uuid`, req.ID)
	if err == nil || !strings.Contains(err.Error(), "hold_below_floor") {
		t.Fatalf("direct R card_tap insert with hold_until=NULL: err=%v, want hold_below_floor", err)
	}

	// 3. Direct R insert with auth_method='t422u_preapprove' (migrate_hook) and hold_until=now() still raises hold_below_floor.
	_, err = e.admin.Pool.Exec(ctx(t),
		`INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash,
		   credential_ref, evidence_type, auth_method, approval_channel, sign_count, hold_until)
		 SELECT r.id, r.draft_id, r.draft_digest, r.content_hash, r.nonce_hash,
		   NULL, 'R', 't422u_preapprove', 'migrate_hook', 0, now()
		 FROM outbox.approval_requests r WHERE r.id = $1::uuid`, req.ID)
	if err == nil || !strings.Contains(err.Error(), "hold_below_floor") {
		t.Fatalf("direct R t422u_preapprove insert with hold_until=now(): err=%v, want hold_below_floor", err)
	}

	// 4. _hold_seconds is unchanged (30 email / 120 whatsapp) and limits rows unchanged.
	var secs int
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT outbox._hold_seconds('email')`).Scan(&secs); err != nil || secs != 30 {
		t.Fatalf("_hold_seconds('email') = %d %v, want 30", secs, err)
	}
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT outbox._hold_seconds('whatsapp')`).Scan(&secs); err != nil || secs != 120 {
		t.Fatalf("_hold_seconds('whatsapp') = %d %v, want 120", secs, err)
	}
	if n := e.count(t, `SELECT value FROM outbox.limits WHERE name = 'r_hold_seconds_email'`); n != 30 {
		t.Fatalf("r_hold_seconds_email = %d, want 30", n)
	}
	if n := e.count(t, `SELECT value FROM outbox.limits WHERE name = 'r_hold_seconds'`); n != 120 {
		t.Fatalf("r_hold_seconds = %d, want 120", n)
	}
}

func TestBUI33_Migration067PureASCIIAndGrants(t *testing.T) {
	e, _ := bui28Env(t)

	sql := readMigration(t, "067_hold_zero.sql")
	for i, r := range sql {
		if r > 0x7f {
			t.Errorf("067 contains non-ASCII rune U+%04X at byte %d", r, i)
			break
		}
	}

	// Verify _cancel remains owner-only (no login role has EXECUTE) and dispatch_check stays context_dispatcher only.
	const fnCancel = "outbox._cancel(uuid, text, text, text, boolean, text, jsonb)"
	for _, role := range loginRoles {
		var has bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, fnCancel).Scan(&has); err != nil {
			t.Fatal(err)
		}
		if has {
			t.Errorf("%s has EXECUTE on %s", role, fnCancel)
		}
	}
	if st, err := e.dispatcher.OutboxDispatchCheck(ctx(t), "00000000-0000-4000-8000-000000000000"); err != nil || st != "not_found" {
		t.Fatalf("OutboxDispatchCheck = %q %v, want not_found", st, err)
	}
}
