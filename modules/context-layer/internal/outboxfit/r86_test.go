package outboxfit

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// Round 86 / t422u (migration 047): the migrator-only, flag-gated enable of the email and
// whatsapp channels for the test window. r84Verified is the t422u fixture; the function takes
// whatever the hook passes. Nothing here sends anything (no provider exists here).

const r86EnableSig = "outbox.outbox_control_enable_allowlist(text, text)"

func read047(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/047_channel_enable_allowlist.sql")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Everything the channel enable must leave alone: class A, the R gate, limits (cap and hold),
// notices, approvals, the allowlist and its slots.
func (e *env) r86Untouched(t *testing.T) string {
	t.Helper()
	var gates, rgate string
	_ = e.admin.Pool.QueryRow(ctx(t), `SELECT string_agg(gate || ':' || open || ':' || reason, ',' ORDER BY gate) FROM outbox.policy_gates`).Scan(&gates)
	_ = e.admin.Pool.QueryRow(ctx(t), `SELECT string_agg(method || ':' || enabled, ',' ORDER BY method) FROM outbox.approval_method_gates`).Scan(&rgate)
	return fmt.Sprintf("gates=%s methods=%s limits=%d hold=%d rcap=%d notices=%d approvals=%d allowlist=%d slots=%d class_a_opens=%d",
		gates, rgate,
		e.count(t, `SELECT sum(value) FROM outbox.limits`),
		e.count(t, `SELECT value FROM outbox.limits WHERE name = 'r_hold_seconds'`),
		e.count(t, `SELECT value FROM outbox.limits WHERE name = 'r_daily_cap'`),
		e.count(t, `SELECT count(*) FROM outbox.send_notices`),
		e.count(t, `SELECT count(*) FROM outbox.approvals`),
		e.count(t, `SELECT count(*) FROM outbox.test_allowlist`),
		e.count(t, `SELECT count(*) FROM outbox.test_window_slots WHERE draft_id IS NULL`),
		e.count(t, `SELECT count(*) FROM outbox.class_a_gate_opens`))
}

func (e *env) r86Controls(t *testing.T) string {
	t.Helper()
	var s string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT string_agg(channel || ':' || enabled, ',' ORDER BY channel) FROM outbox.control`).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// Grants: migrator and owner only; outbox_control_enable stays owner-only; the function takes no
// channel argument.
func TestR86_ChannelEnableGrantsAndShape(t *testing.T) {
	e := setup(t)
	for _, role := range loginRoles {
		for sig, allowed := range map[string]map[string]bool{
			r86EnableSig: {"context_migrator": true, "context_owner": true},
			"outbox.outbox_control_enable(text, text, text)": {"context_owner": true},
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
		WHERE p.oid = $1::regprocedure AND a.grantee = 0)`, r86EnableSig).Scan(&pub); err != nil || pub {
		t.Fatalf("PUBLIC may execute the channel enable: %v %v", pub, err)
	}
	var args string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT pg_get_function_arguments($1::regprocedure)`, r86EnableSig).Scan(&args); err != nil {
		t.Fatal(err)
	}
	if args != "p_actor text, p_verified_by text" {
		t.Fatalf("arguments = %q: the function must take no channel", args)
	}
	code := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(read047(t), "")
	for _, bad := range []string{"outbox.limits", "INSERT INTO outbox.approvals", "policy_gates", "approval_method_gates",
		"outbox_control_enable(text, text, text) TO", "outbox_control_disable", "test_allowlist_add", "INSERT INTO outbox.test_allowlist",
		"send_notices", "TO PUBLIC", "t422u, 1 Dec"} {
		if strings.Contains(code, bad) {
			t.Errorf("047 contains %q", bad)
		}
	}
}

// Every role but the migrator and the owner is refused; a bootstrap (superuser) session is
// not_permitted inside the function; a bad verified_by is refused. Nothing changes.
func TestR86_ChannelEnableRefusesOtherRolesAndBadInput(t *testing.T) {
	e := setup(t)
	testutil.EnforceTestWindow(t, e.admin)
	before, controls := e.r86Untouched(t), e.r86Controls(t)
	approval := testutil.OpenRole(t, "context_approval", 1)
	for name, st := range map[string]*store.Store{"dispatcher": e.dispatcher, "mcp": e.mcp, "approval": approval,
		"writer": e.writer, "processor": e.processor, "retention": e.retention, "notes": e.notes} {
		if _, _, err := st.ControlEnableAllowlist(ctx(t), "context_migrator", r84Verified); err == nil {
			t.Errorf("%s enabled the channels", name)
		}
	}
	if _, _, err := e.admin.ControlEnableAllowlist(ctx(t), "context_migrator", r84Verified); code(err) != "not_permitted" {
		t.Errorf("bootstrap/superuser session: %v", err)
	}
	for _, vb := range []string{"", "  ", "ab", "a\nb", "a\rb", strings.Repeat("x", 201)} {
		if _, _, err := e.migrator.ControlEnableAllowlist(ctx(t), "context_migrator", vb); code(err) != "verified_by_required" {
			t.Errorf("verified_by %q: %v", vb, err)
		}
	}
	if _, _, err := e.migrator.ControlEnableAllowlist(ctx(t), "Not An Actor", r84Verified); code(err) != "invalid_actor" {
		t.Errorf("bad actor: %v", err)
	}
	if after := e.r86Controls(t); after != controls || after != "email:false,whatsapp:false" {
		t.Fatalf("controls changed: %s -> %s", controls, after)
	}
	if after := e.r86Untouched(t); after != before {
		t.Fatalf("state changed: %s -> %s", before, after)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.channel_enable_opens`); n != 0 {
		t.Fatalf("records = %d", n)
	}
}

