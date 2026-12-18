package outboxfit

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/internal/testwindow"
)

// BUI-28 (migration 058): the end of the Round 84 / t422u test window. Every database the tests
// open has already applied 058; to see "before" and "after" in one test, the test puts the window
// back to its 046 state (testutil.EnforceTestWindow) and then runs 058's own end block again, as
// context_migrator, exactly as the migrate job would. Nothing here sends anything (no provider).

const bui28Verified = "Context Owner, primary bot chat question card 11 Dec 2026 08:53 GMT: Yes, remove the test-only limit (BUI-28, SA-RPT-117 s7)"

// A recipient that was never on the allowlist (and never will be: example.invalid).
const bui28Friend = "friend@example.invalid"

func read058(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/058_test_window_end.sql")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// end058 runs 058's end block (everything after the table DDL), as the migrator under
// SET LOCAL ROLE context_outbox_owner, in one transaction: the migrate job's privileges.
func (e *env) end058(t *testing.T) {
	t.Helper()
	sql := read058(t)
	i := strings.Index(sql, "-- 2. End the window")
	j := strings.LastIndex(sql, "RESET ROLE;")
	if i < 0 || j < i {
		t.Fatal("058 end block not found")
	}
	tx, err := e.migrator.Pool.Begin(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx(t), "SET LOCAL ROLE context_outbox_owner;\n"+sql[i:j]); err != nil {
		t.Fatalf("058 end block: %v", err)
	}
	if err := tx.Commit(ctx(t)); err != nil {
		t.Fatal(err)
	}
}

// bui28Env: email on, class A gate open, R gate open, an approval-service pool.
func bui28Env(t *testing.T) (*env, *store.Store) {
	t.Helper()
	e := setup(t)
	e.enable(t, "email")
	if _, err := e.owner.RGateSet(ctx(t), true, "test fixture bui28, not an owner acceptance", "owner_cli"); err != nil {
		t.Fatal(err)
	}
	return e, testutil.OpenRole(t, "context_approval", 2)
}

func (e *env) bui28Draft(t *testing.T, class, kind string, to ...string) store.OutboxDraft {
	t.Helper()
	seq++
	mode := map[string]string{"email_new": "new", "email_reply": "reply", "email_reply_all": "reply_all", "email_forward": "forward"}[kind]
	target, _ := json.Marshal(map[string]any{"mode": mode, "from": "owner@example.invalid", "to": to, "cc": []string{}})
	payload, _ := json.Marshal(map[string]any{"subject": fmt.Sprintf("bui28 %d", seq), "body_text": bodySentinel})
	d, err := e.mcp.CreateDraft(ctx(t), "grokbot-drafter", fmt.Sprintf("bui28-%d", seq), "email", kind, class, target, payload, nil)
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	return d
}

func bui28Hex(n int, c byte) string { return strings.Repeat(string(c), n) }

// tap: an R request by the drafting client, then the card tap (context_approval). Returns the
// request result and the tap result.
func (e *env) bui28Tap(t *testing.T, appr *store.Store, d store.OutboxDraft) (store.ApprovalRequest, store.CardTapResult) {
	t.Helper()
	seq++
	nh := fmt.Sprintf("%064x", seq)
	lh := fmt.Sprintf("%063x1", seq)
	req, err := e.mcp.ApprovalRequestCreate(ctx(t), d.ID, "grokbot-drafter", d.ContentSHA256, nh, lh, "R", 15*time.Minute)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if !req.OK {
		return req, store.CardTapResult{}
	}
	tap, err := appr.ApproveCardTap(ctx(t), req.ID, nh, d.ContentSHA256)
	if err != nil {
		t.Fatalf("tap: %v", err)
	}
	return req, tap
}

// pastHold ends the 120 s hold of a draft's approval. It no longer drains notices (114-r2): with
// migration 059's policy (not required, the reset's state) the claim queues none and waits for
// none, which is what these tests now show; TestBUI28M4_RequiredIsThe055Gate drains on purpose.
func (e *env) bui28PastHold(t *testing.T, draftID string) {
	t.Helper()
	e.replica(t, `UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE draft_id = '`+draftID+`'::uuid`)
}

func (e *env) bui28Claim(t *testing.T) store.OutboxClaimRow {
	t.Helper()
	seq++
	c, err := e.dispatcher.OutboxClaim(ctx(t), "email", fmt.Sprintf("<bui28-%08d@example.invalid>", seq), 5*time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	return c
}

// (a) Before 058 a tapped class A draft to a recipient off the allowlist is cancelled at claim
// (not_allowlisted), and a second allowlisted draft with no free slot is test_slot_missing. After
// 058 the same shape is claimable, but only once it has its own R card tap: an untapped draft
// stays unclaimed.
func TestBUI28_A_WindowEndLetsOnlyATappedClassADraftThrough(t *testing.T) {
	e, appr := bui28Env(t)
	testutil.EnforceTestWindow(t, e.admin)

	before := e.bui28Draft(t, "A", "email_new", bui28Friend)
	if _, tap := e.bui28Tap(t, appr, before); !tap.OK {
		t.Fatalf("tap before 058: %+v", tap)
	}
	e.bui28PastHold(t, before.ID)
	if c := e.bui28Claim(t); c.Code != "not_allowlisted" {
		t.Fatalf("before 058: claim %q, want not_allowlisted", c.Code)
	}
	if s := e.state(t, before.ID); s != "cancelled" {
		t.Fatalf("before 058: state %s, want cancelled", s)
	}
	// The allowlisted address: the first draft binds slot 2, a second identical-shape draft has none.
	g1 := e.bui28Draft(t, "A", "email_new", r84Gmail)
	g2 := e.bui28Draft(t, "A", "email_new", r84Gmail)
	if e.slotDraft(t, 2) != g1.ID {
		t.Fatal("slot 2 is not bound to the first Gmail draft")
	}
	if _, tap := e.bui28Tap(t, appr, g2); !tap.OK {
		t.Fatalf("tap g2: %+v", tap)
	}
	e.bui28PastHold(t, g2.ID)
	if c := e.bui28Claim(t); c.Code != "test_slot_missing" {
		t.Fatalf("before 058: unslotted claim %q, want test_slot_missing", c.Code)
	}
	if ok, _ := e.dispatcher.TestWindowEnforced(ctx(t)); !ok {
		t.Fatal("window not enforced before 058")
	}
	if testwindow.Email(ctx(t), e.dispatcher, json.RawMessage(`{"to":["`+bui28Friend+`"]}`)) {
		t.Fatal("Go check passed a non-allowlisted address while enforced")
	}

	e.end058(t)

	if ok, err := e.dispatcher.TestWindowEnforced(ctx(t)); err != nil || ok {
		t.Fatalf("after 058 enforced = %v %v", ok, err)
	}
	// The dispatchers' own Go check now passes any recipient (the SQL claim decides).
	if !testwindow.Email(ctx(t), e.dispatcher, json.RawMessage(`{"to":["`+bui28Friend+`"]}`)) {
		t.Fatal("Go check still refuses after 058")
	}
	// Untapped: a draft is never claimable.
	untapped := e.bui28Draft(t, "A", "email_new", bui28Friend)
	if c := e.bui28Claim(t); c.Code != "none" {
		t.Fatalf("untapped: claim %q, want none", c.Code)
	}
	if s := e.state(t, untapped.ID); s != "draft" {
		t.Fatalf("untapped: state %s", s)
	}
	// Tapped: claimable once the hold has passed, consuming exactly that approval.
	after := e.bui28Draft(t, "A", "email_new", bui28Friend)
	if _, tap := e.bui28Tap(t, appr, after); !tap.OK {
		t.Fatalf("tap after 058: %+v", tap)
	}
	e.bui28PastHold(t, after.ID)
	c := e.bui28Claim(t)
	if c.Code != "ok" || c.ID != after.ID {
		t.Fatalf("after 058: claim %+v, want ok for the tapped draft", c)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.approvals WHERE draft_id = $1::uuid AND consumed_at IS NOT NULL AND evidence_type = 'R'`, after.ID); n != 1 {
		t.Fatalf("consumed R approvals = %d", n)
	}
	// 059 (BUI-28 M4): the notice is not required, so the claim queues none and says so.
	if n := e.count(t, `SELECT count(*) FROM outbox.send_notices WHERE draft_id = $1::uuid`, after.ID); n != 0 {
		t.Fatalf("notice rows = %d, want 0 (notice not required)", n)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'approval_consumed'
	                    AND detail->>'notice' = 'not_required'`, after.ID); n != 1 {
		t.Fatalf("approval_consumed with notice=not_required = %d", n)
	}
	if s := e.state(t, untapped.ID); s != "draft" {
		t.Fatalf("untapped draft moved to %s", s)
	}
	// No slot is consumed after the window ends; the audit carries no address.
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots WHERE consumed_at IS NOT NULL`); n != 0 {
		t.Fatalf("%d slots consumed", n)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE detail::text LIKE '%@%'`); n != 0 {
		t.Fatal("an address reached the audit detail")
	}
}

// (b) After 058, class B, E and G drafts still cannot be approved by the card (request or tap) or
// the token path, and a forged R approval on such a row is cancelled at claim (class_a_only).
func TestBUI28_B_ClassBEGStayUnapprovableAndUnsendable(t *testing.T) {
	e, appr := bui28Env(t)
	testutil.EnforceTestWindow(t, e.admin)
	e.end058(t)
	for _, tc := range []struct{ class, kind string }{{"B", "email_new"}, {"E", "email_forward"}, {"G", "email_new"}} {
		d := e.bui28Draft(t, tc.class, tc.kind, bui28Friend)
		if req, _ := e.bui28Tap(t, appr, d); req.OK || req.Code != "class_a_only" {
			t.Errorf("class %s: R request %+v, want class_a_only", tc.class, req)
		}
		// The token path is gone for context_mcp (058, BUI-28 M3): permission denied.
		if _, err := e.mcp.ApproveToken(ctx(t), d.ID, d.ContentSHA256, "owner-approver"); err == nil || !strings.Contains(err.Error(), "42501") {
			t.Errorf("class %s: token approve %v, want permission denied", tc.class, err)
		}
		// A request row that exists anyway (inserted as the superuser) cannot be tapped.
		var reqID string
		seq++
		nh, lh := fmt.Sprintf("%063x7", seq), fmt.Sprintf("%063x8", seq)
		if err := e.admin.Pool.QueryRow(ctx(t), `INSERT INTO outbox.approval_requests (draft_id, draft_digest, content_hash, nonce_hash, link_hash, method, requested_by, expires_at)
			SELECT i.id, i.content_sha256, i.content_sha256, $2, $3, 'R', 'grokbot-drafter', now() + interval '10 minutes'
			FROM outbox.items i WHERE i.id = $1::uuid RETURNING id::text`, d.ID, nh, lh).Scan(&reqID); err != nil {
			t.Fatalf("insert request: %v", err)
		}
		tap, err := appr.ApproveCardTap(ctx(t), reqID, nh, d.ContentSHA256)
		if err != nil || tap.OK || tap.Code != "class_a_only" {
			t.Errorf("class %s: tap %+v %v, want class_a_only", tc.class, tap, err)
		}
		if s := e.state(t, d.ID); s != "draft" {
			t.Errorf("class %s: state %s, want draft", tc.class, s)
		}
		// Forge the approval (superuser, triggers off) and the claim still refuses it.
		e.replica(t,
			`UPDATE outbox.approval_requests SET state = 'approved', decided_at = now() WHERE id = '`+reqID+`'::uuid`,
			`INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash, credential_ref,
			   evidence_type, auth_method, approval_channel, sign_count, hold_until)
			 SELECT r.id, r.draft_id, r.draft_digest, r.content_hash, r.nonce_hash, NULL, 'R', 'card_tap', 'grok_app_link', 0, now() - interval '1 second'
			 FROM outbox.approval_requests r WHERE r.id = '`+reqID+`'::uuid`,
			`UPDATE outbox.items SET state = 'approved', approved_by = 'card_tap', approval_path = 'owner_card',
			   approved_at = now(), approved_expires_at = now() + interval '1 hour' WHERE id = '`+d.ID+`'::uuid`)
		if c := e.bui28Claim(t); c.Code != "class_a_only" {
			t.Errorf("class %s: forged claim %q, want class_a_only", tc.class, c.Code)
		}
		if s := e.state(t, d.ID); s != "cancelled" {
			t.Errorf("class %s: forged row state %s, want cancelled", tc.class, s)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE provider_id IS NOT NULL`); n != 0 {
		t.Fatalf("%d rows were claimed", n)
	}
}

// (c) After 058: the 120 s hold, the kill switch, the content-hash binding and r_daily_cap (at
// request, tap and claim) all still apply.
func TestBUI28_C_HoldKillSwitchHashAndDailyCapStillApply(t *testing.T) {
	e, appr := bui28Env(t)
	testutil.EnforceTestWindow(t, e.admin)
	e.end058(t)

	// Hold: card_tap has zero hold since BUI-33 / 067, and outbox_claim still blocks when hold_until is in the future.
	d := e.bui28Draft(t, "A", "email_new", bui28Friend)
	if _, tap := e.bui28Tap(t, appr, d); !tap.OK || tap.HoldUntil == nil || time.Until(*tap.HoldUntil) > 5*time.Second || time.Until(*tap.HoldUntil) < -30*time.Second {
		t.Fatalf("tap: %+v", tap)
	}
	e.replica(t, `UPDATE outbox.approvals SET hold_until = now() + interval '10 seconds' WHERE draft_id = '`+d.ID+`'::uuid`)
	if c := e.bui28Claim(t); c.Code != "none" {
		t.Fatalf("inside hold: claim %q, want none", c.Code)
	}
	// Kill switch: disabled channel -> no claim, row untouched; a card tap is refused too.
	e.bui28PastHold(t, d.ID)
	if _, err := e.retention.ControlDisable(ctx(t), "email", "context_retention", "bui28_test"); err != nil {
		t.Fatal(err)
	}
	if c := e.bui28Claim(t); c.Code != "channel_disabled" {
		t.Fatalf("disabled: claim %q, want channel_disabled", c.Code)
	}
	if s := e.state(t, d.ID); s != "approved" {
		t.Fatalf("disabled: state %s", s)
	}
	e.enable(t, "email")
	// Hash binding: a row changed after the tap is cancelled at claim.
	e.replica(t, `UPDATE outbox.items SET payload = jsonb_set(payload, '{subject}', '"changed"') WHERE id = '`+d.ID+`'::uuid`)
	if c := e.bui28Claim(t); c.Code != "hash_mismatch" {
		t.Fatalf("changed row: claim %q, want hash_mismatch", c.Code)
	}
	if s := e.state(t, d.ID); s != "cancelled" {
		t.Fatalf("changed row: state %s", s)
	}
	// A tap must name the draft's own hash.
	h := e.bui28Draft(t, "A", "email_new", bui28Friend)
	seq++
	nh := fmt.Sprintf("%064x", seq)
	req, err := e.mcp.ApprovalRequestCreate(ctx(t), h.ID, "grokbot-drafter", h.ContentSHA256, nh, bui28Hex(64, '9'), "R", 15*time.Minute)
	if err != nil || !req.OK {
		t.Fatalf("request: %+v %v", req, err)
	}
	if tap, err := appr.ApproveCardTap(ctx(t), req.ID, nh, bui28Hex(64, 'f')); err != nil || tap.OK || tap.Code != "hash_mismatch" {
		t.Fatalf("tap with another hash: %+v %v", tap, err)
	}
	e.exec(t, `UPDATE outbox.approval_requests SET state = 'superseded', decided_at = now() WHERE id = $1::uuid`, req.ID)

	// r_daily_cap (5): start the day clean so the rows above do not count.
	e.replica(t, `UPDATE outbox.approval_requests SET created_at = created_at - interval '2 days', expires_at = expires_at - interval '2 days', decided_at = decided_at - interval '2 days'`,
		`UPDATE outbox.approvals SET approved_at = approved_at - interval '2 days', hold_until = hold_until - interval '2 days', consumed_at = consumed_at - interval '2 days'`)
	// Five tapped sends go out.
	for i := 0; i < 5; i++ {
		s := e.bui28Draft(t, "A", "email_new", bui28Friend)
		if _, tap := e.bui28Tap(t, appr, s); !tap.OK {
			t.Fatalf("send %d tap: %+v", i, tap)
		}
		e.bui28PastHold(t, s.ID)
		if c := e.bui28Claim(t); c.Code != "ok" {
			t.Fatalf("send %d claim %q", i, c.Code)
		}
		// Keep the hourly/daily email send caps out of the way (they are not what this checks).
		e.replica(t, `UPDATE outbox.items SET claimed_at = now() - interval '2 days' WHERE id = '`+s.ID+`'::uuid`)
	}
	// The sixth request of the London day is refused at request time.
	sixth := e.bui28Draft(t, "A", "email_new", bui28Friend)
	if req, _ := e.bui28Tap(t, appr, sixth); req.OK || req.Code != "r_daily_cap" {
		t.Fatalf("sixth request %+v, want r_daily_cap", req)
	}
	// Move the five requests and approvals (not their consumption) to an earlier day: request and
	// tap pass, and the claim's own count of today's consumed R approvals refuses the sixth send.
	e.replica(t, `UPDATE outbox.approval_requests SET created_at = created_at - interval '2 days', expires_at = expires_at - interval '2 days', decided_at = decided_at - interval '2 days'`,
		`UPDATE outbox.approvals SET approved_at = approved_at - interval '2 days', hold_until = hold_until - interval '2 days'`)
	if _, tap := e.bui28Tap(t, appr, sixth); !tap.OK {
		t.Fatalf("sixth tap: %+v", tap)
	}
	e.bui28PastHold(t, sixth.ID)
	if c := e.bui28Claim(t); c.Code != "r_daily_cap" {
		t.Fatalf("sixth claim %q, want r_daily_cap", c.Code)
	}
	if s := e.state(t, sixth.ID); s != "cancelled" {
		t.Fatalf("sixth state %s", s)
	}
	// The limits are the 046 values, untouched.
	if n := e.count(t, `SELECT value FROM outbox.limits WHERE name = 'r_daily_cap'`); n != 5 {
		t.Fatalf("r_daily_cap %d", n)
	}
	if n := e.count(t, `SELECT value FROM outbox.limits WHERE name = 'r_hold_seconds'`); n != 120 {
		t.Fatalf("r_hold_seconds %d", n)
	}
}

// (d) 058 ends the window exactly once with the owner's words, and the guards still refuse UPDATE,
// DELETE and TRUNCATE on outbox.test_window and the new outbox.test_window_ends for everyone.
func TestBUI28_D_EndIsRecordedOnceAndGuardsHold(t *testing.T) {
	e := setup(t)
	testutil.EnforceTestWindow(t, e.admin)
	audit := e.count(t, `SELECT count(*) FROM send_audit.events`)
	untouched := e.r86Untouched(t)
	controls := e.r86Controls(t)

	e.end058(t)

	var enforced bool
	var changed time.Time
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT enforced, changed_at FROM outbox.test_window WHERE singleton`).Scan(&enforced, &changed); err != nil {
		t.Fatal(err)
	}
	if enforced || time.Since(changed) > time.Minute {
		t.Fatalf("window enforced=%v changed_at=%v", enforced, changed)
	}
	var vb, actor string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT verified_by, actor FROM outbox.test_window_ends`).Scan(&vb, &actor); err != nil {
		t.Fatal(err)
	}
	if vb != bui28Verified || actor != "migration" {
		t.Fatalf("end row %q %q", vb, actor)
	}
	if len(bui28Verified) > 200 || strings.ContainsAny(bui28Verified, "\r\n") {
		t.Fatal("verified_by shape")
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE event = 'approval_gate' AND actor = 'migration'
	                    AND detail->>'gate' = 'test_window' AND detail->>'enforced' = 'false' AND detail->>'reason' = 'bui28_window_end'
	                    AND draft_id IS NULL AND channel IS NULL`); n != 1 {
		t.Fatalf("end audit events = %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events`); n != audit+1 {
		t.Fatalf("audit rows %d -> %d", audit, n)
	}
	var ok bool
	if err := e.retention.Pool.QueryRow(ctx(t), `SELECT ok FROM outbox.outbox_audit_verify()`).Scan(&ok); err != nil || !ok {
		t.Fatalf("chain verify after 058: %v %v", ok, err)
	}
	// Nothing else moved: gates, R gate, limits, notices, approvals, allowlist, slots, class A
	// opens, channel rows.
	if after := e.r86Untouched(t); after != untouched {
		t.Fatalf("state changed: %s -> %s", untouched, after)
	}
	if c := e.r86Controls(t); c != controls {
		t.Fatalf("controls changed: %s -> %s", controls, c)
	}

	// Idempotent: a second run writes nothing.
	e.end058(t)
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_ends`); n != 1 {
		t.Fatalf("end rows after a rerun = %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events`); n != audit+1 {
		t.Fatalf("audit rows after a rerun = %d", n)
	}

	// The guards: enabled, and refusing for the superuser and for the table owner role.
	if n := e.count(t, `SELECT count(*) FROM pg_trigger WHERE tgrelid IN ('outbox.test_window'::regclass, 'outbox.test_window_ends'::regclass)
	                    AND NOT tgisinternal AND tgenabled = 'O'`); n != 4 {
		t.Fatalf("enabled guard triggers = %d, want 4", n)
	}
	for _, q := range []string{
		`UPDATE outbox.test_window SET enforced = true`,
		`UPDATE outbox.test_window SET changed_at = now()`,
		`DELETE FROM outbox.test_window`,
		`TRUNCATE outbox.test_window`,
		`UPDATE outbox.test_window_ends SET verified_by = 'someone else'`,
		`DELETE FROM outbox.test_window_ends`,
		`TRUNCATE outbox.test_window_ends`,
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
			if err == nil || !strings.Contains(err.Error(), "test_window_immutable") {
				t.Errorf("%q (owner=%v): %v, want test_window_immutable", q, asOwner, err)
			}
		}
	}
	// No login role has any privilege on the new table.
	for _, role := range []string{"context_mcp", "context_dispatcher", "context_writer", "context_processor", "context_retention",
		"context_owner", "context_migrator", "context_notes", "context_approval"} {
		if n := e.count(t, `SELECT count(*) FROM unnest(ARRAY['SELECT','INSERT','UPDATE','DELETE','TRUNCATE','REFERENCES','TRIGGER']) p
		                    WHERE has_table_privilege($1, 'outbox.test_window_ends', p)`, role); n != 0 {
			t.Errorf("%s has %d privileges on outbox.test_window_ends", role, n)
		}
	}
	if !e.stillEnded(t) {
		t.Fatal("window re-enforced")
	}
}

