package outboxfit

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/maildispatch"
	"github.com/example-org/ai-context-layer/internal/sources/imap"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// Round 102 / t422u (migration 053): the second, single-use, migrator-only retry of the two
// test emails. The fixture rebuilds the live R101 outcome through the real paths: the R100
// shape (slot 1 sent; slots 2 and 3 failed class_a_not_eligible), the real 052 retry, then
// the worker's own mail dispatcher (maildispatch.Dispatcher.RunOnce) with a mail credential
// that is not configured, which claims the new slot 2 and fails it through failTrip
// (auth_failed, email tripped) before any render. The claim queued slot 2's post-send notice;
// slot 3 stays approved and unclaimed until its approved TTL lapses. Nothing here sends.

const (
	r102RetrySig = "outbox.outbox_t422u_email_retry2(text, text)"
	r102Verified = "the owner fresh yes for the second email attempt, 2 Dec 2026 Europe/London"
)

func read053(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/053_t422u_email_retry2.sql")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// r102LiveShape rebuilds the live R101 outcome and returns the slot 1 draft and the 052 slot 2
// (failed auth_failed) and slot 3 (approved, unclaimed) drafts. Slot 2's notice stays queued;
// slot 3's approved TTL has lapsed; and the clock is moved to the next Europe/London day (the
// earlier R consumptions and claims are a day old), as the live run is after 00:00 on 2 Dec.
func (e *env) r102LiveShape(t *testing.T) (s1, s2, s3 string) {
	t.Helper()
	s1, _, _ = e.r101LiveShape(t)
	if ok, reason, err := e.migrator.T422uEmailRetry(ctx(t), "context_migrator", r101Verified); err != nil || !ok || reason != "retried" {
		t.Fatalf("052 retry: ok=%v reason=%s err=%v", ok, reason, err)
	}
	e.replica(t, `UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE consumed_at IS NULL`)

	// The worker's mail dispatcher, exactly as the live run: the claim passes (processor AC13,
	// the test window, R), then the credential is not configured, so failTrip fails the row
	// auth_failed and trips email. No render, no MIME, no provider call.
	e.dispatcher.SetClassAEligibility(e.processor)
	mail := &maildispatch.Dispatcher{
		DB: e.dispatcher, Breaker: &imap.Source{}, From: r88From, Lease: 30 * time.Second,
		Creds: func(context.Context) (string, string, error) { return "", "", ingest.ErrNotConfigured },
		Now: func() time.Time {
			n := time.Now().UTC()
			return time.Date(n.Year(), n.Month(), n.Day(), 12, 0, 0, 0, time.UTC)
		},
	}
	res, err := mail.RunOnce(ctx(t))
	if err != nil || res.Code != maildispatch.CodeNotConfigured || res.ID == "" {
		t.Fatalf("live R101 dispatch: %+v %v", res, err)
	}
	if again, err := mail.RunOnce(ctx(t)); err != nil || again.Code != maildispatch.CodeDisabled {
		t.Fatalf("email not tripped after failTrip: %+v %v", again, err)
	}
	ids := map[int]string{}
	rows, err := e.admin.Pool.Query(ctx(t), `SELECT t.slot, t.draft_id::text, i.state, coalesce(i.result_code, ''), t.consumed_at IS NOT NULL,
		i.sent_at IS NULL AND i.raw_mime IS NULL
		FROM outbox.test_window_slots t JOIN outbox.items i ON i.id = t.draft_id ORDER BY t.slot`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var slot int
		var id, st, rc string
		var consumed, clean bool
		if err := rows.Scan(&slot, &id, &st, &rc, &consumed, &clean); err != nil {
			t.Fatal(err)
		}
		want := map[int]struct {
			st, rc   string
			consumed bool
		}{1: {"sent", "sent", true}, 2: {"failed", "auth_failed", true}, 3: {"approved", "", false}}[slot]
		if st != want.st || rc != want.rc || consumed != want.consumed || (slot > 1 && !clean) {
			t.Fatalf("live R101 slot %d: state=%s rc=%s consumed=%v clean=%v", slot, st, rc, consumed, clean)
		}
		ids[slot] = id
	}
	rows.Close()
	if len(ids) != 3 || ids[2] != res.ID {
		t.Fatalf("live R101 ids %v (dispatched %s)", ids, res.ID)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.control WHERE channel = 'email' AND NOT enabled AND reason = 'auth_failed'
		AND tripped_code = 'auth_failed' AND consecutive_errors = 1`); n != 1 {
		t.Fatalf("email control is not the live auth_failed trip: %s", e.text(t, `SELECT row_to_json(c)::text FROM outbox.control c WHERE channel = 'email'`))
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.send_notices WHERE state = 'queued' AND draft_id = $1::uuid`, ids[2]); n != 1 {
		t.Fatal("slot 2's post-send notice is not queued")
	}
	// After 23:24 on 1 Dec: slot 3's approved TTL has lapsed. After 00:00 London on 2 Dec: the
	// earlier R consumptions and claims belong to the previous day.
	e.replica(t, `UPDATE outbox.items SET approved_expires_at = now() - interval '1 minute' WHERE id = '`+ids[3]+`'::uuid`,
		`UPDATE outbox.approvals SET consumed_at = consumed_at - interval '1 day' WHERE consumed_at IS NOT NULL`,
		`UPDATE outbox.items SET claimed_at = claimed_at - interval '1 day' WHERE claimed_at IS NOT NULL`)
	return ids[1], ids[2], ids[3]
}

// r102DrainNotices marks every queued notice the way the approval mailer does after an SMTP
// 250: through outbox_notice_mark_unconfirmed, as context_approval.
func (e *env) r102DrainNotices(t *testing.T) int {
	t.Helper()
	approval := testutil.OpenRole(t, "context_approval", 1)
	ns, err := approval.NoticePending(ctx(t), 10)
	if err != nil {
		t.Fatalf("notice pending: %v", err)
	}
	for _, n := range ns {
		if ok, err := approval.NoticeMarkUnconfirmed(ctx(t), n.ID); err != nil || !ok {
			t.Fatalf("mark notice: %v %v", ok, err)
		}
	}
	return len(ns)
}

const r102Snapshot = `SELECT (SELECT count(*) FROM send_audit.events)::text || '/' ||
	(SELECT string_agg(coalesce(draft_id::text, '-') || ':' || coalesce(consumed_at::text, '-'), ',' ORDER BY slot) FROM outbox.test_window_slots) || '/' ||
	(SELECT string_agg(state || ':' || coalesce(result_code, '-'), ',' ORDER BY created_at) FROM outbox.items) || '/' ||
	(SELECT string_agg(row_to_json(c)::text, ',' ORDER BY channel) FROM outbox.control c) || '/' ||
	(SELECT count(*) FROM outbox.test_window_slot_retired)::text || '/' ||
	(SELECT count(*) FROM outbox.test_window_approvals)::text || '/' ||
	(SELECT count(*) FROM outbox.channel_enable_opens)::text || '/' ||
	(SELECT count(*) FROM outbox.t422u_email_retry2_runs)::text || '/' ||
	(SELECT string_agg(state, ',' ORDER BY queued_at) FROM outbox.send_notices)`

func TestR102_GrantsAndShape(t *testing.T) {
	e := setup(t)
	for _, role := range loginRoles {
		var has bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, r102RetrySig).Scan(&has); err != nil {
			t.Fatal(err)
		}
		if want := role == "context_migrator" || role == "context_owner"; has != want {
			t.Errorf("%s EXECUTE on %s = %v, want %v", role, r102RetrySig, has, want)
		}
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, 'outbox._test_slot_unclaimable(uuid)', 'EXECUTE')`, role).Scan(&has); err != nil || has {
			t.Errorf("%s EXECUTE on _test_slot_unclaimable = %v %v", role, has, err)
		}
		for _, tbl := range []string{"outbox.t422u_email_retry2_runs", "outbox.test_window_slot_retired", "outbox.test_window_slots", "outbox.send_notices"} {
			for _, priv := range []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE"} {
				var p bool
				if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_table_privilege($1, $2, $3)`, role, tbl, priv).Scan(&p); err != nil {
					t.Fatal(err)
				}
				if p {
					t.Errorf("%s has %s on %s", role, priv, tbl)
				}
			}
		}
	}
	var pub bool
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT EXISTS (SELECT 1 FROM pg_proc p, aclexplode(p.proacl) a
		WHERE p.oid = $1::regprocedure AND a.grantee = 0)`, r102RetrySig).Scan(&pub); err != nil || pub {
		t.Fatalf("PUBLIC may execute the retry2 hook: %v %v", pub, err)
	}
	for _, sig := range []string{
		"outbox.outbox_approve_card_tap(uuid, text, text)",
		"outbox.outbox_create_draft(text, text, text, text, text, jsonb, jsonb, uuid)",
		"outbox.outbox_control_enable(text, text, text)",
		"outbox.outbox_cancel(uuid, text)",
		"outbox.outbox_notice_mark_unconfirmed(uuid)",
		"outbox.outbox_notice_mark_sent(uuid)",
	} {
		var has bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege('context_migrator', $1, 'EXECUTE')`, sig).Scan(&has); err != nil || has {
			t.Errorf("migrator EXECUTE on %s = %v %v", sig, has, err)
		}
	}
	if s := e.text(t, `SELECT p.prosecdef::text || ' ' || pg_get_userbyid(p.proowner) FROM pg_proc p WHERE p.oid = $1::regprocedure`, r102RetrySig); s != "true context_outbox_owner" {
		t.Errorf("definer/owner: %s", s)
	}
	if s := e.text(t, `SELECT string_agg(pg_get_constraintdef(c.oid), ' ') FROM pg_constraint c
		WHERE c.conrelid = 'outbox.test_window_slots'::regclass AND c.contype = 'c'`); !strings.Contains(s, "slot >= 1") || !strings.Contains(s, "slot <= 3") {
		t.Errorf("slot CHECK changed: %s", s)
	}
	// The immutability triggers on the new runs table and the archive are in place.
	if n := e.count(t, `SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgrelid IN
		('outbox.t422u_email_retry2_runs'::regclass, 'outbox.test_window_slot_retired'::regclass)`); n != 5 {
		t.Errorf("immutability triggers=%d, want 5", n)
	}
	// Text constants are 049's, verbatim.
	constRe := regexp.MustCompile(`(?m)^\s*(v_body|v_from|v_to)\s+constant text := (.*);$`)
	grab := func(src string) map[string]string {
		m := map[string]string{}
		for _, g := range constRe.FindAllStringSubmatch(src, -1) {
			m[g[1]] = g[2]
		}
		return m
	}
	c49, c53 := grab(read049(t)), grab(read053(t))
	if len(c53) != 3 {
		t.Fatalf("053 constants: %v", c53)
	}
	for k, v := range c53 {
		if c49[k] != v {
			t.Errorf("053 %s = %s, 049 has %s", k, v, c49[k])
		}
	}
}

