package outboxfit

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"strings"
	"testing"
	"time"
)

// AC2: the legal-transition table is enforced by a trigger under the grants,
// for every ordered pair of states.
func TestAC2_LegalTransitionTableEnforcedForEveryPair(t *testing.T) {
	e := setup(t)
	states := []string{"draft", "approved", "sending", "sent", "unknown", "failed", "cancelled", "expired"}
	legal := map[string]bool{}
	for _, p := range [][2]string{
		{"draft", "approved"}, {"draft", "cancelled"}, {"draft", "expired"},
		{"approved", "sending"}, {"approved", "expired"}, {"approved", "cancelled"},
		{"sending", "sent"}, {"sending", "unknown"}, {"sending", "failed"},
		{"unknown", "sent"}, {"unknown", "failed"},
	} {
		legal[p[0]+">"+p[1]] = true
	}
	n := 0
	for _, from := range states {
		for _, to := range states {
			n++
			id := fmt.Sprintf("00000000-0000-0000-0000-%012d", n)
			// Insert a row directly in state `from` (triggers bypassed), then try
			// the move with triggers live, as the table owner's superuser would.
			e.replica(t, fmt.Sprintf(`INSERT INTO outbox.items (id, channel, kind, state, created_by, idempotency_key, risk_class, target, payload, content_sha256, provider_id, expires_at)
				VALUES ('%s', 'email', 'email_new', '%s', 'grokbot-drafter', 'pair-%d', 'A', '{}', '{}', '%s', 'provider-id-%d', now() + interval '1 day')`,
				id, from, n, strings.Repeat("a", 64), n))
			_, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.items SET state = $2 WHERE id = $1::uuid`, id, to)
			switch {
			case from == to:
				if err != nil {
					t.Errorf("%s -> %s (no change) failed: %v", from, to, err)
				}
			case legal[from+">"+to] && err != nil:
				t.Errorf("%s -> %s is legal but raised: %v", from, to, err)
			case !legal[from+">"+to] && (err == nil || !strings.Contains(err.Error(), "illegal_transition")):
				t.Errorf("%s -> %s must raise illegal_transition, got %v", from, to, err)
			}
		}
	}
	// A row cannot be inserted in any state but draft; rows are never deleted.
	if _, err := e.admin.Pool.Exec(ctx(t), `INSERT INTO outbox.items (channel, kind, state, created_by, idempotency_key, risk_class, target, payload, content_sha256, provider_id, expires_at)
		VALUES ('email', 'email_new', 'approved', 'x', 'k', 'A', '{}', '{}', $1, 'p', now())`, strings.Repeat("b", 64)); err == nil {
		t.Error("inserted a non-draft row")
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `DELETE FROM outbox.items`); err == nil {
		t.Error("deleted outbox rows")
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `TRUNCATE outbox.items`); err == nil {
		t.Error("truncated outbox.items")
	}
	e.replica(t, `DELETE FROM outbox.items`)
	// Through the functions: moves out of order raise or are refused.
	e.enable(t, "email")
	d := e.draft(t, "grokbot-drafter", "email", "email_reply", "A")
	if err := e.dispatcher.MarkSent(ctx(t), d.ID, ""); code(err) != "illegal_transition" {
		t.Fatalf("mark_sent on a draft: %v", err)
	}
	e.approve(t, d)
	if r, err := testutil.ApproveTokenForTest(t, e.mcp, d.ID, d.ContentSHA256, "owner-approver"); err != nil || r.OK || r.Code != "not_draft" {
		t.Fatalf("second approve: %+v %v", r, err)
	}
	// Immutable columns.
	if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.items SET risk_class = 'B' WHERE id = $1::uuid`, d.ID); err == nil || !strings.Contains(err.Error(), "immutable_column") {
		t.Errorf("risk_class changed: %v", err)
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.items SET payload = '{"text":"other"}' WHERE id = $1::uuid`, d.ID); err == nil || !strings.Contains(err.Error(), "immutable_column") {
		t.Errorf("payload changed after create: %v", err)
	}
}

// AC7 / C-02 / C-07: the approval_path enum, no recipient_hash, no recipient_seen.
func TestAC7_ApprovalPathEnumAndNoRecipientColumns(t *testing.T) {
	e := setup(t)
	d := e.draft(t, "grokbot-drafter", "email", "email_reply", "A")
	for _, bad := range []string{"bot", "recipient_hash", "owner_cli", "grokbot-approver", ""} {
		if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.items SET approval_path = $2, approved_by = 'x' WHERE id = $1::uuid`, d.ID, bad); err == nil {
			t.Errorf("approval_path %q accepted", bad)
		}
	}
	var def string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = 'outbox.items'::regclass AND pg_get_constraintdef(oid) LIKE '%approval_path%owner_selfchat%'`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(def, "owner_selfchat") || !strings.Contains(def, "owner_token") || !strings.Contains(def, "owner_passkey") || !strings.Contains(def, "owner_card") || strings.Count(def, "'") != 8 {
		t.Fatalf("approval_path constraint: %s", def)
	}
	if n := e.count(t, `SELECT count(*) FROM information_schema.columns WHERE column_name ILIKE '%recipient%hash%' OR column_name ILIKE 'recipient_hash'`); n != 0 {
		t.Fatalf("%d recipient_hash columns exist", n)
	}
	if n := e.count(t, `SELECT count(*) FROM pg_class WHERE relname ILIKE '%recipient_seen%'`); n != 0 {
		t.Fatal("a recipient_seen relation exists")
	}
	rows, err := e.admin.Pool.Query(ctx(t), `SELECT column_name FROM information_schema.columns WHERE table_schema = 'send_audit' AND table_name = 'events' ORDER BY ordinal_position`)
	if err != nil {
		t.Fatal(err)
	}
	var cols []string
	for rows.Next() {
		var c string
		_ = rows.Scan(&c)
		cols = append(cols, c)
	}
	rows.Close()
	want := "id,at,draft_id,actor,actor_class,event,from_state,to_state,channel,risk_class,content_sha256,detail,prev_hash,row_hash"
	if strings.Join(cols, ",") != want {
		t.Fatalf("send_audit.events columns = %v", cols)
	}
}

// AC6: the token path rejects class >= B, a creator cannot approve its own
// draft, a DraftTools-style client and grokbot-approver get not_permitted from
// the token function, and self-chat can approve class B.
func TestAC6_FFMS14_TokenPathRejectsClassBAndNonApprovers(t *testing.T) {
	e := setup(t)
	testutil.GrantSelfChatForTest(t, e.admin) // 046 revoked it; the SQL evidence checks stay covered
	e.enable(t, "email")
	a := e.draft(t, "grokbot-drafter", "email", "email_reply", "A")
	b := e.draft(t, "grokbot-drafter", "email", "email_new", "B")
	for _, tc := range []struct {
		name, actor, id, sha, wantCode string
	}{
		{"drafter", "grokbot-drafter", a.ID, a.ContentSHA256, "not_permitted"},
		{"grokbot-approver", "grokbot-approver", a.ID, a.ContentSHA256, "not_permitted"},
		{"unknown client", "some-bot", a.ID, a.ContentSHA256, "not_permitted"},
		{"class B", "owner-approver", b.ID, b.ContentSHA256, "owner_approval_required"},
		{"wrong hash", "owner-approver", a.ID, strings.Repeat("0", 64), "hash_mismatch"},
	} {
		r, err := testutil.ApproveTokenForTest(t, e.mcp, tc.id, tc.sha, tc.actor)
		if err != nil || r.OK || r.Code != tc.wantCode {
			t.Errorf("%s: %+v %v, want %s", tc.name, r, err, tc.wantCode)
		}
	}
	if e.state(t, a.ID) != "draft" || e.state(t, b.ID) != "draft" {
		t.Fatal("a refused approval changed state")
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE event = 'policy_denied'`); n != 5 {
		t.Fatalf("policy_denied events = %d, want 5", n)
	}
	// A creator that is itself an approver name still cannot approve its own draft.
	e.exec(t, `INSERT INTO outbox.approver_names (name) VALUES ('self-approver')`)
	own := e.draft(t, "self-approver", "email", "email_reply", "A")
	if r, _ := testutil.ApproveTokenForTest(t, e.mcp, own.ID, own.ContentSHA256, "self-approver"); r.OK || r.Code != "not_permitted" {
		t.Fatalf("creator approved its own draft: %+v", r)
	}
	// Class A approves on the token path; class B on the self-chat path.
	if r, err := testutil.ApproveTokenForTest(t, e.mcp, a.ID, a.ContentSHA256, "owner-approver"); err != nil || !r.OK || r.State != "approved" || r.ApprovedExpires == nil {
		t.Fatalf("class A token approve: %+v %v", r, err)
	}
	if r, err := e.dispatcher.ApproveSelfChat(ctx(t), b.ID, b.ContentSHA256, e.evidence(t, b, "YES")); err != nil || !r.OK {
		t.Fatalf("class B selfchat approve: %+v %v", r, err)
	}
	var path1, path2 string
	_ = e.admin.Pool.QueryRow(ctx(t), `SELECT approval_path FROM outbox.items WHERE id = $1::uuid`, a.ID).Scan(&path1)
	_ = e.admin.Pool.QueryRow(ctx(t), `SELECT approval_path FROM outbox.items WHERE id = $1::uuid`, b.ID).Scan(&path2)
	if path1 != "owner_token" || path2 != "owner_selfchat" {
		t.Fatalf("approval paths %q %q", path1, path2)
	}
	// Class C is not approved: it cannot even be drafted. Neither can F/H/I yet.
	for _, class := range []string{"C", "F", "H", "I", "Z"} {
		_, err := e.mcp.CreateDraft(ctx(t), "grokbot-drafter", "cls-"+class, "whatsapp", "message", class, json.RawMessage(`{"to":"x"}`), json.RawMessage(`{"text":"y"}`), nil)
		if code(err) != "policy_blocked" {
			t.Errorf("class %s: %v", class, err)
		}
	}
}