func (e *env) stillEnded(t *testing.T) bool {
	t.Helper()
	return e.count(t, `SELECT count(*) FROM outbox.test_window WHERE NOT enforced`) == 1
}

// A missing window row (which 046 reads as enforced) is ended by inserting it as not enforced.
func TestBUI28_D_MissingRowIsEndedToo(t *testing.T) {
	e := setup(t)
	e.replica(t, `DELETE FROM outbox.test_window`)
	t.Cleanup(func() {
		e.replica(t, `INSERT INTO outbox.test_window (singleton, enforced) VALUES (true, false) ON CONFLICT DO NOTHING`)
	})
	if on, _ := e.dispatcher.TestWindowEnforced(ctx(t)); !on {
		t.Fatal("a missing row must read as enforced")
	}
	e.end058(t)
	if !e.stillEnded(t) {
		t.Fatal("missing row not ended")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_ends WHERE verified_by = $1`, bui28Verified); n != 1 {
		t.Fatalf("end rows %d", n)
	}
}

// (e) After 058 the 047 migrate hook refuses (window_not_enforced) and writes nothing, as does the
// 046 class A open hook while the gate is closed. Re-enabling is the owner CLI only.
func TestBUI28_E_ChannelEnableHookRefusesAfterTheEnd(t *testing.T) {
	e := setup(t)
	testutil.EnforceTestWindow(t, e.admin)
	e.end058(t)
	audit := e.count(t, `SELECT count(*) FROM send_audit.events`)
	untouched := e.r86Untouched(t)
	for _, st := range []*store.Store{e.migrator, e.owner} {
		ok, reason, err := st.ControlEnableAllowlist(ctx(t), "context_migrator", r84Verified)
		if err != nil || ok || reason != "window_not_enforced" {
			t.Fatalf("047 after 058: %v %s %v", ok, reason, err)
		}
	}
	if c := e.r86Controls(t); c != "email:false,whatsapp:false" {
		t.Fatalf("controls %s", c)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.channel_enable_opens`); n != 0 {
		t.Fatalf("channel_enable_opens %d", n)
	}
	// 046's class A open hook, with the gate closed, refuses the same way.
	if _, err := e.owner.ClassAGateSet(ctx(t), false, "owner_cli", "bui28_test"); err != nil {
		t.Fatal(err)
	}
	audit = e.count(t, `SELECT count(*) FROM send_audit.events`)
	untouched = e.r86Untouched(t)
	if ok, reason, err := e.migrator.ClassAGateOpenAllowlist(ctx(t), "context_migrator", r84Verified); err != nil || ok || reason != "window_not_enforced" {
		t.Fatalf("class A open after 058: %v %s %v", ok, reason, err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.class_a_gate_opens`); n != 0 {
		t.Fatalf("class_a_gate_opens %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events`); n != audit {
		t.Fatalf("audit rows %d -> %d", audit, n)
	}
	if after := e.r86Untouched(t); after != untouched {
		t.Fatalf("state changed: %s -> %s", untouched, after)
	}
	// The owner path still works (the reviewed general enable, not a hook).
	e.enable(t, "whatsapp")
	if c := e.r86Controls(t); c != "email:false,whatsapp:true" {
		t.Fatalf("owner enable: %s", c)
	}
}

// (f) The file's shape: it writes only the window row, its own table, one end row and one audit
// event; no grant, function, limit, gate, control, allowlist or slot change; the owner's words verbatim.
func TestBUI28_F_MigrationShape(t *testing.T) {
	sql := read058(t)
	var code []string
	for _, l := range strings.Split(sql, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "--") {
			code = append(code, l)
		}
	}
	body := strings.Join(code, "\n")
	for _, banned := range []string{"GRANT ", "CREATE FUNCTION", "CREATE OR REPLACE FUNCTION", "outbox.limits", "policy_gates",
		"outbox.control", "test_allowlist", "test_window_slots", "approval_method_gates", "outbox_claim", "selfchat",
		"session_replication_role", "DROP ", "metadata"} {
		if strings.Contains(body, banned) {
			t.Errorf("058 code contains %q", banned)
		}
	}
	if strings.Count(body, "REVOKE ") != 2 || !strings.Contains(body, "REVOKE EXECUTE ON FUNCTION outbox.outbox_approve_token(uuid, text, text) FROM PUBLIC, context_mcp;") {
		t.Error("058 must revoke outbox_approve_token from PUBLIC and context_mcp (BUI-28 M3), and revoke nothing else")
	}
	if !strings.Contains(body, "'"+bui28Verified+"'") {
		t.Error("058 does not record the owner's words verbatim")
	}
	if strings.Count(body, "DISABLE TRIGGER test_window_no_update") != 1 || strings.Count(body, "ENABLE TRIGGER test_window_no_update") != 1 {
		t.Error("058 must disable and re-enable the 046 update guard exactly once")
	}
	writes := regexp.MustCompile(`(?m)^\s*(UPDATE|INSERT INTO|DELETE FROM)\s+(\S+)`)
	for _, m := range writes.FindAllStringSubmatch(body, -1) {
		switch m[2] {
		case "outbox.test_window", "outbox.test_window_ends":
		default:
			t.Errorf("058 writes %s", m[2])
		}
	}
	for _, want := range []string{"R1 ", "R2 ", "R3 ", "R4 ", "M3 FIXED HERE", "059", "test_allowlist_open", "047", "owner CLI"} {
		if !strings.Contains(sql, want) {
			t.Errorf("058 header does not mention %q", want)
		}
	}
}
