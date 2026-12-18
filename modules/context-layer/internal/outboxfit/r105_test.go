package outboxfit

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// Round 105 / t422u (migration 054): the single-use, migrator-only hook that arms ONE more test
// email. The fixture rebuilds the live R103 outcome through the real paths: the R101 shape, the
// real 053 retry, then the real claims of 053's slot 2 and slot 3 (dispatcher role, the
// processor-role AC13 checker), each with its raw MIME stored and marked sent, and each
// post-send notice marked by context_approval's own path; then email is disabled with reason
// t422u_email_retry_done. Nothing here sends anything (no provider exists here).

const (
	r105Sig      = "outbox.outbox_t422u_email_test3(text, text)"
	r105Verified = "the owner t303u, 2 Dec 2026 09:31 Europe/London: Test it"
	r105Slot2Row = `SELECT row_to_json(t)::text FROM outbox.test_window_slots t WHERE slot = 2`
	r105CapQ     = `SELECT count(*) FROM outbox.approvals WHERE evidence_type = 'R' AND consumed_at >= outbox._london_day_start()`
)

func read054(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/054_t422u_email_test3.sql")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// r105LiveShape rebuilds the live R103 outcome and returns the slot 1 draft and 053's slot 2
// and slot 3 drafts (both sent). Slot 3's post-send notice is left queued; call
// r102DrainNotices for the drained live state.
func (e *env) r105LiveShape(t *testing.T) (s1, s2, s3 string) {
	t.Helper()
	s1, _, _ = e.r102LiveShape(t)
	if n := e.r102DrainNotices(t); n != 1 {
		t.Fatalf("drained %d notices before 053", n)
	}
	if ok, reason, err := e.migrator.T422uEmailRetry2(ctx(t), "context_migrator", r102Verified); err != nil || !ok || reason != "retried2" {
		t.Fatalf("053 retry2: ok=%v reason=%s err=%v", ok, reason, err)
	}
	e.replica(t, `UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE consumed_at IS NULL`)
	e.dispatcher.SetClassAEligibility(e.processor)
	for i, mid := range []string{"<r105-claim-a@example.com>", "<r105-claim-b@example.com>"} {
		c, err := e.dispatcher.OutboxClaim(ctx(t), "email", mid, 5*time.Minute)
		if err != nil || c.Code != "ok" {
			t.Fatalf("053 claim %d: %+v %v", i, c, err)
		}
		if ok, err := e.dispatcher.StoreRawMIME(ctx(t), c.ID, []byte("Subject: fixture\r\n\r\nfixture\r\n")); err != nil || !ok {
			t.Fatalf("053 raw mime %d: %v %v", i, ok, err)
		}
		if err := e.dispatcher.MarkSent(ctx(t), c.ID, ""); err != nil {
			t.Fatalf("053 sent %d: %v", i, err)
		}
		if i == 0 {
			if n := e.r102DrainNotices(t); n != 1 {
				t.Fatalf("slot 2 notices=%d", n)
			}
		}
	}
	if _, err := e.owner.ControlDisable(ctx(t), "email", "owner_cli", "t422u_email_retry_done"); err != nil {
		t.Fatalf("disable email: %v", err)
	}
	ids := map[int]string{}
	rows, err := e.admin.Pool.Query(ctx(t), `SELECT t.slot, t.draft_id::text, i.state, t.consumed_at IS NOT NULL,
		i.sent_at IS NOT NULL, (i.raw_mime IS NOT NULL OR t.slot = 1), coalesce(i.created_by, '')
		FROM outbox.test_window_slots t JOIN outbox.items i ON i.id = t.draft_id ORDER BY t.slot`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var slot int
		var id, st, by string
		var consumed, sent, mime bool
		if err := rows.Scan(&slot, &id, &st, &consumed, &sent, &mime, &by); err != nil {
			t.Fatal(err)
		}
		if st != "sent" || !consumed || !sent || !mime || (slot > 1 && by != "t422u_email_retry2") {
			t.Fatalf("live R103 slot %d: state=%s consumed=%v sent=%v mime=%v by=%s", slot, st, consumed, sent, mime, by)
		}
		ids[slot] = id
	}
	rows.Close()
	if len(ids) != 3 {
		t.Fatalf("live R103 ids %v", ids)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.control WHERE NOT enabled AND tripped_code IS NULL
		AND ((channel = 'email' AND reason = 't422u_email_retry_done') OR channel = 'whatsapp')`); n != 2 {
		t.Fatalf("controls: %s", e.text(t, `SELECT string_agg(row_to_json(c)::text, ',') FROM outbox.control c`))
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.send_notices WHERE state = 'queued' AND draft_id = $1::uuid`, ids[3]); n != 1 {
		t.Fatal("slot 3's post-send notice is not queued")
	}
	if n := e.count(t, r105CapQ); n != 2 {
		t.Fatalf("R approvals consumed today=%d, want 2 (053's sends)", n)
	}
	return ids[1], ids[2], ids[3]
}

const r105Snapshot = r102Snapshot + ` || '/' ||
	(SELECT count(*) FROM outbox.t422u_email_test3_runs)::text || '/' ||
	(SELECT count(*) FROM outbox.approvals)::text || '/' ||
	(SELECT count(*) FROM outbox.approval_requests)::text`

func TestR105_GrantsAndShape(t *testing.T) {
	e := setup(t)
	for _, role := range loginRoles {
		var has bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, r105Sig).Scan(&has); err != nil {
			t.Fatal(err)
		}
		if want := role == "context_migrator" || role == "context_owner"; has != want {
			t.Errorf("%s EXECUTE on %s = %v, want %v", role, r105Sig, has, want)
		}
		for _, priv := range []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE"} {
			var p bool
			if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_table_privilege($1, 'outbox.t422u_email_test3_runs', $2)`, role, priv).Scan(&p); err != nil {
				t.Fatal(err)
			}
			if p {
				t.Errorf("%s has %s on t422u_email_test3_runs", role, priv)
			}
		}
	}
	var pub bool
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT EXISTS (SELECT 1 FROM pg_proc p, aclexplode(p.proacl) a
		WHERE p.oid = $1::regprocedure AND a.grantee = 0)`, r105Sig).Scan(&pub); err != nil || pub {
		t.Fatalf("PUBLIC may execute the test3 hook: %v %v", pub, err)
	}
	for _, sig := range []string{
		"outbox.outbox_approve_card_tap(uuid, text, text)",
		"outbox.outbox_create_draft(text, text, text, text, text, jsonb, jsonb, uuid)",
		"outbox.outbox_control_enable(text, text, text)",
		"outbox.outbox_cancel(uuid, text)",
		"outbox.outbox_notice_mark_unconfirmed(uuid)",
	} {
		var has bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege('context_migrator', $1, 'EXECUTE')`, sig).Scan(&has); err != nil || has {
			t.Errorf("migrator EXECUTE on %s = %v %v", sig, has, err)
		}
	}
	if s := e.text(t, `SELECT p.prosecdef::text || ' ' || pg_get_userbyid(p.proowner) FROM pg_proc p WHERE p.oid = $1::regprocedure`, r105Sig); s != "true context_outbox_owner" {
		t.Errorf("definer/owner: %s", s)
	}
	if s := e.text(t, `SELECT string_agg(pg_get_constraintdef(c.oid), ' ') FROM pg_constraint c
		WHERE c.conrelid = 'outbox.test_window_slots'::regclass AND c.contype = 'c'`); !strings.Contains(s, "slot >= 1") || !strings.Contains(s, "slot <= 3") {
		t.Errorf("slot CHECK changed: %s", s)
	}
	if n := e.count(t, `SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgrelid = 'outbox.t422u_email_test3_runs'::regclass`); n != 2 {
		t.Errorf("immutability triggers=%d, want 2", n)
	}
	constRe := regexp.MustCompile(`(?m)^\s*(v_body|v_from|v_to)\s+constant text := (.*);$`)
	grab := func(src string) map[string]string {
		m := map[string]string{}
		for _, g := range constRe.FindAllStringSubmatch(src, -1) {
			m[g[1]] = g[2]
		}
		return m
	}
	c49, c54 := grab(read049(t)), grab(read054(t))
	if len(c54) != 3 {
		t.Fatalf("054 constants: %v", c54)
	}
	for k, v := range c54 {
		if c49[k] != v {
			t.Errorf("054 %s = %s, 049 has %s", k, v, c49[k])
		}
	}
}

func TestR105_RefusesOtherRolesAndBadInput(t *testing.T) {
	e := setup(t)
	e.r105LiveShape(t)
	e.r102DrainNotices(t)
	snap := e.text(t, r105Snapshot)
	approval := testutil.OpenRole(t, "context_approval", 1)
	for name, st := range map[string]*store.Store{"dispatcher": e.dispatcher, "mcp": e.mcp, "approval": approval,
		"writer": e.writer, "processor": e.processor, "retention": e.retention, "notes": e.notes} {
		if _, _, err := st.T422uEmailTest3(ctx(t), "context_migrator", r105Verified); err == nil {
			t.Errorf("%s ran the test3 hook", name)
		} else if !strings.Contains(err.Error(), "permission denied") && code(err) != "not_permitted" {
			t.Errorf("%s: unexpected refusal %v", name, err)
		}
	}
	for _, role := range []string{"context_r_gate", "context_ops"} {
		var has bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, r105Sig).Scan(&has); err != nil || has {
			t.Errorf("%s EXECUTE = %v %v", role, has, err)
		}
	}
	if _, _, err := e.admin.T422uEmailTest3(ctx(t), "context_migrator", r105Verified); code(err) != "not_permitted" {
		t.Errorf("bootstrap/superuser session: %v", err)
	}
	for _, vb := range []string{"", "  ", "ab", "a\nb", "a\rb", strings.Repeat("x", 201)} {
		if _, _, err := e.migrator.T422uEmailTest3(ctx(t), "context_migrator", vb); code(err) != "verified_by_required" {
			t.Errorf("verified_by %q: %v", vb, err)
		}
	}
	if _, _, err := e.migrator.T422uEmailTest3(ctx(t), "Not An Actor", r105Verified); code(err) != "invalid_actor" {
		t.Errorf("bad actor: %v", err)
	}
	if got := e.text(t, r105Snapshot); got != snap {
		t.Fatalf("a refused call wrote:\n%s\n%s", snap, got)
	}
}

func TestR105_NoOpWhenWindowOffOrAllowlistEmptyAndSeedNotEligible(t *testing.T) {
	e := setup(t)
	if ok, reason, err := e.migrator.T422uEmailTest3(ctx(t), "context_migrator", r105Verified); err != nil || ok || reason != "window_not_enforced" {
		t.Fatalf("ok=%v reason=%s err=%v", ok, reason, err)
	}
	testutil.EnforceTestWindow(t, e.admin)
	if _, _, err := e.migrator.T422uEmailTest3(ctx(t), "context_migrator", r105Verified); code(err) != "retry_not_eligible" {
		t.Fatalf("unbound seed slots: %v", err)
	}
	e.replica(t, `DELETE FROM outbox.test_allowlist`)
	if ok, reason, err := e.migrator.T422uEmailTest3(ctx(t), "context_migrator", r105Verified); err != nil || ok || reason != "allowlist_empty" {
		t.Fatalf("empty allowlist: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.t422u_email_test3_runs`); n != 0 {
		t.Fatal("no-op wrote a run")
	}
}

