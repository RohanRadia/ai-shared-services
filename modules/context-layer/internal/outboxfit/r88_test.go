package outboxfit

import (
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// Round 88 / t422u (migration 048): migrator-only, flag-gated pre-approval of the three
// hash-bound test-window slots. r84Verified is the t422u fixture; the function takes
// whatever the hook passes. Nothing here sends anything (no provider exists here).

const (
	r88PreapproveSig = "outbox.outbox_t422u_slot_preapprove(text, text)"
	r88Body          = "Test from the owner's assistant, please ignore"
	r88From          = "owner@example.com"
	r88To            = "owner-alerts@example.com"
	r88WA            = "10000000000000@lid"
)

func read048(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/048_t422u_slot_preapprove.sql")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestR88_PreapproveGrantsAndShape(t *testing.T) {
	e := setup(t)
	for _, role := range loginRoles {
		for sig, allowed := range map[string]map[string]bool{
			r88PreapproveSig: {"context_migrator": true, "context_owner": true},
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
		WHERE p.oid = $1::regprocedure AND a.grantee = 0)`, r88PreapproveSig).Scan(&pub); err != nil || pub {
		t.Fatalf("PUBLIC may execute the preapprove hook: %v %v", pub, err)
	}
	// Migrator still has no generic approve / create / owner enable.
	for _, sig := range []string{
		"outbox.outbox_approve_card_tap(uuid, text, text)",
		"outbox.outbox_create_draft(text, text, text, text, text, jsonb, jsonb, uuid)",
		"outbox.outbox_control_enable(text, text, text)",
	} {
		var has bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege('context_migrator', $1, 'EXECUTE')`, sig).Scan(&has); err != nil || has {
			t.Errorf("migrator EXECUTE on %s = %v", sig, has)
		}
	}
	code := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(read048(t), "")
	for _, bad := range []string{"TO PUBLIC", "outbox_approve_card_tap(uuid", "outbox_create_draft(text",
		"outbox_control_enable(text, text, text) TO", "database-url-owner"} {
		if strings.Contains(code, bad) {
			t.Errorf("048 contains %q", bad)
		}
	}
	// The function must not pin the only accepted verified_by.
	if strings.Contains(code, "t422u, 1 Dec") {
		t.Error("048 pins the t422u verified_by fixture")
	}
}

