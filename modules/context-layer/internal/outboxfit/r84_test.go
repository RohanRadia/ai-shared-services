package outboxfit

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// Round 84 / t422u (migration 046): the test-window allowlist, the three hash-bound slots, the
// self-chat revoke and the migrator-only class A open. The two seeded recipients are the real
// allowlist values; nothing in these tests sends anything (no provider exists here).

const (
	r84LID      = "10000000000000@lid"
	r84Gmail    = "owner-alerts@example.com"
	r84WABody   = "Test from the owner's assistant, please ignore"
	r84Verified = "Engineering Lead chat t422u, 1 Dec 2026 10:21 Europe/London" // the t422u fixture
)

func read046(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/046_test_window_allowlist.sql")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func r84WATarget(jid, kind string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"chat_jid": jid, "is_group": false, "handle_kind": kind, "handle": jid})
	return b
}

func r84Mail(mode string, to ...string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"mode": mode, "from": "owner@example.invalid", "to": to, "cc": []string{}})
	return b
}

func (e *env) r84Draft(t *testing.T, channel, kind string, target json.RawMessage, payload map[string]any) store.OutboxDraft {
	t.Helper()
	seq++
	p, _ := json.Marshal(payload)
	d, err := e.mcp.CreateDraft(ctx(t), "grokbot-drafter", fmt.Sprintf("r84-%d", seq), channel, kind, "A", target, p, nil)
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	return d
}

