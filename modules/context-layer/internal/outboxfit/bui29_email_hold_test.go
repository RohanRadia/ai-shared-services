package outboxfit

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
)

// BUI-29 (Security Reviewer GO, migration 065): email hold 30 s, WhatsApp hold 120 s,
// DB-level 30 s floor (helper + BEFORE INSERT trigger), and row-locked
// outbox_dispatch_check(uuid). Nothing here sends anything (no provider).

func (e *env) bui29WADraft(t *testing.T, actor, class string) store.OutboxDraft {
	t.Helper()
	seq++
	target, _ := json.Marshal(map[string]any{
		"chat_jid": "15550100123@s.whatsapp.net",
		"is_group": false,
	})
	payload, _ := json.Marshal(map[string]any{
		"text": fmt.Sprintf("bui29 wa %d", seq),
	})
	d, err := e.mcp.CreateDraft(ctx(t), actor, fmt.Sprintf("bui29-wa-%d", seq), "whatsapp", "message", class, target, payload, nil)
	if err != nil {
		t.Fatalf("create wa draft: %v", err)
	}
	return d
}

func (e *env) bui29HoldDelta(t *testing.T, draftID string) float64 {
	t.Helper()
	var secs float64
	if err := e.admin.Pool.QueryRow(ctx(t),
		`SELECT extract(epoch FROM (hold_until - approved_at)) FROM outbox.approvals WHERE draft_id = $1::uuid`,
		draftID).Scan(&secs); err != nil {
		t.Fatalf("hold delta for %s: %v", draftID, err)
	}
	return secs
}

func TestBUI29_EmailHold30sWhatsAppHold120s(t *testing.T) {
	e, appr := bui28Env(t)
	e.enable(t, "whatsapp")

	// Limits: r_hold_seconds stays 120 and r_hold_seconds_email is 30.
	if n := e.count(t, `SELECT value FROM outbox.limits WHERE name = 'r_hold_seconds'`); n != 120 {
		t.Fatalf("r_hold_seconds = %d, want 120", n)
	}
	if n := e.count(t, `SELECT value FROM outbox.limits WHERE name = 'r_hold_seconds_email'`); n != 30 {
		t.Fatalf("r_hold_seconds_email = %d, want 30", n)
	}

	// 1. Email owner-words approval: zero hold since BUI-33 / 067 (hold_until - approved_at == 0, audit hold == 0).
	emOW := e.ashDraft(t, "A", "email_new")
	ev1 := nextEvidence(8101)
	r1, err := e.mcp.ApproveOwnerWords(ctx(t), emOW.ID, emOW.ContentSHA256, ashOwnerActor, ev1, ev1.Timestamp)
	if err != nil || !r1.OK || r1.HoldUntil == nil {
		t.Fatalf("email owner_words approve: %+v %v", r1, err)
	}
	if rem := time.Until(*r1.HoldUntil); rem > 5*time.Second || rem < -30*time.Second {
		t.Fatalf("email owner_words hold_until remaining = %v, want ~0s", rem)
	}
	if delta := e.bui29HoldDelta(t, emOW.ID); delta != 0 {
		t.Fatalf("email owner_words hold_until - approved_at = %.3fs, want 0s", delta)
	}
	_, det1 := e.r11ApprovedDetail(t, emOW.ID)
	if det1["hold"] != float64(0) {
		t.Fatalf("email owner_words audit hold = %v, want 0", det1["hold"])
	}

	// 2. WhatsApp owner-words approval: zero hold since BUI-33 / 067 (hold_until - approved_at == 0, audit hold == 0).
	waOW := e.bui29WADraft(t, ashOwnerActor, "A")
	ev2 := nextEvidence(8102)
	r2, err := e.mcp.ApproveOwnerWords(ctx(t), waOW.ID, waOW.ContentSHA256, ashOwnerActor, ev2, ev2.Timestamp)
	if err != nil || !r2.OK || r2.HoldUntil == nil {
		t.Fatalf("whatsapp owner_words approve: %+v %v", r2, err)
	}
	if rem := time.Until(*r2.HoldUntil); rem > 5*time.Second || rem < -30*time.Second {
		t.Fatalf("whatsapp owner_words hold_until remaining = %v, want ~0s", rem)
	}
	if delta := e.bui29HoldDelta(t, waOW.ID); delta != 0 {
		t.Fatalf("whatsapp owner_words hold_until - approved_at = %.3fs, want 0s", delta)
	}
	_, det2 := e.r11ApprovedDetail(t, waOW.ID)
	if det2["hold"] != float64(0) {
		t.Fatalf("whatsapp owner_words audit hold = %v, want 0", det2["hold"])
	}

	// 3. Email card tap approval: zero hold since BUI-33 / 067 (hold_until - approved_at == 0, audit hold == 0).
	emTap := e.bui28Draft(t, "A", "email_new", bui28Friend)
	if _, tap := e.bui28Tap(t, appr, emTap); !tap.OK || tap.HoldUntil == nil {
		t.Fatalf("email card_tap approve: %+v", tap)
	} else if rem := time.Until(*tap.HoldUntil); rem > 5*time.Second || rem < -30*time.Second {
		t.Fatalf("email card_tap hold_until remaining = %v, want ~0s", rem)
	}
	if delta := e.bui29HoldDelta(t, emTap.ID); delta != 0 {
		t.Fatalf("email card_tap hold_until - approved_at = %.3fs, want 0s", delta)
	}
	_, det3 := e.r11ApprovedDetail(t, emTap.ID)
	if det3["hold"] != float64(0) {
		t.Fatalf("email card_tap audit hold = %v, want 0", det3["hold"])
	}

	// 4. WhatsApp card tap approval: zero hold since BUI-33 / 067 (hold_until - approved_at == 0, audit hold == 0).
	waTap := e.bui29WADraft(t, "grokbot-drafter", "A")
	if _, tap := e.bui28Tap(t, appr, waTap); !tap.OK || tap.HoldUntil == nil {
		t.Fatalf("whatsapp card_tap approve: %+v", tap)
	} else if rem := time.Until(*tap.HoldUntil); rem > 5*time.Second || rem < -30*time.Second {
		t.Fatalf("whatsapp card_tap hold_until remaining = %v, want ~0s", rem)
	}
	if delta := e.bui29HoldDelta(t, waTap.ID); delta != 0 {
		t.Fatalf("whatsapp card_tap hold_until - approved_at = %.3fs, want 0s", delta)
	}
	_, det4 := e.r11ApprovedDetail(t, waTap.ID)
	if det4["hold"] != float64(0) {
		t.Fatalf("whatsapp card_tap audit hold = %v, want 0", det4["hold"])
	}
}