// Not while the window is off or the allowlist is empty; a broken chain or a missing anchor
// raises, as for outbox_control_enable. Nothing changes in any of these.
func TestR86_ChannelEnablePreconditionsChangeNothing(t *testing.T) {
	e := setup(t)
	before := e.r86Untouched(t)
	audit := e.count(t, `SELECT count(*) FROM send_audit.events`)
	check := func(label string) {
		t.Helper()
		if c := e.r86Controls(t); c != "email:false,whatsapp:false" {
			t.Fatalf("%s: controls %s", label, c)
		}
		if n := e.count(t, `SELECT count(*) FROM outbox.channel_enable_opens`); n != 0 {
			t.Fatalf("%s: records %d", label, n)
		}
		if n := e.count(t, `SELECT count(*) FROM send_audit.events`); n != audit {
			t.Fatalf("%s: audit rows %d -> %d", label, audit, n)
		}
	}
	// The test reset leaves the window off.
	if ok, reason, err := e.migrator.ControlEnableAllowlist(ctx(t), "context_migrator", r84Verified); err != nil || ok || reason != "window_not_enforced" {
		t.Fatalf("window off: %v %s %v", ok, reason, err)
	}
	check("window off")
	testutil.EnforceTestWindow(t, e.admin)
	e.replica(t, `DELETE FROM outbox.test_allowlist`)
	t.Cleanup(func() {
		e.replica(t, `INSERT INTO outbox.test_allowlist (kind, value, approval_id)
		                SELECT 'whatsapp_lid', '`+r84LID+`', min(id) FROM outbox.test_window_approvals WHERE purpose = 'allowlist' AND origin = 'migration'`,
			`INSERT INTO outbox.test_allowlist (kind, value, approval_id)
			    SELECT 'email', '`+r84Gmail+`', max(id) FROM outbox.test_window_approvals WHERE purpose = 'allowlist' AND origin = 'migration'`)
	})
	if ok, reason, err := e.migrator.ControlEnableAllowlist(ctx(t), "context_migrator", r84Verified); err != nil || ok || reason != "allowlist_empty" {
		t.Fatalf("empty allowlist: %v %s %v", ok, reason, err)
	}
	check("allowlist empty")
	e.replica(t, `INSERT INTO outbox.test_allowlist (kind, value, approval_id)
	                SELECT 'email', '`+r84Gmail+`', max(id) FROM outbox.test_window_approvals WHERE purpose = 'allowlist' AND origin = 'migration'`)
	// A tip that does not match the chain.
	e.replica(t, `UPDATE send_audit.tip_anchor SET tip_id = 1, tip_hash = repeat('b', 64)`)
	if _, _, err := e.migrator.ControlEnableAllowlist(ctx(t), "context_migrator", r84Verified); code(err) != "chain_verify_failure" {
		t.Fatalf("broken chain: %v", err)
	}
	check("chain broken")
	e.replica(t, `DELETE FROM send_audit.tip_anchor`)
	if _, _, err := e.migrator.ControlEnableAllowlist(ctx(t), "context_migrator", r84Verified); code(err) != "anchor_missing" {
		t.Fatalf("no anchor: %v", err)
	}
	check("anchor missing")
	e.replica(t, `DELETE FROM outbox.test_allowlist WHERE kind = 'email'`) // the Cleanup puts the seed back
	if after := e.r86Untouched(t); strings.Replace(after, "allowlist=0", "allowlist=2", 1) != before {
		t.Fatalf("state changed: %s -> %s", before, after)
	}
}