func TestR102_RefusesOtherRolesAndBadInput(t *testing.T) {
	e := setup(t)
	e.r102LiveShape(t)
	e.r102DrainNotices(t)
	snap := e.text(t, r102Snapshot)
	approval := testutil.OpenRole(t, "context_approval", 1)
	for name, st := range map[string]*store.Store{"dispatcher": e.dispatcher, "mcp": e.mcp, "approval": approval,
		"writer": e.writer, "processor": e.processor, "retention": e.retention, "notes": e.notes} {
		if _, _, err := st.T422uEmailRetry2(ctx(t), "context_migrator", r102Verified); err == nil {
			t.Errorf("%s ran the retry2 hook", name)
		} else if !strings.Contains(err.Error(), "permission denied") && code(err) != "not_permitted" {
			t.Errorf("%s: unexpected refusal %v", name, err)
		}
	}
	if _, _, err := e.admin.T422uEmailRetry2(ctx(t), "context_migrator", r102Verified); code(err) != "not_permitted" {
		t.Errorf("bootstrap/superuser session: %v", err)
	}
	for _, vb := range []string{"", "  ", "ab", "a\nb", "a\rb", strings.Repeat("x", 201)} {
		if _, _, err := e.migrator.T422uEmailRetry2(ctx(t), "context_migrator", vb); code(err) != "verified_by_required" {
			t.Errorf("verified_by %q: %v", vb, err)
		}
	}
	if _, _, err := e.migrator.T422uEmailRetry2(ctx(t), "Not An Actor", r102Verified); code(err) != "invalid_actor" {
		t.Errorf("bad actor: %v", err)
	}
	if got := e.text(t, r102Snapshot); got != snap {
		t.Fatalf("a refused call wrote:\n%s\n%s", snap, got)
	}
}

