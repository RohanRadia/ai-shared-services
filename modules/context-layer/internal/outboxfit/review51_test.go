package outboxfit

import (
	"github.com/example-org/ai-context-layer/internal/testutil"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
)

// Architect 51-r1 M1: outbox_mark_failed moves only a row that is `sending`.
// unknown -> failed belongs to the owner alone (outbox_resolve_unknown).
func TestR51_M1_MarkFailedOnlyFromSending(t *testing.T) {
	e := setup(t)
	e.enable(t, "email")

	// unknown: the dispatcher must not turn it into failed.
	u := e.claimSending(t, "email", "email_reply")
	if err := e.dispatcher.MarkUnknown(ctx(t), u.ID, "timeout"); err != nil {
		t.Fatal(err)
	}
	if err := e.dispatcher.MarkFailed(ctx(t), u.ID, "provider_refused"); code(err) != "illegal_transition" {
		t.Fatalf("dispatcher marked an unknown row failed: %v", err)
	}
	if e.state(t, u.ID) != "unknown" {
		t.Fatalf("state = %s", e.state(t, u.ID))
	}
	// approved and draft rows, and terminal rows, are refused too.
	dr := e.draft(t, "grokbot-drafter", "email", "email_reply", "A")
	if err := e.dispatcher.MarkFailed(ctx(t), dr.ID, "provider_refused"); code(err) != "illegal_transition" {
		t.Fatalf("draft: %v", err)
	}
	e.approve(t, dr)
	if err := e.dispatcher.MarkFailed(ctx(t), dr.ID, "provider_refused"); code(err) != "illegal_transition" {
		t.Fatalf("approved: %v", err)
	}
	sent := e.sendOne(t, "email", "email_reply")
	if err := e.dispatcher.MarkFailed(ctx(t), sent.ID, "provider_refused"); code(err) != "illegal_transition" || e.state(t, sent.ID) != "sent" {
		t.Fatalf("sent: %v state %s", err, e.state(t, sent.ID))
	}
	f := e.claimSending(t, "email", "email_reply")
	if err := e.dispatcher.MarkFailed(ctx(t), f.ID, "provider_refused"); err != nil {
		t.Fatalf("sending -> failed: %v", err)
	}
	if err := e.dispatcher.MarkFailed(ctx(t), f.ID, "provider_refused"); code(err) != "illegal_transition" {
		t.Fatalf("failed -> failed: %v", err)
	}
	// The owner path still works, and only from unknown.
	if _, err := e.owner.Pool.Exec(ctx(t), `SELECT outbox.outbox_resolve_unknown($1::uuid, 'failed', 'owner', 'owner_cli')`, u.ID); err != nil {
		t.Fatalf("owner resolve: %v", err)
	}
	if e.state(t, u.ID) != "failed" {
		t.Fatal("owner could not resolve")
	}
	s2 := e.claimSending(t, "email", "email_reply")
	if _, err := e.owner.Pool.Exec(ctx(t), `SELECT outbox.outbox_resolve_unknown($1::uuid, 'failed', 'owner', 'owner_cli')`, s2.ID); err == nil || !strings.Contains(err.Error(), "illegal_transition") {
		t.Fatalf("owner resolved a row that was not unknown: %v", err)
	}
}