func TestR105_NoticeQueuedThenArmThenSendsThenExhausted(t *testing.T) {
	e := setup(t)
	s1, s2, s3 := e.r105LiveShape(t)
	slot1Before := e.text(t, r101Slot1Row)
	slot2Before := e.text(t, r105Slot2Row)
	waBefore := e.text(t, r101WARow)
	if !strings.Contains(waBefore, `"enabled":false`) {
		t.Fatalf("whatsapp precondition: %s", waBefore)
	}
	oldSlot3Hash := e.text(t, `SELECT content_sha256 FROM outbox.test_window_slots WHERE slot = 3`)
	waItems := e.count(t, `SELECT count(*) FROM outbox.items WHERE channel = 'whatsapp'`)
	approvals := e.count(t, `SELECT count(*) FROM outbox.approvals`)
	itemsBefore := e.text(t, `SELECT string_agg(row_to_json(i)::text, ',' ORDER BY id) FROM outbox.items i`)

	// 049, 052 and 053 cannot be replayed on the live shape.
	if _, _, err := e.migrator.T422uSlotRearm(ctx(t), "context_migrator", r84Verified); code(err) != "slot_claimed" {
		t.Fatalf("049 replay: %v", err)
	}
	if _, _, err := e.migrator.T422uEmailRetry(ctx(t), "context_migrator", r101Verified); code(err) != "retry_exhausted" {
		t.Fatalf("052 replay: %v", err)
	}
	if _, _, err := e.migrator.T422uEmailRetry2(ctx(t), "context_migrator", r102Verified); code(err) != "retry_exhausted" {
		t.Fatalf("053 replay: %v", err)
	}

	// Slot 3's notice is still queued: a logged no-op that writes nothing, not even a run.
	snap := e.text(t, r105Snapshot)
	ok, reason, err := e.migrator.T422uEmailTest3(ctx(t), "context_migrator", r105Verified)
	if err != nil || ok || reason != "notice_queued" {
		t.Fatalf("queued notice: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if got := e.text(t, r105Snapshot); got != snap {
		t.Fatalf("notice_queued wrote:\n%s\n%s", snap, got)
	}
	if n := e.r102DrainNotices(t); n != 1 {
		t.Fatalf("drained %d notices, want slot 3's one", n)
	}
	notices := e.count(t, `SELECT count(*) FROM outbox.send_notices`)

	ok, reason, err = e.migrator.T422uEmailTest3(ctx(t), "context_migrator", r105Verified)
	if err != nil || !ok || reason != "armed3" {
		t.Fatalf("test3: ok=%v reason=%s err=%v", ok, reason, err)
	}

	// Three slot rows; slots 1 and 2, the whatsapp row and every earlier item byte-equal.
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots`); n != 3 {
		t.Fatalf("slots=%d, want 3", n)
	}
	if got := e.text(t, r101Slot1Row); got != slot1Before {
		t.Fatalf("slot 1 changed:\n%s\n%s", slot1Before, got)
	}
	if got := e.text(t, r105Slot2Row); got != slot2Before {
		t.Fatalf("slot 2 changed:\n%s\n%s", slot2Before, got)
	}
	if got := e.text(t, r101WARow); got != waBefore {
		t.Fatalf("whatsapp control changed:\n%s\n%s", waBefore, got)
	}
	if got := e.text(t, `SELECT string_agg(row_to_json(i)::text, ',' ORDER BY id) FROM outbox.items i WHERE created_by <> 't422u_email_test3'`); got != itemsBefore {
		t.Fatal("an earlier item changed")
	}
	if e.state(t, s1) != "sent" || e.state(t, s2) != "sent" || e.state(t, s3) != "sent" {
		t.Fatal("a sent item changed state")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE channel = 'whatsapp'`); n != waItems {
		t.Fatalf("whatsapp items %d -> %d", waItems, n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.send_notices`); n != notices {
		t.Fatalf("notices %d -> %d", notices, n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.approvals`); n != approvals+1 {
		t.Fatalf("approvals %d -> %d, want one more", approvals, n)
	}
	// Email on with the test3 reason, nothing tripped; a record and an audit event.
	if n := e.count(t, `SELECT count(*) FROM outbox.control WHERE channel = 'email' AND enabled AND reason = 't422u_email_test3'
		AND consecutive_errors = 0 AND tripped_code IS NULL AND changed_by = 'context_migrator'`); n != 1 {
		t.Fatal("email not enabled with reason t422u_email_test3")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.channel_enable_opens WHERE channel = 'email' AND reason = 't422u_email_test3' AND verified_by = $1`, r105Verified); n != 1 {
		t.Fatalf("enable opens=%d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.channel_enable_opens WHERE channel = 'whatsapp'`); n != 0 {
		t.Fatal("whatsapp enable recorded")
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE event = 'kill_switch' AND channel = 'email'
		AND detail->>'reason' = 't422u_email_test3' AND detail->>'via' = 'migrate_hook' AND (detail->>'enabled')::boolean`); n != 1 {
		t.Fatalf("kill_switch audit=%d", n)
	}
	for _, q := range []string{`UPDATE outbox.t422u_email_test3_runs SET actor = 'y'`, `DELETE FROM outbox.t422u_email_test3_runs`,
		`TRUNCATE outbox.t422u_email_test3_runs`} {
		if _, err := e.admin.Pool.Exec(ctx(t), q); err == nil || !strings.Contains(err.Error(), "test_window_immutable") {
			t.Errorf("%s: %v", q, err)
		}
	}
	// The archive gained exactly one row: the consumed slot 3 (sent), every column copied.
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slot_retired WHERE reason = 't422u_email_test3'`); n != 1 {
		t.Fatalf("054 retired rows=%d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slot_retired r
		WHERE r.reason = 't422u_email_test3' AND r.actor = 'context_migrator' AND r.slot = 3 AND r.draft_id = $1::uuid
		  AND r.channel = 'email' AND r.kind = 'email_reply' AND r.email_mode = 'reply' AND r.thread_of = 2
		  AND r.recipient_kind = 'email' AND r.recipient_value = $2 AND r.body IS NULL AND r.bound_at IS NOT NULL
		  AND r.consumed_at IS NOT NULL AND r.old_item_state = 'sent' AND r.content_sha256 = $3`, s3, r88To, oldSlot3Hash); n != 1 {
		t.Fatal("retired slot 3 does not copy the live slot")
	}

	// The fresh slot 3: email_new, mode new, no thread, a new 'slots' approval with the caller's
	// words, bound to the NEW item (never slot 2), unconsumed.
	var newID, mid string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT i.id::text, i.provider_id FROM outbox.test_window_slots t
		JOIN outbox.items i ON i.id = t.draft_id JOIN outbox.test_window_approvals a ON a.id = t.approval_id
		JOIN outbox.t422u_email_test3_runs r ON r.draft_id = i.id
		WHERE t.slot = 3 AND t.kind = 'email_new' AND t.email_mode = 'new' AND t.thread_of IS NULL AND t.channel = 'email'
		  AND t.recipient_kind = 'email' AND t.recipient_value = $1 AND t.body IS NULL AND t.consumed_at IS NULL
		  AND t.content_sha256 = i.content_sha256 AND a.purpose = 'slots' AND a.origin = 'function'
		  AND a.verified_by = $2 AND a.actor = 'context_migrator' AND i.created_by = 't422u_email_test3'
		  AND r.actor = 'context_migrator' AND r.verified_by = $2 AND r.reason = 't422u_email_test3'`,
		r88To, r105Verified).Scan(&newID, &mid); err != nil {
		t.Fatalf("fresh slot 3: %v", err)
	}
	if newID == s2 || newID == s3 || !strings.HasPrefix(mid, "<") || !strings.HasSuffix(mid, "@example.com>") {
		t.Fatalf("new draft %s mid %q", newID, mid)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots WHERE draft_id = $1::uuid`, newID); n != 1 {
		t.Fatal("the new draft is bound to more than one slot")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE provider_id = $1`, mid); n != 1 {
		t.Fatal("the new Message-ID is not unique")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items i JOIN outbox.approvals a ON a.draft_id = i.id
		JOIN outbox.approval_requests q ON q.id = a.request_id
		WHERE i.id = $1::uuid AND i.channel = 'email' AND i.kind = 'email_new' AND i.risk_class = 'A'
		  AND i.state = 'approved' AND i.approval_path = 'owner_card' AND i.approved_by = 't422u_preapprove'
		  AND a.auth_method = 't422u_preapprove' AND a.approval_channel = 'migrate_hook' AND a.evidence_type = 'R'
		  AND a.consumed_at IS NULL AND q.state = 'approved' AND q.method = 'R'
		  AND a.hold_until BETWEEN now() + interval '100 seconds' AND now() + interval '130 seconds'
		  AND i.approved_expires_at BETWEEN now() + interval '115 minutes' AND now() + interval '125 minutes'
		  AND i.target->>'from' = $2 AND i.target->'to' = jsonb_build_array($3::text) AND i.target->'cc' = '[]'::jsonb
		  AND NOT i.target ? 'bcc' AND i.target->>'mode' = 'new'
		  AND i.payload->>'subject' = $4 AND i.payload->>'body_text' = $4 AND NOT i.payload ? 'in_reply_to'`,
		newID, r88From, r88To, r88Body); n != 1 {
		t.Fatal("the new draft is not the pre-approved 049 email")
	}
	// Same From, To, subject and body (and so the same hash) as 053's slot 2 email.
	if n := e.count(t, `SELECT count(*) FROM outbox.items n JOIN outbox.items o ON o.id = $2::uuid
		WHERE n.id = $1::uuid AND n.target = o.target AND n.payload = o.payload AND n.content_sha256 = o.content_sha256`, newID, s2); n != 1 {
		t.Error("new email content differs from 053's slot 2")
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND detail->>'reason' = 't422u_email_test3'
		AND ((event = 'created' AND to_state = 'draft') OR (event = 'approved' AND to_state = 'approved' AND detail->>'evidence' = 'R'))`, newID); n != 2 {
		t.Fatalf("created/approved audit=%d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.limits WHERE (name = 'approved_ttl_minutes' AND value = 60) OR (name = 'r_daily_cap' AND value = 5)`); n != 2 {
		t.Error("outbox.limits changed")
	}
	if s := e.text(t, `SELECT ok::text FROM send_audit.audit_verify(NULL, NULL)`); s != "true" {
		t.Fatalf("audit chain: %s", s)
	}
	if n := e.count(t, `SELECT coalesce(sum(n), 0)::int FROM outbox.outbox_approval_orphans()`); n != 0 {
		t.Fatalf("approval orphans=%d", n)
	}
	itemState := func() map[int]string {
		st, err := e.retention.Pool.Query(ctx(t), `SELECT slot, state, hash FROM outbox.outbox_item_state()`)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		seen := map[int]string{}
		for st.Next() {
			var slot int
			var state, hash string
			if err := st.Scan(&slot, &state, &hash); err != nil {
				t.Fatal(err)
			}
			seen[slot] = state
		}
		return seen
	}
	if seen := itemState(); len(seen) != 3 || seen[1] != "sent" || seen[2] != "sent" || seen[3] != "approved" {
		t.Fatalf("outbox_item_state: %v", seen)
	}

	// Replay: already_done, nothing written. 049/052/053 still refuse.
	snap = e.text(t, r105Snapshot)
	ok, reason, err = e.migrator.T422uEmailTest3(ctx(t), "context_migrator", "another valid verified_by string")
	if err != nil || !ok || reason != "already_done" {
		t.Fatalf("replay: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if got := e.text(t, r105Snapshot); got != snap {
		t.Fatalf("replay wrote:\n%s\n%s", snap, got)
	}
	if _, _, err := e.migrator.T422uSlotRearm(ctx(t), "context_migrator", r84Verified); code(err) != "slot_claimed" {
		t.Fatalf("049 replay after 054: %v", err)
	}
	if _, _, err := e.migrator.T422uEmailRetry(ctx(t), "context_migrator", r101Verified); code(err) != "retry_exhausted" {
		t.Fatalf("052 replay after 054: %v", err)
	}
	if _, _, err := e.migrator.T422uEmailRetry2(ctx(t), "context_migrator", r102Verified); code(err) != "retry_exhausted" {
		t.Fatalf("053 replay after 054: %v", err)
	}
	if got := e.text(t, r105Snapshot); got != snap {
		t.Fatalf("refused replays wrote:\n%s\n%s", snap, got)
	}
	// The new slot 3 cannot be deleted outside the function.
	if _, err := e.admin.Pool.Exec(ctx(t), `DELETE FROM outbox.test_window_slots WHERE slot = 3`); err == nil || !strings.Contains(err.Error(), "test_window_immutable") {
		t.Errorf("delete of the armed slot 3: %v", err)
	}

	// Claim during the hold: not ok. After the hold the worker's real claim path (dispatcher
	// role, processor-role AC13) takes the new email; the daily cap is not reached.
	if c, err := e.dispatcher.OutboxClaim(ctx(t), "email", "<r105-held@example.com>", 5*time.Minute); err != nil || c.Code == "ok" {
		t.Fatalf("claim during hold: %+v %v", c, err)
	}
	e.replica(t, `UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE consumed_at IS NULL`)
	c, err := e.dispatcher.OutboxClaim(ctx(t), "email", "<r105-claim-c@example.com>", 5*time.Minute)
	if err != nil || c.Code != "ok" || c.ID != newID || c.Kind != "email_new" || c.ProviderID != mid {
		t.Fatalf("test3 claim: %+v %v (want %s with %s)", c, err, newID, mid)
	}
	if ok, err := e.dispatcher.StoreRawMIME(ctx(t), c.ID, []byte("Subject: fixture\r\n\r\nfixture\r\n")); err != nil || !ok {
		t.Fatalf("raw mime: %v %v", ok, err)
	}
	if err := e.dispatcher.MarkSent(ctx(t), c.ID, ""); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, r105CapQ); n != 3 {
		t.Fatalf("R approvals consumed today=%d, want 3", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.send_notices WHERE state = 'queued' AND draft_id = $1::uuid`, newID); n != 1 {
		t.Fatal("the post-send notice was not queued by the claim")
	}
	if n := e.r102DrainNotices(t); n != 1 {
		t.Fatalf("drained %d", n)
	}
	if seen := itemState(); seen[1] != "sent" || seen[2] != "sent" || seen[3] != "sent" {
		t.Fatalf("outbox_item_state after the send: %v", seen)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots WHERE slot = 3 AND draft_id = $1::uuid AND consumed_at IS NOT NULL`, newID); n != 1 {
		t.Fatal("slot 3 not consumed by the claim")
	}
	if got := e.text(t, r105Slot2Row); got != slot2Before {
		t.Fatal("slot 2 changed after the send")
	}
	if c, err := e.dispatcher.OutboxClaim(ctx(t), "email", "<r105-claim-d@example.com>", 5*time.Minute); err != nil || c.Code != "none" {
		t.Fatalf("a second claim: %+v %v", c, err)
	}

	// Never again.
	if _, _, err := e.migrator.T422uEmailTest3(ctx(t), "context_migrator", r105Verified); code(err) != "retry_exhausted" {
		t.Fatalf("second test3: %v", err)
	}
	if _, _, err := e.migrator.T422uEmailRetry2(ctx(t), "context_migrator", r102Verified); code(err) != "retry_exhausted" {
		t.Fatalf("053 after the send: %v", err)
	}
	if _, _, err := e.migrator.T422uSlotRearm(ctx(t), "context_migrator", r84Verified); code(err) != "slot_claimed" {
		t.Fatalf("049 after the send: %v", err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slot_retired WHERE reason = 't422u_email_test3'`); n != 1 {
		t.Fatal("exhausted call archived rows")
	}
}

// A run row whose draft no longer has enough TTL (or email is off) is exhausted, not done.
func TestR105_ReplayWithLowTTLIsExhausted(t *testing.T) {
	e := setup(t)
	e.r105LiveShape(t)
	e.r102DrainNotices(t)
	if ok, reason, err := e.migrator.T422uEmailTest3(ctx(t), "context_migrator", r105Verified); err != nil || !ok || reason != "armed3" {
		t.Fatalf("test3: ok=%v reason=%s err=%v", ok, reason, err)
	}
	e.replica(t, `UPDATE outbox.items SET approved_expires_at = now() + interval '30 minutes' WHERE created_by = 't422u_email_test3'`)
	snap := e.text(t, r105Snapshot)
	if _, _, err := e.migrator.T422uEmailTest3(ctx(t), "context_migrator", r105Verified); code(err) != "retry_exhausted" {
		t.Fatalf("low TTL replay: %v", err)
	}
	if got := e.text(t, r105Snapshot); got != snap {
		t.Fatal("exhausted replay wrote")
	}
}

func TestR105_CapReached(t *testing.T) {
	// 053's two sends were consumed today. Move k of the earlier (previous-day) R consumptions to
	// today: 2+2 = 4 still leaves room for one (armed3); 2+3 = 5 is the cap (cap_reached).
	for _, c := range []struct {
		moved int
		want  string
	}{{2, "armed3"}, {3, "cap_reached"}, {4, "cap_reached"}} {
		t.Run(c.want+"_"+string(rune('0'+c.moved)), func(t *testing.T) {
			e := setup(t)
			e.r105LiveShape(t)
			e.r102DrainNotices(t)
			e.replica(t, `UPDATE outbox.approvals SET consumed_at = now() WHERE id IN (SELECT id FROM outbox.approvals
				WHERE evidence_type = 'R' AND consumed_at < outbox._london_day_start() ORDER BY consumed_at, id LIMIT `+string(rune('0'+c.moved))+`)`)
			if n := e.count(t, r105CapQ); n != 2+c.moved {
				t.Fatalf("consumed today=%d, want %d", n, 2+c.moved)
			}
			snap := e.text(t, r105Snapshot)
			ok, reason, err := e.migrator.T422uEmailTest3(ctx(t), "context_migrator", r105Verified)
			if err != nil || reason != c.want || ok != (c.want == "armed3") {
				t.Fatalf("ok=%v reason=%s err=%v", ok, reason, err)
			}
			if c.want == "armed3" {
				// The claim the hook armed is not refused by the cap.
				e.replica(t, `UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE consumed_at IS NULL`)
				e.dispatcher.SetClassAEligibility(e.processor)
				if cl, err := e.dispatcher.OutboxClaim(ctx(t), "email", "<r105-cap-edge@example.com>", 5*time.Minute); err != nil || cl.Code != "ok" {
					t.Fatalf("claim at the edge of the cap: %+v %v", cl, err)
				}
				return
			}
			if got := e.text(t, r105Snapshot); got != snap {
				t.Fatalf("cap_reached wrote:\n%s\n%s", snap, got)
			}
			if n := e.count(t, `SELECT count(*) FROM outbox.control WHERE enabled`); n != 0 {
				t.Fatal("a channel is on after cap_reached")
			}
		})
	}
}

func TestR105_RetryNotEligible(t *testing.T) {
	slot := func(n int) string {
		return `(SELECT draft_id FROM outbox.test_window_slots WHERE slot = ` + string(rune('0'+n)) + `)`
	}
	retiredSlot2 := `(SELECT draft_id FROM outbox.test_window_slot_retired WHERE slot = 2 ORDER BY id LIMIT 1)`
	cases := map[string]func(e *env){
		"slot3_not_consumed": func(e *env) {
			e.replica(t, `UPDATE outbox.test_window_slots SET consumed_at = NULL WHERE slot = 3`)
		},
		"slot3_not_sent": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET state = 'failed', result_code = 'provider_error', sent_at = NULL WHERE id = `+slot(3))
		},
		"slot3_wrong_creator": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET created_by = 'someone_else' WHERE id = `+slot(3))
		},
		"slot3_cc": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET target = jsonb_set(target, '{cc}', '["someone@example.invalid"]') WHERE id = `+slot(3))
		},
		"slot2_not_sent": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET state = 'unknown' WHERE id = `+slot(2))
		},
		"slot2_sent_at_null": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET sent_at = NULL WHERE id = `+slot(2))
		},
		"slot2_hash_changed": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET content_sha256 = repeat('b', 64) WHERE id = `+slot(2))
		},
		"slot2_extra_recipient": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET target = jsonb_set(target, '{to}', '["owner-alerts@example.com", "someone@example.invalid"]') WHERE id = `+slot(2))
		},
		"slot2_bcc": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET target = target || '{"bcc": []}'::jsonb WHERE id = `+slot(2))
		},
		"email_already_enabled": func(e *env) { e.enable(t, "email") },
		"another_approved_email_item": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET state = 'approved' WHERE id = `+retiredSlot2)
		},
		"another_sending_email_item": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET state = 'sending' WHERE id = `+retiredSlot2)
		},
		"no_053_run": func(e *env) {
			e.replica(t, `DELETE FROM outbox.t422u_email_retry2_runs`)
		},
		"slot1_not_sent": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET state = 'unknown' WHERE id = `+slot(1))
		},
		"slot1_hash_changed": func(e *env) {
			e.replica(t, `UPDATE outbox.items SET content_sha256 = repeat('a', 64) WHERE id = `+slot(1))
		},
	}
	for name, tamper := range cases {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			e.r105LiveShape(t)
			e.r102DrainNotices(t)
			tamper(e)
			snap := e.text(t, r105Snapshot)
			if _, _, err := e.migrator.T422uEmailTest3(ctx(t), "context_migrator", r105Verified); code(err) != "retry_not_eligible" {
				t.Fatalf("want retry_not_eligible, got %v", err)
			}
			if got := e.text(t, r105Snapshot); got != snap {
				t.Fatalf("a refused call wrote:\n%s\n%s", snap, got)
			}
		})
	}
}