func TestR102_NoOpWhenWindowOffOrAllowlistEmpty(t *testing.T) {
	e := setup(t)
	if ok, reason, err := e.migrator.T422uEmailRetry2(ctx(t), "context_migrator", r102Verified); err != nil || ok || reason != "window_not_enforced" {
		t.Fatalf("ok=%v reason=%s err=%v", ok, reason, err)
	}
	testutil.EnforceTestWindow(t, e.admin)
	e.replica(t, `DELETE FROM outbox.test_allowlist`)
	if ok, reason, err := e.migrator.T422uEmailRetry2(ctx(t), "context_migrator", r102Verified); err != nil || ok || reason != "allowlist_empty" {
		t.Fatalf("empty allowlist: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.t422u_email_retry2_runs`); n != 0 {
		t.Fatal("no-op wrote a run")
	}
}

func TestR102_DefaultSeededStateIsNotEligible(t *testing.T) {
	e := setup(t)
	testutil.EnforceTestWindow(t, e.admin)
	if _, _, err := e.migrator.T422uEmailRetry2(ctx(t), "context_migrator", r102Verified); code(err) != "retry_not_eligible" {
		t.Fatalf("unbound slots: %v", err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.t422u_email_retry2_runs`); n != 0 {
		t.Fatal("wrote a run")
	}
}

func TestR102_NoticeQueuedThenRetryThenSendsThenExhausted(t *testing.T) {
	e := setup(t)
	s1, s2, s3 := e.r102LiveShape(t)
	slot1Before := e.text(t, r101Slot1Row)
	waBefore := e.text(t, r101WARow)
	if !strings.Contains(waBefore, `"enabled":false`) {
		t.Fatalf("whatsapp precondition: %s", waBefore)
	}
	oldHashes := e.text(t, `SELECT string_agg(content_sha256, ',' ORDER BY slot) FROM outbox.test_window_slots WHERE slot IN (2, 3)`)
	waItems := e.count(t, `SELECT count(*) FROM outbox.items WHERE channel = 'whatsapp'`)
	notices := e.count(t, `SELECT count(*) FROM outbox.send_notices`)

	// Neither 049 nor 052 can be replayed on the live shape.
	if _, _, err := e.migrator.T422uSlotRearm(ctx(t), "context_migrator", r84Verified); code(err) != "slot_claimed" {
		t.Fatalf("049 replay: %v", err)
	}
	if _, _, err := e.migrator.T422uEmailRetry(ctx(t), "context_migrator", r101Verified); code(err) != "retry_exhausted" {
		t.Fatalf("052 replay: %v", err)
	}

	// F3: slot 2's notice is still queued. A logged no-op that writes nothing, not even a run.
	snap := e.text(t, r102Snapshot)
	ok, reason, err := e.migrator.T422uEmailRetry2(ctx(t), "context_migrator", r102Verified)
	if err != nil || ok || reason != "notice_queued" {
		t.Fatalf("queued notice: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if got := e.text(t, r102Snapshot); got != snap {
		t.Fatalf("notice_queued wrote:\n%s\n%s", snap, got)
	}
	// The approval mailer drains it (context_approval's own path); then the same call succeeds.
	if n := e.r102DrainNotices(t); n != 1 {
		t.Fatalf("drained %d notices, want the one stale slot 2 notice", n)
	}

	ok, reason, err = e.migrator.T422uEmailRetry2(ctx(t), "context_migrator", r102Verified)
	if err != nil || !ok || reason != "retried2" {
		t.Fatalf("retry2: ok=%v reason=%s err=%v", ok, reason, err)
	}

	// Three slot rows; slot 1 and the whatsapp row byte-equal; no WhatsApp item; no notice touched.
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots`); n != 3 {
		t.Fatalf("slots=%d, want 3", n)
	}
	if got := e.text(t, r101Slot1Row); got != slot1Before {
		t.Fatalf("slot 1 changed:\n%s\n%s", slot1Before, got)
	}
	if got := e.text(t, r101WARow); got != waBefore {
		t.Fatalf("whatsapp control changed:\n%s\n%s", waBefore, got)
	}
	if e.state(t, s1) != "sent" {
		t.Fatal("slot 1 item changed state")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE channel = 'whatsapp'`); n != waItems {
		t.Fatalf("whatsapp items %d -> %d", waItems, n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.send_notices`); n != notices {
		t.Fatalf("notices %d -> %d", notices, n)
	}
	// Email on with the retry2 reason, trip cleared; a record and an audit event.
	if n := e.count(t, `SELECT count(*) FROM outbox.control WHERE channel = 'email' AND enabled AND reason = 't422u_email_retry2'
		AND consecutive_errors = 0 AND tripped_code IS NULL AND changed_by = 'context_migrator'`); n != 1 {
		t.Fatal("email not enabled with reason t422u_email_retry2")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.channel_enable_opens WHERE channel = 'email' AND reason = 't422u_email_retry2' AND verified_by = $1`, r102Verified); n != 1 {
		t.Fatalf("enable opens=%d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.channel_enable_opens WHERE channel = 'whatsapp'`); n != 0 {
		t.Fatal("whatsapp enable recorded")
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE event = 'kill_switch' AND channel = 'email'
		AND detail->>'reason' = 't422u_email_retry2' AND detail->>'via' = 'migrate_hook' AND (detail->>'enabled')::boolean`); n != 1 {
		t.Fatalf("kill_switch audit=%d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.t422u_email_retry2_runs WHERE actor = 'context_migrator' AND verified_by = $1 AND reason = 't422u_email_retry2'`, r102Verified); n != 1 {
		t.Fatalf("runs=%d", n)
	}
	for _, q := range []string{`UPDATE outbox.t422u_email_retry2_runs SET actor = 'y'`, `DELETE FROM outbox.t422u_email_retry2_runs`,
		`TRUNCATE outbox.t422u_email_retry2_runs`, `UPDATE outbox.test_window_slot_retired SET actor = 'y'`, `DELETE FROM outbox.test_window_slot_retired`} {
		if _, err := e.admin.Pool.Exec(ctx(t), q); err == nil || !strings.Contains(err.Error(), "test_window_immutable") {
			t.Errorf("%s: %v", q, err)
		}
	}
	// The archive gained two rows: slot 2 consumed (failed / auth_failed) and slot 3 unconsumed
	// (approved, no code), every column copied; the old slot 3 item is now cancelled.
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slot_retired WHERE reason = 't422u_email_retry2'`); n != 2 {
		t.Fatalf("053 retired rows=%d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slot_retired r
		WHERE r.reason = 't422u_email_retry2' AND r.actor = 'context_migrator' AND r.channel = 'email' AND r.recipient_kind = 'email'
		  AND r.recipient_value = $3 AND r.body IS NULL AND r.bound_at IS NOT NULL
		  AND ((r.slot = 2 AND r.draft_id = $1::uuid AND r.kind = 'email_new' AND r.email_mode = 'new' AND r.thread_of IS NULL
		        AND r.consumed_at IS NOT NULL AND r.old_item_state = 'failed' AND r.old_result_code = 'auth_failed')
		    OR (r.slot = 3 AND r.draft_id = $2::uuid AND r.kind = 'email_reply' AND r.email_mode = 'reply' AND r.thread_of = 2
		        AND r.consumed_at IS NULL AND r.old_item_state = 'approved' AND r.old_result_code IS NULL))`, s2, s3, r88To); n != 2 {
		t.Fatalf("retired rows do not copy the live slots: %d", n)
	}
	if got := e.text(t, `SELECT string_agg(content_sha256, ',' ORDER BY slot) FROM outbox.test_window_slot_retired WHERE reason = 't422u_email_retry2'`); got != oldHashes {
		t.Fatalf("retired hashes %s, want %s", got, oldHashes)
	}
	if st := e.state(t, s3); st != "cancelled" {
		t.Fatalf("old slot 3 item state %s, want cancelled", st)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'cancelled'
		AND from_state = 'approved' AND to_state = 'cancelled' AND detail->>'code' = 't422u_email_retry2'`, s3); n != 1 {
		t.Fatal("old slot 3 cancel not audited")
	}
	if e.state(t, s2) != "failed" {
		t.Fatal("old slot 2 item changed")
	}
	// Fresh slot rows: same definitions, under a fresh 'slots' approval with the caller's words.
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots t
		JOIN outbox.test_window_slot_retired r ON r.slot = t.slot AND r.reason = 't422u_email_retry2'
		JOIN outbox.test_window_approvals a ON a.id = t.approval_id
		WHERE t.channel = r.channel AND t.kind = r.kind AND t.recipient_kind = r.recipient_kind AND t.recipient_value = r.recipient_value
		  AND t.email_mode IS NOT DISTINCT FROM r.email_mode AND t.body IS NOT DISTINCT FROM r.body AND t.thread_of IS NOT DISTINCT FROM r.thread_of
		  AND t.approval_id <> r.approval_id AND a.purpose = 'slots' AND a.origin = 'function' AND a.verified_by = $1 AND a.actor = 'context_migrator'
		  AND t.consumed_at IS NULL AND t.draft_id IS NOT NULL AND t.draft_id NOT IN ($2::uuid, $3::uuid)`, r102Verified, s2, s3); n != 2 {
		t.Fatalf("fresh slot rows=%d", n)
	}

	// The new drafts: bound, approved, R preapprove, hold ~120 s, TTL ~120 min, 049's content.
	var mid string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT i.provider_id FROM outbox.test_window_slots t JOIN outbox.items i ON i.id = t.draft_id
		WHERE t.slot = 2 AND i.created_by = 't422u_email_retry2'`).Scan(&mid); err != nil || !strings.HasPrefix(mid, "<") || !strings.HasSuffix(mid, "@example.com>") {
		t.Fatalf("new slot 2 write-ahead id %q %v", mid, err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE provider_id = $1`, mid); n != 1 {
		t.Fatal("new slot 2 Message-ID is not unique")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots t JOIN outbox.items i ON i.id = t.draft_id
		JOIN outbox.approvals a ON a.draft_id = i.id
		WHERE t.slot IN (2, 3) AND i.created_by = 't422u_email_retry2' AND i.channel = 'email' AND i.risk_class = 'A'
		  AND t.content_sha256 = i.content_sha256 AND i.state = 'approved' AND i.approval_path = 'owner_card'
		  AND i.approved_by = 't422u_preapprove' AND a.auth_method = 't422u_preapprove' AND a.approval_channel = 'migrate_hook'
		  AND a.evidence_type = 'R' AND a.consumed_at IS NULL
		  AND a.hold_until BETWEEN now() + interval '100 seconds' AND now() + interval '130 seconds'
		  AND i.approved_expires_at BETWEEN now() + interval '115 minutes' AND now() + interval '125 minutes'
		  AND i.target->>'from' = $1 AND i.target->'to' = jsonb_build_array($2::text) AND i.target->'cc' = '[]'::jsonb AND NOT i.target ? 'bcc'
		  AND i.payload->>'body_text' = $3
		  AND ((t.slot = 2 AND i.kind = 'email_new' AND i.target->>'mode' = 'new' AND i.payload->>'subject' = $3)
		    OR (t.slot = 3 AND i.kind = 'email_reply' AND i.target->>'mode' = 'reply' AND i.payload->>'subject' = 'Re: ' || $3
		        AND i.payload->>'in_reply_to' = $4 AND i.payload->'references' = jsonb_build_array($4::text)))`,
		r88From, r88To, r88Body, mid); n != 2 {
		t.Fatalf("new bound drafts=%d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items n JOIN outbox.items o ON o.id = $1::uuid
		WHERE n.created_by = 't422u_email_retry2' AND n.kind = 'email_new' AND n.content_sha256 = o.content_sha256
		  AND n.target = o.target AND n.payload = o.payload`, s2); n != 1 {
		t.Error("new slot 2 content differs from the failed slot 2")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items n JOIN outbox.items o ON o.id = $1::uuid
		WHERE n.created_by = 't422u_email_retry2' AND n.kind = 'email_reply' AND n.target = o.target
		  AND n.payload - 'in_reply_to' - 'references' = o.payload - 'in_reply_to' - 'references'`, s3); n != 1 {
		t.Error("new slot 3 content differs from the old slot 3 beyond threading")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.limits WHERE (name = 'approved_ttl_minutes' AND value = 60) OR (name = 'r_daily_cap' AND value = 5)`); n != 2 {
		t.Error("outbox.limits changed")
	}
	// The audit chain verifies and no approval orphan was made by cancelling the old slot 3.
	if s := e.text(t, `SELECT ok::text FROM send_audit.audit_verify(NULL, NULL)`); s != "true" {
		t.Fatalf("audit chain: %s", s)
	}
	if n := e.count(t, `SELECT coalesce(sum(n), 0)::int FROM outbox.outbox_approval_orphans()`); n != 0 {
		t.Fatalf("approval orphans=%d", n)
	}
	itemState := func() map[int]string {
		st, err := e.retention.Pool.Query(ctx(t), `SELECT slot, state FROM outbox.outbox_item_state()`)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		seen := map[int]string{}
		for st.Next() {
			var slot int
			var state string
			if err := st.Scan(&slot, &state); err != nil {
				t.Fatal(err)
			}
			seen[slot] = state
		}
		return seen
	}
	if seen := itemState(); len(seen) != 3 || seen[1] != "sent" || seen[2] != "approved" || seen[3] != "approved" {
		t.Fatalf("outbox_item_state: %v", seen)
	}

	// Replay: already_done, nothing written.
	snap = e.text(t, r102Snapshot)
	ok, reason, err = e.migrator.T422uEmailRetry2(ctx(t), "context_migrator", "another valid verified_by string")
	if err != nil || !ok || reason != "already_done" {
		t.Fatalf("replay: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if got := e.text(t, r102Snapshot); got != snap {
		t.Fatalf("replay wrote:\n%s\n%s", snap, got)
	}
	if _, _, err := e.migrator.T422uSlotRearm(ctx(t), "context_migrator", r84Verified); code(err) != "slot_claimed" {
		t.Fatalf("049 replay after 053: %v", err)
	}

	// Claim during the hold: not ok.
	e.dispatcher.SetClassAEligibility(e.processor)
	if c, err := e.dispatcher.OutboxClaim(ctx(t), "email", "<r102-held@example.com>", 5*time.Minute); err != nil || c.Code == "ok" {
		t.Fatalf("claim during hold: %+v %v", c, err)
	}
	// After the hold, on the new London day (cap count 0), the worker's real AC13
	// (context_processor) passes. Slot 2 first; slot 3 waits on slot 2's notice; then slot 3.
	e.replica(t, `UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE consumed_at IS NULL`)
	capQ := `SELECT count(*) FROM outbox.approvals WHERE evidence_type = 'R' AND consumed_at >= outbox._london_day_start()`
	if n := e.count(t, capQ); n != 0 {
		t.Fatalf("R approvals consumed today before the sends=%d, want 0", n)
	}
	c2, err := e.dispatcher.OutboxClaim(ctx(t), "email", "<r102-claim-a@example.com>", 5*time.Minute)
	if err != nil || c2.Code != "ok" || c2.Kind != "email_new" || c2.ProviderID != mid {
		t.Fatalf("slot 2 claim: %+v %v (want email_new with %s)", c2, err, mid)
	}
	if err := e.dispatcher.MarkSent(ctx(t), c2.ID, ""); err != nil {
		t.Fatal(err)
	}
	if c, err := e.dispatcher.OutboxClaim(ctx(t), "email", "<r102-claim-wait@example.com>", 5*time.Minute); err != nil || c.Code != "notice_unsent" {
		t.Fatalf("slot 3 before slot 2's notice drained: %+v %v", c, err)
	}
	if n := e.r102DrainNotices(t); n != 1 {
		t.Fatalf("slot 2 notices drained=%d", n)
	}
	c3, err := e.dispatcher.OutboxClaim(ctx(t), "email", "<r102-claim-b@example.com>", 5*time.Minute)
	if err != nil || c3.Code != "ok" || c3.Kind != "email_reply" {
		t.Fatalf("slot 3 claim: %+v %v", c3, err)
	}
	if err := e.dispatcher.MarkSent(ctx(t), c3.ID, ""); err != nil {
		t.Fatal(err)
	}
	e.r102DrainNotices(t)
	if n := e.count(t, capQ); n != 2 {
		t.Fatalf("R approvals consumed today=%d, want 2", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots WHERE slot IN (2, 3) AND consumed_at IS NOT NULL AND draft_id = ANY($1::uuid[])`,
		[]string{c2.ID, c3.ID}); n != 2 {
		t.Fatal("new slots not consumed by the claims")
	}
	if seen := itemState(); seen[1] != "sent" || seen[2] != "sent" || seen[3] != "sent" {
		t.Fatalf("outbox_item_state after sends: %v", seen)
	}
	if got := e.text(t, r101Slot1Row); got != slot1Before {
		t.Fatal("slot 1 changed after the sends")
	}

	// Never again: 053, 052 and 049 all refuse now.
	if _, _, err := e.migrator.T422uEmailRetry2(ctx(t), "context_migrator", r102Verified); code(err) != "retry_exhausted" {
		t.Fatalf("second retry2: %v", err)
	}
	if _, _, err := e.migrator.T422uEmailRetry(ctx(t), "context_migrator", r101Verified); code(err) != "retry_exhausted" {
		t.Fatalf("052 after the sends: %v", err)
	}
	if _, _, err := e.migrator.T422uSlotRearm(ctx(t), "context_migrator", r84Verified); code(err) != "slot_claimed" {
		t.Fatalf("049 after the sends: %v", err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slot_retired WHERE reason = 't422u_email_retry2'`); n != 2 {
		t.Fatal("exhausted call archived rows")
	}
}

// Slot 3 may already have been moved by the dispatcher's TTL sweep (expired) or cancelled; both
// are accepted and archived as they are, with no further cancel.
func TestR102_Slot3AlreadyExpiredOrCancelled(t *testing.T) {
	for name, move := range map[string]func(e *env, s3 string){
		"expired_by_sweep": func(e *env, _ string) {
			if n, err := e.dispatcher.ExpireDue(ctx(t)); err != nil || n != 1 {
				t.Fatalf("expire due: %d %v", n, err)
			}
		},
		"cancelled": func(e *env, s3 string) {
			// A real, audited move (chain triggers on), as the owner cancel path would make.
			if _, err := e.admin.Pool.Exec(ctx(t), `SELECT outbox._move($1::uuid, 'cancelled', 'cancelled', 'owner_cli', 'owner_cli', 'cancelled_by_client')`, s3); err != nil {
				t.Fatalf("cancel slot 3: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			_, _, s3 := e.r102LiveShape(t)
			e.r102DrainNotices(t)
			move(e, s3)
			before := e.state(t, s3)
			if before == "approved" {
				t.Fatal("fixture did not move slot 3")
			}
			events := e.count(t, `SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid`, s3)
			if ok, reason, err := e.migrator.T422uEmailRetry2(ctx(t), "context_migrator", r102Verified); err != nil || !ok || reason != "retried2" {
				t.Fatalf("retry2: ok=%v reason=%s err=%v", ok, reason, err)
			}
			if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slot_retired WHERE slot = 3 AND draft_id = $1::uuid
				AND consumed_at IS NULL AND old_item_state = $2`, s3, before); n != 1 {
				t.Fatalf("slot 3 archive for state %s missing", before)
			}
			if e.state(t, s3) != before || e.count(t, `SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid`, s3) != events {
				t.Fatal("a terminal slot 3 item was touched")
			}
		})
	}
}

func TestR102_RetryNotEligible(t *testing.T) {
	slot := func(n int) string {
		return `(SELECT draft_id FROM outbox.test_window_slots WHERE slot = ` + string(rune('0'+n)) + `)`
	}
	cases := map[string]func(e *env){
		"slot3_still_claimable": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET approved_expires_at = now() + interval '30 minutes' WHERE id = `+slot(3))
		},
		"slot3_claimed_at": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET claimed_at = now() WHERE id = `+slot(3))
		},
		"slot3_consumed": func(e *env) {
			e.replica(t, `UPDATE outbox.test_window_slots SET consumed_at = now() WHERE slot = 3`)
		},
		"email_already_enabled": func(e *env) { e.enable(t, "email") },
		"slot2_sent": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET state = 'sent', result_code = 'sent', sent_at = now() WHERE id = `+slot(2))
		},
		"slot2_other_code": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET result_code = 'provider_error' WHERE id = `+slot(2))
		},
		"slot2_class_a_code": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET result_code = 'class_a_not_eligible' WHERE id = `+slot(2))
		},
		"slot2_raw_mime": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET raw_mime = '\x00'::bytea WHERE id = `+slot(2))
		},
		"slot2_not_consumed": func(e *env) {
			e.replica(t, `UPDATE outbox.test_window_slots SET consumed_at = NULL WHERE slot = 2`)
		},
		"slot2_provider_ack": func(e *env) {
			// Appended through the chain itself (hash triggers on), so only eligibility refuses.
			if _, err := e.admin.Pool.Exec(ctx(t), `SELECT send_audit.audit_append(i.id, 'dispatcher', 'dispatcher', 'provider_ack', NULL, NULL, 'email', 'A', i.content_sha256, '{}'::jsonb)
				FROM outbox.items i WHERE i.id = `+slot(2)); err != nil {
				t.Fatalf("append provider_ack: %v", err)
			}
		},
		"slot2_no_failtrip_event": func(e *env) {
			// The same end state reached by another writer (not the dispatcher's failTrip event).
			e.replica(t, `UPDATE send_audit.events SET actor = 'someone_else' WHERE draft_id = `+slot(2)+` AND event = 'failed'`)
			e.replica(t, `UPDATE send_audit.tip_anchor SET tip_id = 0, tip_hash = repeat('0', 64), row_count = 0`)
		},
		"slot1_not_sent": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET state = 'unknown' WHERE id = `+slot(1))
		},
		"slot1_hash_changed": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET content_sha256 = repeat('a', 64) WHERE id = `+slot(1))
		},
		"slot3_extra_recipient": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET target = jsonb_set(target, '{to}', '["owner-alerts@example.com", "someone@example.invalid"]') WHERE id = `+slot(3))
		},
		"slot2_cc": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET target = jsonb_set(target, '{cc}', '["someone@example.invalid"]') WHERE id = `+slot(2))
		},
		"slot2_bcc": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET target = target || '{"bcc": []}'::jsonb WHERE id = `+slot(2))
		},
	}
	for name, tamper := range cases {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			e.r102LiveShape(t)
			e.r102DrainNotices(t)
			tamper(e)
			snap := e.text(t, r102Snapshot)
			_, _, err := e.migrator.T422uEmailRetry2(ctx(t), "context_migrator", r102Verified)
			want := "retry_not_eligible"
			if name == "slot2_no_failtrip_event" {
				// Tampering with an audit row is caught first only if the chain is checked first;
				// either refusal writes nothing.
				if c := code(err); c != "retry_not_eligible" && c != "chain_verify_failure" {
					t.Fatalf("want a refusal, got %v", err)
				}
			} else if code(err) != want {
				t.Fatalf("want %s, got %v", want, err)
			}
			if got := e.text(t, r102Snapshot); got != snap {
				t.Fatalf("a refused call wrote:\n%s\n%s", snap, got)
			}
		})
	}
}

