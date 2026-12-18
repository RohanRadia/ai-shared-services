package outboxfit

import (
	"database/sql"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// Round 91 / t422u (migration 049): migrator-only, flag-gated re-arm of the three
// unclaimed hash-bound test-window slots and re-enable of email and whatsapp.
// r84Verified is the t422u fixture; the function takes whatever the hook passes.
// Nothing here sends anything (no provider exists here).

const (
	r91RearmSig = "outbox.outbox_t422u_slot_rearm(text, text)"
)

func read049(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/049_t422u_slot_rearm.sql")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestR91_RearmGrantsAndShape(t *testing.T) {
	e := setup(t)
	for _, role := range loginRoles {
		for sig, allowed := range map[string]map[string]bool{
			r91RearmSig: {"context_migrator": true, "context_owner": true},
			"outbox.outbox_approve_card_tap(uuid, text, text)":                             {"context_approval": true},
			"outbox.outbox_create_draft(text, text, text, text, text, jsonb, jsonb, uuid)": {"context_mcp": true},
			"outbox.outbox_control_enable(text, text, text)":                               {"context_owner": true},
		} {
			var has bool
			if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, sig).Scan(&has); err != nil {
				t.Fatal(err)
			}
			if has != allowed[role] {
				t.Errorf("%s EXECUTE on %s = %v, want %v", role, sig, has, allowed[role])
			}
		}
	}
	var pub bool
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT EXISTS (SELECT 1 FROM pg_proc p, aclexplode(p.proacl) a
		WHERE p.oid = $1::regprocedure AND a.grantee = 0)`, r91RearmSig).Scan(&pub); err != nil || pub {
		t.Fatalf("PUBLIC may execute the rearm hook: %v %v", pub, err)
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
	code := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(read049(t), "")
	for _, bad := range []string{"TO PUBLIC", "outbox_approve_card_tap(uuid", "outbox_create_draft(text",
		"outbox_control_enable(text, text, text) TO", "outbox_cancel(uuid", "database-url-owner"} {
		if strings.Contains(code, bad) {
			t.Errorf("049 contains %q", bad)
		}
	}
	if strings.Contains(code, "t422u, 1 Dec") {
		t.Error("049 pins the t422u verified_by fixture")
	}
	if strings.Contains(read049(t), "INSERT INTO outbox.test_window_slots") {
		t.Error("049 inserts a slot row")
	}
}

func TestR91_RearmRefusesOtherRolesAndBadInput(t *testing.T) {
	e := setup(t)
	testutil.EnforceTestWindow(t, e.admin)
	approval := testutil.OpenRole(t, "context_approval", 1)
	for name, st := range map[string]*store.Store{"dispatcher": e.dispatcher, "mcp": e.mcp, "approval": approval,
		"writer": e.writer, "processor": e.processor, "retention": e.retention, "notes": e.notes} {
		if _, _, err := st.T422uSlotRearm(ctx(t), "context_migrator", r84Verified); err == nil {
			t.Errorf("%s ran the rearm hook", name)
		}
	}
	if _, _, err := e.admin.T422uSlotRearm(ctx(t), "context_migrator", r84Verified); code(err) != "not_permitted" {
		t.Errorf("bootstrap/superuser session: %v", err)
	}
	for _, vb := range []string{"", "  ", "ab", "a\nb", "a\rb", strings.Repeat("x", 201)} {
		if _, _, err := e.migrator.T422uSlotRearm(ctx(t), "context_migrator", vb); code(err) != "verified_by_required" {
			t.Errorf("verified_by %q: %v", vb, err)
		}
	}
	if _, _, err := e.migrator.T422uSlotRearm(ctx(t), "Not An Actor", r84Verified); code(err) != "invalid_actor" {
		t.Errorf("bad actor: %v", err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE created_by = 't422u_rearm'`); n != 0 {
		t.Fatalf("refusals created %d drafts", n)
	}
}