func (e *env) r84Claim(t *testing.T, channel string) store.OutboxClaimRow {
	t.Helper()
	seq++
	c, err := e.dispatcher.OutboxClaim(ctx(t), channel, fmt.Sprintf("r84-claim-%08d", seq), 5*time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	return c
}

func (e *env) slotDraft(t *testing.T, slot int) string {
	t.Helper()
	var id *string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT draft_id::text FROM outbox.test_window_slots WHERE slot = $1`, slot).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if id == nil {
		return ""
	}
	return *id
}

// The seed is exactly two allowlist rows and three unbound slots, each under a verified_by
// approval row, and the window is enforced in a freshly migrated database.
func TestR84_SeedIsExactlyTwoRecipientsAndThreeSlots(t *testing.T) {
	e := setup(t)
	rows, err := e.admin.Pool.Query(ctx(t), `SELECT l.kind, l.value, a.verified_by, a.origin FROM outbox.test_allowlist l
	  JOIN outbox.test_window_approvals a ON a.id = l.approval_id ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var k, v, vb, o string
		if err := rows.Scan(&k, &v, &vb, &o); err != nil {
			t.Fatal(err)
		}
		if vb != r84Verified || o != "migration" {
			t.Errorf("%s: verified_by %q origin %s", k, vb, o)
		}
		got = append(got, k+" "+v)
	}
	rows.Close()
	if strings.Join(got, "|") != "email "+r84Gmail+"|whatsapp_lid "+r84LID {
		t.Fatalf("allowlist = %v", got)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots WHERE draft_id IS NULL AND consumed_at IS NULL`); n != 3 {
		t.Fatalf("unbound slots = %d, want 3", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots s JOIN outbox.test_window_approvals a ON a.id = s.approval_id
	                    WHERE a.verified_by = $1 AND a.purpose = 'slots'`, r84Verified); n != 3 {
		t.Fatalf("slots under the t422u approval = %d", n)
	}
	var body string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT body FROM outbox.test_window_slots WHERE slot = 1`).Scan(&body); err != nil || body != r84WABody {
		t.Fatalf("slot 1 body %q %v", body, err)
	}
	// The migration seeds the window ENFORCED (the test reset turns it off for older tests).
	sql := read046(t)
	if !strings.Contains(sql, "INSERT INTO outbox.test_window (singleton, enforced) VALUES (true, true);") {
		t.Fatal("046 does not seed the window enforced")
	}
	testutil.EnforceTestWindow(t, e.admin)
	on, err := e.dispatcher.TestWindowEnforced(ctx(t))
	if err != nil || !on {
		t.Fatalf("enforced = %v %v", on, err)
	}
	// No approval row was pre-inserted, and the limits are unchanged.
	if n := e.count(t, `SELECT count(*) FROM outbox.approvals`); n != 0 {
		t.Fatalf("%d approvals rows exist", n)
	}
}

// outbox.limits keeps r_daily_cap 5 and r_hold_seconds 120 (065 adds r_hold_seconds_email = 30;
// 068 adds wa_duplicate_window_minutes = 10), and 046 changes no limit at all.
func TestR84_LimitsUnchanged(t *testing.T) {
	e := setup(t)
	want := map[string]int{"pending_cap": 5, "drafts_per_client_hour": 20, "email_per_day": 20, "email_per_hour": 5,
		"whatsapp_per_day": 30, "whatsapp_per_hour": 6, "whatsapp_per_10min": 3, "reaction_per_day": 60,
		"draft_ttl_hours": 24, "approved_ttl_minutes": 60, "previews_per_hour": 30, "previews_per_draft": 3,
		"acks_per_hour": 60, "r_daily_cap": 5, "r_hold_seconds": 120, "r_hold_seconds_email": 30,
		"wa_duplicate_window_minutes": 10}
	rows, err := e.admin.Pool.Query(ctx(t), `SELECT name, value FROM outbox.limits`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]int{}
	for rows.Next() {
		var n string
		var v int
		if err := rows.Scan(&n, &v); err != nil {
			t.Fatal(err)
		}
		got[n] = v
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("limits = %v, want %v", got, want)
	}
	code := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(read046(t), "")
	if strings.Contains(code, "outbox.limits") || strings.Contains(code, "INSERT INTO outbox.approvals") {
		t.Fatal("046 writes outbox.limits or pre-inserts an approval")
	}
}

// Exact match only, through the dispatcher's lookup: no trim, no case fold, no display name, no
// list, no JID for a LID.
func TestR84_AllowlistIsExactMatch(t *testing.T) {
	e := setup(t)
	cases := []struct {
		kind, value string
		want        bool
	}{
		{"whatsapp_lid", r84LID, true},
		{"email", r84Gmail, true},
		{"whatsapp_lid", "10000000000001@lid", false},
		{"whatsapp_jid", r84LID, false},
		{"whatsapp_jid", "10000000000000@s.whatsapp.net", false},
		{"whatsapp_lid", "10000000000000@s.whatsapp.net", false},
		{"whatsapp_lid", " " + r84LID, false},
		{"whatsapp_lid", "10000000000000:1@lid", false},
		{"email", "example-org17@example.org", false},
		{"email", "owner-alerts@EXAMPLE.COM", false},
		{"email", " " + r84Gmail, false},
		{"email", r84Gmail + " ", false},
		{"email", "the owner <" + r84Gmail + ">", false},
		{"email", r84Gmail + ", other@example.invalid", false},
		{"email", "owner.example17@example.org", false},
		{"email", "", false},
		{"whatsapp_lid", "", false},
	}
	for _, c := range cases {
		got, err := e.dispatcher.TestAllowlistHas(ctx(t), c.kind, c.value)
		if err != nil || got != c.want {
			t.Errorf("has(%s, %q) = %v %v, want %v", c.kind, c.value, got, err, c.want)
		}
	}
}

// While the window is enforced the claim refuses every recipient that is not an exact allowlist
// row (fake address, wrong LID, the JID form, a group, Cc to another address, a Bcc) and cancels
// the row; the allowed recipient without a bound R slot is refused too.
func TestR84_ClaimRefusesEverythingOutsideTheAllowlist(t *testing.T) {
	e := setup(t)
	testutil.EnforceTestWindow(t, e.admin)
	e.enable(t, "email")
	e.enable(t, "whatsapp")
	type tc struct {
		name, channel, kind string
		target              json.RawMessage
		payload             map[string]any
		want                string
	}
	cc, _ := json.Marshal(map[string]any{"mode": "new", "from": "owner@example.invalid", "to": []string{r84Gmail}, "cc": []string{targetSentinel}})
	bcc, _ := json.Marshal(map[string]any{"mode": "new", "from": "owner@example.invalid", "to": []string{r84Gmail}, "cc": []string{}, "bcc": []string{targetSentinel}})
	group, _ := json.Marshal(map[string]any{"chat_jid": "120363000000000000@g.us", "is_group": true})
	cases := []tc{
		{"fake email", "email", "email_new", r84Mail("new", targetSentinel), map[string]any{"subject": "s", "body_text": "b"}, "not_allowlisted"},
		{"upper case", "email", "email_new", r84Mail("new", "example-org17@example.org"), map[string]any{"subject": "s", "body_text": "b"}, "not_allowlisted"},
		{"cc another", "email", "email_new", cc, map[string]any{"subject": "s", "body_text": "b"}, "not_allowlisted"},
		{"bcc", "email", "email_new", bcc, map[string]any{"subject": "s", "body_text": "b"}, "not_allowlisted"},
		{"wrong lid", "whatsapp", "message", r84WATarget("10000000000001@lid", "whatsapp_lid"), map[string]any{"text": r84WABody}, "not_allowlisted"},
		{"jid for lid", "whatsapp", "message", r84WATarget("10000000000000@s.whatsapp.net", "whatsapp_jid"), map[string]any{"text": r84WABody}, "not_allowlisted"},
		{"lid labelled jid", "whatsapp", "message", r84WATarget(r84LID, "whatsapp_jid"), map[string]any{"text": r84WABody}, "not_allowlisted"},
		{"group", "whatsapp", "message", group, map[string]any{"text": r84WABody}, "not_allowlisted"},
		// Allowlisted and slot-bound, but approved on the token path: no R card tap, no send.
		{"token path", "email", "email_new", r84Mail("new", r84Gmail), map[string]any{"subject": "s", "body_text": "b"}, "test_slot_needs_r"},
		// Slot 2 is now bound to the draft above: an identical second draft has no slot.
		{"no slot", "email", "email_new", r84Mail("new", r84Gmail), map[string]any{"subject": "s2", "body_text": "b"}, "test_slot_missing"},
	}
	for _, c := range cases {
		d := e.r84Draft(t, c.channel, c.kind, c.target, c.payload)
		e.approve(t, d)
		got := e.r84Claim(t, c.channel)
		if got.Code != c.want {
			t.Errorf("%s: claim %q, want %q", c.name, got.Code, c.want)
		}
		if s := e.state(t, d.ID); s != "cancelled" {
			t.Errorf("%s: state %s, want cancelled", c.name, s)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE provider_id IS NOT NULL`); n != 0 {
		t.Fatalf("%d rows were claimed", n)
	}
	// The audit carries the code only, never the address.
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE detail::text LIKE '%@%'`); n != 0 {
		t.Fatal("an address reached the audit detail")
	}
}

// An empty allowlist (a failure of the seed, simulated as the superuser with triggers off) refuses
// everything, including the recipient that used to be on it.
func TestR84_EmptyAllowlistFailsClosed(t *testing.T) {
	e := setup(t)
	testutil.EnforceTestWindow(t, e.admin)
	e.enable(t, "email")
	d := e.r84Draft(t, "email", "email_new", r84Mail("new", r84Gmail), map[string]any{"subject": "s", "body_text": "b"})
	e.approve(t, d)
	e.replica(t, `DELETE FROM outbox.test_allowlist`) // triggers and FK checks off, as the superuser
	t.Cleanup(func() {
		// Put the seed back for later tests (this database is shared).
		e.replica(t, `INSERT INTO outbox.test_allowlist (kind, value, approval_id)
		                SELECT 'whatsapp_lid', '`+r84LID+`', min(id) FROM outbox.test_window_approvals WHERE purpose = 'allowlist' AND origin = 'migration'`,
			`INSERT INTO outbox.test_allowlist (kind, value, approval_id)
			    SELECT 'email', '`+r84Gmail+`', max(id) FROM outbox.test_window_approvals WHERE purpose = 'allowlist' AND origin = 'migration'`)
	})
	if c := e.r84Claim(t, "email"); c.Code != "not_allowlisted" {
		t.Fatalf("claim with an empty allowlist: %+v", c)
	}
	if ok, err := e.dispatcher.TestAllowlistHas(ctx(t), "email", r84Gmail); err != nil || ok {
		t.Fatalf("lookup on an empty allowlist: %v %v", ok, err)
	}
}

// Widening needs a new approval row with verified_by, written by the dedicated function as
// context_migrator or context_owner. Plain writes fail for every login role and, without a fresh
// approval row, even for the table owner.
func TestR84_WideningNeedsANewApprovalRow(t *testing.T) {
	e := setup(t)
	for name, st := range map[string]*store.Store{"dispatcher": e.dispatcher, "mcp": e.mcp, "writer": e.writer,
		"processor": e.processor, "retention": e.retention, "owner": e.owner, "migrator": e.migrator, "notes": e.notes} {
		for _, q := range []string{
			`INSERT INTO outbox.test_allowlist (kind, value, approval_id) VALUES ('email', 'x@example.invalid', 1)`,
			`UPDATE outbox.test_allowlist SET value = 'x@example.invalid'`,
			`DELETE FROM outbox.test_allowlist`,
			`INSERT INTO outbox.test_window_approvals (purpose, verified_by, actor, origin) VALUES ('allowlist', 'abc', 'x', 'function')`,
			`UPDATE outbox.test_window_slots SET draft_id = gen_random_uuid()`,
			`UPDATE outbox.test_window SET enforced = false`,
		} {
			if _, err := st.Pool.Exec(ctx(t), q); err == nil {
				t.Errorf("%s ran %s", name, q)
			}
		}
	}
	for name, st := range map[string]*store.Store{"dispatcher": e.dispatcher, "mcp": e.mcp, "writer": e.writer, "retention": e.retention} {
		if _, err := st.Pool.Exec(ctx(t), `SELECT * FROM outbox.outbox_test_allowlist_add('email', 'x@example.invalid', 'x', $1)`, r84Verified); err == nil {
			t.Errorf("%s widened the allowlist", name)
		}
	}
	// The table owner (here the test superuser) cannot insert without a fresh approval row, nor
	// reuse an old one, nor change a value.
	if _, err := e.admin.Pool.Exec(ctx(t), `INSERT INTO outbox.test_allowlist (kind, value, approval_id)
	    SELECT 'email', 'x@example.invalid', min(id) FROM outbox.test_window_approvals`); err == nil || !strings.Contains(err.Error(), "approval_required") {
		t.Errorf("insert with an old approval: %v", err)
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.test_allowlist SET value = 'x@example.invalid' WHERE kind = 'email'`); err == nil {
		t.Error("an allowlist value was changed")
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.test_window SET enforced = false`); err == nil {
		t.Error("the window was switched off without a migration")
	}
	// The function refuses a session user that is not the migrator or the owner.
	if _, err := e.admin.Pool.Exec(ctx(t), `SELECT * FROM outbox.outbox_test_allowlist_add('email', 'x@example.invalid', 'x', $1)`, r84Verified); err == nil || !strings.Contains(err.Error(), "not_permitted") {
		t.Errorf("superuser session: %v", err)
	}
	add := func(kind, value, vb string) (bool, string, error) {
		var ok bool
		var reason string
		err := e.migrator.Pool.QueryRow(ctx(t), `SELECT ok, reason FROM outbox.outbox_test_allowlist_add($1, $2, 'context_migrator', $3)`, kind, value, vb).Scan(&ok, &reason)
		return ok, reason, err
	}
	for _, vb := range []string{"", "  ", "ab", "line\nbreak", strings.Repeat("x", 201)} {
		if _, _, err := add("email", "x@example.invalid", vb); err == nil {
			t.Errorf("widened with verified_by %q", vb)
		}
	}
	for _, bad := range []struct{ k, v string }{{"email", "X@example.invalid"}, {"email", "the owner <x@example.invalid>"}, {"whatsapp_lid", "15550100123@s.whatsapp.net"}, {"phone", "+15550100123"}} {
		if _, _, err := add(bad.k, bad.v, "a reviewed widening"); err == nil {
			t.Errorf("widened with %s %q", bad.k, bad.v)
		}
	}
	before := e.count(t, `SELECT count(*) FROM outbox.test_window_approvals`)
	if ok, reason, err := add("email", "x@example.invalid", "a reviewed widening"); err != nil || !ok || reason != "added" {
		t.Fatalf("add: %v %s %v", ok, reason, err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_approvals`); n != before+1 {
		t.Fatalf("approval rows %d -> %d, want one new row", before, n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_allowlist l JOIN outbox.test_window_approvals a ON a.id = l.approval_id
	                    WHERE l.value = 'x@example.invalid' AND a.verified_by = 'a reviewed widening' AND a.origin = 'function'`); n != 1 {
		t.Fatal("the new row is not bound to its own approval")
	}
	if ok, reason, err := add("email", "x@example.invalid", "again"); err != nil || ok || reason != "already_present" {
		t.Fatalf("second add: %v %s %v", ok, reason, err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_approvals`); n != before+1 {
		t.Fatal("a repeated add wrote an approval row")
	}
}