func TestR88_PreapproveRefusesOtherRolesAndBadInput(t *testing.T) {
	e := setup(t)
	testutil.EnforceTestWindow(t, e.admin)
	approval := testutil.OpenRole(t, "context_approval", 1)
	for name, st := range map[string]*store.Store{"dispatcher": e.dispatcher, "mcp": e.mcp, "approval": approval,
		"writer": e.writer, "processor": e.processor, "retention": e.retention, "notes": e.notes} {
		if _, _, err := st.T422uSlotPreapprove(ctx(t), "context_migrator", r84Verified); err == nil {
			t.Errorf("%s ran the preapprove hook", name)
		}
	}
	if _, _, err := e.admin.T422uSlotPreapprove(ctx(t), "context_migrator", r84Verified); code(err) != "not_permitted" {
		t.Errorf("bootstrap/superuser session: %v", err)
	}
	for _, vb := range []string{"", "  ", "ab", "a\nb", "a\rb", strings.Repeat("x", 201)} {
		if _, _, err := e.migrator.T422uSlotPreapprove(ctx(t), "context_migrator", vb); code(err) != "verified_by_required" {
			t.Errorf("verified_by %q: %v", vb, err)
		}
	}
	if _, _, err := e.migrator.T422uSlotPreapprove(ctx(t), "Not An Actor", r84Verified); code(err) != "invalid_actor" {
		t.Errorf("bad actor: %v", err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE created_by = 't422u_preapprove'`); n != 0 {
		t.Fatalf("refusals created %d drafts", n)
	}
}

func TestR88_PreapproveNoOpWhenWindowOrSlotsMissing(t *testing.T) {
	e := setup(t)
	if ok, reason, err := e.migrator.T422uSlotPreapprove(ctx(t), "context_migrator", r84Verified); err != nil || ok || reason != "window_not_enforced" {
		t.Fatalf("window closed: ok=%v reason=%s err=%v", ok, reason, err)
	}
	testutil.EnforceTestWindow(t, e.admin)
	e.replica(t, `DELETE FROM outbox.test_allowlist`)
	t.Cleanup(func() {
		e.replica(t, `INSERT INTO outbox.test_allowlist (kind, value, approval_id)
		                SELECT 'whatsapp_lid', '10000000000000@lid', min(id) FROM outbox.test_window_approvals WHERE purpose = 'allowlist' AND origin = 'migration'`,
			`INSERT INTO outbox.test_allowlist (kind, value, approval_id)
			    SELECT 'email', 'owner-alerts@example.com', max(id) FROM outbox.test_window_approvals WHERE purpose = 'allowlist' AND origin = 'migration'`)
	})
	if ok, reason, err := e.migrator.T422uSlotPreapprove(ctx(t), "context_migrator", r84Verified); err != nil || ok || reason != "allowlist_empty" {
		t.Fatalf("empty allowlist: ok=%v reason=%s err=%v", ok, reason, err)
	}
	testutil.EnforceTestWindow(t, e.admin)
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE created_by = 't422u_preapprove'`); n != 0 {
		t.Fatalf("no-ops created %d drafts", n)
	}
}

func TestR88_PreapproveInsertsBindsAndHoldsThree(t *testing.T) {
	e := setup(t)
	testutil.EnforceTestWindow(t, e.admin)
	testutil.RequireNoticeForTest(t, e.admin) // pre-059: the notice was required
	ok, reason, err := e.migrator.T422uSlotPreapprove(ctx(t), "context_migrator", r84Verified)
	if err != nil || !ok || reason != "preapproved" {
		t.Fatalf("preapprove: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE created_by = 't422u_preapprove'`); n != 3 {
		t.Fatalf("items=%d, want 3", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots WHERE draft_id IS NOT NULL AND consumed_at IS NULL`); n != 3 {
		t.Fatalf("bound unconsumed slots=%d, want 3", n)
	}
	var mid string
	type row struct {
		slot                                   int
		state, kind, ch, rc                    string
		path, by                               string
		provider                               sql.NullString
		auth, channel, ev                      string
		hold                                   time.Time
		mode, fromAddr, toAddr                 sql.NullString
		waJID, subj, body, text, inReply, refs sql.NullString
		isGroup                                sql.NullBool
	}
	rows, err := e.admin.Pool.Query(ctx(t), `
		SELECT t.slot, i.state, i.kind, i.channel, i.risk_class, i.approval_path, i.approved_by,
		       i.provider_id, a.auth_method, a.approval_channel, a.evidence_type, a.hold_until,
		       i.target->>'mode', i.target->>'from', i.target->'to'->>0, i.target->>'chat_jid',
		       i.payload->>'subject', i.payload->>'body_text', i.payload->>'text',
		       i.payload->>'in_reply_to', i.payload->'references'->>0, (i.target->>'is_group')::boolean
		FROM outbox.test_window_slots t JOIN outbox.items i ON i.id = t.draft_id
		JOIN outbox.approvals a ON a.draft_id = i.id
		ORDER BY t.slot`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := 0
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.slot, &r.state, &r.kind, &r.ch, &r.rc, &r.path, &r.by, &r.provider,
			&r.auth, &r.channel, &r.ev, &r.hold, &r.mode, &r.fromAddr, &r.toAddr, &r.waJID,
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
		switch r.slot {
		case 1:
			if r.ch != "whatsapp" || r.kind != "message" || r.waJID.String != r88WA || r.text.String != r88Body || r.isGroup.Bool {
				t.Errorf("slot 1: %+v", r)
			}
			if r.provider.Valid {
				t.Errorf("slot 1 should have no provider_id yet: %v", r.provider.String)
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
	if err := rows.Err(); err != nil || got != 3 {
		t.Fatalf("rows=%d err=%v", got, err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.t422u_slot_preapprove_runs WHERE actor = 'context_migrator' AND verified_by = $1 AND reason = 't422u_test_window'`, r84Verified); n != 1 {
		t.Fatalf("runs=%d", n)
	}
	// Replay is already_done and changes nothing (no fourth item, no second run row).
	ok, reason, err = e.migrator.T422uSlotPreapprove(ctx(t), "context_migrator", "another valid verified_by string")
	if err != nil || !ok || reason != "already_done" {
		t.Fatalf("replay: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE created_by = 't422u_preapprove'`); n != 3 {
		t.Fatalf("replay created extras: %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.t422u_slot_preapprove_runs`); n != 1 {
		t.Fatalf("replay wrote another run: %d", n)
	}

	// A claim during the hold finds no eligible row (046 skips hold_until > now()).
	e.enable(t, "email")
	e.enable(t, "whatsapp")
	if _, err := e.owner.RGateSet(ctx(t), true, "test fixture, not an owner acceptance", "owner_cli"); err != nil {
		t.Fatalf("open R: %v", err)
	}
	held, err := e.dispatcher.OutboxClaim(ctx(t), "email", "<fresh-claim@example.com>", 5*time.Minute)
	if err != nil || held.Code == "ok" {
		t.Fatalf("claim during hold: %+v %v", held, err)
	}
	if held.Code != "none" && held.Code != "held" {
		t.Logf("claim during hold code=%s (expected none or held)", held.Code)
	}

	// Expire the hold and claim. The email new row must keep its write-ahead Message-ID
	// even when the dispatcher offers a different one. Mark each notice unconfirmed so
	// the next claim is not blocked by notice_unsent.
	e.replica(t, `UPDATE outbox.approvals SET hold_until = now() - interval '1 second', approved_at = now() - interval '3 minutes'`)

	c2, err := e.dispatcher.OutboxClaim(ctx(t), "email", "<other-mid@example.com>", 5*time.Minute)
	if err != nil || c2.Code != "ok" {
		t.Fatalf("claim slot 2: %+v %v", c2, err)
	}
	if c2.ProviderID != mid {
		t.Fatalf("claim returned provider_id %q, want pre-assigned %q", c2.ProviderID, mid)
	}
	var stored string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT provider_id FROM outbox.items WHERE id = $1::uuid`, c2.ID).Scan(&stored); err != nil || stored != mid {
		t.Fatalf("stored provider_id %q err=%v, want %q", stored, err, mid)
	}
	e.replica(t, `UPDATE outbox.send_notices SET state = 'unconfirmed', sent_at = now() WHERE draft_id = '`+c2.ID+`'`)

	c3, err := e.dispatcher.OutboxClaim(ctx(t), "email", "<reply-fresh@example.com>", 5*time.Minute)
	if err != nil || c3.Code != "ok" {
		t.Fatalf("claim slot 3: %+v %v", c3, err)
	}
	e.replica(t, `UPDATE outbox.send_notices SET state = 'unconfirmed', sent_at = now() WHERE draft_id = '`+c3.ID+`'`)

	c1, err := e.dispatcher.OutboxClaim(ctx(t), "whatsapp", "wa-t422u-slot-1", 5*time.Minute)
	if err != nil || c1.Code != "ok" {
		t.Fatalf("claim slot 1: %+v %v", c1, err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots WHERE consumed_at IS NOT NULL`); n != 3 {
		t.Fatalf("consumed slots=%d, want 3", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.send_notices`); n != 3 {
		t.Fatalf("notices=%d, want 3", n)
	}
	// Daily cap counts these three (evidence R).
	if n := e.count(t, `SELECT count(*) FROM outbox.approvals WHERE evidence_type = 'R'`); n != 3 {
		t.Fatalf("R approvals=%d", n)
	}
}

func TestR88_DefaultMigrateDoesNotPreapprove(t *testing.T) {
	// setup() applies all migrations with no hook flags; the three slots stay unbound.
	e := setup(t)
	testutil.EnforceTestWindow(t, e.admin)
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE created_by = 't422u_preapprove'`); n != 0 {
		t.Fatalf("default migrate preapproved %d drafts", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots WHERE draft_id IS NOT NULL`); n != 0 {
		t.Fatalf("default migrate bound %d slots", n)
	}
	_ = fmt.Sprintf // quiet if unused on some builds
}