func TestR91_RearmNoOpWhenWindowMissing(t *testing.T) {
	e := setup(t)
	if ok, reason, err := e.migrator.T422uSlotRearm(ctx(t), "context_migrator", r84Verified); err != nil || ok || reason != "window_not_enforced" {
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
	if ok, reason, err := e.migrator.T422uSlotRearm(ctx(t), "context_migrator", r84Verified); err != nil || ok || reason != "allowlist_empty" {
		t.Fatalf("empty allowlist: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE created_by = 't422u_rearm'`); n != 0 {
		t.Fatalf("no-ops created %d drafts", n)
	}
}

func TestR91_RearmCancelsUnclaimed048InsertsFreshEnablesAndIsIdempotent(t *testing.T) {
	e := setup(t)
	testutil.EnforceTestWindow(t, e.admin)
	if ok, reason, err := e.migrator.T422uSlotPreapprove(ctx(t), "context_migrator", r84Verified); err != nil || !ok || reason != "preapproved" {
		t.Fatalf("048 seed: ok=%v reason=%s err=%v", ok, reason, err)
	}
	var oldIDs []string
	rows, err := e.admin.Pool.Query(ctx(t), `SELECT draft_id::text FROM outbox.test_window_slots ORDER BY slot`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		oldIDs = append(oldIDs, id)
	}
	rows.Close()
	if len(oldIDs) != 3 {
		t.Fatalf("048 ids=%d", len(oldIDs))
	}
	// Channels start off (kill switch / default). 049 must turn only these two on.
	if n := e.count(t, `SELECT count(*) FROM outbox.control WHERE channel IN ('email','whatsapp') AND enabled`); n != 0 {
		t.Fatalf("channels already on: %d", n)
	}

	ok, reason, err := e.migrator.T422uSlotRearm(ctx(t), "context_migrator", r84Verified)
	if err != nil || !ok || reason != "rearmed" {
		t.Fatalf("rearm: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots`); n != 3 {
		t.Fatalf("slots=%d, want 3 (no fourth)", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE created_by = 't422u_rearm' AND state = 'approved'`); n != 3 {
		t.Fatalf("rearm items=%d, want 3", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE id = ANY($1::uuid[]) AND state = 'cancelled'`, oldIDs); n != 3 {
		t.Fatalf("cancelled leftovers=%d, want 3", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots WHERE draft_id IS NOT NULL AND consumed_at IS NULL`); n != 3 {
		t.Fatalf("bound unconsumed=%d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots WHERE draft_id = ANY($1::uuid[])`, oldIDs); n != 0 {
		t.Fatalf("slots still bound to 048 drafts: %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.control WHERE channel IN ('email','whatsapp') AND enabled AND reason = 't422u_rearm'`); n != 2 {
		t.Fatalf("enabled channels=%d, want 2", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.control WHERE enabled AND channel NOT IN ('email','whatsapp')`); n != 0 {
		t.Fatalf("enabled a non-email/whatsapp channel")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.channel_enable_opens WHERE reason = 't422u_rearm'`); n != 2 {
		t.Fatalf("enable opens=%d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.t422u_slot_rearm_runs WHERE actor = 'context_migrator' AND verified_by = $1 AND reason = 't422u_rearm'`, r84Verified); n != 1 {
		t.Fatalf("runs=%d", n)
	}

	type row struct {
		slot                    int
		state, kind, ch, rc     string
		path, by                string
		provider                sql.NullString
		auth, channel, ev       string
		hold, aexp              time.Time
		mode, fromAddr, toAddr  sql.NullString
		waJID, subj, body, text sql.NullString
		inReply, refs           sql.NullString
		isGroup                 sql.NullBool
	}
	q, err := e.admin.Pool.Query(ctx(t), `
		SELECT t.slot, i.state, i.kind, i.channel, i.risk_class, i.approval_path, i.approved_by,
		       i.provider_id, a.auth_method, a.approval_channel, a.evidence_type, a.hold_until,
		       i.approved_expires_at,
		       i.target->>'mode', i.target->>'from', i.target->'to'->>0, i.target->>'chat_jid',
		       i.payload->>'subject', i.payload->>'body_text', i.payload->>'text',
		       i.payload->>'in_reply_to', i.payload->'references'->>0, (i.target->>'is_group')::boolean
		FROM outbox.test_window_slots t JOIN outbox.items i ON i.id = t.draft_id
		JOIN outbox.approvals a ON a.draft_id = i.id
		ORDER BY t.slot`)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	got := 0
	var mid string
	for q.Next() {
		var r row
		if err := q.Scan(&r.slot, &r.state, &r.kind, &r.ch, &r.rc, &r.path, &r.by, &r.provider,
			&r.auth, &r.channel, &r.ev, &r.hold, &r.aexp, &r.mode, &r.fromAddr, &r.toAddr, &r.waJID,
			&r.subj, &r.body, &r.text, &r.inReply, &r.refs, &r.isGroup); err != nil {
			t.Fatal(err)
		}
		got++
		if r.state != "approved" || r.rc != "A" || r.path != "owner_card" || r.by != "t422u_preapprove" ||
			r.auth != "t422u_preapprove" || r.channel != "migrate_hook" || r.ev != "R" {
			t.Errorf("slot %d: %+v", r.slot, r)
		}
		if time.Until(r.hold) < 100*time.Second || time.Until(r.hold) > 130*time.Second {
			t.Errorf("slot %d hold_until %s (want ~120s)", r.slot, time.Until(r.hold))
		}
		if time.Until(r.aexp) < 170*time.Minute || time.Until(r.aexp) > 190*time.Minute {
			t.Errorf("slot %d approved_expires_at %s (want ~180m)", r.slot, time.Until(r.aexp))
		}
		switch r.slot {
		case 1:
			if r.ch != "whatsapp" || r.kind != "message" || r.waJID.String != r88WA || r.text.String != r88Body || r.isGroup.Bool {
				t.Errorf("slot 1: %+v", r)
			}
		case 2:
			if r.ch != "email" || r.kind != "email_new" || r.mode.String != "new" || r.fromAddr.String != r88From || r.toAddr.String != r88To || r.subj.String != r88Body || r.body.String != r88Body {
				t.Errorf("slot 2: %+v", r)
			}
			if !r.provider.Valid || !strings.HasPrefix(r.provider.String, "<") || !strings.HasSuffix(r.provider.String, "@example.com>") {
				t.Errorf("slot 2 provider_id %v", r.provider)
			} else {
				mid = r.provider.String
			}
		case 3:
			if r.ch != "email" || r.kind != "email_reply" || r.mode.String != "reply" || r.fromAddr.String != r88From || r.toAddr.String != r88To ||
				r.subj.String != "Re: "+r88Body || r.body.String != r88Body {
				t.Errorf("slot 3: %+v", r)
			}
			if mid == "" {
				t.Fatal("slot 2 Message-ID missing")
			}
			if r.inReply.String != mid || r.refs.String != mid {
				t.Errorf("slot 3 thread in_reply_to=%q refs=%q mid=%q", r.inReply.String, r.refs.String, mid)
			}
		}
	}
	if err := q.Err(); err != nil || got != 3 {
		t.Fatalf("rows=%d err=%v", got, err)
	}

	// Replay is already_done: same drafts, no fourth slot, no second run row, channels stay on.
	var firstIDs []string
	idrows, err := e.admin.Pool.Query(ctx(t), `SELECT draft_id::text FROM outbox.test_window_slots ORDER BY slot`)
	if err != nil {
		t.Fatal(err)
	}
	for idrows.Next() {
		var id string
		if err := idrows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		firstIDs = append(firstIDs, id)
	}
	idrows.Close()
	ok, reason, err = e.migrator.T422uSlotRearm(ctx(t), "context_migrator", "another valid verified_by string")
	if err != nil || !ok || reason != "already_done" {
		t.Fatalf("replay: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE created_by = 't422u_rearm'`); n != 3 {
		t.Fatalf("replay created extras: %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.t422u_slot_rearm_runs`); n != 1 {
		t.Fatalf("replay wrote another run: %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots WHERE draft_id = ANY($1::uuid[])`, firstIDs); n != 3 {
		t.Fatalf("replay rebound slots")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots`); n != 3 {
		t.Fatalf("replay slot count %d", n)
	}
}

func TestR91_RearmRefusesIfAnySlotWasClaimed(t *testing.T) {
	e := setup(t)
	testutil.EnforceTestWindow(t, e.admin)
	if ok, reason, err := e.migrator.T422uSlotPreapprove(ctx(t), "context_migrator", r84Verified); err != nil || !ok || reason != "preapproved" {
		t.Fatalf("048 seed: ok=%v reason=%s err=%v", ok, reason, err)
	}
	// Consume slot 1 only, without enabling channels or claiming. The guard allows consume-once.
	if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.test_window_slots SET consumed_at = now() WHERE slot = 1 AND consumed_at IS NULL`); err != nil {
		t.Fatalf("consume slot 1: %v", err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.control WHERE channel IN ('email','whatsapp') AND enabled`); n != 0 {
		t.Fatalf("precondition: channels on")
	}
	_, _, err := e.migrator.T422uSlotRearm(ctx(t), "context_migrator", r84Verified)
	if err == nil || code(err) != "slot_claimed" {
		t.Fatalf("want slot_claimed, got %v", err)
	}
	// Transaction rolled back: no enable, no cancel, slot 1 still consumed, 2 and 3 still the 048 drafts.
	if n := e.count(t, `SELECT count(*) FROM outbox.control WHERE channel IN ('email','whatsapp') AND enabled`); n != 0 {
		t.Fatalf("slot_claimed enabled channels: %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE created_by = 't422u_rearm'`); n != 0 {
		t.Fatalf("slot_claimed wrote rearm drafts: %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots WHERE consumed_at IS NOT NULL`); n != 1 {
		t.Fatalf("consumed slots after refuse=%d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.t422u_slot_rearm_runs`); n != 0 {
		t.Fatalf("slot_claimed wrote a run")
	}
	// A consumed slot cannot be unbound.
	if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.test_window_slots SET draft_id = NULL, content_sha256 = NULL, bound_at = NULL WHERE slot = 1`); err == nil || !strings.Contains(err.Error(), "test_window_immutable") {
		t.Fatalf("unbind consumed: %v", err)
	}
}

func TestR91_DefaultMigrateDoesNotRearm(t *testing.T) {
	e := setup(t)
	testutil.EnforceTestWindow(t, e.admin)
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE created_by = 't422u_rearm'`); n != 0 {
		t.Fatalf("default migrate rearmed %d drafts", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots WHERE draft_id IS NOT NULL`); n != 0 {
		t.Fatalf("default migrate bound %d slots", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.control WHERE channel IN ('email','whatsapp') AND enabled`); n != 0 {
		t.Fatalf("default migrate enabled channels: %d", n)
	}
}