// SA-RPT-27 R51-F5(i): the dispatcher cannot label a resolution as owner-given.
func TestR51_F5_OwnerMethodIsOwnerOnly(t *testing.T) {
	e := setup(t)
	e.enable(t, "email")
	c := e.claimSending(t, "email", "email_reply")
	if err := e.dispatcher.MarkUnknown(ctx(t), c.ID, "timeout"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.dispatcher.Pool.Exec(ctx(t), `SELECT outbox.outbox_resolve_unknown($1::uuid, 'sent', 'owner', 'dispatcher')`, c.ID); err == nil || !strings.Contains(err.Error(), "not_permitted") {
		t.Fatalf("dispatcher used method owner: %v", err)
	}
	if e.state(t, c.ID) != "unknown" {
		t.Fatal("state moved")
	}
	if _, err := e.owner.Pool.Exec(ctx(t), `SELECT outbox.outbox_resolve_unknown($1::uuid, 'sent', 'owner', 'owner_cli')`, c.ID); err != nil {
		t.Fatalf("owner: %v", err)
	}
}

// SA-RPT-27 R51-F5(ii): no login role except the migrator can SET ROLE to the
// owner of the schemas (has_*_privilege does not show a NOINHERIT member).
func TestR51_F5_OnlyTheMigratorCanSetRoleToTheOutboxOwner(t *testing.T) {
	e := setup(t)
	for _, role := range loginRoles {
		var set, member bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT pg_has_role($1, 'context_outbox_owner', 'SET'), pg_has_role($1, 'context_outbox_owner', 'MEMBER')`, role).Scan(&set, &member); err != nil {
			t.Fatal(err)
		}
		want := role == "context_migrator"
		if set != want || member != want {
			t.Errorf("%s: SET=%v MEMBER=%v, want %v", role, set, member, want)
		}
		var usage bool
		_ = e.admin.Pool.QueryRow(ctx(t), `SELECT pg_has_role($1, 'context_outbox_owner', 'USAGE')`, role).Scan(&usage)
		if usage {
			t.Errorf("%s inherits context_outbox_owner", role)
		}
	}
}

// SA-RPT-27 R51-F6: result codes come from an allow-list, per outcome kind.
func TestR51_F6_ResultCodesAreAnAllowList(t *testing.T) {
	e := setup(t)
	e.enable(t, "email")
	for _, bad := range []string{"12345", "free text", "550_5_1_1_user_unknown_for_someone", "invalid_code_xyz", "timeout"} {
		c := e.claimSending(t, "email", "email_reply")
		if err := e.dispatcher.MarkFailed(ctx(t), c.ID, bad); code(err) != "invalid_code" {
			t.Errorf("MarkFailed(%q) = %v", bad, err)
		}
		if e.state(t, c.ID) != "sending" {
			t.Errorf("state moved on bad code %q", bad)
		}
	}
	for _, bad := range []string{"8675309", "provider_refused", "smtp_552 mailbox full"} {
		c := e.claimSending(t, "email", "email_reply")
		if err := e.dispatcher.MarkUnknown(ctx(t), c.ID, bad); code(err) != "invalid_code" {
			t.Errorf("MarkUnknown(%q) = %v", bad, err)
		}
	}
	c := e.claimSending(t, "email", "email_reply")
	if err := e.dispatcher.MarkFailed(ctx(t), c.ID, "smtp_5xx"); err != nil {
		t.Fatalf("allowed code refused: %v", err)
	}
	var detail string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT detail::text FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'failed'`, c.ID).Scan(&detail); err != nil || !strings.Contains(detail, "smtp_5xx") {
		t.Fatalf("audit detail %q %v", detail, err)
	}
}

// Architect 51-r1 S6: an unknown row that nobody resolves does not keep its body forever.
func TestR51_S6_UnresolvedUnknownBodiesAreScrubbedAfterNinetyDays(t *testing.T) {
	e := setup(t)
	e.enable(t, "email")
	old := e.claimSending(t, "email", "email_reply")
	recent := e.claimSending(t, "email", "email_reply")
	for _, id := range []string{old.ID, recent.ID} {
		if err := e.dispatcher.MarkUnknown(ctx(t), id, "timeout"); err != nil {
			t.Fatal(err)
		}
	}
	e.replica(t,
		`UPDATE outbox.items SET claimed_at = now() - interval '91 days' WHERE id = '`+old.ID+`'`,
		`UPDATE outbox.items SET claimed_at = now() - interval '89 days' WHERE id = '`+recent.ID+`'`)
	n, err := e.retention.OutboxPurgeBodies(ctx(t), 30)
	if err != nil || n != 1 {
		t.Fatalf("scrubbed %d, %v", n, err)
	}
	var oldPayload, recentPayload string
	_ = e.admin.Pool.QueryRow(ctx(t), `SELECT payload::text FROM outbox.items WHERE id = $1::uuid`, old.ID).Scan(&oldPayload)
	_ = e.admin.Pool.QueryRow(ctx(t), `SELECT payload::text FROM outbox.items WHERE id = $1::uuid`, recent.ID).Scan(&recentPayload)
	if oldPayload != "{}" || !strings.Contains(recentPayload, "MARKER") {
		t.Fatalf("old %q recent %q", oldPayload, recentPayload)
	}
	if e.state(t, old.ID) != "unknown" {
		t.Fatal("scrub changed state")
	}
}

// SA-RPT-27 R51-F1 / MS-05 evidence set. ---------------------------------------

func (e *env) selfChatDraft(t *testing.T) store.OutboxDraft {
	t.Helper()
	e.enable(t, "whatsapp")
	return e.draft(t, "grokbot-drafter", "whatsapp", "message", "B")
}

func TestR51_F1_SelfChatApprovalAuditsTheDispatcherNeverAnOwner(t *testing.T) {
	e := setup(t)
	testutil.GrantSelfChatForTest(t, e.admin) // 046 revoked it; the SQL evidence checks stay covered
	d := e.selfChatDraft(t)
	ev := e.evidence(t, d, "YES")
	r, err := e.dispatcher.ApproveSelfChat(ctx(t), d.ID, d.ContentSHA256, ev)
	if err != nil || !r.OK || r.State != "approved" {
		t.Fatalf("approve: %+v %v", r, err)
	}
	var actor, class, detail, path string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT actor, actor_class, detail::text FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'approved'`, d.ID).Scan(&actor, &class, &detail); err != nil {
		t.Fatal(err)
	}
	if class != "dispatcher" || actor != "dispatcher" {
		t.Fatalf("audit actor %q class %q: a dispatcher call must not look like an owner", actor, class)
	}
	if !strings.Contains(detail, `"via": "selfchat"`) || !strings.Contains(detail, ev.EvidenceRawItemID) || !strings.Contains(detail, "owner_selfchat") {
		t.Fatalf("detail %s", detail)
	}
	_ = e.admin.Pool.QueryRow(ctx(t), `SELECT approval_path FROM outbox.items WHERE id = $1::uuid`, d.ID).Scan(&path)
	if path != "owner_selfchat" {
		t.Fatalf("approval_path %q", path)
	}
	// owner_selfchat is not an audit class at all: it cannot be written by anything.
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE actor_class = 'owner_selfchat'`); n != 0 {
		t.Fatalf("%d owner_selfchat rows", n)
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `SELECT send_audit.audit_append(NULL, 'x', 'owner_selfchat', 'approved', NULL, NULL, NULL, NULL, NULL)`); err == nil {
		t.Fatal("owner_selfchat accepted as an audit class")
	}
}

