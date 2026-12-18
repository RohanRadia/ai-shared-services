package outboxfit

import (
	"sort"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

// MS-10 AC19 (SA-RPT-46 M6): the approval service's database role has only the request and
// approve functions (and the reads those need). It cannot create or edit a draft, cannot
// claim, holds no send function and no credential; it has no table privilege in either
// schema. This is the other direction of AC6.
func TestMS10_ApprovalRoleHasOnlyRequestAndApproveFunctions(t *testing.T) {
	e := setup(t)
	rows, err := e.admin.Pool.Query(ctx(t), `
		SELECT n.nspname || '.' || p.proname FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname IN ('outbox', 'send_audit') AND has_function_privilege('context_approval', p.oid, 'EXECUTE')`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		got = append(got, s)
	}
	rows.Close()
	sort.Strings(got)
	want := []string{
		"outbox.outbox_approval_fail", "outbox.outbox_approval_request_get", "outbox.outbox_approval_status",
		"outbox.outbox_approve_card_tap", "outbox.outbox_approve_passkey", "outbox.outbox_notice_mark_unconfirmed",
		"outbox.outbox_notice_pending", "outbox.outbox_notice_policy_get", "outbox.outbox_passkey_active",
		"outbox.outbox_passkey_enrol_assert_begin", "outbox.outbox_passkey_enrol_assert_finish",
		"outbox.outbox_passkey_enrol_assert_session", "outbox.outbox_passkey_enrol_begin",
		"outbox.outbox_passkey_enrol_finish", "outbox.outbox_passkey_enrol_session", "outbox.outbox_sent_to",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("context_approval can execute:\n got  %v\n want %v", got, want)
	}
	for _, banned := range []string{"outbox_create_draft", "outbox_claim", "outbox_store_raw_mime", "outbox_mark_sent", "outbox_notice_mark_sent", "outbox_mark_unknown",
		"outbox_mark_failed", "outbox_approve_token", "outbox_approve_selfchat", "outbox_reject_selfchat", "outbox_cancel",
		"outbox_reject", "outbox_control_enable", "outbox_control_enable_allowlist", "outbox_control_disable", "outbox_class_a_gate_set", "outbox_preview_create",
		"outbox_record_self", "outbox_approval_request_create", "outbox_passkey_enrol_token_create", "outbox_passkey_revoke", "outbox_r_gate_set"} {
		for _, g := range got {
			if strings.HasSuffix(g, "."+banned) {
				t.Errorf("context_approval can execute %s", banned)
			}
		}
	}
	// Real attempts as the role. None of them may work.
	ap := testutil.OpenRole(t, "context_approval", 2)
	for _, q := range []string{
		`SELECT * FROM outbox.outbox_create_draft('x', 'k', 'email', 'email_new', 'B', '{}', '{}', NULL)`,
		`SELECT * FROM outbox.outbox_claim('email', 'mid-00000001@example.invalid', 300)`,
		`SELECT * FROM outbox.outbox_approve_token(gen_random_uuid(), repeat('a', 64), 'owner-approver')`,
		`SELECT outbox.outbox_cancel(gen_random_uuid(), 'x')`,
		`SELECT * FROM outbox.outbox_control_enable('email', 'x', 'y')`,
		`SELECT * FROM outbox.outbox_control_enable_allowlist('x', 'yyy')`,
		`UPDATE outbox.items SET payload = '{}'`,
		`UPDATE outbox.items SET target = '{}'`,
		`INSERT INTO outbox.items (channel, kind, created_by, idempotency_key, risk_class, target, payload, content_sha256, expires_at)
		   VALUES ('email', 'email_new', 'x', 'k', 'B', '{}', '{}', repeat('a', 64), now() + interval '1 hour')`,
		`SELECT * FROM outbox.items`,
		`SELECT * FROM send_audit.events`,
		`SELECT send_audit.audit_append(NULL, 'x', 'client', 'approved', NULL, NULL, NULL, NULL, NULL)`,
		`SELECT * FROM raw_items`,
		`UPDATE identities SET owner_confirmed_at = now()`,
		`INSERT INTO documents (source, source_id, title, body) VALUES ('email', 'x', 'x', 'x')`,
		`SELECT title FROM documents`,
		`SELECT body FROM documents`,
	} {
		if _, err := ap.Pool.Exec(ctx(t), q); err == nil {
			t.Errorf("context_approval ran %q", q)
		}
	}
	// The only corpus reads it has are the columns the exact-handle eligibility question needs.
	for _, c := range []struct {
		table, col string
		want       bool
	}{
		{"identities", "kind", true}, {"identities", "value", true}, {"identities", "owner_confirmed_at", true},
		{"identities", "person_id", false}, {"documents", "source", true}, {"documents", "metadata", true},
		{"documents", "occurred_at", true}, {"documents", "title", false}, {"documents", "body", false},
	} {
		var has bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_column_privilege('context_approval', $1, $2, 'SELECT')`, c.table, c.col).Scan(&has); err != nil {
			t.Fatal(err)
		}
		if has != c.want {
			t.Errorf("SELECT on %s.%s = %v, want %v", c.table, c.col, has, c.want)
		}
	}
	for _, tb := range []string{"identities", "documents", "raw_items", "people", "tasks"} {
		var w bool
		_ = e.admin.Pool.QueryRow(ctx(t), `SELECT has_table_privilege('context_approval', $1, 'INSERT,UPDATE,DELETE,TRUNCATE')`, tb).Scan(&w)
		if w {
			t.Errorf("context_approval can write %s", tb)
		}
	}
	// Not an admin: the migrate job's limited-role assertion covers it too.
	var super, createrole, createdb, bypass bool
	_ = e.admin.Pool.QueryRow(ctx(t), `SELECT rolsuper, rolcreaterole, rolcreatedb, rolbypassrls FROM pg_roles WHERE rolname = 'context_approval'`).Scan(&super, &createrole, &createdb, &bypass)
	if super || createrole || createdb || bypass {
		t.Fatal("context_approval has admin attributes")
	}
	// The mirror: nobody but context_approval can approve with a passkey or a tap.
	for _, role := range loginRoles {
		for _, fn := range []string{"outbox.outbox_approve_passkey(uuid, text, text, bytea, bigint)", "outbox.outbox_approve_card_tap(uuid, text, text)"} {
			var has bool
			_ = e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, fn).Scan(&has)
			if has != (role == "context_approval") {
				t.Errorf("%s EXECUTE on %s = %v", role, fn, has)
			}
		}
	}
}
