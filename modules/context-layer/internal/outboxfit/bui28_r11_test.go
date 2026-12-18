package outboxfit

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/store"
)

// BUI-28 r11 (Security Reviewer SA-RPT-127, migration 061): approve_with_owner_words accepts
// risk classes A, B and F. the owner, primary bot chat t547u, 11 Dec 2026 21:20 GMT. Nothing here
// sends anything (no provider). D6 tests at the SQL level; the MCP level is in
// internal/mcp/bui28_r11_test.go.

func (e *env) r11Approve(t *testing.T, d store.OutboxDraft, pos int64) store.OwnerWordsResult {
	t.Helper()
	ev := nextEvidence(pos)
	r, err := e.mcp.ApproveOwnerWords(ctx(t), d.ID, d.ContentSHA256, ashOwnerActor, ev, ev.Timestamp)
	if err != nil {
		t.Fatalf("approve owner words: %v", err)
	}
	return r
}

func (e *env) r11ApprovedDetail(t *testing.T, draftID string) (class string, detail map[string]any) {
	t.Helper()
	var raw string
	if err := e.admin.Pool.QueryRow(ctx(t),
		`SELECT risk_class, detail::text FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'approved'`,
		draftID).Scan(&class, &raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(raw), &detail); err != nil {
		t.Fatal(err)
	}
	return class, detail
}

// D1/D6: a class B draft approves via owner words, sits out the 120 s hold, and the
// claim then returns it for sending (it is not cancelled class_a_only).
func TestBUI28R11_ClassBOwnerWordsApprovesAndClaims(t *testing.T) {
	e, _ := bui28Env(t)
	d := e.ashDraft(t, "B", "email_new")
	if ok, err := e.mcp.SetDraftWarnings(ctx(t), d.ID, ashOwnerActor, []string{"recipient_not_known"}); err != nil || !ok {
		t.Fatalf("set warnings: %v %v", ok, err)
	}
	r := e.r11Approve(t, d, 4700)
	if !r.OK || r.Code != "ok" || r.State != "approved" || r.HoldUntil == nil {
		t.Fatalf("class B approve: %+v", r)
	}
	if r.RiskClass != "B" || r.Channel != "email" || !r.WarningsRecorded || strings.Join(r.Warnings, ",") != "recipient_not_known" ||
		!strings.Contains(string(r.Target), bui28Friend) {
		t.Fatalf("class B approve result: %+v", r)
	}
	// Under BUI-33 / 067 owner_words has zero hold, so claim returns it immediately.
	c := e.bui28Claim(t)
	if c.Code != "ok" || c.ID != d.ID || c.RiskClass != "B" {
		t.Fatalf("class B immediate claim: %+v, want ok", c)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'approval_consumed' AND detail->>'method' = 'owner_words'`, d.ID); n != 1 {
		t.Fatalf("approval_consumed events = %d, want 1", n)
	}
	// D5: the approved event records the class (a column) and the warnings.
	class, det := e.r11ApprovedDetail(t, d.ID)
	if class != "B" || det["warnings"] != "recorded" || det["warning_1"] != "recipient_not_known" || det["method"] != "owner_words" {
		t.Fatalf("approved event: class %s detail %v", class, det)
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
	if ver, err := e.retention.AuditVerify(ctx(t), nil); err != nil || !ver.OK {
		t.Fatalf("audit verify: %+v %v", ver, err)
	}
}

// D1: classes E and G stay refused with class_a_only and nothing changes.
func TestBUI28R11_ClassEAndGStayRefused(t *testing.T) {
	e, _ := bui28Env(t)
	for i, tc := range []struct{ class, kind string }{{"E", "email_forward"}, {"E", "email_reply_all"}, {"G", "email_new"}} {
		d := e.ashDraft(t, tc.class, tc.kind)
		r := e.r11Approve(t, d, int64(4710+i))
		if r.OK || r.Code != "class_a_only" || r.RiskClass != tc.class {
			t.Errorf("class %s (%s): %+v, want class_a_only", tc.class, tc.kind, r)
		}
		if n := e.count(t, `SELECT count(*) FROM outbox.approvals WHERE draft_id = $1::uuid`, d.ID); n != 0 {
			t.Errorf("class %s wrote %d approvals", tc.class, n)
		}
		if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE id = $1::uuid AND state = 'draft'`, d.ID); n != 1 {
			t.Errorf("class %s draft left draft state", tc.class)
		}
		if can, err := e.mcp.CancelDraft(ctx(t), d.ID, ashOwnerActor); err != nil || !can.OK {
			t.Fatalf("cancel: %+v %v", can, err)
		}
	}
}