func TestBUI29_HoldBoundaryClaimAndCancel(t *testing.T) {
	e, _ := bui28Env(t)

	// 1. Claim at hold_until - 1 s returns none; at hold_until + epsilon it claims.
	//    Cancel after claim (state 'sending') or after 'sent' -> already_dispatched (BUI-33 / 067).
	d1 := e.ashDraft(t, "A", "email_new")
	ev1 := nextEvidence(8201)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), d1.ID, d1.ContentSHA256, ashOwnerActor, ev1, ev1.Timestamp); err != nil || !r.OK {
		t.Fatalf("approve d1: %+v %v", r, err)
	}
	// Simulate a remaining hold (e.g. migrate_hook): move hold_until to now() + 1 second (hold - 1 s): claim must return none.
	e.replica(t, `UPDATE outbox.approvals SET hold_until = now() + interval '1 second' WHERE draft_id = '`+d1.ID+`'::uuid`)
	if c := e.bui28Claim(t); c.Code != "none" {
		t.Fatalf("at hold - 1s: claim = %+v, want none", c)
	}
	// Move hold_until to now() - 100 milliseconds (hold + epsilon): claim must succeed.
	e.replica(t, `UPDATE outbox.approvals SET hold_until = now() - interval '100 milliseconds' WHERE draft_id = '`+d1.ID+`'::uuid`)
	c1 := e.bui28Claim(t)
	if c1.Code != "ok" || c1.ID != d1.ID {
		t.Fatalf("at hold + epsilon: claim = %+v, want ok for %s", c1, d1.ID)
	}
	// Cancel while sending -> ok=false, code=already_dispatched, state=sending.
	canSending, err := e.mcp.CancelDraft(ctx(t), d1.ID, ashOwnerActor)
	if err != nil || canSending.OK || canSending.Code != "already_dispatched" || canSending.State != "sending" {
		t.Fatalf("cancel while sending: %+v %v, want ok=false code=already_dispatched state=sending", canSending, err)
	}
	// Mark sent, then cancel -> ok=false, code=already_dispatched, state=sent.
	if err := e.dispatcher.MarkSent(ctx(t), d1.ID, ""); err != nil {
		t.Fatalf("mark sent: %v", err)
	}
	canSent, err := e.mcp.CancelDraft(ctx(t), d1.ID, ashOwnerActor)
	if err != nil || canSent.OK || canSent.Code != "already_dispatched" || canSent.State != "sent" {
		t.Fatalf("cancel after sent: %+v %v, want ok=false code=already_dispatched state=sent", canSent, err)
	}

	// 2. Cancel during the hold at hold - 1 s: succeeds (cancelled) and is never claimed afterwards.
	d2 := e.ashDraft(t, "A", "email_new")
	ev2 := nextEvidence(8202)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), d2.ID, d2.ContentSHA256, ashOwnerActor, ev2, ev2.Timestamp); err != nil || !r.OK {
		t.Fatalf("approve d2: %+v %v", r, err)
	}
	e.replica(t, `UPDATE outbox.approvals SET hold_until = now() + interval '1 second' WHERE draft_id = '`+d2.ID+`'::uuid`)
	canHold, err := e.mcp.CancelDraft(ctx(t), d2.ID, ashOwnerActor)
	if err != nil || !canHold.OK || canHold.State != "cancelled" {
		t.Fatalf("cancel at hold - 1s: %+v %v, want ok=true state=cancelled", canHold, err)
	}
	e.bui28PastHold(t, d2.ID)
	if c := e.bui28Claim(t); c.Code != "none" {
		t.Fatalf("claim after cancel at hold - 1s: %+v, want none", c)
	}
}

