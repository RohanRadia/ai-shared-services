package outboxfit

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// Round 101 / t422u (migration 052): the one-time, migrator-only retry of the two failed
// test emails. The fixtures rebuild the live R100 shape through the real claim path: slot 1
// (WhatsApp) sent; slots 2 and 3 claimed and failed class_a_not_eligible by the post-claim
// AC13 refusal before any render or SMTP; both channels disabled t422u_verify_failed.
// Nothing here sends anything (no provider exists here).

const (
	r101RetrySig  = "outbox.outbox_t422u_email_retry(text, text)"
	r101Verified  = "the owner card t279s938, 1 Dec 2026 20:05 Europe/London"
	r101KillCause = "t422u_verify_failed"
)

type noneEligible struct{}

func (noneEligible) ClassAEligibleIdentity(context.Context, string, string) (bool, string) {
	return false, "test_deny"
}

func read052(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/052_t422u_email_retry.sql")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// liveShape rebuilds the R100 state. It returns the old slot 1, 2 and 3 draft ids.
func (e *env) r101LiveShape(t *testing.T) (s1, s2, s3 string) {
	t.Helper()
	testutil.EnforceTestWindow(t, e.admin)
	// The live t422u sends ran before migration 059 (BUI-28 M4): the notice was required.
	testutil.RequireNoticeForTest(t, e.admin)
	if ok, reason, err := e.migrator.T422uSlotPreapprove(ctx(t), "context_migrator", r84Verified); err != nil || !ok || reason != "preapproved" {
		t.Fatalf("048 seed: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if _, err := e.owner.RGateSet(ctx(t), true, "test fixture, not an owner acceptance", "owner_cli"); err != nil {
		t.Fatalf("open R: %v", err)
	}
	e.replica(t, `UPDATE outbox.approvals SET hold_until = now() - interval '1 second'`)
	e.enable(t, "email")
	e.enable(t, "whatsapp")

	e.dispatcher.SetClassAEligibility(allEligible{})
	wa, err := e.dispatcher.OutboxClaim(ctx(t), "whatsapp", "3EB0R101SLOT1WA", 5*time.Minute)
	if err != nil || wa.Code != "ok" {
		t.Fatalf("slot 1 claim: %+v %v", wa, err)
	}
	if err := e.dispatcher.MarkSent(ctx(t), wa.ID, ""); err != nil {
		t.Fatalf("slot 1 sent: %v", err)
	}
	e.drainNotices(t)
	// The pre-051 failure: the post-claim AC13 checker said no for the Gmail address.
	e.dispatcher.SetClassAEligibility(noneEligible{})
	for i, mid := range []string{"<r101-fail-a@example.com>", "<r101-fail-b@example.com>"} {
		c, err := e.dispatcher.OutboxClaim(ctx(t), "email", mid, 5*time.Minute)
		if err != nil || c.Code != "class_a_not_eligible" {
			t.Fatalf("email claim %d: %+v %v", i, c, err)
		}
		e.drainNotices(t)
	}
	e.dispatcher.SetClassAEligibility(allEligible{})
	for _, ch := range []string{"email", "whatsapp"} {
		if _, err := e.owner.ControlDisable(ctx(t), ch, "owner_cli", r101KillCause); err != nil {
			t.Fatalf("disable %s: %v", ch, err)
		}
	}
	ids := map[int]string{}
	rows, err := e.admin.Pool.Query(ctx(t), `SELECT t.slot, t.draft_id::text, i.state, coalesce(i.result_code, ''), t.consumed_at IS NOT NULL
		FROM outbox.test_window_slots t JOIN outbox.items i ON i.id = t.draft_id ORDER BY t.slot`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var slot int
		var id, st, rc string
		var consumed bool
		if err := rows.Scan(&slot, &id, &st, &rc, &consumed); err != nil {
			t.Fatal(err)
		}
		want := map[int][2]string{1: {"sent", "sent"}, 2: {"failed", "class_a_not_eligible"}, 3: {"failed", "class_a_not_eligible"}}[slot]
		if st != want[0] || rc != want[1] || !consumed {
			t.Fatalf("live shape slot %d: state=%s rc=%s consumed=%v", slot, st, rc, consumed)
		}
		ids[slot] = id
	}
	if len(ids) != 3 {
		t.Fatalf("live shape ids %v", ids)
	}
	return ids[1], ids[2], ids[3]
}

func (e *env) text(t *testing.T, q string, args ...any) string {
	t.Helper()
	var s string
	if err := e.admin.Pool.QueryRow(ctx(t), q, args...).Scan(&s); err != nil {
		t.Fatalf("text: %v\n%s", err, q)
	}
	return s
}

const (
	r101Slot1Row = `SELECT row_to_json(t)::text FROM outbox.test_window_slots t WHERE slot = 1`
	r101WARow    = `SELECT row_to_json(c)::text FROM outbox.control c WHERE channel = 'whatsapp'`
)

// assertNothingWritten checks a refused or no-op call left the retry state untouched.
func (e *env) r101NothingWritten(t *testing.T, s2, s3 string) {
	t.Helper()
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slot_retired`); n != 0 {
		t.Errorf("retired rows=%d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.t422u_email_retry_runs`); n != 0 {
		t.Errorf("runs=%d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE created_by = 't422u_email_retry'`); n != 0 {
		t.Errorf("retry drafts=%d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.control WHERE enabled`); n != 0 {
		t.Errorf("enabled channels=%d", n)
	}
	if s2 != "" {
		if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots WHERE (slot = 2 AND draft_id = $1::uuid) OR (slot = 3 AND draft_id = $2::uuid)`, s2, s3); n != 2 {
			t.Errorf("slots 2/3 no longer bound to the old drafts (%d)", n)
		}
	}
}

func TestR101_GrantsAndShape(t *testing.T) {
	e := setup(t)
	for _, role := range loginRoles {
		var has bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, r101RetrySig).Scan(&has); err != nil {
			t.Fatal(err)
		}
		if want := role == "context_migrator" || role == "context_owner"; has != want {
			t.Errorf("%s EXECUTE on %s = %v, want %v", role, r101RetrySig, has, want)
		}
		for _, tbl := range []string{"outbox.test_window_slot_retired", "outbox.t422u_email_retry_runs", "outbox.test_window_slots"} {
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
		WHERE p.oid = $1::regprocedure AND a.grantee = 0)`, r101RetrySig).Scan(&pub); err != nil || pub {
		t.Fatalf("PUBLIC may execute the retry hook: %v %v", pub, err)
	}
	for _, sig := range []string{
		"outbox.outbox_approve_card_tap(uuid, text, text)",
		"outbox.outbox_create_draft(text, text, text, text, text, jsonb, jsonb, uuid)",
		"outbox.outbox_control_enable(text, text, text)",
		"outbox.outbox_cancel(uuid, text)",
	} {
		var has bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege('context_migrator', $1, 'EXECUTE')`, sig).Scan(&has); err != nil || has {
			t.Errorf("migrator EXECUTE on %s = %v", sig, has)
		}
	}
	// Owner and definer shape.
	if s := e.text(t, `SELECT p.prosecdef::text || ' ' || pg_get_userbyid(p.proowner) FROM pg_proc p WHERE p.oid = $1::regprocedure`, r101RetrySig); s != "true context_outbox_owner" {
		t.Errorf("definer/owner: %s", s)
	}
	// The slot-count CHECK is unchanged.
	if s := e.text(t, `SELECT string_agg(pg_get_constraintdef(c.oid), ' ') FROM pg_constraint c
		WHERE c.conrelid = 'outbox.test_window_slots'::regclass AND c.contype = 'c'`); !strings.Contains(s, "slot >= 1") || !strings.Contains(s, "slot <= 3") {
		t.Errorf("slot CHECK changed: %s", s)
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
	c49, c52 := grab(read049(t)), grab(read052(t))
	if len(c52) != 3 {
		t.Fatalf("052 constants: %v", c52)
	}
	for k, v := range c52 {
		if c49[k] != v {
			t.Errorf("052 %s = %s, 049 has %s", k, v, c49[k])
		}
	}
	code := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(read052(t), "")
	for _, bad := range []string{"TO PUBLIC", "outbox_approve_card_tap(uuid", "outbox_create_draft(text",
		"outbox_control_enable(text, text, text) TO", "outbox_cancel(uuid", "database-url-owner", "t279s938", "'whatsapp'"} {
		if strings.Contains(code, bad) {
			t.Errorf("052 contains %q", bad)
		}
	}
}

func TestR101_RefusesOtherRolesAndBadInput(t *testing.T) {
	e := setup(t)
	_, s2, s3 := e.r101LiveShape(t)
	approval := testutil.OpenRole(t, "context_approval", 1)
	for name, st := range map[string]*store.Store{"dispatcher": e.dispatcher, "mcp": e.mcp, "approval": approval,
		"writer": e.writer, "processor": e.processor, "retention": e.retention, "notes": e.notes} {
		if _, _, err := st.T422uEmailRetry(ctx(t), "context_migrator", r101Verified); err == nil {
			t.Errorf("%s ran the email retry hook", name)
		} else if !strings.Contains(err.Error(), "permission denied") && code(err) != "not_permitted" {
			t.Errorf("%s: unexpected refusal %v", name, err)
		}
	}
	if _, _, err := e.admin.T422uEmailRetry(ctx(t), "context_migrator", r101Verified); code(err) != "not_permitted" {
		t.Errorf("bootstrap/superuser session: %v", err)
	}
	for _, vb := range []string{"", "  ", "ab", "a\nb", "a\rb", strings.Repeat("x", 201)} {
		if _, _, err := e.migrator.T422uEmailRetry(ctx(t), "context_migrator", vb); code(err) != "verified_by_required" {
			t.Errorf("verified_by %q: %v", vb, err)
		}
	}
	if _, _, err := e.migrator.T422uEmailRetry(ctx(t), "Not An Actor", r101Verified); code(err) != "invalid_actor" {
		t.Errorf("bad actor: %v", err)
	}
	e.r101NothingWritten(t, s2, s3)
}

func TestR101_NoOpWhenWindowOffOrAllowlistEmpty(t *testing.T) {
	e := setup(t)
	if ok, reason, err := e.migrator.T422uEmailRetry(ctx(t), "context_migrator", r101Verified); err != nil || ok || reason != "window_not_enforced" {
		t.Fatalf("ok=%v reason=%s err=%v", ok, reason, err)
	}
	testutil.EnforceTestWindow(t, e.admin)
	e.replica(t, `DELETE FROM outbox.test_allowlist`)
	t.Cleanup(func() {
		e.replica(t, `INSERT INTO outbox.test_allowlist (kind, value, approval_id)
		                SELECT 'whatsapp_lid', '10000000000000@lid', min(id) FROM outbox.test_window_approvals WHERE purpose = 'allowlist' AND origin = 'migration'`,
			`INSERT INTO outbox.test_allowlist (kind, value, approval_id)
			    SELECT 'email', 'owner-alerts@example.com', max(id) FROM outbox.test_window_approvals WHERE purpose = 'allowlist' AND origin = 'migration'`)
	})
	if ok, reason, err := e.migrator.T422uEmailRetry(ctx(t), "context_migrator", r101Verified); err != nil || ok || reason != "allowlist_empty" {
		t.Fatalf("empty allowlist: ok=%v reason=%s err=%v", ok, reason, err)
	}
	e.r101NothingWritten(t, "", "")
}

func TestR101_DefaultSeededStateIsNotEligible(t *testing.T) {
	e := setup(t)
	testutil.EnforceTestWindow(t, e.admin)
	if _, _, err := e.migrator.T422uEmailRetry(ctx(t), "context_migrator", r101Verified); code(err) != "retry_not_eligible" {
		t.Fatalf("unbound slots: %v", err)
	}
	e.r101NothingWritten(t, "", "")
}

func TestR101_RetryFromLiveShapeThenAlreadyDoneThenSendsThenExhausted(t *testing.T) {
	e := setup(t)
	s1, s2, s3 := e.r101LiveShape(t)
	slot1Before := e.text(t, r101Slot1Row)
	waBefore := e.text(t, r101WARow)
	if !strings.Contains(waBefore, `"reason":"`+r101KillCause+`"`) || !strings.Contains(waBefore, `"enabled":false`) {
		t.Fatalf("whatsapp precondition: %s", waBefore)
	}
	oldHashes := e.text(t, `SELECT string_agg(content_sha256, ',' ORDER BY slot) FROM outbox.test_window_slots WHERE slot IN (2, 3)`)
	waItems := e.count(t, `SELECT count(*) FROM outbox.items WHERE channel = 'whatsapp'`)

	ok, reason, err := e.migrator.T422uEmailRetry(ctx(t), "context_migrator", r101Verified)
	if err != nil || !ok || reason != "retried" {
		t.Fatalf("retry: ok=%v reason=%s err=%v", ok, reason, err)
	}

	// Exactly three slot rows; slot 1 byte-equal; whatsapp control byte-equal and disabled.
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
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE created_by = 't422u_email_retry' AND (channel <> 'email' OR kind NOT IN ('email_new', 'email_reply'))`); n != 0 {
		t.Fatalf("retry created a non-email item")
	}
	// Email on, with the retry reason and a record; nothing else enabled.
	if n := e.count(t, `SELECT count(*) FROM outbox.control WHERE channel = 'email' AND enabled AND reason = 't422u_email_retry'
		AND consecutive_errors = 0 AND tripped_code IS NULL AND changed_by = 'context_migrator'`); n != 1 {
		t.Fatal("email not enabled with reason t422u_email_retry")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.channel_enable_opens WHERE channel = 'email' AND reason = 't422u_email_retry' AND verified_by = $1`, r101Verified); n != 1 {
		t.Fatalf("enable opens=%d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.channel_enable_opens WHERE channel = 'whatsapp' AND reason = 't422u_email_retry'`); n != 0 {
		t.Fatal("whatsapp enable recorded")
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE event = 'kill_switch' AND channel = 'email'
		AND detail->>'reason' = 't422u_email_retry' AND detail->>'via' = 'migrate_hook' AND (detail->>'enabled')::boolean`); n != 1 {
		t.Fatalf("kill_switch audit=%d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.t422u_email_retry_runs WHERE actor = 'context_migrator' AND verified_by = $1 AND reason = 't422u_email_retry'`, r101Verified); n != 1 {
		t.Fatalf("runs=%d", n)
	}
	for _, q := range []string{`UPDATE outbox.t422u_email_retry_runs SET actor = 'y'`, `DELETE FROM outbox.t422u_email_retry_runs`,
		`UPDATE outbox.test_window_slot_retired SET actor = 'y'`, `DELETE FROM outbox.test_window_slot_retired`} {
		if _, err := e.admin.Pool.Exec(ctx(t), q); err == nil || !strings.Contains(err.Error(), "test_window_immutable") {
			t.Errorf("%s: %v", q, err)
		}
	}
	// The retired archive: both old rows, every column, the old item outcome.
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slot_retired r
		WHERE ((r.slot = 2 AND r.draft_id = $1::uuid AND r.kind = 'email_new' AND r.thread_of IS NULL AND r.email_mode = 'new')
		    OR (r.slot = 3 AND r.draft_id = $2::uuid AND r.kind = 'email_reply' AND r.thread_of = 2 AND r.email_mode = 'reply'))
		  AND r.channel = 'email' AND r.recipient_kind = 'email' AND r.recipient_value = $3 AND r.body IS NULL
		  AND r.old_item_state = 'failed' AND r.old_result_code = 'class_a_not_eligible'
		  AND r.consumed_at IS NOT NULL AND r.bound_at IS NOT NULL AND r.actor = 'context_migrator' AND r.reason = 't422u_email_retry'`,
		s2, s3, r88To); n != 2 {
		t.Fatalf("retired rows=%d", n)
	}
	if got := e.text(t, `SELECT string_agg(content_sha256, ',' ORDER BY slot) FROM outbox.test_window_slot_retired`); got != oldHashes {
		t.Fatalf("retired hashes %s, want %s", got, oldHashes)
	}
	// New slot rows: same definition, a fresh 'slots' approval with the caller's verified_by.
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots t JOIN outbox.test_window_slot_retired r USING (slot)
		JOIN outbox.test_window_approvals a ON a.id = t.approval_id
		WHERE t.channel = r.channel AND t.kind = r.kind AND t.recipient_kind = r.recipient_kind AND t.recipient_value = r.recipient_value
		  AND t.email_mode IS NOT DISTINCT FROM r.email_mode AND t.body IS NOT DISTINCT FROM r.body AND t.thread_of IS NOT DISTINCT FROM r.thread_of
		  AND t.approval_id <> r.approval_id AND a.purpose = 'slots' AND a.origin = 'function' AND a.verified_by = $1 AND a.actor = 'context_migrator'
		  AND t.consumed_at IS NULL AND t.draft_id IS NOT NULL AND t.draft_id NOT IN ($2::uuid, $3::uuid)`, r101Verified, s2, s3); n != 2 {
		t.Fatalf("fresh slot rows=%d", n)
	}

	// The new drafts: bound, approved, R preapprove, hold ~120 s, TTL ~120 min, 049's content.
	type row struct {
		slot                  int
		kind, state, path, by string
		auth, ch, ev          string
		hold, aexp            time.Time
		provider              *string
		mode, from, to        string
		subj, body            string
		inReply, refs         *string
		toN                   int
		cc, bcc               bool
	}
	q, err := e.admin.Pool.Query(ctx(t), `
		SELECT t.slot, i.kind, i.state, i.approval_path, i.approved_by, a.auth_method, a.approval_channel, a.evidence_type,
		       a.hold_until, i.approved_expires_at, i.provider_id, i.target->>'mode', i.target->>'from', i.target->'to'->>0,
		       i.payload->>'subject', i.payload->>'body_text', i.payload->>'in_reply_to', i.payload->'references'->>0,
		       jsonb_array_length(i.target->'to'), i.target->'cc' <> '[]'::jsonb, i.target ? 'bcc'
		FROM outbox.test_window_slots t JOIN outbox.items i ON i.id = t.draft_id JOIN outbox.approvals a ON a.draft_id = i.id
		WHERE t.slot IN (2, 3) AND i.created_by = 't422u_email_retry' AND t.content_sha256 = i.content_sha256 AND i.risk_class = 'A'
		ORDER BY t.slot`)
	if err != nil {
		t.Fatal(err)
	}
	var rows []row
	for q.Next() {
		var r row
		if err := q.Scan(&r.slot, &r.kind, &r.state, &r.path, &r.by, &r.auth, &r.ch, &r.ev, &r.hold, &r.aexp, &r.provider,
			&r.mode, &r.from, &r.to, &r.subj, &r.body, &r.inReply, &r.refs, &r.toN, &r.cc, &r.bcc); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, r)
	}
	q.Close()
	if len(rows) != 2 {
		t.Fatalf("new bound drafts=%d", len(rows))
	}
	for _, r := range rows {
		if r.state != "approved" || r.path != "owner_card" || r.by != "t422u_preapprove" || r.auth != "t422u_preapprove" ||
			r.ch != "migrate_hook" || r.ev != "R" || r.from != r88From || r.to != r88To || r.toN != 1 || r.cc || r.bcc || r.body != r88Body {
			t.Errorf("slot %d: %+v", r.slot, r)
		}
		if d := time.Until(r.hold); d < 100*time.Second || d > 130*time.Second {
			t.Errorf("slot %d hold %s", r.slot, d)
		}
		if d := time.Until(r.aexp); d < 115*time.Minute || d > 125*time.Minute {
			t.Errorf("slot %d approved TTL %s", r.slot, d)
		}
	}
	if rows[0].kind != "email_new" || rows[0].mode != "new" || rows[0].subj != r88Body || rows[0].provider == nil ||
		!strings.HasPrefix(*rows[0].provider, "<") || !strings.HasSuffix(*rows[0].provider, "@example.com>") {
		t.Fatalf("new slot 2: %+v", rows[0])
	}
	mid := *rows[0].provider
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE provider_id = $1`, mid); n != 1 {
		t.Fatal("slot 2 Message-ID is not unique")
	}
	if rows[1].kind != "email_reply" || rows[1].mode != "reply" || rows[1].subj != "Re: "+r88Body ||
		rows[1].inReply == nil || *rows[1].inReply != mid || rows[1].refs == nil || *rows[1].refs != mid {
		t.Fatalf("new slot 3 thread: %+v mid=%s", rows[1], mid)
	}
	// Same content as the 048/049 drafts (the hash is over target and payload; only the
	// Message-ID threading of slot 3 differs).
	if n := e.count(t, `SELECT count(*) FROM outbox.items n JOIN outbox.items o ON o.id = $1::uuid
		WHERE n.created_by = 't422u_email_retry' AND n.kind = 'email_new' AND n.content_sha256 = o.content_sha256
		  AND n.target = o.target AND n.payload = o.payload`, s2); n != 1 {
		t.Error("new slot 2 content differs from the failed slot 2")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items n JOIN outbox.items o ON o.id = $1::uuid
		WHERE n.created_by = 't422u_email_retry' AND n.kind = 'email_reply' AND n.target = o.target
		  AND n.payload - 'in_reply_to' - 'references' = o.payload - 'in_reply_to' - 'references'`, s3); n != 1 {
		t.Error("new slot 3 content differs from the failed slot 3 beyond threading")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.limits WHERE name = 'approved_ttl_minutes' AND value = 60`); n != 1 {
		t.Error("approved_ttl_minutes changed")
	}

	// outbox_item_state (retention) shows the new slots 2/3.
	st, err := e.retention.Pool.Query(ctx(t), `SELECT slot, state, hash FROM outbox.outbox_item_state()`)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int]string{}
	for st.Next() {
		var slot int
		var state string
		var hash *string
		if err := st.Scan(&slot, &state, &hash); err != nil {
			t.Fatal(err)
		}
		seen[slot] = state
	}
	st.Close()
	if len(seen) != 3 || seen[1] != "sent" || seen[2] != "approved" || seen[3] != "approved" {
		t.Fatalf("outbox_item_state: %v", seen)
	}

	// 049 is not replayable on this shape.
	if _, _, err := e.migrator.T422uSlotRearm(ctx(t), "context_migrator", r84Verified); code(err) != "slot_claimed" {
		t.Fatalf("049 replay: %v", err)
	}

	// Replay: already_done, nothing written.
	snap := e.text(t, `SELECT (SELECT count(*) FROM send_audit.events)::text || '/' ||
		(SELECT string_agg(draft_id::text, ',' ORDER BY slot) FROM outbox.test_window_slots)`)
	ok, reason, err = e.migrator.T422uEmailRetry(ctx(t), "context_migrator", "another valid verified_by string")
	if err != nil || !ok || reason != "already_done" {
		t.Fatalf("replay: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if got := e.text(t, `SELECT (SELECT count(*) FROM send_audit.events)::text || '/' ||
		(SELECT string_agg(draft_id::text, ',' ORDER BY slot) FROM outbox.test_window_slots)`); got != snap {
		t.Fatalf("replay wrote: %s -> %s", snap, got)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.t422u_email_retry_runs`); n != 1 {
		t.Fatal("replay wrote another run")
	}

	// Claim during the hold: not ok.
	e.dispatcher.SetClassAEligibility(e.processor)
	if c, err := e.dispatcher.OutboxClaim(ctx(t), "email", "<r101-held@example.com>", 5*time.Minute); err != nil || c.Code == "ok" {
		t.Fatalf("claim during hold: %+v %v", c, err)
	}
	// After the hold, the worker's real AC13 (context_processor) passes and both claim, slot 2
	// first. The R daily cap counts 3 consumed R approvals already (slot 1 and the two failed
	// claims); the two retried sends make 5 = r_daily_cap, which the claim allows.
	e.replica(t, `UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE consumed_at IS NULL`)
	capQ := `SELECT count(*) FROM outbox.approvals WHERE evidence_type = 'R' AND consumed_at >= outbox._london_day_start()`
	if n := e.count(t, capQ); n != 3 {
		t.Fatalf("R approvals consumed before the retry sends=%d, want 3", n)
	}
	var claimed []string
	for i, pid := range []string{"<r101-claim-a@example.com>", "<r101-claim-b@example.com>"} {
		c, err := e.dispatcher.OutboxClaim(ctx(t), "email", pid, 5*time.Minute)
		if err != nil || c.Code != "ok" {
			t.Fatalf("retry claim %d: %+v %v", i, c, err)
		}
		if i == 0 && (c.Kind != "email_new" || c.ProviderID != mid) {
			t.Fatalf("first claim is %s with %s, want slot 2 with its write-ahead id", c.Kind, c.ProviderID)
		}
		if err := e.dispatcher.MarkSent(ctx(t), c.ID, ""); err != nil {
			t.Fatal(err)
		}
		claimed = append(claimed, c.ID)
		e.drainNotices(t)
	}
	if n := e.count(t, capQ); n != 5 {
		t.Fatalf("R approvals consumed=%d, want 5", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.limits WHERE name = 'r_daily_cap' AND value = 5`); n != 1 {
		t.Fatal("r_daily_cap changed")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots WHERE slot IN (2, 3) AND consumed_at IS NOT NULL AND draft_id = ANY($1::uuid[])`, claimed); n != 2 {
		t.Fatal("new slots not consumed by the claims")
	}
	if got := e.text(t, r101Slot1Row); got != slot1Before {
		t.Fatal("slot 1 changed after the sends")
	}

	// Never a second retry.
	if _, _, err := e.migrator.T422uEmailRetry(ctx(t), "context_migrator", r101Verified); code(err) != "retry_exhausted" {
		t.Fatalf("second retry: %v", err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slot_retired`); n != 2 {
		t.Fatal("exhausted call archived rows")
	}
}

func TestR101_RetryNotEligible(t *testing.T) {
	for name, tamper := range map[string]string{
		"slot1_not_sent":          `UPDATE outbox.items SET state = 'unknown' WHERE id = (SELECT draft_id FROM outbox.test_window_slots WHERE slot = 1)`,
		"slot2_sent":              `UPDATE outbox.items SET state = 'sent', result_code = 'sent', sent_at = now() WHERE id = (SELECT draft_id FROM outbox.test_window_slots WHERE slot = 2)`,
		"slot3_other_code":        `UPDATE outbox.items SET result_code = 'smtp_rejected' WHERE id = (SELECT draft_id FROM outbox.test_window_slots WHERE slot = 3)`,
		"slot2_smtp_attempt_mime": `UPDATE outbox.items SET raw_mime = '\x00'::bytea WHERE id = (SELECT draft_id FROM outbox.test_window_slots WHERE slot = 2)`,
		"slot3_sent_at":           `UPDATE outbox.items SET sent_at = now() WHERE id = (SELECT draft_id FROM outbox.test_window_slots WHERE slot = 3)`,
		"slot2_not_consumed":      `UPDATE outbox.test_window_slots SET consumed_at = NULL WHERE slot = 2`,
		"slot3_other_recipient":   `UPDATE outbox.items SET target = jsonb_set(target, '{to}', '["someone@example.invalid"]') WHERE id = (SELECT draft_id FROM outbox.test_window_slots WHERE slot = 3)`,
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			_, s2, s3 := e.r101LiveShape(t)
			e.replica(t, tamper)
			if _, _, err := e.migrator.T422uEmailRetry(ctx(t), "context_migrator", r101Verified); code(err) != "retry_not_eligible" {
				t.Fatalf("want retry_not_eligible, got %v", err)
			}
			e.r101NothingWritten(t, s2, s3)
		})
	}
	// An SMTP attempt recorded in the audit chain (the dispatcher's unknown path) also refuses.
	t.Run("slot2_audited_unknown", func(t *testing.T) {
		e := setup(t)
		_, s2, s3 := e.r101LiveShape(t)
		// Re-run a real unknown transition on a copy is not possible on a failed row, so add the
		// event through the chain's own append (as the owner) and re-anchor.
		e.replica(t, `UPDATE outbox.items SET state = 'sending' WHERE id = (SELECT draft_id FROM outbox.test_window_slots WHERE slot = 2)`)
		if err := e.dispatcher.MarkUnknown(ctx(t), s2, "smtp_timeout"); err != nil {
			t.Fatalf("mark unknown: %v", err)
		}
		e.replica(t, `UPDATE outbox.items SET state = 'failed', result_code = 'class_a_not_eligible' WHERE id = (SELECT draft_id FROM outbox.test_window_slots WHERE slot = 2)`)
		if _, err := e.retention.Pool.Exec(ctx(t), `SELECT outbox.outbox_tip_record()`); err != nil {
			t.Fatalf("tip: %v", err)
		}
		if _, _, err := e.migrator.T422uEmailRetry(ctx(t), "context_migrator", r101Verified); code(err) != "retry_not_eligible" {
			t.Fatalf("want retry_not_eligible, got %v", err)
		}
		_ = s3
		if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slot_retired`); n != 0 {
			t.Fatal("archived")
		}
	})
}

