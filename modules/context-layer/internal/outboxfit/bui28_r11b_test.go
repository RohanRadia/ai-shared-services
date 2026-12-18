package outboxfit

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
)

// BUI-28 r11b (Security Reviewer ruling (b) on SA-RPT-127, migration 062): the owner's own WhatsApp
// chat may be a target only for a draft approved through approve_with_owner_words. Card,
// passkey, token and self-chat stay refused for a self target. SQL level; the end-to-end
// dispatch with a fake client is internal/bridge/r11b_test.go.

const r11bOtherChat = "15550100123@s.whatsapp.net"

func r11bTarget(chat string) []byte {
	hk := "whatsapp_jid"
	if strings.HasSuffix(chat, "@lid") {
		hk = "whatsapp_lid"
	}
	tg, _ := json.Marshal(map[string]any{"chat_jid": chat, "handle_kind": hk, "handle": chat, "is_group": false})
	return tg
}

func (e *env) r11bDraft(t *testing.T, client, chat, class string) (store.OutboxDraft, error) {
	t.Helper()
	seq++
	pl, _ := json.Marshal(map[string]any{"text": fmt.Sprintf("FAKE-R11B-BODY-%d note to self", seq)})
	return e.mcp.CreateDraft(ctx(t), client, fmt.Sprintf("r11b-%d", seq), "whatsapp", "message", class, r11bTarget(chat), pl, nil)
}

func (e *env) r11bMustDraft(t *testing.T, client, chat, class string, warnings ...string) store.OutboxDraft {
	t.Helper()
	d, err := e.r11bDraft(t, client, chat, class)
	if err != nil {
		t.Fatalf("draft to %s by %s: %v", chat, client, err)
	}
	if ok, err := e.mcp.SetDraftWarnings(ctx(t), d.ID, client, warnings); err != nil || !ok {
		t.Fatalf("set warnings: %v %v", ok, err)
	}
	return d
}