func TestR102_SlotDeleteAndRetiredAreGuarded(t *testing.T) {
	e := setup(t)
	e.r102LiveShape(t)
	for _, q := range []string{
		`DELETE FROM outbox.test_window_slots WHERE slot = 1`,
		`DELETE FROM outbox.test_window_slots WHERE slot = 2`,
		`DELETE FROM outbox.test_window_slots WHERE slot = 3`,
		`TRUNCATE outbox.test_window_slots CASCADE`,
	} {
		if _, err := e.admin.Pool.Exec(ctx(t), q); err == nil || !strings.Contains(err.Error(), "test_window_immutable") {
			t.Errorf("%s: %v", q, err)
		}
	}
	retire3 := `INSERT INTO outbox.test_window_slot_retired (slot, approval_id, channel, kind,
		recipient_kind, recipient_value, email_mode, body, thread_of, draft_id, content_sha256, bound_at, consumed_at,
		old_item_state, old_result_code, actor, reason)
		SELECT t.slot, t.approval_id, t.channel, t.kind, t.recipient_kind, t.recipient_value, t.email_mode, t.body, t.thread_of,
		       t.draft_id, t.content_sha256, t.bound_at, t.consumed_at, i.state, i.result_code, 'x', 'x'
		FROM outbox.test_window_slots t JOIN outbox.items i ON i.id = t.draft_id WHERE t.slot = 3`
	// An unconsumed slot that is still claimable cannot be archived.
	e.replica(t, `UPDATE outbox.items SET approved_expires_at = now() + interval '30 minutes' WHERE id = (SELECT draft_id FROM outbox.test_window_slots WHERE slot = 3)`)
	if _, err := e.admin.Pool.Exec(ctx(t), retire3); err == nil || !strings.Contains(err.Error(), "test_window_immutable") {
		t.Errorf("archive of a claimable slot 3: %v", err)
	}
	e.replica(t, `UPDATE outbox.items SET approved_expires_at = now() - interval '1 minute' WHERE id = (SELECT draft_id FROM outbox.test_window_slots WHERE slot = 3)`)
	// A wrong recorded item state is refused.
	if _, err := e.admin.Pool.Exec(ctx(t), strings.Replace(retire3, "i.state, i.result_code", "'expired', i.result_code", 1)); err == nil {
		t.Error("archive with a wrong old_item_state accepted")
	}
	// Archive and delete in ONE transaction while the item is still approved (expired TTL, not
	// cancelled): the delete is refused; only a terminal (cancelled/expired) item may go.
	tx, err := e.admin.Pool.Begin(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx(t), retire3); err != nil {
		t.Fatalf("archive of an unclaimable slot 3 as table owner: %v", err)
	}
	if _, err := tx.Exec(ctx(t), `DELETE FROM outbox.test_window_slots WHERE slot = 3`); err == nil || !strings.Contains(err.Error(), "test_window_immutable") {
		t.Errorf("delete of an approved (not terminal) slot 3: %v", err)
	}
	_ = tx.Rollback(ctx(t))
	// A retired copy written in an EARLIER transaction does not license a delete, even once the
	// item is terminal.
	if _, err := e.admin.Pool.Exec(ctx(t), retire3); err != nil {
		t.Fatalf("archive: %v", err)
	}
	e.replica(t, `UPDATE outbox.items SET state = 'expired' WHERE id = (SELECT draft_id FROM outbox.test_window_slots WHERE slot = 3)`)
	if _, err := e.admin.Pool.Exec(ctx(t), `DELETE FROM outbox.test_window_slots WHERE slot = 3`); err == nil || !strings.Contains(err.Error(), "test_window_immutable") {
		t.Errorf("delete with a stale retired row: %v", err)
	}
	// Slot 1 can never be archived (CHECK slot IN (2, 3)) or deleted.
	if _, err := e.admin.Pool.Exec(ctx(t), strings.Replace(retire3, "t.slot = 3", "t.slot = 1", 1)); err == nil {
		t.Error("slot 1 archived")
	}
	// The 046/049 update rules still hold, and a fourth slot is impossible.
	if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.test_window_slots SET draft_id = NULL, content_sha256 = NULL, bound_at = NULL WHERE slot = 2`); err == nil {
		t.Error("unbind of a consumed slot accepted")
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.test_window_slots SET recipient_value = 'owner-alerts@example.com', kind = 'email_new' WHERE slot = 3`); err == nil {
		t.Error("edit of slot definition accepted")
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `WITH a AS (INSERT INTO outbox.test_window_approvals (purpose, verified_by, actor, origin)
		VALUES ('slots', 'test fixture xyz', 'x', 'function') RETURNING id)
		INSERT INTO outbox.test_window_slots (slot, approval_id, channel, kind, recipient_kind, recipient_value, email_mode)
		SELECT 4, a.id, 'email', 'email_new', 'email', 'owner-alerts@example.com', 'new' FROM a`); err == nil {
		t.Error("fourth slot inserted")
	}
}