func TestBUI29_HoldFloorTriggerAndHelper(t *testing.T) {
	e, _ := bui28Env(t)

	// 1. Trigger rejects non-card_tap/owner_words R inserts (e.g. migrate_hook t422u_preapprove)
	//    with hold_until < approved_at + 30 s (BUI-33 / 067 allows zero hold for card_tap/owner_words only).
	d := e.bui28Draft(t, "A", "email_new", bui28Friend)
	seq++
	nh := fmt.Sprintf("%064x", seq)
	lh := fmt.Sprintf("%063x2", seq)
	req, err := e.mcp.ApprovalRequestCreate(ctx(t), d.ID, "grokbot-drafter", d.ContentSHA256, nh, lh, "R", 15*time.Minute)
	if err != nil || !req.OK {
		t.Fatalf("request: %+v %v", req, err)
	}
	for _, expr := range []string{"now()", "now() + interval '29 seconds'", "now() - interval '1 second'"} {
		_, err := e.admin.Pool.Exec(ctx(t),
			`INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash,
			   credential_ref, evidence_type, auth_method, approval_channel, sign_count, hold_until)
			 SELECT r.id, r.draft_id, r.draft_digest, r.content_hash, r.nonce_hash,
			   NULL, 'R', 't422u_preapprove', 'migrate_hook', 0, `+expr+`
			 FROM outbox.approval_requests r WHERE r.id = $1::uuid`, req.ID)
		if err == nil || !strings.Contains(err.Error(), "hold_below_floor") {
			t.Fatalf("R migrate_hook insert with hold_until=%s: err=%v, want hold_below_floor", expr, err)
		}
	}
	// Exact 30 s floor passes for migrate_hook (inside a rolled-back transaction).
	tx, err := e.admin.Pool.Begin(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx(t),
		`INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash,
		   credential_ref, evidence_type, auth_method, approval_channel, sign_count, approved_at, hold_until)
		 SELECT r.id, r.draft_id, r.draft_digest, r.content_hash, r.nonce_hash,
		   NULL, 'R', 't422u_preapprove', 'migrate_hook', 0, now(), now() + interval '30 seconds'
		 FROM outbox.approval_requests r WHERE r.id = $1::uuid`, req.ID); err != nil {
		_ = tx.Rollback(context.Background())
		t.Fatalf("R migrate_hook insert at exact 30 s floor failed: %v", err)
	}
	_ = tx.Rollback(context.Background())

	// 2. _hold_seconds returns 30 for email, 120 for whatsapp, and raises hold_below_floor if < 30 or NULL.
	var secs int
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT outbox._hold_seconds('email')`).Scan(&secs); err != nil || secs != 30 {
		t.Fatalf("_hold_seconds('email') = %d %v, want 30", secs, err)
	}
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT outbox._hold_seconds('whatsapp')`).Scan(&secs); err != nil || secs != 120 {
		t.Fatalf("_hold_seconds('whatsapp') = %d %v, want 120", secs, err)
	}
	for _, tc := range []struct {
		name    string
		mutate  string
		channel string
	}{
		{"email_29", `UPDATE outbox.limits SET value = 29 WHERE name = 'r_hold_seconds_email'`, "email"},
		{"email_null", `DELETE FROM outbox.limits WHERE name = 'r_hold_seconds_email'`, "email"},
		{"whatsapp_29", `UPDATE outbox.limits SET value = 29 WHERE name = 'r_hold_seconds'`, "whatsapp"},
	} {
		tx, err := e.admin.Pool.Begin(ctx(t))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx(t), tc.mutate); err != nil {
			_ = tx.Rollback(context.Background())
			t.Fatalf("%s mutate: %v", tc.name, err)
		}
		var got int
		err = tx.QueryRow(ctx(t), `SELECT outbox._hold_seconds($1)`, tc.channel).Scan(&got)
		_ = tx.Rollback(context.Background())
		if err == nil || !strings.Contains(err.Error(), "hold_below_floor") {
			t.Errorf("%s: _hold_seconds(%q) = %d %v, want hold_below_floor", tc.name, tc.channel, got, err)
		}
	}
}