func (e *env) r11bClaim(t *testing.T) store.OutboxClaimRow {
	t.Helper()
	seq++
	c, err := e.dispatcher.OutboxClaim(ctx(t), "whatsapp", fmt.Sprintf("3EB0R11B%012d", seq), 5*time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	return c
}

func r11bEnv(t *testing.T) (*env, *store.Store) {
	t.Helper()
	e, appr := bui28Env(t)
	e.enable(t, "whatsapp")
	e.recordSelf(t)
	return e, appr
}

// Owner-words to the owner's own chat, phone form and LID form: the draft exists with the
// owner_self warning (added by the database), owner_words approves it, and the claim returns
// it with approved_by and auth_method owner_words.
func TestBUI28R11b_OwnerWordsSelfChatPhoneAndLID(t *testing.T) {
	e, _ := r11bEnv(t)
	for i, chat := range []string{ownPhone + "@s.whatsapp.net", ownLID + "@lid"} {
		d := e.r11bMustDraft(t, ashOwnerActor, chat, "B", "recipient_not_known")
		w, rec, err := e.mcp.DraftWarnings(ctx(t), d.ID, ashOwnerActor)
		if err != nil || !rec || strings.Join(w, ":") != "owner_self:recipient_not_known" {
			t.Fatalf("%s warnings: %v %v %v", chat, w, rec, err)
		}
		// Write-once: a second set changes nothing.
		if ok, err := e.mcp.SetDraftWarnings(ctx(t), d.ID, ashOwnerActor, nil); err != nil || ok {
			t.Fatalf("second set: %v %v", ok, err)
		}
		// Another client cannot read them.
		if _, rec, err := e.mcp.DraftWarnings(ctx(t), d.ID, "grokbot-drafter"); err != nil || rec {
			t.Fatalf("other client read warnings: %v %v", rec, err)
		}
		r := e.r11Approve(t, d, int64(6200+i))
		if !r.OK || r.RiskClass != "B" || r.Channel != "whatsapp" || strings.Join(r.Warnings, ":") != "owner_self:recipient_not_known" {
			t.Fatalf("%s owner words: %+v", chat, r)
		}
		if _, det := e.r11ApprovedDetail(t, d.ID); det["warning_1"] != "owner_self" {
			t.Fatalf("approved event: %v", det)
		}
		e.bui28PastHold(t, d.ID)
		c := e.r11bClaim(t)
		if c.Code != "ok" || c.ID != d.ID || c.ApprovedBy != "owner_words" || c.AuthMethod != "owner_words" || !c.OwnerWords() {
			t.Fatalf("%s claim: %+v", chat, c)
		}
		if err := e.dispatcher.MarkSent(ctx(t), c.ID, chat); err != nil {
			t.Fatal(err)
		}
	}
	// Empty client warnings: the stored list is exactly owner_self.
	d := e.r11bMustDraft(t, ashOwnerActor, ownPhone+"@s.whatsapp.net", "B")
	if w, _, _ := e.mcp.DraftWarnings(ctx(t), d.ID, ashOwnerActor); strings.Join(w, ":") != "owner_self" {
		t.Fatalf("warnings with none passed: %v", w)
	}
	// Every other client is still refused at draft time (MS-05 AC3).
	for _, chat := range []string{ownPhone + "@s.whatsapp.net", ownLID + "@lid"} {
		if _, err := e.r11bDraft(t, "grokbot-drafter", chat, "B"); code(err) != "policy_blocked" {
			t.Errorf("grokbot-drafter draft to own chat %s: %v, want policy_blocked", chat, err)
		}
	}
}

// Card: a request for a self draft is refused, a card tap is refused, an approvals row
// that is not owner_words cannot be written, and a card-approved self row (seeded with
// triggers bypassed) is cancelled at claim, also when only approved_by claims owner_words.
func TestBUI28R11b_CardApprovedSelfTargetRefused(t *testing.T) {
	e, appr := r11bEnv(t)
	d := e.r11bMustDraft(t, ashOwnerActor, ownPhone+"@s.whatsapp.net", "A")
	seq++
	nh, lh := fmt.Sprintf("%064x", seq), fmt.Sprintf("%063x6", seq)
	if req, err := e.mcp.ApprovalRequestCreate(ctx(t), d.ID, ashOwnerActor, d.ContentSHA256, nh, lh, "R", 15*time.Minute); err != nil || req.OK || req.Code != "recipient_is_self" {
		t.Fatalf("R request for a self draft: %+v %v, want recipient_is_self", req, err)
	}
	var reqID string
	if err := e.admin.Pool.QueryRow(ctx(t), `INSERT INTO outbox.approval_requests (draft_id, draft_digest, content_hash, nonce_hash, link_hash, method, requested_by, expires_at)
		SELECT id, content_sha256, content_sha256, $2, $3, 'R', 'primary-bot-drafter', now() + interval '10 minutes'
		FROM outbox.items WHERE id = $1::uuid RETURNING id::text`, d.ID, nh, lh).Scan(&reqID); err != nil {
		t.Fatal(err)
	}
	if tap, err := appr.ApproveCardTap(ctx(t), reqID, nh, d.ContentSHA256); err != nil || tap.OK || tap.Code != "recipient_is_self" {
		t.Fatalf("card tap of a self draft: %+v %v, want recipient_is_self", tap, err)
	}
	// The guards: neither a card-tap approvals row nor an approved state without owner_words.
	if _, err := e.admin.Pool.Exec(ctx(t), `INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash, credential_ref, evidence_type, auth_method, approval_channel, sign_count, hold_until)
		SELECT r.id, r.draft_id, r.draft_digest, r.content_hash, r.nonce_hash, NULL, 'R', 'card_tap', 'grok_app_link', 0, now()
		FROM outbox.approval_requests r WHERE r.id = $1::uuid`, reqID); err == nil || !strings.Contains(err.Error(), "recipient_is_self") {
		t.Fatalf("card_tap approvals row for a self draft: %v, want recipient_is_self", err)
	}
	// (owner_token: an owner_card move without an approvals row is refused earlier, approval_missing.)
	if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.items SET state = 'approved', approved_by = 'owner-approver', approval_path = 'owner_token',
		approved_at = now(), approved_expires_at = now() + interval '1 hour' WHERE id = $1::uuid`, d.ID); err == nil || !strings.Contains(err.Error(), "recipient_is_self") {
		t.Fatalf("approve a self draft on the token path: %v, want recipient_is_self", err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE id = $1::uuid AND state = 'draft'`, d.ID); n != 1 {
		t.Fatal("self draft left draft state")
	}
	for i, approvedBy := range []string{"card_tap", "owner_words"} {
		x := e.r11bMustDraft(t, ashOwnerActor, ownLID+"@lid", "A")
		seq++
		xnh, xlh := fmt.Sprintf("%064x", seq), fmt.Sprintf("%063x7", seq)
		e.replica(t,
			`INSERT INTO outbox.approval_requests (draft_id, draft_digest, content_hash, nonce_hash, link_hash, method, requested_by, expires_at, state, decided_at)
			 SELECT id, content_sha256, content_sha256, '`+xnh+`', '`+xlh+`', 'R', 'primary-bot-drafter', now() + interval '10 minutes', 'approved', now()
			 FROM outbox.items WHERE id = '`+x.ID+`'::uuid`,
			`INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash, credential_ref, evidence_type, auth_method, approval_channel, sign_count, hold_until)
			 SELECT r.id, r.draft_id, r.draft_digest, r.content_hash, r.nonce_hash, NULL, 'R', 'card_tap', 'grok_app_link', 0, now() - interval '1 second'
			 FROM outbox.approval_requests r WHERE r.nonce_hash = '`+xnh+`'`,
			`UPDATE outbox.items SET state = 'approved', approved_by = '`+approvedBy+`', approval_path = 'owner_card', approved_at = now(), approved_expires_at = now() + interval '1 hour' WHERE id = '`+x.ID+`'::uuid`)
		if c := e.r11bClaim(t); c.Code != "recipient_is_self" {
			t.Fatalf("case %d: claim of a card-tapped self row (approved_by %s): %+v, want recipient_is_self", i, approvedBy, c)
		}
		if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE id = $1::uuid AND state = 'cancelled' AND result_code = 'recipient_is_self'`, x.ID); n != 1 {
			t.Fatalf("case %d: card-tapped self row not cancelled recipient_is_self", i)
		}
		if n := e.count(t, `SELECT count(*) FROM outbox.approvals WHERE draft_id = $1::uuid AND consumed_at IS NOT NULL`, x.ID); n != 0 {
			t.Fatalf("case %d: refused claim consumed the approval", i)
		}
	}
}

// Passkey: a P request, a passkey assertion and a seeded passkey approval of a self target
// are all refused.
func TestBUI28R11b_PasskeySelfTargetRefused(t *testing.T) {
	e, appr := r11bEnv(t)
	d := e.r11bMustDraft(t, ashOwnerActor, ownPhone+"@s.whatsapp.net", "A")
	seq++
	nh, lh := fmt.Sprintf("%064x", seq), fmt.Sprintf("%063x8", seq)
	if req, err := e.mcp.ApprovalRequestCreate(ctx(t), d.ID, ashOwnerActor, d.ContentSHA256, nh, lh, "P", 15*time.Minute); err != nil || req.OK || req.Code != "recipient_is_self" {
		t.Fatalf("P request for a self draft: %+v %v, want recipient_is_self", req, err)
	}
	var credID, reqID string
	if err := e.admin.Pool.QueryRow(ctx(t), `INSERT INTO outbox.passkey_credentials (credential_id, credential, label, enrolled_via)
		VALUES (decode(repeat('cd', 16), 'hex'), '{"id":"test"}'::jsonb, 'test_key', gen_random_uuid()) RETURNING id::text`).Scan(&credID); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.Pool.QueryRow(ctx(t), `INSERT INTO outbox.approval_requests (draft_id, draft_digest, content_hash, nonce_hash, link_hash, method, requested_by, expires_at)
		SELECT id, content_sha256, content_sha256, $2, $3, 'P', 'primary-bot-drafter', now() + interval '10 minutes'
		FROM outbox.items WHERE id = $1::uuid RETURNING id::text`, d.ID, nh, lh).Scan(&reqID); err != nil {
		t.Fatal(err)
	}
	cred := make([]byte, 16)
	for i := range cred {
		cred[i] = 0xcd
	}
	if r, err := appr.ApprovePasskey(ctx(t), reqID, nh, d.ContentSHA256, cred, 1); err != nil || r.OK || r.Code != "recipient_is_self" {
		t.Fatalf("passkey approval of a self draft: %+v %v, want recipient_is_self", r, err)
	}
	e.replica(t,
		`UPDATE outbox.approval_requests SET state = 'approved', decided_at = now() WHERE id = '`+reqID+`'::uuid`,
		`INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash, credential_ref, evidence_type, auth_method, approval_channel, sign_count, hold_until)
		 SELECT r.id, r.draft_id, r.draft_digest, r.content_hash, r.nonce_hash, '`+credID+`'::uuid, 'P', 'webauthn', 'grok_app_link', 1, NULL
		 FROM outbox.approval_requests r WHERE r.id = '`+reqID+`'::uuid`,
		`UPDATE outbox.items SET state = 'approved', approved_by = 'owner_passkey', approval_path = 'owner_passkey', approved_at = now(), approved_expires_at = now() + interval '1 hour' WHERE id = '`+d.ID+`'::uuid`)
	if c := e.r11bClaim(t); c.Code != "recipient_is_self" {
		t.Fatalf("claim of a passkey-approved self row: %+v, want recipient_is_self", c)
	}
}

// Non-owner: another client cannot approve through owner words, and a self row approved on
// the token or self-chat path (seeded) is never claimed.
func TestBUI28R11b_NonOwnerAndOtherPathsRefused(t *testing.T) {
	e, _ := r11bEnv(t)
	d := e.r11bMustDraft(t, ashOwnerActor, ownPhone+"@s.whatsapp.net", "B")
	for _, actor := range []string{"grokbot-drafter", "owner-approver"} {
		ev := nextEvidence(6300)
		r, err := e.mcp.ApproveOwnerWords(ctx(t), d.ID, d.ContentSHA256, actor, ev, ev.Timestamp)
		if err != nil || r.OK || r.Code != "not_permitted" {
			t.Fatalf("owner words as %s: %+v %v, want not_permitted", actor, r, err)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.approvals WHERE draft_id = $1::uuid`, d.ID); n != 0 {
		t.Fatalf("%d approvals written", n)
	}
	for _, tc := range []struct{ by, path string }{
		{"owner-approver", "owner_token"}, {"dispatcher", "owner_selfchat"}, {"owner_words", "owner_token"},
	} {
		x := e.r11bMustDraft(t, ashOwnerActor, ownLID+"@lid", "B")
		e.replica(t, `UPDATE outbox.items SET state = 'approved', approved_by = '`+tc.by+`', approval_path = '`+tc.path+`', approved_at = now(), approved_expires_at = now() + interval '1 hour' WHERE id = '`+x.ID+`'::uuid`)
		if c := e.r11bClaim(t); c.Code != "recipient_is_self" {
			t.Fatalf("%s/%s self row claim: %+v, want recipient_is_self", tc.by, tc.path, c)
		}
	}
}