func TestR101_SlotDeleteAndRetiredAreGuarded(t *testing.T) {
	e := setup(t)
	e.r101LiveShape(t)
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
	// A retired row written in an EARLIER transaction does not license a delete.
	if _, err := e.admin.Pool.Exec(ctx(t), `INSERT INTO outbox.test_window_slot_retired (slot, approval_id, channel, kind,
		recipient_kind, recipient_value, email_mode, body, thread_of, draft_id, content_sha256, bound_at, consumed_at,
		old_item_state, old_result_code, actor, reason)
		SELECT t.slot, t.approval_id, t.channel, t.kind, t.recipient_kind, t.recipient_value, t.email_mode, t.body, t.thread_of,
		       t.draft_id, t.content_sha256, t.bound_at, t.consumed_at, 'failed', 'class_a_not_eligible', 'x', 'x'
		FROM outbox.test_window_slots t WHERE t.slot = 3`); err != nil {
		t.Fatalf("retired insert as table owner: %v", err)
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `DELETE FROM outbox.test_window_slots WHERE slot = 3`); err == nil || !strings.Contains(err.Error(), "test_window_immutable") {
		t.Errorf("delete with a stale retired row: %v", err)
	}
	// A retired row must copy a consumed slot exactly.
	if _, err := e.admin.Pool.Exec(ctx(t), `INSERT INTO outbox.test_window_slot_retired (slot, approval_id, channel, kind,
		recipient_kind, recipient_value, email_mode, body, thread_of, draft_id, content_sha256, bound_at, consumed_at,
		old_item_state, old_result_code, actor, reason)
		SELECT t.slot, t.approval_id, t.channel, t.kind, t.recipient_kind, 'other@example.invalid', t.email_mode, t.body, t.thread_of,
		       gen_random_uuid(), t.content_sha256, t.bound_at, t.consumed_at, 'failed', 'x', 'x', 'x'
		FROM outbox.test_window_slots t WHERE t.slot = 2`); err == nil {
		t.Error("retired insert not matching a slot was accepted")
	}
	for _, q := range []string{
		`UPDATE outbox.test_window_slot_retired SET actor = 'y'`,
		`DELETE FROM outbox.test_window_slot_retired`,
		`TRUNCATE outbox.test_window_slot_retired`,
		`TRUNCATE outbox.t422u_email_retry_runs`,
	} {
		if _, err := e.admin.Pool.Exec(ctx(t), q); err == nil || !strings.Contains(err.Error(), "test_window_immutable") {
			t.Errorf("%s: %v", q, err)
		}
	}
	// The 046/049 update rules still hold: a consumed slot cannot be unbound or edited.
	if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.test_window_slots SET draft_id = NULL, content_sha256 = NULL, bound_at = NULL WHERE slot = 2`); err == nil {
		t.Error("unbind of a consumed slot accepted")
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.test_window_slots SET recipient_value = 'owner-alerts@example.com', kind = 'email_new' WHERE slot = 3`); err == nil {
		t.Error("edit of slot definition accepted")
	}
	// A fourth slot is impossible.
	if _, err := e.admin.Pool.Exec(ctx(t), `WITH a AS (INSERT INTO outbox.test_window_approvals (purpose, verified_by, actor, origin)
		VALUES ('slots', 'test fixture xyz', 'x', 'function') RETURNING id)
		INSERT INTO outbox.test_window_slots (slot, approval_id, channel, kind, recipient_kind, recipient_value, email_mode)
		SELECT 4, a.id, 'email', 'email_new', 'email', 'owner-alerts@example.com', 'new' FROM a`); err == nil {
		t.Error("fourth slot inserted")
	}
}