func TestR51_F1_SelfChatEvidenceIsMandatoryAndFailsClosed(t *testing.T) {
	e := setup(t)
	testutil.GrantSelfChatForTest(t, e.admin) // 046 revoked it; the SQL evidence checks stay covered
	d := e.selfChatDraft(t)
	other := e.draft(t, "grokbot-drafter", "whatsapp", "message", "B")
	otherPreview := e.preview(t, other.ID)
	cases := []struct {
		name string
		mut  func(*store.SelfChatEvidence)
		sha  string
		want string
	}{
		{"not from me", func(v *store.SelfChatEvidence) { v.FromMe = false }, "", "not_from_me"},
		{"not the self chat", func(v *store.SelfChatEvidence) { v.InSelfChat = false }, "", "not_self_chat"},
		{"sent by the bridge device", func(v *store.SelfChatEvidence) { v.SenderDevice = v.BridgeDevice }, "", "device_not_owner"},
		{"lower-case yes", func(v *store.SelfChatEvidence) { v.Decision = "yes" }, "", "decision_invalid"},
		{"NO on an approve", func(v *store.SelfChatEvidence) { v.Decision = "NO" }, "", "decision_invalid"},
		{"wrong hash prefix", func(v *store.SelfChatEvidence) { v.HashPrefix = "zzzz" }, "", "hash_prefix_mismatch"},
		{"short hash prefix", func(v *store.SelfChatEvidence) { v.HashPrefix = d.ContentSHA256[:3] }, "", "hash_prefix_mismatch"},
		{"wrong content hash", func(v *store.SelfChatEvidence) {}, strings.Repeat("0", 64), "hash_mismatch"},
		{"unknown preview", func(v *store.SelfChatEvidence) { v.QuotedPreviewID = "3EB0NOSUCHPREVIEW" }, "", "preview_not_found"},
		{"a preview bound to another draft", func(v *store.SelfChatEvidence) { v.QuotedPreviewID = otherPreview }, "", "preview_not_found"},
		{"message older than the draft", func(v *store.SelfChatEvidence) { v.MessageAt = time.Now().Add(-48 * time.Hour) }, "", "evidence_stale"},
		{"message from the future", func(v *store.SelfChatEvidence) { v.MessageAt = time.Now().Add(time.Hour) }, "", "evidence_stale"},
		{"no decision", func(v *store.SelfChatEvidence) { v.Decision = "" }, "", "evidence_required"},
		{"no hash prefix", func(v *store.SelfChatEvidence) { v.HashPrefix = "" }, "", "evidence_required"},
		{"no preview id", func(v *store.SelfChatEvidence) { v.QuotedPreviewID = "" }, "", "evidence_required"},
		{"no evidence item", func(v *store.SelfChatEvidence) { v.EvidenceRawItemID = "" }, "", "evidence_required"},
		{"no timestamp", func(v *store.SelfChatEvidence) { v.MessageAt = time.Time{} }, "", "evidence_required"},
		{"nothing at all", func(v *store.SelfChatEvidence) { *v = store.SelfChatEvidence{} }, "", "evidence_required"},
	}
	for _, tc := range cases {
		ev := e.evidence(t, d, "YES")
		tc.mut(&ev)
		sha := d.ContentSHA256
		if tc.sha != "" {
			sha = tc.sha
		}
		r, err := e.dispatcher.ApproveSelfChat(ctx(t), d.ID, sha, ev)
		if err != nil || r.OK || r.Code != tc.want {
			t.Errorf("%s: %+v %v, want %s", tc.name, r, err, tc.want)
		}
		if e.state(t, d.ID) != "draft" {
			t.Fatalf("%s: state moved to %s", tc.name, e.state(t, d.ID))
		}
	}
	// Every refusal left a policy_denied row labelled as the dispatcher, never an owner.
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'policy_denied' AND actor_class = 'dispatcher' AND detail->>'via' = 'selfchat'`, d.ID); n != len(cases) {
		t.Fatalf("policy_denied rows = %d, want %d", n, len(cases))
	}
	// The SQL itself fails closed on NULLs (a caller that skips the arguments).
	if _, err := e.dispatcher.Pool.Exec(ctx(t), `SELECT * FROM outbox.outbox_approve_selfchat($1::uuid, $2, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL)`, d.ID, d.ContentSHA256); err != nil {
		t.Fatalf("null evidence call: %v", err)
	}
	if e.state(t, d.ID) != "draft" {
		t.Fatal("NULL evidence approved a draft")
	}
	// No draft: a plain not_found, nothing audited.
	if r, err := e.dispatcher.ApproveSelfChat(ctx(t), "00000000-0000-4000-8000-00000000dead", d.ContentSHA256, e.evidence(t, d, "YES")); err != nil || r.OK || r.Code != "not_found" {
		t.Fatalf("missing draft: %+v %v", r, err)
	}
	// And the valid set still works after all those refusals.
	if r, err := e.dispatcher.ApproveSelfChat(ctx(t), d.ID, d.ContentSHA256, e.evidence(t, d, "YES")); err != nil || !r.OK {
		t.Fatalf("valid approve: %+v %v", r, err)
	}
}

func TestR51_F1_SelfChatEvidenceIsOneTime(t *testing.T) {
	e := setup(t)
	testutil.GrantSelfChatForTest(t, e.admin) // 046 revoked it; the SQL evidence checks stay covered
	d1 := e.selfChatDraft(t)
	d2 := e.draft(t, "grokbot-drafter", "whatsapp", "message", "B")
	ev1 := e.evidence(t, d1, "YES")
	if r, err := e.dispatcher.ApproveSelfChat(ctx(t), d1.ID, d1.ContentSHA256, ev1); err != nil || !r.OK {
		t.Fatalf("first: %+v %v", r, err)
	}
	// The same landed message cannot approve another draft.
	ev2 := e.evidence(t, d2, "YES")
	ev2.EvidenceRawItemID = ev1.EvidenceRawItemID
	if r, _ := e.dispatcher.ApproveSelfChat(ctx(t), d2.ID, d2.ContentSHA256, ev2); r.OK || r.Code != "evidence_reused" {
		t.Fatalf("raw item reuse: %+v", r)
	}
	// Nor can the same preview be used twice, even with a fresh message.
	ev3 := e.evidence(t, d2, "YES")
	ev3.QuotedPreviewID = ev1.QuotedPreviewID
	if r, _ := e.dispatcher.ApproveSelfChat(ctx(t), d2.ID, d2.ContentSHA256, ev3); r.OK || r.Code != "evidence_reused" && r.Code != "preview_not_found" {
		t.Fatalf("preview reuse: %+v", r)
	}
	if e.state(t, d2.ID) != "draft" {
		t.Fatal("reuse moved a draft")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.selfchat_evidence`); n != 1 {
		t.Fatalf("evidence rows = %d", n)
	}
	// The ledger of evidence cannot be edited or emptied.
	for _, q := range []string{`DELETE FROM outbox.selfchat_evidence`, `UPDATE outbox.selfchat_evidence SET decision = 'NO'`, `TRUNCATE outbox.selfchat_evidence`} {
		if _, err := e.admin.Pool.Exec(ctx(t), q); err == nil {
			t.Errorf("%q succeeded", q)
		}
	}
}