// Non-self targets behave as before: no owner_self warning, owner_words approves and claims,
// and a card-tapped class A row to another chat is claimed with approved_by card_tap.
func TestBUI28R11b_NonSelfTargetsUnchanged(t *testing.T) {
	e, appr := r11bEnv(t)
	d := e.r11bMustDraft(t, ashOwnerActor, r11bOtherChat, "B", "recipient_not_known")
	if w, _, _ := e.mcp.DraftWarnings(ctx(t), d.ID, ashOwnerActor); strings.Join(w, ":") != "recipient_not_known" {
		t.Fatalf("non-self warnings: %v", w)
	}
	if r := e.r11Approve(t, d, 6400); !r.OK {
		t.Fatalf("owner words non-self: %+v", r)
	}
	e.bui28PastHold(t, d.ID)
	c := e.r11bClaim(t)
	if c.Code != "ok" || c.ID != d.ID || !c.OwnerWords() {
		t.Fatalf("non-self owner_words claim: %+v", c)
	}
	if err := e.dispatcher.MarkSent(ctx(t), c.ID, r11bOtherChat); err != nil {
		t.Fatal(err)
	}
	a, err := e.r11bDraft(t, "grokbot-drafter", "15550100124@s.whatsapp.net", "A")
	if err != nil {
		t.Fatal(err)
	}
	if req, tap := e.bui28Tap(t, appr, a); !req.OK || !tap.OK {
		t.Fatalf("card tap non-self: %+v %+v", req, tap)
	}
	e.bui28PastHold(t, a.ID)
	c = e.r11bClaim(t)
	if c.Code != "ok" || c.ID != a.ID || c.ApprovedBy != "card_tap" || c.AuthMethod != "card_tap" || c.OwnerWords() {
		t.Fatalf("non-self card claim: %+v", c)
	}
	// grokbot-drafter warnings to another chat are stored exactly as passed.
	g, err := e.r11bDraft(t, "grokbot-drafter", "15550100125@s.whatsapp.net", "B")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := e.mcp.SetDraftWarnings(ctx(t), g.ID, "grokbot-drafter", nil); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if w, rec, _ := e.mcp.DraftWarnings(ctx(t), g.ID, "grokbot-drafter"); !rec || len(w) != 0 {
		t.Fatalf("grokbot warnings: %v %v", w, rec)
	}
}

