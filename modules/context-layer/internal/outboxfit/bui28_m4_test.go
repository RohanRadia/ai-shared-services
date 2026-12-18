package outboxfit

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

// BUI-28 review 114-r2 (Security Reviewer SA-RPT-118 s5.2 M3, M4 and s5.3 R3). M3: migration 058 switches
// the token approval path off in the database before it ends the window. M4: migration 059 adds
// outbox.notice_policy (not required, the owner t336u), makes the claim's notice parts conditional on
// it, and retires the notice that had stayed queued since 2 Dec.

func readMigration(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// section returns the text of a migration from the line holding from up to (not including) to.
func section(t *testing.T, sql, from, to string) string {
	t.Helper()
	i := strings.Index(sql, from)
	j := strings.Index(sql, to)
	if i < 0 || j < i {
		t.Fatalf("section %q..%q not found", from, to)
	}
	return sql[i:j]
}

// asOwner runs sql as the migrator under SET LOCAL ROLE context_outbox_owner in one transaction
// (the migrate job's privileges) and returns its error.
func (e *env) asOwner(t *testing.T, sql string) error {
	t.Helper()
	tx, err := e.migrator.Pool.Begin(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx(t), "SET LOCAL ROLE context_outbox_owner;\n"+sql); err != nil {
		return err
	}
	return tx.Commit(ctx(t))
}

// --- M3 ------------------------------------------------------------------------------------------

// (ii)/(iii): after 058 no login role can run outbox_approve_token (context_mcp gets permission
// denied and nothing moves), nor the self-chat approve/reject functions (R3 (b)), checked over
// every login role in the cluster, not only the known ones.
func TestBUI28M3_NoLoginRoleCanApproveByTokenOrSelfChat(t *testing.T) {
	e := setup(t)
	e.enable(t, "email")
	for _, fn := range []string{
		"outbox.outbox_approve_token(uuid, text, text)",
		"outbox.outbox_approve_selfchat(uuid, text, text, text, boolean, boolean, integer, integer, text, uuid, timestamptz)",
		"outbox.outbox_reject_selfchat(uuid, text, text, text, boolean, boolean, integer, integer, text, uuid, timestamptz)",
	} {
		var who string
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT coalesce(string_agg(rolname, ','), '') FROM pg_roles
			WHERE rolcanlogin AND NOT rolsuper AND has_function_privilege(oid, $1::regprocedure, 'EXECUTE')`, fn).Scan(&who); err != nil {
			t.Fatal(err)
		}
		if who != "" {
			t.Errorf("%s is executable by %s", fn, who)
		}
	}
	d := e.draft(t, "grokbot-drafter", "email", "email_new", "A")
	audit := e.count(t, `SELECT count(*) FROM send_audit.events`)
	if _, err := e.mcp.ApproveToken(ctx(t), d.ID, d.ContentSHA256, "owner-approver"); err == nil || !strings.Contains(err.Error(), "42501") {
		t.Fatalf("context_mcp ran outbox_approve_token: %v", err)
	}
	if s := e.state(t, d.ID); s != "draft" {
		t.Fatalf("state %s", s)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events`); n != audit {
		t.Fatalf("audit rows %d -> %d", audit, n)
	}
}

// (ii): a token-approved, still claimable row stops 058 (approve_token_row_live) before the
// window can end, and while the window stands such a row is refused at claim. 058's step 0
// re-run on a clean database passes and leaves the revoke in place.
func TestBUI28M3_LiveTokenApprovedRowStops058(t *testing.T) {
	e := setup(t)
	testutil.EnforceTestWindow(t, e.admin)
	e.enable(t, "email")
	step0 := section(t, read058(t), "-- 0. BUI28-M3", "-- 1. The record of the end")
	if err := e.asOwner(t, step0); err != nil {
		t.Fatalf("058 step 0 on a clean database: %v", err)
	}
	// Forge the pre-058 world: the token path granted for one call (as the superuser can).
	d := e.draft(t, "grokbot-drafter", "email", "email_new", "A")
	if r, err := testutil.ApproveTokenForTest(t, e.mcp, d.ID, d.ContentSHA256, "owner-approver"); err != nil || !r.OK {
		t.Fatalf("forged token approval: %+v %v", r, err)
	}
	if err := e.asOwner(t, step0); err == nil || !strings.Contains(err.Error(), "approve_token_row_live") {
		t.Fatalf("058 step 0 with a live owner_token row: %v", err)
	}
	if !e.windowEnforced(t) {
		t.Fatal("the window ended")
	}
	if c := e.bui28Claim(t); c.Code == "ok" {
		t.Fatalf("owner_token row claimed while the window stands: %+v", c)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE provider_id IS NOT NULL AND id = $1::uuid`, d.ID); n != 0 {
		t.Fatal("the owner_token row was claimed")
	}
	// The assertion also catches a leftover grant.
	e.replica(t, `GRANT EXECUTE ON FUNCTION outbox.outbox_approve_token(uuid, text, text) TO context_dispatcher`)
	t.Cleanup(func() {
		e.replica(t, `REVOKE EXECUTE ON FUNCTION outbox.outbox_approve_token(uuid, text, text) FROM context_dispatcher`)
	})
	noRevokeOfDispatcher := strings.Replace(step0, "FROM PUBLIC, context_mcp;", "FROM PUBLIC;", 1)
	if err := e.asOwner(t, noRevokeOfDispatcher); err == nil || !strings.Contains(err.Error(), "approve_token_still_executable: context_dispatcher") {
		t.Fatalf("058 assertion with a leftover grant: %v", err)
	}
}

func (e *env) windowEnforced(t *testing.T) bool {
	t.Helper()
	on, err := e.dispatcher.TestWindowEnforced(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	return on
}

// --- M4 ------------------------------------------------------------------------------------------

const bui28M4Verified = "Context Owner, primary bot chat question card 11 Dec 2026 10:27:23 GMT: Yes, send without the notice (BUI-28 M4, SA-RPT-118 s8; background t336u 2 Dec 14:47:10 GMT)"

// Policy not required (059's seed, the reset's state): two tapped drafts both claim, one after
// the other, with no superuser notice drain; no notice is queued; the retention checks stay clean.
func TestBUI28M4_TwoTappedDraftsClaimWithoutANotice(t *testing.T) {
	e, appr := bui28Env(t)
	if on, _, err := e.approvalPolicy(t); err != nil || on {
		t.Fatalf("policy required=%v %v, want false", on, err)
	}
	a := e.bui28Draft(t, "A", "email_new", bui28Friend)
	b := e.bui28Draft(t, "A", "email_new", bui28Friend)
	if _, tap := e.bui28Tap(t, appr, a); !tap.OK {
		t.Fatalf("tap a: %+v", tap)
	}
	if _, tap := e.bui28Tap(t, appr, b); !tap.OK {
		t.Fatalf("tap b: %+v", tap)
	}
	e.bui28PastHold(t, a.ID)
	e.bui28PastHold(t, b.ID)
	if c := e.bui28Claim(t); c.Code != "ok" || c.ID != a.ID {
		t.Fatalf("first claim %+v", c)
	}
	if c := e.bui28Claim(t); c.Code != "ok" || c.ID != b.ID {
		t.Fatalf("second claim %+v (no notice gate when not required)", c)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.send_notices`); n != 0 {
		t.Fatalf("%d notices queued", n)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE event = 'approval_consumed' AND detail->>'notice' = 'not_required'`); n != 2 {
		t.Fatalf("approval_consumed notice=not_required = %d, want 2", n)
	}
	orph, err := e.retention.ApprovalOrphans(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	for k, n := range orph {
		if n != 0 {
			t.Errorf("orphan %s = %d", k, n)
		}
	}
	if n, err := e.retention.NoticeBacklog(ctx(t)); err != nil || n != 0 {
		t.Fatalf("backlog %d %v", n, err)
	}
	// The hold mechanism in outbox_claim still applies when a row carries a future hold_until (BUI-33 / 067 gives card_tap 0 s hold).
	c3 := e.bui28Draft(t, "A", "email_new", bui28Friend)
	if _, tap := e.bui28Tap(t, appr, c3); !tap.OK {
		t.Fatalf("tap c: %+v", tap)
	}
	e.replica(t, `UPDATE outbox.approvals SET hold_until = now() + interval '10 seconds' WHERE draft_id = '`+c3.ID+`'::uuid`)
	if c := e.bui28Claim(t); c.Code != "none" {
		t.Fatalf("inside the hold: %+v", c)
	}
}

func (e *env) approvalPolicy(t *testing.T) (required bool, changed string, err error) {
	t.Helper()
	ap := testutil.OpenRole(t, "context_approval", 1)
	err = ap.Pool.QueryRow(ctx(t), `SELECT required, coalesce(changed_at::text, '') FROM outbox.outbox_notice_policy_get()`).Scan(&required, &changed)
	return
}

// Policy required: the gate is exactly 055's. The first R claim queues a notice, the second is
// notice_unsent while it is queued (and housekeeping's backlog sees it once stale), and a drained
// notice lets the second through. Here the drain IS the subject.
func TestBUI28M4_RequiredIsThe055Gate(t *testing.T) {
	e, appr := bui28Env(t)
	testutil.RequireNoticeForTest(t, e.admin)
	a := e.bui28Draft(t, "A", "email_new", bui28Friend)
	b := e.bui28Draft(t, "A", "email_new", bui28Friend)
	if _, tap := e.bui28Tap(t, appr, a); !tap.OK {
		t.Fatal("tap a")
	}
	if _, tap := e.bui28Tap(t, appr, b); !tap.OK {
		t.Fatal("tap b")
	}
	e.bui28PastHold(t, a.ID)
	e.bui28PastHold(t, b.ID)
	if c := e.bui28Claim(t); c.Code != "ok" || c.ID != a.ID {
		t.Fatalf("first claim %+v", c)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.send_notices WHERE state = 'queued' AND draft_id = $1::uuid`, a.ID); n != 1 {
		t.Fatalf("queued notices %d, want 1", n)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE event = 'approval_consumed' AND detail ? 'notice'`); n != 0 {
		t.Fatal("a required claim marked its audit detail")
	}
	if c := e.bui28Claim(t); c.Code != "notice_unsent" {
		t.Fatalf("second claim %q, want notice_unsent", c.Code)
	}
	e.replica(t, `UPDATE outbox.send_notices SET queued_at = now() - interval '1 hour'`)
	if n, err := e.retention.NoticeBacklog(ctx(t)); err != nil || n != 1 {
		t.Fatalf("backlog %d %v, want 1", n, err)
	}
	e.replica(t, `UPDATE outbox.send_notices SET state = 'unconfirmed', sent_at = now() WHERE state = 'queued'`)
	if c := e.bui28Claim(t); c.Code != "ok" || c.ID != b.ID {
		t.Fatalf("after the drain %+v", c)
	}
}

// The live state: a notice queued since 2 Dec (required then) blocks every card send. 059's
// retirement records it as retired (never deleted), audits it with codes only, and the next
// tapped draft claims; the stale alert goes quiet. A retired row cannot move again.
func TestBUI28M4_StaleQueuedNoticeIsRetiredAndStopsBlocking(t *testing.T) {
	e, appr := bui28Env(t)
	testutil.RequireNoticeForTest(t, e.admin)
	old := e.bui28Draft(t, "A", "email_new", bui28Friend)
	if _, tap := e.bui28Tap(t, appr, old); !tap.OK {
		t.Fatal("tap old")
	}
	e.bui28PastHold(t, old.ID)
	if c := e.bui28Claim(t); c.Code != "ok" {
		t.Fatalf("old claim %+v", c)
	}
	e.replica(t, `UPDATE outbox.send_notices SET queued_at = now() - interval '9 days'`)
	next := e.bui28Draft(t, "A", "email_new", bui28Friend)
	if _, tap := e.bui28Tap(t, appr, next); !tap.OK {
		t.Fatal("tap next")
	}
	e.bui28PastHold(t, next.ID)
	if c := e.bui28Claim(t); c.Code != "notice_unsent" {
		t.Fatalf("blocked claim %q, want notice_unsent", c.Code)
	}
	// 059: the seed (not required) and the retirement block, as the migrate job runs them.
	e.replica(t, `UPDATE outbox.notice_policy SET required = false`)
	audit := e.count(t, `SELECT count(*) FROM send_audit.events`)
	retire := section(t, readMigration(t, "059_notice_policy.sql"), "DO $$\nDECLARE\n  n record;", "-- 4. Claim")
	if err := e.asOwner(t, retire); err != nil {
		t.Fatalf("059 retirement: %v", err)
	}
	var state, code string
	var retiredAt, sentAt *string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT state, retired_code, retired_at::text, sent_at::text FROM outbox.send_notices WHERE draft_id = $1::uuid`, old.ID).
		Scan(&state, &code, &retiredAt, &sentAt); err != nil {
		t.Fatal(err)
	}
	if state != "retired" || code != "bui28_notice_disabled" || retiredAt == nil || sentAt != nil {
		t.Fatalf("notice %s %s %v %v", state, code, retiredAt, sentAt)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE event = 'notice_retired' AND draft_id = $1::uuid
	                    AND detail->>'code' = 'bui28_notice_disabled' AND actor = 'migration'`, old.ID); n != 1 {
		t.Fatalf("notice_retired events %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE event = 'approval_gate' AND detail->>'gate' = 'notice_policy'
	                    AND detail->>'required' = 'false' AND detail->>'reason' = 'bui28_notice_disabled'`); n != 1 {
		t.Fatal("policy audit event missing")
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events`); n != audit+2 {
		t.Fatalf("audit rows %d -> %d, want +2", audit, n)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE detail::text LIKE '%@%'`); n != 0 {
		t.Fatal("an address reached the audit detail")
	}
	var ok bool
	if err := e.retention.Pool.QueryRow(ctx(t), `SELECT ok FROM outbox.outbox_audit_verify()`).Scan(&ok); err != nil || !ok {
		t.Fatalf("chain verify: %v %v", ok, err)
	}
	if n, err := e.retention.NoticeBacklog(ctx(t)); err != nil || n != 0 {
		t.Fatalf("backlog %d %v after retirement", n, err)
	}
	if c := e.bui28Claim(t); c.Code != "ok" || c.ID != next.ID {
		t.Fatalf("claim after retirement %+v", c)
	}
	orph, err := e.retention.ApprovalOrphans(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	for k, n := range orph {
		if n != 0 {
			t.Errorf("orphan %s = %d", k, n)
		}
	}
	// Retired is terminal and the row stays (record, never delete).
	for _, q := range []string{
		`UPDATE outbox.send_notices SET state = 'queued', retired_code = NULL, retired_at = NULL WHERE state = 'retired'`,
		`UPDATE outbox.send_notices SET state = 'unconfirmed', sent_at = now() WHERE state = 'retired'`,
		`DELETE FROM outbox.send_notices`,
	} {
		if _, err := e.admin.Pool.Exec(ctx(t), q); err == nil {
			t.Errorf("%q succeeded", q)
		}
	}
	// A queued row cannot be retired without its reason and time, with another reason, or with a
	// sent time; and sent/unconfirmed never carry a retirement.
	if _, err := e.admin.Pool.Exec(ctx(t), `INSERT INTO outbox.send_notices (draft_id, channel, hash_prefix) VALUES ($1::uuid, 'email', 'abcdef12')`, next.ID); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE outbox.send_notices SET state = 'retired' WHERE state = 'queued'`,
		`UPDATE outbox.send_notices SET state = 'retired', retired_code = 'other', retired_at = now() WHERE state = 'queued'`,
		`UPDATE outbox.send_notices SET state = 'retired', retired_code = 'bui28_notice_disabled', retired_at = now(), sent_at = now() WHERE state = 'queued'`,
		`UPDATE outbox.send_notices SET state = 'unconfirmed', sent_at = now(), retired_code = 'bui28_notice_disabled', retired_at = now() WHERE state = 'queued'`,
	} {
		if _, err := e.admin.Pool.Exec(ctx(t), q); err == nil {
			t.Errorf("%q succeeded", q)
		}
	}
}

// The policy tables are guarded like 046's test window: nobody updates, deletes or truncates
// them (not the superuser, not the owner role); no login role has a table privilege; the seed
// quotes t336u; a missing row reads as required (fail closed).
func TestBUI28M4_PolicyIsGuardedSeededAndFailsClosed(t *testing.T) {
	e := setup(t)
	var vb, actor string
	var req bool
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT required, verified_by, actor FROM outbox.notice_policy_changes ORDER BY id LIMIT 1`).Scan(&req, &vb, &actor); err != nil {
		t.Fatal(err)
	}
	if req || vb != bui28M4Verified || actor != "migration" || len(vb) > 200 {
		t.Fatalf("seed %v %q %q", req, vb, actor)
	}
	if !strings.Contains(readMigration(t, "059_notice_policy.sql"), "'"+bui28M4Verified+"'") {
		t.Fatal("059 does not record the owner's 11 Dec 10:27:23 GMT words verbatim")
	}
	for _, q := range []string{
		`UPDATE outbox.notice_policy SET required = true`,
		`DELETE FROM outbox.notice_policy`,
		`TRUNCATE outbox.notice_policy`,
		`UPDATE outbox.notice_policy_changes SET verified_by = 'someone else'`,
		`DELETE FROM outbox.notice_policy_changes`,
		`TRUNCATE outbox.notice_policy_changes`,
	} {
		for _, asOwner := range []bool{false, true} {
			tx, err := e.admin.Pool.Begin(ctx(t))
			if err != nil {
				t.Fatal(err)
			}
			if asOwner {
				if _, err := tx.Exec(ctx(t), `SET LOCAL ROLE context_outbox_owner`); err != nil {
					t.Fatal(err)
				}
			}
			_, err = tx.Exec(ctx(t), q)
			_ = tx.Rollback(context.Background())
			if err == nil || !strings.Contains(err.Error(), "notice_policy_immutable") {
				t.Errorf("%q (owner=%v): %v", q, asOwner, err)
			}
		}
	}
	for _, role := range loginRoles {
		for _, tbl := range []string{"outbox.notice_policy", "outbox.notice_policy_changes"} {
			if n := e.count(t, `SELECT count(*) FROM unnest(ARRAY['SELECT','INSERT','UPDATE','DELETE','TRUNCATE','REFERENCES','TRIGGER']) p
			                    WHERE has_table_privilege($1, $2, p)`, role, tbl); n != 0 {
				t.Errorf("%s has %d privileges on %s", role, n, tbl)
			}
		}
	}
	e.replica(t, `DELETE FROM outbox.notice_policy`)
	t.Cleanup(func() {
		e.replica(t, `INSERT INTO outbox.notice_policy (singleton, required) VALUES (true, false) ON CONFLICT DO NOTHING`)
	})
	if on, _, err := e.approvalPolicy(t); err != nil || !on {
		t.Fatalf("missing row: required=%v %v, want true", on, err)
	}
}

// 059's claim is 055's body with only the notice parts changed: the allowed edits below, applied
// to 055's text, give 059's text byte for byte. When v_notice is true each edited predicate is
// 055's predicate (an extra "AND true"), the INSERT runs as before, and the audit detail gets
// '{}' appended (no change).
func TestBUI28M4_ClaimIs055ExceptTheNoticeParts(t *testing.T) {
	claimOf := func(sql string) string {
		a := strings.Index(sql, "CREATE OR REPLACE FUNCTION outbox.outbox_claim(p_channel text")
		if a < 0 {
			t.Fatal("claim not found")
		}
		b := strings.Index(sql[a:], "\n$$;")
		return sql[a : a+b+4]
	}
	c055 := claimOf(readMigration(t, "055_ms08c_attachments.sql"))
	c059 := claimOf(readMigration(t, "059_notice_policy.sql"))
	edits := [][2]string{
		{"  v_slot smallint;\nBEGIN\n", "  v_slot smallint;\n  v_notice boolean;\nBEGIN\n"},
		{"    RETURN;\n  END IF;\n  SELECT i.* INTO v FROM outbox.items i", "    RETURN;\n  END IF;\n  v_notice := outbox._notice_required();\n  SELECT i.* INTO v FROM outbox.items i"},
		{"AND NOT (i.approval_path = 'owner_card' AND EXISTS (SELECT 1 FROM outbox.send_notices q WHERE q.state = 'queued'))",
			"AND NOT (i.approval_path = 'owner_card' AND v_notice AND EXISTS (SELECT 1 FROM outbox.send_notices q WHERE q.state = 'queued'))"},
		{"    IF EXISTS (SELECT 1 FROM outbox.send_notices q WHERE q.state = 'queued')\n", "    IF v_notice AND EXISTS (SELECT 1 FROM outbox.send_notices q WHERE q.state = 'queued')\n"},
		{"    IF ap.evidence_type = 'R' THEN\n      INSERT INTO outbox.send_notices", "    IF ap.evidence_type = 'R' AND v_notice THEN\n      INSERT INTO outbox.send_notices"},
		{"'chash', pg_catalog.left(ap.content_hash, 16)));",
			"'chash', pg_catalog.left(ap.content_hash, 16))\n" +
				"                                    || CASE WHEN ap.evidence_type = 'R' AND NOT v_notice\n" +
				"                                            THEN pg_catalog.jsonb_build_object('notice', 'not_required')\n" +
				"                                            ELSE '{}'::jsonb END);"},
	}
	want := c055
	for _, ed := range edits {
		if strings.Count(want, ed[0]) != 1 {
			t.Fatalf("055 does not contain exactly one %q", ed[0])
		}
		want = strings.Replace(want, ed[0], ed[1], 1)
	}
	if want != c059 {
		t.Fatalf("059's claim differs from 055's beyond the notice parts:\n--- want\n%s\n--- got\n%s", want, c059)
	}
	// 061 (BUI-28 r11, SA-RPT-127) replaced it with 059's body plus exactly one
	// change: the class B owner_words arm of the class_a_only check.
	c061 := claimOf(readMigration(t, "061_owner_words_any_class.sql"))
	want061 := strings.Replace(c059,
		"      WHEN ap.evidence_type = 'R' AND v.risk_class NOT IN ('A', 'F') THEN 'class_a_only'\n",
		"      -- 061 (BUI-28 r11, SA-RPT-127 D1): a class B row passes only on the owner's own words (owner_words);\n"+
			"      -- a card tap or passkey approval of class B (or any R approval of E/G) is still class_a_only.\n"+
			"      WHEN ap.evidence_type = 'R' AND v.risk_class NOT IN ('A', 'F')\n"+
			"           AND NOT (v.risk_class = 'B' AND ap.auth_method = 'owner_words') THEN 'class_a_only'\n", 1)
	if want061 == c059 || want061 != c061 {
		t.Fatalf("061's claim differs from 059's beyond the owner_words class B arm:\n--- want\n%s\n--- got\n%s", want061, c061)
	}
	// 062 (BUI-28 r11b, Security Reviewer ruling b) dropped and recreated it with 061's body plus
	// exactly: two result columns (approved_by, auth_method), the owner's-own-chat checks
	// (recipient_is_self unless owner_words), and nothing else.
	c062 := claim062(t)
	if want := r11bClaimFrom061(t, c061); want != c062 {
		t.Fatalf("062's claim differs from 061's beyond the owner_self parts:\n--- want\n%s\n--- got\n%s", want, c062)
	}
	// 063 (BUI-28 r12, SA-RPT-128 C1) replaced it with 062's body plus exactly one arm: a
	// passkey (evidence P) approval of any class but A or F is class_a_only.
	c063 := claimOf(readMigration(t, "063_passkey_class_b_claim.sql"))
	r11Comment := "      -- 061 (BUI-28 r11, SA-RPT-127 D1): a class B row passes only on the owner's own words (owner_words);\n"
	want063 := strings.Replace(c062, "CREATE FUNCTION outbox.outbox_claim(", "CREATE OR REPLACE FUNCTION outbox.outbox_claim(", 1)
	if strings.Count(want063, r11Comment) != 1 {
		t.Fatal("062 does not contain exactly one owner_words class B arm")
	}
	want063 = strings.Replace(want063, r11Comment,
		"      -- 063 (BUI-28 r12, SA-RPT-128 C1): a passkey (evidence P) approval is class A / F only.\n"+
			"      WHEN ap.evidence_type = 'P' AND v.risk_class NOT IN ('A', 'F') THEN 'class_a_only'\n"+r11Comment, 1)
	if want063 != c063 {
		t.Fatalf("063's claim differs from 062's beyond the passkey class arm:\n--- want\n%s\n--- got\n%s", want063, c063)
	}
	// The live function is the latest text (063; no later migration replaced it).
	var def string
	e := setup(t)
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT prosrc FROM pg_proc WHERE oid = 'outbox.outbox_claim(text, text, integer)'::regprocedure`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c063, strings.TrimSpace(def)) {
		t.Fatal("the live outbox_claim is not 063's body")
	}
}