// D1: the R card stays class A/F only. A card request for class B is refused, and a
// card-tap approval of class B (seeded directly, as no function writes one) is still
// cancelled class_a_only at claim. Only owner_words lets a class B row through.
func TestBUI28R11_CardTapOfClassBStillRefusedAndCancelled(t *testing.T) {
	e, appr := bui28Env(t)
	d := e.bui28Draft(t, "B", "email_new", bui28Friend)
	if req, _ := e.bui28Tap(t, appr, d); req.OK || req.Code != "class_a_only" {
		t.Fatalf("R request for class B: %+v, want class_a_only", req)
	}
	// A pending R request seeded directly: the tap itself refuses class B.
	seq++
	nh, lh := fmt.Sprintf("%064x", seq), fmt.Sprintf("%063x4", seq)
	var reqID string
	if err := e.admin.Pool.QueryRow(ctx(t), `INSERT INTO outbox.approval_requests (draft_id, draft_digest, content_hash, nonce_hash, link_hash, method, requested_by, expires_at)
		SELECT id, content_sha256, content_sha256, $2, $3, 'R', 'grokbot-drafter', now() + interval '10 minutes'
		FROM outbox.items WHERE id = $1::uuid RETURNING id::text`, d.ID, nh, lh).Scan(&reqID); err != nil {
		t.Fatal(err)
	}
	if tap, err := appr.ApproveCardTap(ctx(t), reqID, nh, d.ContentSHA256); err != nil || tap.OK || tap.Code != "class_a_only" {
		t.Fatalf("card tap of class B: %+v %v, want class_a_only", tap, err)
	}
	// A card-tap approval row for class B (as if written by an older function): the claim cancels it.
	e.replica(t,
		`UPDATE outbox.approval_requests SET state = 'approved', decided_at = now() WHERE id = '`+reqID+`'::uuid`,
		`INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash, credential_ref, evidence_type, auth_method, approval_channel, sign_count, hold_until)
		 SELECT r.id, r.draft_id, r.draft_digest, r.content_hash, r.nonce_hash, NULL, 'R', 'card_tap', 'grok_app_link', 0, now() - interval '1 second'
		 FROM outbox.approval_requests r WHERE r.id = '`+reqID+`'::uuid`,
		`UPDATE outbox.items SET state = 'approved', approved_by = 'owner_card', approval_path = 'owner_card', approved_at = now(), approved_expires_at = now() + interval '1 hour' WHERE id = '`+d.ID+`'::uuid`)
	if c := e.bui28Claim(t); c.Code != "class_a_only" {
		t.Fatalf("claim of card-tapped class B: %+v, want class_a_only", c)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE id = $1::uuid AND state = 'cancelled' AND result_code = 'class_a_only'`, d.ID); n != 1 {
		t.Fatal("card-tapped class B row not cancelled class_a_only")
	}
	// An owner_words approval row on a class G draft (seeded directly) is cancelled too: the
	// claim's exception is class B only.
	g := e.ashDraft(t, "G", "email_new")
	seq++
	gnh, glh := fmt.Sprintf("%064x", seq), fmt.Sprintf("%063x5", seq)
	e.replica(t,
		`INSERT INTO outbox.approval_requests (draft_id, draft_digest, content_hash, nonce_hash, link_hash, method, requested_by, expires_at, state, decided_at)
		 SELECT id, content_sha256, content_sha256, '`+gnh+`', '`+glh+`', 'R', 'primary-bot-drafter', now() + interval '10 minutes', 'approved', now()
		 FROM outbox.items WHERE id = '`+g.ID+`'::uuid`,
		`INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash, credential_ref, evidence_type, auth_method, approval_channel, sign_count, hold_until, owner_words)
		 SELECT r.id, r.draft_id, r.draft_digest, r.content_hash, r.nonce_hash, NULL, 'R', 'owner_words', 'ash_chat', 0, now() - interval '1 second',
		        '{"ash_position": 4799, "timestamp": "2026-12-11T21:20:00Z", "exact_words": "yes"}'::jsonb
		 FROM outbox.approval_requests r WHERE r.nonce_hash = '`+gnh+`'`,
		`UPDATE outbox.items SET state = 'approved', approved_by = 'owner_words', approval_path = 'owner_card', approved_at = now(), approved_expires_at = now() + interval '1 hour' WHERE id = '`+g.ID+`'::uuid`)
	if c := e.bui28Claim(t); c.Code != "class_a_only" {
		t.Fatalf("claim of owner_words class G: %+v, want class_a_only", c)
	}
}

// D3: one approval per ash_position, whatever the class.
func TestBUI28R11_ReplayRefusedForClassB(t *testing.T) {
	e, _ := bui28Env(t)
	a := e.ashDraft(t, "A", "email_new")
	if r := e.r11Approve(t, a, 4720); !r.OK {
		t.Fatalf("class A approve: %+v", r)
	}
	b := e.ashDraft(t, "B", "email_new")
	if r := e.r11Approve(t, b, 4720); r.OK || r.Code != "words_reused" {
		t.Fatalf("class B with a used ash_position: %+v, want words_reused", r)
	}
	if r := e.r11Approve(t, b, 4721); !r.OK {
		t.Fatalf("class B with a fresh ash_position: %+v", r)
	}
	if r := e.r11Approve(t, b, 4722); r.OK || r.Code != "not_draft" {
		t.Fatalf("second approval of the same draft: %+v, want not_draft", r)
	}
}

// D3/D6: r_daily_cap (5 a Europe/London day) is shared across classes and paths: two
// class A card taps plus three class B owner-words approvals reach it, and the next
// owner-words approval (any class) and the next card request are refused.
func TestBUI28R11_DailyCapSharedAcrossClassesAndPaths(t *testing.T) {
	e, appr := bui28Env(t)
	for i := 0; i < 2; i++ {
		d := e.bui28Draft(t, "A", "email_new", bui28Friend)
		if _, tap := e.bui28Tap(t, appr, d); !tap.OK {
			t.Fatalf("card tap %d: %+v", i, tap)
		}
	}
	for i := 0; i < 3; i++ {
		d := e.ashDraft(t, "B", "email_new")
		if r := e.r11Approve(t, d, int64(4730+i)); !r.OK {
			t.Fatalf("owner words B %d: %+v", i, r)
		}
	}
	for i, class := range []string{"B", "A"} {
		d := e.ashDraft(t, class, "email_new")
		if r := e.r11Approve(t, d, int64(4740+i)); r.OK || r.Code != "r_daily_cap" {
			t.Fatalf("6th approval (class %s): %+v, want r_daily_cap", class, r)
		}
		if can, err := e.mcp.CancelDraft(ctx(t), d.ID, ashOwnerActor); err != nil || !can.OK {
			t.Fatalf("cancel: %+v %v", can, err)
		}
	}
	d := e.bui28Draft(t, "A", "email_new", bui28Friend)
	if req, _ := e.bui28Tap(t, appr, d); req.OK || req.Code != "r_daily_cap" {
		t.Fatalf("card request after 2 taps + 3 owner words: %+v, want r_daily_cap", req)
	}
}

// D5: warnings are recorded once at draft creation; a draft with none says 'none' and a
// draft whose warnings were never recorded (created before 061) says 'unrecorded'.
func TestBUI28R11_WarningsRecordedOnceAndUnrecordedForOldDrafts(t *testing.T) {
	e, _ := bui28Env(t)

	// Old draft (no warnings recorded): 'unrecorded'.
	old := e.ashDraft(t, "B", "email_new")
	r := e.r11Approve(t, old, 4750)
	if !r.OK || r.WarningsRecorded || r.Warnings != nil {
		t.Fatalf("unrecorded draft: %+v", r)
	}
	if class, det := e.r11ApprovedDetail(t, old.ID); class != "B" || det["warnings"] != "unrecorded" || det["warning_1"] != nil {
		t.Fatalf("unrecorded detail: %s %v", class, det)
	}

	// No warnings: 'none'.
	none := e.ashDraft(t, "A", "email_new")
	if ok, err := e.mcp.SetDraftWarnings(ctx(t), none.ID, ashOwnerActor, nil); err != nil || !ok {
		t.Fatalf("set empty warnings: %v %v", ok, err)
	}
	r = e.r11Approve(t, none, 4751)
	if !r.OK || !r.WarningsRecorded || len(r.Warnings) != 0 {
		t.Fatalf("none draft: %+v", r)
	}
	if class, det := e.r11ApprovedDetail(t, none.ID); class != "A" || det["warnings"] != "none" {
		t.Fatalf("none detail: %s %v", class, det)
	}

	// Two codes, separate keys (no comma in an audit value).
	two := e.ashDraft(t, "B", "email_reply")
	if ok, err := e.mcp.SetDraftWarnings(ctx(t), two.ID, ashOwnerActor, []string{"recipient_not_known", "source_headers_unavailable"}); err != nil || !ok {
		t.Fatalf("set warnings: %v %v", ok, err)
	}
	// Write-once: a second set is a no-op, another client cannot set it, and a direct update is refused.
	if ok, err := e.mcp.SetDraftWarnings(ctx(t), two.ID, ashOwnerActor, nil); err != nil || ok {
		t.Fatalf("second set: %v %v, want false", ok, err)
	}
	other := e.bui28Draft(t, "B", "email_new", bui28Friend)
	if ok, err := e.mcp.SetDraftWarnings(ctx(t), other.ID, ashOwnerActor, nil); err != nil || ok {
		t.Fatalf("set on another client's draft: %v %v, want false", ok, err)
	}
	if _, err := e.mcp.SetDraftWarnings(ctx(t), other.ID, "grokbot-drafter", []string{"Bad,Code"}); err == nil {
		t.Fatal("malformed warnings accepted")
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.items SET warnings = '' WHERE id = $1::uuid`, two.ID); err == nil ||
		!strings.Contains(err.Error(), "immutable_column") {
		t.Fatalf("direct warnings update: %v, want immutable_column", err)
	}
	r = e.r11Approve(t, two, 4752)
	if !r.OK || strings.Join(r.Warnings, ",") != "recipient_not_known,source_headers_unavailable" {
		t.Fatalf("two-code draft: %+v", r)
	}
	if class, det := e.r11ApprovedDetail(t, two.ID); class != "B" || det["warnings"] != "recorded" ||
		det["warning_1"] != "recipient_not_known" || det["warning_2"] != "source_headers_unavailable" {
		t.Fatalf("two-code detail: %s %v", class, det)
	}
	// The detail still carries no body, address or words.
	for _, id := range []string{old.ID, none.ID, two.ID} {
		var raw string
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT detail::text FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'approved'`, id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{bodySentinel, bui28Friend, ownerWordsSentinel} {
			if strings.Contains(raw, secret) {
				t.Errorf("approved detail leaked %q", secret)
			}
		}
	}
}

// D3: everything else is 060/064's: the class_a gate is still required open for every class,
// the R gate, the kill switch and words_at window still refuse a class B draft.
func TestBUI28R11_ClassBKeepsEveryOtherCheck(t *testing.T) {
	e, _ := bui28Env(t)
	d := e.ashDraft(t, "B", "email_new")
	if _, err := e.owner.ClassAGateSet(ctx(t), false, "owner_cli", "test_close"); err != nil {
		t.Fatal(err)
	}
	if r := e.r11Approve(t, d, 4760); r.OK || r.Code != "class_a_gate_closed" {
		t.Errorf("gate closed: %+v", r)
	}
	if _, err := e.owner.ClassAGateSet(ctx(t), true, "owner_cli", "test_reopen"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.owner.RGateSet(ctx(t), false, "", "owner_cli"); err != nil {
		t.Fatal(err)
	}
	if r := e.r11Approve(t, d, 4761); r.OK || r.Code != "r_not_enabled" {
		t.Errorf("R gate closed: %+v", r)
	}
	if _, err := e.owner.RGateSet(ctx(t), true, "test fixture reopen", "owner_cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.retention.ControlDisable(ctx(t), "email", "context_retention", "test_off"); err != nil {
		t.Fatal(err)
	}
	if r := e.r11Approve(t, d, 4762); r.OK || r.Code != "channel_disabled" {
		t.Errorf("channel disabled: %+v", r)
	}
	e.enable(t, "email")
	ev := nextEvidence(4763)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), d.ID, d.ContentSHA256, ashOwnerActor, ev, "2026-01-01T00:00:00Z"); err != nil || r.OK || r.Code != "words_at_too_old" {
		t.Errorf("words_at too old: %+v %v", r, err)
	}
	ev2 := nextEvidence(4764)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), d.ID, bui28Hex(64, 'e'), ashOwnerActor, ev2, ev2.Timestamp); err != nil || r.OK || r.Code != "hash_mismatch" {
		t.Errorf("wrong hash: %+v %v", r, err)
	}
	if r := e.r11Approve(t, d, 4765); !r.OK {
		t.Fatalf("finally: %+v", r)
	}
}