func claim062(t *testing.T) string {
	t.Helper()
	sql := readMigration(t, "062_owner_self_owner_words.sql")
	a := strings.Index(sql, "CREATE FUNCTION outbox.outbox_claim(p_channel text")
	if a < 0 {
		t.Fatal("062 claim not found")
	}
	b := strings.Index(sql[a:], "\n$$;")
	return sql[a : a+b+4]
}

// r11bClaimFrom061 applies exactly 062's edits to 061's claim.
func r11bClaimFrom061(t *testing.T, c061 string) string {
	t.Helper()
	nulls := "NULL::uuid, NULL::bytea, NULL::text, NULL::text;"
	edits := []struct {
		from, to string
		n        int
	}{
		{"CREATE OR REPLACE FUNCTION outbox.outbox_claim(", "CREATE FUNCTION outbox.outbox_claim(", 1},
		{"content_sha256 text, provider_id text)\n", "content_sha256 text, provider_id text,\n               approved_by text, auth_method text)\n", 1},
		{nulls, "NULL::uuid, NULL::bytea, NULL::text, NULL::text, NULL::text, NULL::text;", 9},
		{"  IF v.approval_path IN ('owner_passkey', 'owner_card') THEN\n    SELECT a.* INTO ap",
			"  -- 062 (BUI-28 r11b, Security Reviewer ruling b): a row to the owner's own chat is claimed only when it was\n" +
				"  -- approved through approve_with_owner_words (approved_by and the approval's auth_method, below).\n" +
				"  IF outbox._is_self(v.channel, v.target)\n" +
				"     AND (v.approval_path IS DISTINCT FROM 'owner_card' OR v.approved_by IS DISTINCT FROM 'owner_words') THEN\n" +
				"    PERFORM outbox._move(v.id, 'cancelled', 'policy_denied', 'dispatcher', 'dispatcher', 'recipient_is_self');\n" +
				"    RETURN QUERY SELECT 'recipient_is_self', 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,\n" +
				"                        NULL::uuid, NULL::bytea, NULL::text, NULL::text, NULL::text, NULL::text;\n" +
				"    RETURN;\n" +
				"  END IF;\n" +
				"  IF v.approval_path IN ('owner_passkey', 'owner_card') THEN\n    SELECT a.* INTO ap", 1},
		{"        THEN 'credential_revoked'\n",
			"        THEN 'credential_revoked'\n" +
				"      WHEN outbox._is_self(v.channel, v.target)\n" +
				"           AND (ap.evidence_type IS DISTINCT FROM 'R' OR ap.auth_method IS DISTINCT FROM 'owner_words') THEN 'recipient_is_self'\n", 1},
		{"v.content_sha256, COALESCE(v.provider_id, p_provider_id);",
			"v.content_sha256, COALESCE(v.provider_id, p_provider_id), v.approved_by, ap.auth_method;", 1},
	}
	out := c061
	for _, ed := range edits {
		if got := strings.Count(out, ed.from); got != ed.n {
			t.Fatalf("061 claim has %d of %q, want %d", got, ed.from, ed.n)
		}
		out = strings.ReplaceAll(out, ed.from, ed.to)
	}
	return out
}