func TestR105_SlotRowsStayGuarded(t *testing.T) {
	e := setup(t)
	e.r105LiveShape(t)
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
	// A consumed slot 3 copied in an EARLIER transaction does not license a delete.
	retire3 := `INSERT INTO outbox.test_window_slot_retired (slot, approval_id, channel, kind,
		recipient_kind, recipient_value, email_mode, body, thread_of, draft_id, content_sha256, bound_at, consumed_at,
		old_item_state, old_result_code, actor, reason)
		SELECT t.slot, t.approval_id, t.channel, t.kind, t.recipient_kind, t.recipient_value, t.email_mode, t.body, t.thread_of,
		       t.draft_id, t.content_sha256, t.bound_at, t.consumed_at, i.state, i.result_code, 'x', 'x'
		FROM outbox.test_window_slots t JOIN outbox.items i ON i.id = t.draft_id WHERE t.slot = 3`
	if _, err := e.admin.Pool.Exec(ctx(t), retire3); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `DELETE FROM outbox.test_window_slots WHERE slot = 3`); err == nil || !strings.Contains(err.Error(), "test_window_immutable") {
		t.Errorf("delete with a stale retired row: %v", err)
	}
	// Slot 1 can never be archived; a definition edit and a fourth slot are refused.
	if _, err := e.admin.Pool.Exec(ctx(t), strings.Replace(retire3, "t.slot = 3", "t.slot = 1", 1)); err == nil {
		t.Error("slot 1 archived")
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.test_window_slots SET kind = 'email_new', email_mode = 'new', thread_of = NULL WHERE slot = 3`); err == nil {
		t.Error("edit of slot 3's definition accepted")
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `WITH a AS (INSERT INTO outbox.test_window_approvals (purpose, verified_by, actor, origin)
		VALUES ('slots', 'test fixture xyz', 'x', 'function') RETURNING id)
		INSERT INTO outbox.test_window_slots (slot, approval_id, channel, kind, recipient_kind, recipient_value, email_mode)
		SELECT 4, a.id, 'email', 'email_new', 'email', 'owner-alerts@example.com', 'new' FROM a`); err == nil {
		t.Error("fourth slot inserted")
	}
}