func TestBUI29_DispatchCheckGrantsAnd065ASCII(t *testing.T) {
	e, _ := bui28Env(t)

	// 1. outbox_dispatch_check returns current state and 'not_found'.
	if st, err := e.dispatcher.OutboxDispatchCheck(ctx(t), "00000000-0000-4000-8000-000000000000"); err != nil || st != "not_found" {
		t.Fatalf("missing row dispatch check = %q %v, want not_found", st, err)
	}
	d := e.ashDraft(t, "A", "email_new")
	if st, err := e.dispatcher.OutboxDispatchCheck(ctx(t), d.ID); err != nil || st != "draft" {
		t.Fatalf("draft dispatch check = %q %v, want draft", st, err)
	}
	ev := nextEvidence(8301)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), d.ID, d.ContentSHA256, ashOwnerActor, ev, ev.Timestamp); err != nil || !r.OK {
		t.Fatalf("approve: %+v %v", r, err)
	}
	if st, err := e.dispatcher.OutboxDispatchCheck(ctx(t), d.ID); err != nil || st != "approved" {
		t.Fatalf("approved dispatch check = %q %v, want approved", st, err)
	}
	e.bui28PastHold(t, d.ID)
	if c := e.bui28Claim(t); c.Code != "ok" || c.ID != d.ID {
		t.Fatalf("claim: %+v", c)
	}
	if st, err := e.dispatcher.OutboxDispatchCheck(ctx(t), d.ID); err != nil || st != "sending" {
		t.Fatalf("sending dispatch check = %q %v, want sending", st, err)
	}

	// 2. Grants: outbox_dispatch_check(uuid) -> context_dispatcher only; helpers -> no login role; 058 intact.
	const fnChk = "outbox.outbox_dispatch_check(uuid)"
	for _, role := range loginRoles {
		var has bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, fnChk).Scan(&has); err != nil {
			t.Fatal(err)
		}
		if want := role == "context_dispatcher"; has != want {
			t.Errorf("%s EXECUTE on %s = %v, want %v", role, fnChk, has, want)
		}
	}
	if _, err := e.mcp.OutboxDispatchCheck(ctx(t), d.ID); err == nil || !strings.Contains(err.Error(), "42501") {
		t.Errorf("context_mcp ran outbox_dispatch_check: %v, want 42501", err)
	}
	for _, fn := range []string{"outbox._hold_seconds(text)", "outbox.approvals_hold_floor_guard()", "outbox.outbox_approve_token(uuid, text, text)"} {
		for _, role := range loginRoles {
			var has bool
			if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, fn).Scan(&has); err != nil {
				t.Fatal(err)
			}
			if has {
				t.Errorf("%s has EXECUTE on %s", role, fn)
			}
		}
	}

	// 3. Migration 065 is pure ASCII.
	sql := readMigration(t, "065_email_hold_30s.sql")
	for i, r := range sql {
		if r > 0x7f {
			t.Errorf("065 contains non-ASCII rune U+%04X at byte %d", r, i)
			break
		}
	}
}