func TestR51_F1_SelfChatRejectNeedsTheSameEvidence(t *testing.T) {
	e := setup(t)
	testutil.GrantSelfChatForTest(t, e.admin) // 046 revoked it; the SQL evidence checks stay covered
	d := e.selfChatDraft(t)
	bad := e.evidence(t, d, "YES") // a YES cannot reject
	if r, err := e.dispatcher.RejectSelfChat(ctx(t), d.ID, d.ContentSHA256, bad); err != nil || r.OK || r.Code != "decision_invalid" {
		t.Fatalf("YES as reject: %+v %v", r, err)
	}
	noDev := e.evidence(t, d, "NO")
	noDev.SenderDevice = noDev.BridgeDevice
	if r, _ := e.dispatcher.RejectSelfChat(ctx(t), d.ID, d.ContentSHA256, noDev); r.OK || r.Code != "device_not_owner" {
		t.Fatalf("bridge device reject: %+v", r)
	}
	if r, _ := e.dispatcher.RejectSelfChat(ctx(t), d.ID, d.ContentSHA256, store.SelfChatEvidence{}); r.OK || r.Code != "evidence_required" {
		t.Fatalf("empty evidence reject: %+v", r)
	}
	if e.state(t, d.ID) != "draft" {
		t.Fatal("refused reject moved the draft")
	}
	r, err := e.dispatcher.RejectSelfChat(ctx(t), d.ID, d.ContentSHA256, e.evidence(t, d, "NO"))
	if err != nil || !r.OK || r.State != "cancelled" {
		t.Fatalf("reject: %+v %v", r, err)
	}
	var class, actor, detail string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT actor, actor_class, detail::text FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'rejected'`, d.ID).Scan(&actor, &class, &detail); err != nil {
		t.Fatal(err)
	}
	if class != "dispatcher" || actor != "dispatcher" || !strings.Contains(detail, `"via": "selfchat"`) {
		t.Fatalf("reject audit %q %q %s", actor, class, detail)
	}
}

// preview rows are bound to one draft and immutable.
func TestR51_F1_PreviewBindingIsImmutable(t *testing.T) {
	e := setup(t)
	d := e.draft(t, "grokbot-drafter", "whatsapp", "message", "B")
	other := e.draft(t, "grokbot-drafter", "whatsapp", "message", "B")
	e.preview(t, d.ID)
	if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.items SET preview_for = $1::uuid WHERE kind = 'approval_preview'`, other.ID); err == nil || !strings.Contains(err.Error(), "immutable_column") {
		t.Fatalf("preview_for rewritten: %v", err)
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.items SET preview_for = $1::uuid WHERE id = $1::uuid`, d.ID); err == nil {
		t.Fatal("a non-preview row got a preview_for")
	}
}

// Anchor (SA-RPT-27 R51-F3, Architect S1/S3). ------------------------------------------

func TestR51_F3_AnchorIsSeededGuardedAndNeverDeleted(t *testing.T) {
	e := setup(t)
	if n := e.count(t, `SELECT count(*) FROM send_audit.tip_anchor WHERE tip_id = 0 AND tip_hash = repeat('0', 64) AND row_count = 0`); n != 1 {
		t.Fatalf("genesis anchor rows = %d", n)
	}
	tip, err := e.retention.AuditTipGet(ctx(t))
	if err != nil || tip == nil || tip.LastID != 0 {
		t.Fatalf("tip get: %+v %v", tip, err)
	}
	// Even the schema owner, outside outbox_tip_record, cannot move or remove it.
	for _, q := range []string{
		`UPDATE send_audit.tip_anchor SET tip_id = 5`,
		`UPDATE send_audit.tip_anchor SET tip_id = 5, tip_hash = repeat('b', 64)`,
		`DELETE FROM send_audit.tip_anchor`,
		`TRUNCATE send_audit.tip_anchor`,
		`INSERT INTO send_audit.tip_anchor (singleton, tip_id, tip_hash, row_count) VALUES (false, 1, repeat('a', 64), 1)`,
	} {
		tx, err := e.admin.Pool.Begin(ctx(t))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = tx.Exec(ctx(t), `SET LOCAL ROLE context_outbox_owner`)
		if _, err := tx.Exec(ctx(t), q); err == nil {
			t.Errorf("owner role ran %q", q)
		}
		_ = tx.Rollback(ctx(t))
	}
	// With the GUC set (the function's own move) a regression is still refused.
	tx, _ := e.admin.Pool.Begin(ctx(t))
	_, _ = tx.Exec(ctx(t), `SET LOCAL ROLE context_outbox_owner`)
	_, _ = tx.Exec(ctx(t), `SELECT set_config('send_audit.tip_record', 'on', true)`)
	e.exec(t, `SELECT 1`)
	if _, err := tx.Exec(ctx(t), `UPDATE send_audit.tip_anchor SET tip_id = 3, tip_hash = repeat('c', 64)`); err != nil {
		t.Fatalf("forward move with the guard flag: %v", err)
	}
	if _, err := tx.Exec(ctx(t), `UPDATE send_audit.tip_anchor SET tip_id = 2`); err == nil {
		t.Error("backwards move accepted")
	}
	_ = tx.Rollback(ctx(t))
	if tip, _ = e.retention.AuditTipGet(ctx(t)); tip.LastID != 0 {
		t.Fatalf("anchor moved: %+v", tip)
	}
	// A missing row is an error, not "no tip".
	e.replica(t, `DELETE FROM send_audit.tip_anchor`)
	if _, err := e.retention.AuditTipGet(ctx(t)); code(err) != "anchor_missing" {
		t.Fatalf("tip get without an anchor: %v", err)
	}
	if _, err := e.retention.AuditTipRecord(ctx(t)); code(err) != "anchor_missing" {
		t.Fatalf("tip record without an anchor: %v", err)
	}
}

// Architect S3: the caller supplies nothing; the tip is the verified one.
func TestR51_S3_TipRecordVerifiesAndRecordsItsOwnTip(t *testing.T) {
	e := setup(t)
	e.seedChain(t)
	// No argument form exists any more.
	if _, err := e.retention.Pool.Exec(ctx(t), `SELECT outbox.outbox_tip_record(99, repeat('a', 64), 99)`); err == nil {
		t.Fatal("a caller-supplied tip was accepted")
	}
	tip, err := e.retention.AuditTipRecord(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	res, _ := e.retention.AuditVerify(ctx(t), nil)
	if tip != res.Tip {
		t.Fatalf("recorded %+v, chain tip %+v", tip, res.Tip)
	}
	got, _ := e.retention.AuditTipGet(ctx(t))
	if *got != tip {
		t.Fatalf("anchor %+v", got)
	}
	// A tampered chain is not recorded, and the anchor stays where it was.
	e.replica(t, `UPDATE send_audit.events SET detail = '{"code": "forged"}' WHERE id = 2`)
	e.exec(t, `SELECT send_audit.audit_append(NULL, 'system', 'system', 'kill_switch', NULL, NULL, 'email', NULL, NULL, '{"enabled": false}'::jsonb)`)
	if _, err := e.retention.AuditTipRecord(ctx(t)); code(err) != "chain_verify_failure" {
		t.Fatalf("record over a broken chain: %v", err)
	}
	if got2, _ := e.retention.AuditTipGet(ctx(t)); *got2 != tip {
		t.Fatalf("anchor moved over a broken chain: %+v", got2)
	}
}

// Architect S1: enable is at least as strict as the job that may have tripped it.
func TestR51_S1_EnableVerifiesAgainstTheRecordedTip(t *testing.T) {
	e := setup(t)
	e.seedChain(t) // enables email
	if _, err := e.retention.AuditTipRecord(ctx(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.owner.ControlDisable(ctx(t), "whatsapp", "owner_cli", "test_disable"); err != nil {
		t.Fatal(err)
	}
	// Delete the tail: an unanchored verify still passes, the anchored one does not.
	e.replica(t, `DELETE FROM send_audit.events WHERE id = (SELECT max(id) FROM send_audit.events)`)
	if r, _ := e.retention.AuditVerify(ctx(t), nil); !r.OK {
		t.Fatalf("precondition: unanchored verify should pass: %+v", r)
	}
	if _, err := e.owner.ControlEnable(ctx(t), "whatsapp", "owner_example", "planned_enable"); code(err) != "chain_verify_failure" {
		t.Fatalf("enable over a deleted tail: %v", err)
	}
	if ok, _ := e.mcp.ControlEnabled(ctx(t), "whatsapp"); ok {
		t.Fatal("enabled")
	}
	// A missing anchor refuses too.
	e.replica(t, `DELETE FROM send_audit.tip_anchor`)
	if _, err := e.owner.ControlEnable(ctx(t), "whatsapp", "owner_example", "planned_enable"); code(err) != "anchor_missing" {
		t.Fatalf("enable without an anchor: %v", err)
	}
}

// Security Reviewer F4 (audit side): the approver is the audit actor of the enable row.
func TestR51_F4_EnableAuditCarriesTheApprover(t *testing.T) {
	e := setup(t)
	if _, err := e.owner.ControlEnable(ctx(t), "email", "owner_example", "planned_enable"); err != nil {
		t.Fatal(err)
	}
	var actor, class, detail string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT actor, actor_class, detail::text FROM send_audit.events WHERE event = 'kill_switch' ORDER BY id DESC LIMIT 1`).Scan(&actor, &class, &detail); err != nil {
		t.Fatal(err)
	}
	if actor != "owner_example" || class != "owner_cli" || !strings.Contains(detail, "planned_enable") {
		t.Fatalf("enable audit %q %q %s", actor, class, detail)
	}
}

// Architect S2 (SQL layer): purge refuses to move chain_base over a tampered prefix.
func TestR51_S2_PurgeRefusesATamperedPrefix(t *testing.T) {
	e := setup(t)
	e.enable(t, "email")
	for i := 0; i < 3; i++ {
		d := e.draft(t, "grokbot-drafter", "email", "email_new", "A")
		_, _ = e.mcp.CancelDraft(ctx(t), d.ID, "grokbot-drafter")
	}
	e.replica(t, `UPDATE send_audit.events SET at = now() - interval '401 days' WHERE id <= 3`, rehashSQL,
		`UPDATE send_audit.events SET detail = '{"code": "forged"}' WHERE id = 2`)
	if _, err := e.retention.AuditPurge(ctx(t)); code(err) != "chain_verify_failure" {
		t.Fatalf("purge over a tampered prefix: %v", err)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE id <= 3`); n != 3 {
		t.Fatalf("rows deleted: %d left", n)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.chain_base WHERE base_id = 0`); n != 1 {
		t.Fatal("chain_base moved")
	}
}