// The migrator opens both channels once, exactly as outbox_control_enable would (trip cleared),
// with one record and one audit event per channel; a repeat by the migrator or the owner is
// already_enabled and changes nothing; with one channel off only that one is enabled. Class A,
// R, limits, hold, notices and disable are untouched.
func TestR86_ChannelEnableOpensBothOnceAndIsIdempotent(t *testing.T) {
	e := setup(t)
	testutil.EnforceTestWindow(t, e.admin)
	// A tripped channel: the enable clears the trip like outbox_control_enable.
	e.replica(t, `UPDATE outbox.control SET consecutive_errors = 3, tripped_code = 'consecutive_errors' WHERE channel = 'whatsapp'`)
	before := e.r86Untouched(t)
	ok, reason, err := e.migrator.ControlEnableAllowlist(ctx(t), "context_migrator", r84Verified)
	if err != nil || !ok || reason != "opened" {
		t.Fatalf("open: %v %s %v", ok, reason, err)
	}
	if c := e.r86Controls(t); c != "email:true,whatsapp:true" {
		t.Fatalf("controls %s", c)
	}
	for _, ch := range []string{"email", "whatsapp"} {
		s, err := e.owner.ControlGet(ctx(t), ch)
		if err != nil || !s.Enabled || s.Reason != "t422u_test_window" || s.ChangedBy != "context_migrator" || s.ConsecutiveErrors != 0 || s.TrippedCode != "" {
			t.Fatalf("%s: %+v %v", ch, s, err)
		}
		if on, err := e.dispatcher.ControlEnabled(ctx(t), ch); err != nil || !on {
			t.Fatalf("%s not enabled for the dispatcher: %v", ch, err)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.control WHERE enabled AND channel NOT IN ('email', 'whatsapp')`); n != 0 {
		t.Fatalf("%d other channels enabled", n)
	}
	records := `SELECT count(*) FROM outbox.channel_enable_opens WHERE actor = 'context_migrator' AND verified_by = $1 AND reason = 't422u_test_window'`
	audits := `SELECT count(*) FROM send_audit.events WHERE event = 'kill_switch' AND detail->>'reason' = 't422u_test_window'
		AND detail->>'via' = 'migrate_hook' AND (detail->>'enabled')::boolean`
	if n := e.count(t, records, r84Verified); n != 2 {
		t.Fatalf("records = %d, want 2", n)
	}
	if n := e.count(t, audits); n != 2 {
		t.Fatalf("audit rows = %d, want 2", n)
	}
	if n := e.count(t, `SELECT count(DISTINCT channel) FROM send_audit.events WHERE detail->>'via' = 'migrate_hook'`); n != 2 {
		t.Fatalf("audited channels = %d, want 2", n)
	}
	if r, err := e.retention.AuditVerify(ctx(t), nil); err != nil || !r.OK {
		t.Fatalf("chain after enable: %+v %v", r, err)
	}
	// verified_by is never in the audit chain.
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE detail::text LIKE '%t422u, 1 Dec%'`); n != 0 {
		t.Fatal("verified_by reached the audit chain")
	}
	// Idempotent, for both permitted callers.
	for _, st := range []*store.Store{e.migrator, e.owner} {
		if ok, reason, err := st.ControlEnableAllowlist(ctx(t), "context_migrator", "again"); err != nil || !ok || reason != "already_enabled" {
			t.Fatalf("repeat: %v %s %v", ok, reason, err)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.channel_enable_opens`); n != 2 {
		t.Fatalf("records after repeat = %d, want 2", n)
	}
	if n := e.count(t, audits); n != 2 {
		t.Fatalf("audit rows after repeat = %d, want 2", n)
	}
	// Disable is unchanged and still works; a later run enables only the channel that is off.
	if changed, err := e.mcp.ControlDisable(ctx(t), "whatsapp", "grokbot-drafter", "test_disable"); err != nil || !changed {
		t.Fatalf("disable: %v %v", changed, err)
	}
	if ok, reason, err := e.migrator.ControlEnableAllowlist(ctx(t), "context_migrator", r84Verified); err != nil || !ok || reason != "opened" {
		t.Fatalf("reopen: %v %s %v", ok, reason, err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.channel_enable_opens WHERE channel = 'whatsapp'`); n != 2 {
		t.Fatalf("whatsapp records = %d, want 2", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.channel_enable_opens WHERE channel = 'email'`); n != 1 {
		t.Fatalf("email records = %d, want 1 (it was already on)", n)
	}
	if c := e.r86Controls(t); c != "email:true,whatsapp:true" {
		t.Fatalf("controls %s", c)
	}
	// A trip still turns a channel off.
	if _, err := e.dispatcher.ControlTrip(ctx(t), "email", "auth_failed"); err != nil {
		t.Fatal(err)
	}
	if on, _ := e.dispatcher.ControlEnabled(ctx(t), "email"); on {
		t.Fatal("a trip did not disable email")
	}
	if after := e.r86Untouched(t); after != before {
		t.Fatalf("class A, R, limits, notices or the allowlist changed: %s -> %s", before, after)
	}
	// The records are immutable.
	for _, q := range []string{`UPDATE outbox.channel_enable_opens SET reason = 'x'`, `DELETE FROM outbox.channel_enable_opens`,
		`TRUNCATE outbox.channel_enable_opens`} {
		if _, err := e.admin.Pool.Exec(ctx(t), q); err == nil {
			t.Errorf("%s succeeded", q)
		}
	}
}