// A slot binds once, at draft time, to exactly the matching draft (channel, recipient, WA body,
// mode); a still-bound slot cannot be rebound or have its identity or hash edited; a hash
// mismatch or an unbound slot is not claimable. Round 91 (049) allows clearing an unconsumed
// binding so the same three slots can be reused; that transition is tested in r91_test.go.
func TestR84_SlotsBindOnceAndExactly(t *testing.T) {
	e := setup(t)
	testutil.EnforceTestWindow(t, e.admin)
	e.enable(t, "whatsapp")
	e.enable(t, "email")
	// Near misses do not bind slot 1. Each is cancelled at once (the global pending cap is 5).
	near := func(channel, kind string, target json.RawMessage, payload map[string]any) {
		d := e.r84Draft(t, channel, kind, target, payload)
		if r, err := e.mcp.CancelDraft(ctx(t), d.ID, "grokbot-drafter"); err != nil || !r.OK {
			t.Fatalf("cancel: %+v %v", r, err)
		}
	}
	near("whatsapp", "message", r84WATarget(r84LID, "whatsapp_lid"), map[string]any{"text": r84WABody + "."})
	near("whatsapp", "message", r84WATarget(r84LID, "whatsapp_lid"), map[string]any{"text": strings.ToLower(r84WABody)})
	near("whatsapp", "message", r84WATarget("10000000000000@s.whatsapp.net", "whatsapp_jid"), map[string]any{"text": r84WABody})
	near("whatsapp", "message", r84WATarget(r84LID, "whatsapp_lid"), map[string]any{"text": r84WABody, "n": 1})
	// reply_all to the Gmail address binds nothing; neither does a reply before slot 2 was sent.
	near("email", "email_reply_all", r84Mail("reply_all", r84Gmail), map[string]any{"subject": "s", "body_text": "b", "in_reply_to": "<a@b.c>", "references": []string{"<a@b.c>"}})
	near("email", "email_reply", r84Mail("reply", r84Gmail), map[string]any{"subject": "s", "body_text": "b", "in_reply_to": "<a@b.c>", "references": []string{"<a@b.c>"}})
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots WHERE draft_id IS NOT NULL`); n != 0 {
		t.Fatalf("%d slots bound by near misses", n)
	}
	wa := e.r84Draft(t, "whatsapp", "message", r84WATarget(r84LID, "whatsapp_lid"), map[string]any{"text": r84WABody})
	if got := e.slotDraft(t, 1); got != wa.ID {
		t.Fatalf("slot 1 bound to %q, want %s", got, wa.ID)
	}
	wa2 := e.r84Draft(t, "whatsapp", "message", r84WATarget(r84LID, "whatsapp_lid"), map[string]any{"text": r84WABody})
	if e.slotDraft(t, 1) != wa.ID || wa2.ID == wa.ID {
		t.Fatal("slot 1 was rebound")
	}
	// Bound slots are immutable for everyone, the owner of the table included.
	for _, q := range []string{
		`UPDATE outbox.test_window_slots SET draft_id = gen_random_uuid() WHERE slot = 1`,
		`UPDATE outbox.test_window_slots SET content_sha256 = repeat('b', 64) WHERE slot = 1`,
		`UPDATE outbox.test_window_slots SET body = 'other' WHERE slot = 1`,
		`DELETE FROM outbox.test_window_slots`,
		`INSERT INTO outbox.test_window_slots (slot, approval_id, channel, kind, recipient_kind, recipient_value, email_mode)
		   SELECT 3, max(id), 'email', 'email_new', 'email', '` + r84Gmail + `', 'new' FROM outbox.test_window_approvals`,
	} {
		if _, err := e.admin.Pool.Exec(ctx(t), q); err == nil {
			t.Errorf("ran %s", q)
		}
	}
	// The second identical draft is approved but has no slot: refused, not sent.
	e.approve(t, wa2)
	if c := e.r84Claim(t, "whatsapp"); c.Code != "test_slot_missing" {
		t.Fatalf("unbound draft: %+v", c)
	}
	// A bound draft whose slot hash differs (tampering as the superuser) is refused.
	e.approve(t, wa)
	e.replica(t, `UPDATE outbox.test_window_slots SET content_sha256 = repeat('c', 64) WHERE slot = 1`)
	if c := e.r84Claim(t, "whatsapp"); c.Code != "test_slot_hash" {
		t.Fatalf("slot hash mismatch: %+v", c)
	}
	// An edited draft is refused before anything else (the content digest no longer matches).
	m := e.r84Draft(t, "email", "email_new", r84Mail("new", r84Gmail), map[string]any{"subject": "s", "body_text": "b"})
	if e.slotDraft(t, 2) != m.ID {
		t.Fatal("slot 2 not bound")
	}
	e.approve(t, m)
	e.replica(t, `UPDATE outbox.items SET payload = '{"subject": "s", "body_text": "edited"}' WHERE id = '`+m.ID+`'::uuid`)
	if c := e.r84Claim(t, "email"); c.Code != "hash_mismatch" {
		t.Fatalf("edited draft: %+v", c)
	}
}

// Self-chat approval is unreachable in SQL: the dispatcher has no EXECUTE and a call fails
// closed (the draft stays a draft, nothing is burned or audited).
func TestR84_SelfChatApprovalIsRevoked(t *testing.T) {
	e := setup(t)
	e.enable(t, "whatsapp")
	for _, role := range loginRoles {
		for _, fn := range []string{
			"outbox.outbox_approve_selfchat(uuid, text, text, text, boolean, boolean, integer, integer, text, uuid, timestamptz)",
			"outbox.outbox_reject_selfchat(uuid, text, text, text, boolean, boolean, integer, integer, text, uuid, timestamptz)",
		} {
			var has bool
			if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, fn).Scan(&has); err != nil {
				t.Fatal(err)
			}
			if has {
				t.Errorf("%s may execute %s", role, fn)
			}
		}
	}
	d := e.draft(t, "grokbot-drafter", "whatsapp", "message", "B")
	before := e.count(t, `SELECT count(*) FROM send_audit.events`)
	r, err := e.dispatcher.ApproveSelfChat(ctx(t), d.ID, d.ContentSHA256, e.evidence(t, d, "YES"))
	if err == nil || r.OK || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("approve selfchat: %+v %v", r, err)
	}
	if _, err := e.dispatcher.RejectSelfChat(ctx(t), d.ID, d.ContentSHA256, e.evidence(t, d, "NO")); err == nil {
		t.Fatal("reject selfchat ran")
	}
	if s := e.state(t, d.ID); s != "draft" {
		t.Fatalf("state %s", s)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.selfchat_evidence`); n != 0 {
		t.Fatal("evidence was burned")
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events`); n != before {
		t.Fatal("a refused self-chat call was audited")
	}
}

// The class A open for the test window: migrator (and owner) only, session user checked, opens
// once, already_open afterwards, recorded with verified_by, and nothing else changes.
func TestR84_ClassAOpenIsMigratorOnlyAndIdempotent(t *testing.T) {
	e := setup(t)
	if _, err := e.owner.ClassAGateSet(ctx(t), false, "owner_cli", "test_close"); err != nil {
		t.Fatal(err)
	}
	var setPriv bool
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege('context_migrator', 'outbox.outbox_class_a_gate_set(boolean, text, text)', 'EXECUTE')`).Scan(&setPriv); err != nil || setPriv {
		t.Fatalf("context_migrator may execute outbox_class_a_gate_set: %v %v", setPriv, err)
	}
	for name, st := range map[string]*store.Store{"dispatcher": e.dispatcher, "mcp": e.mcp, "writer": e.writer,
		"processor": e.processor, "retention": e.retention, "notes": e.notes} {
		if _, _, err := st.ClassAGateOpenAllowlist(ctx(t), "x", r84Verified); err == nil {
			t.Errorf("%s opened the gate", name)
		}
	}
	if _, _, err := e.admin.ClassAGateOpenAllowlist(ctx(t), "x", r84Verified); err == nil || !strings.Contains(err.Error(), "not_permitted") {
		t.Errorf("superuser session: %v", err)
	}
	for _, vb := range []string{"", "ab", "a\nb"} {
		if _, _, err := e.migrator.ClassAGateOpenAllowlist(ctx(t), "context_migrator", vb); err == nil {
			t.Errorf("opened with verified_by %q", vb)
		}
	}
	controls := func() string {
		var s string
		_ = e.admin.Pool.QueryRow(ctx(t), `SELECT string_agg(channel || ':' || enabled, ',' ORDER BY channel) FROM outbox.control`).Scan(&s)
		var r bool
		_ = e.admin.Pool.QueryRow(ctx(t), `SELECT enabled FROM outbox.approval_method_gates WHERE method = 'R'`).Scan(&r)
		return fmt.Sprintf("%s r=%v limits=%d", s, r, e.count(t, `SELECT sum(value) FROM outbox.limits`))
	}
	before := controls()
	// Not while the window is off (the test reset's state): class A for allowlisted recipients only.
	if ok, reason, err := e.migrator.ClassAGateOpenAllowlist(ctx(t), "context_migrator", r84Verified); err != nil || ok || reason != "window_not_enforced" {
		t.Fatalf("window off: %v %s %v", ok, reason, err)
	}
	testutil.EnforceTestWindow(t, e.admin)
	if ok, reason, err := e.migrator.ClassAGateOpenAllowlist(ctx(t), "context_migrator", r84Verified); err != nil || !ok || reason != "opened" {
		t.Fatalf("open: %v %s %v", ok, reason, err)
	}
	g, err := e.owner.ClassAGateGet(ctx(t))
	if err != nil || !g.Open || g.Reason != "test_allowlist_open" || g.ChangedBy != "context_migrator" {
		t.Fatalf("gate %+v %v", g, err)
	}
	for _, st := range []*store.Store{e.migrator, e.owner} {
		if ok, reason, err := st.ClassAGateOpenAllowlist(ctx(t), "context_migrator", "again"); err != nil || !ok || reason != "already_open" {
			t.Fatalf("second call: %v %s %v", ok, reason, err)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.class_a_gate_opens WHERE actor = 'context_migrator' AND verified_by = $1 AND reason = 'test_allowlist_open'`, r84Verified); n != 1 {
		t.Fatalf("open records = %d, want 1", n)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE event = 'kill_switch' AND detail->>'reason' = 'test_allowlist_open'`); n != 1 {
		t.Fatalf("audit rows = %d, want 1", n)
	}
	if after := controls(); after != before {
		t.Fatalf("opening changed channels, R or limits: %s -> %s", before, after)
	}
}