// AC3 / FF-MS-05: every transition writes exactly one audit row, and the audit
// insert is in the same transaction as the state change (a failing audit
// insert rolls the transition back).
func TestAC3_EveryTransitionAuditedInSameTransaction(t *testing.T) {
	e := setup(t)
	e.enable(t, "email")
	before := e.count(t, `SELECT count(*) FROM send_audit.events`)
	d := e.draft(t, "grokbot-drafter", "email", "email_reply", "A")
	steps := []struct {
		name string
		do   func() error
		from string
		to   string
		ev   string
	}{
		{"approve", func() error { e.approve(t, d); return nil }, "draft", "approved", "approved"},
		{"claim", func() error {
			c, err := e.dispatcher.OutboxClaim(ctx(t), "email", "<msg-0001@example.invalid>", time.Minute)
			if err == nil && c.Code != "ok" {
				err = fmt.Errorf("claim code %s", c.Code)
			}
			return err
		}, "approved", "sending", "claimed"},
		{"unknown", func() error { return e.dispatcher.MarkUnknown(ctx(t), d.ID, "timeout") }, "sending", "unknown", "unknown"},
		{"sent", func() error {
			_, err := e.owner.Pool.Exec(ctx(t), `SELECT outbox.outbox_resolve_unknown($1::uuid, 'sent', 'sent_folder', 'owner_cli')`, d.ID)
			return err
		}, "unknown", "sent", "linked"},
	}
	n := e.count(t, `SELECT count(*) FROM send_audit.events`)
	if n != before+1 {
		t.Fatalf("create wrote %d audit rows", n-before)
	}
	for _, s := range steps {
		if err := s.do(); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		after := e.count(t, `SELECT count(*) FROM send_audit.events`)
		if after != n+1 {
			t.Fatalf("%s wrote %d audit rows, want exactly 1", s.name, after-n)
		}
		n = after
		var ev, from, to string
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT event, from_state, to_state FROM send_audit.events ORDER BY id DESC LIMIT 1`).Scan(&ev, &from, &to); err != nil {
			t.Fatal(err)
		}
		if ev != s.ev || from != s.from || to != s.to {
			t.Errorf("%s audit = %s %s>%s, want %s %s>%s", s.name, ev, from, to, s.ev, s.from, s.to)
		}
	}

	// Fault: a failing audit insert rolls the state change back.
	e.exec(t, `CREATE FUNCTION public.ms01_fail_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected audit failure'; END $$`)
	t.Cleanup(func() {
		_, _ = e.admin.Pool.Exec(context.Background(), `DROP TRIGGER IF EXISTS ms01_fail_audit ON send_audit.events`)
		_, _ = e.admin.Pool.Exec(context.Background(), `DROP FUNCTION IF EXISTS public.ms01_fail_audit()`)
	})
	d2 := e.draft(t, "grokbot-drafter", "email", "email_reply", "A")
	e.exec(t, `CREATE TRIGGER ms01_fail_audit BEFORE INSERT ON send_audit.events FOR EACH ROW EXECUTE FUNCTION public.ms01_fail_audit()`)
	if r, err := testutil.ApproveTokenForTest(t, e.mcp, d2.ID, d2.ContentSHA256, "owner-approver"); err == nil {
		t.Fatalf("approve succeeded with a failing audit insert: %+v", r)
	}
	if e.state(t, d2.ID) != "draft" {
		t.Fatalf("state = %s after a failed audit insert, want draft (rolled back)", e.state(t, d2.ID))
	}
	if _, err := e.mcp.CreateDraft(ctx(t), "grokbot-drafter", "fault-create", "email", "email_new", "A", json.RawMessage(`{"to":"x"}`), json.RawMessage(`{"text":"y"}`), nil); err == nil {
		t.Fatal("create succeeded with a failing audit insert")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE idempotency_key = 'fault-create'`); n != 0 {
		t.Fatal("the draft row survived a failed audit insert")
	}
	e.exec(t, `DROP TRIGGER ms01_fail_audit ON send_audit.events`)
	e.approve(t, d2)
}

// FF-MS-06: audit rows hold codes, ids and hashes only. No body, address, phone
// number or token from the draft reaches any audit row.
func TestFFMS06_AuditCarriesNoBodiesAddressesOrNumbers(t *testing.T) {
	e := setup(t)
	e.enable(t, "whatsapp")
	// chat_jid: the claim re-asks eligibility of the 1:1 chat's handle (MS-04).
	target, _ := json.Marshal(map[string]any{"jid": phoneSentinel + "@s.whatsapp.net", "chat_jid": phoneSentinel + "@s.whatsapp.net", "to": targetSentinel})
	payload, _ := json.Marshal(map[string]any{"text": bodySentinel})
	d, err := e.mcp.CreateDraft(ctx(t), "grokbot-drafter", "k1", "whatsapp", "message", "A", target, payload, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.approve(t, d)
	c, err := e.dispatcher.OutboxClaim(ctx(t), "whatsapp", "3EB0AAAA00000001", time.Minute)
	if err != nil || c.Code != "ok" {
		t.Fatal(c.Code, err)
	}
	_ = e.dispatcher.MarkFailed(ctx(t), c.ID, "provider_refused")
	_, _ = e.mcp.CancelDraft(ctx(t), d.ID, "grokbot-drafter") // refused, audited
	var all string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT string_agg(to_jsonb(e)::text, ' ') FROM send_audit.events e`).Scan(&all); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"MARKER", "hello there", "example.invalid", "7700900123", "whatsapp.net", "@"} {
		if strings.Contains(all, bad) {
			t.Errorf("audit rows contain %q: %s", bad, all)
		}
	}
	// The writer itself refuses detail that is not a short code.
	for _, detail := range []string{`{"body": "hello there"}`, `{"to": "a@b.invalid"}`, `{"x": {"nested": 1}}`, `{"x": ["a"]}`, `{"Bad Key": "x"}`, `[]`} {
		if _, err := e.admin.Pool.Exec(ctx(t), `SELECT send_audit.audit_append(NULL, 'system', 'system', 'kill_switch', NULL, NULL, NULL, NULL, NULL, $1::jsonb)`, detail); err == nil {
			t.Errorf("audit_append accepted detail %s", detail)
		}
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `SELECT send_audit.audit_append(NULL, 'Not A Name!', 'system', 'kill_switch', NULL, NULL, NULL, NULL, NULL)`); err == nil {
		t.Error("audit_append accepted a free-text actor")
	}
}