// 062's other redefinitions are 055's bodies with exactly the owner_self edits.
func TestBUI28R11b_RedefinitionsAre055PlusOwnerSelf(t *testing.T) {
	fnOf := func(sql, head string) string {
		a := strings.Index(sql, head)
		if a < 0 {
			t.Fatalf("%q not found", head)
		}
		b := strings.Index(sql[a:], "\n$$;")
		return sql[a : a+b+4]
	}
	m055 := readMigration(t, "055_ms08c_attachments.sql")
	m062 := readMigration(t, "062_owner_self_owner_words.sql")
	for _, tc := range []struct{ head, from, to string }{
		{"CREATE OR REPLACE FUNCTION outbox.outbox_create_draft(",
			"  -- MS-05 AC3: a draft addressed to the owner's own chat is refused.\n  IF outbox._is_self(p_channel, p_target) THEN\n",
			"  -- MS-05 AC3: a draft addressed to the owner's own chat is refused, except (062, BUI-28 r11b,\n" +
				"  -- Security Reviewer ruling b) a draft by primary-bot-drafter, the only client whose drafts\n" +
				"  -- outbox_approve_owner_words can approve; it can be sent only on that approval (claim).\n" +
				"  IF outbox._is_self(p_channel, p_target) AND p_client <> 'primary-bot-drafter' THEN\n"},
		{"CREATE OR REPLACE FUNCTION outbox.outbox_approval_request_create(",
			"  ELSIF p_method = 'P' AND NOT EXISTS (SELECT 1 FROM outbox.passkey_credentials c WHERE c.revoked_at IS NULL) THEN\n",
			"  ELSIF outbox._is_self(v.channel, v.target) THEN\n" +
				"    -- 062 (BUI-28 r11b, Security Reviewer ruling b): the owner's own chat is approved only by owner_words.\n" +
				"    v_code := 'recipient_is_self';\n" +
				"  ELSIF p_method = 'P' AND NOT EXISTS (SELECT 1 FROM outbox.passkey_credentials c WHERE c.revoked_at IS NULL) THEN\n"},
		{"CREATE OR REPLACE FUNCTION outbox._approve_common_check(",
			"    RETURN 'class_a_gate_closed';\n  END IF;\n  RETURN NULL;",
			"    RETURN 'class_a_gate_closed';\n" +
				"  ELSIF outbox._is_self(v.channel, v.target) THEN\n" +
				"    -- 062 (BUI-28 r11b, Security Reviewer ruling b): no card tap or passkey approves the owner's own chat.\n" +
				"    RETURN 'recipient_is_self';\n" +
				"  END IF;\n  RETURN NULL;"},
	} {
		old := fnOf(m055, tc.head)
		if strings.Count(old, tc.from) != 1 {
			t.Fatalf("055 %s: edit anchor not found once", tc.head)
		}
		if want := strings.Replace(old, tc.from, tc.to, 1); want != fnOf(m062, tc.head) {
			t.Fatalf("062 %s differs from 055 beyond the owner_self edit", tc.head)
		}
	}
}
