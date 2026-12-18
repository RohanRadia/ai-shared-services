package outboxfit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// BUI-28 r6 (Security Reviewer SA-RPT-122, migration 060): in-chat owner-words approval.
// Nothing here sends anything (no provider).

const (
	ashOwnerActor      = "primary-bot-drafter"
	ownerWordsSentinel = "YES-MARKER-9c4e send that email to alice now"
)

func (e *env) ashDraft(t *testing.T, class, kind string) store.OutboxDraft {
	t.Helper()
	seq++
	mode := map[string]string{
		"email_new":       "new",
		"email_reply":     "reply",
		"email_reply_all": "reply_all",
		"email_forward":   "forward",
	}[kind]
	if mode == "" {
		mode = "new"
	}
	target, _ := json.Marshal(map[string]any{
		"mode": mode,
		"from": "owner@example.invalid",
		"to":   []string{bui28Friend},
		"cc":   []string{},
	})
	payloadObj := map[string]any{
		"subject":   fmt.Sprintf("owner-words %d", seq),
		"body_text": bodySentinel,
	}
	if class == "F" {
		payloadObj["attachments"] = []map[string]any{{
			"staging_id":  "11111111-2222-4333-8444-555555555555",
			"filename":    "doc.pdf",
			"mime":        "application/pdf",
			"size":        1024,
			"sha256":      strings.Repeat("a", 64),
			"generation":  42,
			"disposition": "attachment",
		}}
	}
	payload, _ := json.Marshal(payloadObj)
	d, err := e.mcp.CreateDraft(ctx(t), ashOwnerActor, fmt.Sprintf("ow-%d", seq), "email", kind, class, target, payload, nil)
	if err != nil {
		t.Fatalf("create primary-bot draft: %v", err)
	}
	return d
}

func nextEvidence(pos int64) store.OwnerWordsEvidence {
	return store.OwnerWordsEvidence{
		AshPosition: pos,
		Timestamp:   time.Now().UTC().Truncate(time.Second).Format(time.RFC3339),
		ExactWords:  ownerWordsSentinel,
	}
}

func TestBUI28OwnerWords_GrantsAndTokenStillRevoked(t *testing.T) {
	e := setup(t)
	const fnOW = "outbox.outbox_approve_owner_words(uuid, text, text, jsonb, text)"
	const fnTok = "outbox.outbox_approve_token(uuid, text, text)"

	// context_mcp has EXECUTE on the new function; every other login role does not.
	for _, role := range loginRoles {
		var has bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, fnOW).Scan(&has); err != nil {
			t.Fatal(err)
		}
		if want := role == "context_mcp"; has != want {
			t.Errorf("%s EXECUTE on %s = %v, want %v", role, fnOW, has, want)
		}
	}
	// PUBLIC has no EXECUTE.
	var pubCount int
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT count(*) FROM pg_proc p, aclexplode(COALESCE(p.proacl, acldefault('f', p.proowner))) a
		WHERE p.oid = $1::regprocedure AND a.grantee = 0`, fnOW).Scan(&pubCount); err != nil {
		t.Fatal(err)
	}
	if pubCount != 0 {
		t.Errorf("PUBLIC has EXECUTE on %s", fnOW)
	}
	// 058 stays intact: outbox_approve_token is still not executable by context_mcp or any login role.
	for _, role := range loginRoles {
		var has bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, fnTok).Scan(&has); err != nil {
			t.Fatal(err)
		}
		if has {
			t.Errorf("%s still has EXECUTE on %s", role, fnTok)
		}
	}
	// Real calls from non-MCP roles fail with permission denied (42501).
	e.enable(t, "email")
	d := e.ashDraft(t, "A", "email_new")
	ev := nextEvidence(2500)
	if _, err := e.dispatcher.ApproveOwnerWords(ctx(t), d.ID, d.ContentSHA256, ashOwnerActor, ev, ev.Timestamp); err == nil || !strings.Contains(err.Error(), "42501") {
		t.Errorf("context_dispatcher ran outbox_approve_owner_words: %v", err)
	}
	// setup(t) already holds the test DB lock; open the role pool directly (a second
	// setup/bui28Env call in the same test would self-deadlock on that lock).
	appr := testutil.OpenRole(t, "context_approval", 2)
	if _, err := appr.ApproveOwnerWords(ctx(t), d.ID, d.ContentSHA256, ashOwnerActor, ev, ev.Timestamp); err == nil || !strings.Contains(err.Error(), "42501") {
		t.Errorf("context_approval ran outbox_approve_owner_words: %v", err)
	}
}

func TestBUI28OwnerWords_ApproveHoldCancelClaimAndNoNotice(t *testing.T) {
	e, _ := bui28Env(t)

	// 1. Class A email draft: approve -> 0s hold (BUI-33 / 067) -> cancel_draft before claim voids it.
	d1 := e.ashDraft(t, "A", "email_new")
	ev1 := nextEvidence(2500)
	r1, err := e.mcp.ApproveOwnerWords(ctx(t), d1.ID, d1.ContentSHA256, ashOwnerActor, ev1, ev1.Timestamp)
	if err != nil || !r1.OK || r1.Code != "ok" || r1.State != "approved" || r1.HoldUntil == nil {
		t.Fatalf("approve d1: %+v %v", r1, err)
	}
	if rem := time.Until(*r1.HoldUntil); rem > 5*time.Second || rem < -30*time.Second {
		t.Fatalf("hold_until remaining = %v, want ~0s", rem)
	}

	// Verify stored approvals row and immutability of owner_words.
	var evType, authMethod, channel string
	var storedWords []byte
	if err := e.admin.Pool.QueryRow(ctx(t),
		`SELECT evidence_type, auth_method, approval_channel, owner_words FROM outbox.approvals WHERE draft_id = $1::uuid`,
		d1.ID).Scan(&evType, &authMethod, &channel, &storedWords); err != nil {
		t.Fatal(err)
	}
	if evType != "R" || authMethod != "owner_words" || channel != "ash_chat" {
		t.Fatalf("approval row = (%s, %s, %s), want (R, owner_words, ash_chat)", evType, authMethod, channel)
	}
	var gotEV store.OwnerWordsEvidence
	if err := json.Unmarshal(storedWords, &gotEV); err != nil || gotEV != ev1 {
		t.Fatalf("stored owner_words = %s (%+v), want %+v", storedWords, gotEV, ev1)
	}
	var storedMap map[string]any
	if err := json.Unmarshal(storedWords, &storedMap); err != nil || storedMap["words_at"] != ev1.Timestamp {
		t.Fatalf("stored owner_words missing words_at %q: %s", ev1.Timestamp, storedWords)
	}
	// approvals_guard freezes owner_words against UPDATE.
	if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.approvals SET owner_words = '{"ash_position":1,"timestamp":"2026-12-11T12:00:00Z","exact_words":"tampered"}'::jsonb WHERE draft_id = $1::uuid`, d1.ID); err == nil || !strings.Contains(err.Error(), "immutable_column") {
		t.Fatalf("owner_words update error = %v, want immutable_column", err)
	}

	// Verify send_audit event carries metadata and hash of exact_words, never body/address/exact_words.
	var detailRaw string
	if err := e.admin.Pool.QueryRow(ctx(t),
		`SELECT detail::text FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'approved' AND actor = $2`,
		d1.ID, ashOwnerActor).Scan(&detailRaw); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(ev1.ExactWords))
	wantWordsHash := hex.EncodeToString(sum[:])
	for _, want := range []string{`"method": "owner_words"`, `"approval_channel": "ash_chat"`, `"ash_pos": 2500`, `"words_at":`, `"verified_at":`, wantWordsHash, d1.ContentSHA256[:16]} {
		if !strings.Contains(detailRaw, want) {
			t.Errorf("audit detail missing %q: %s", want, detailRaw)
		}
	}
	for _, secret := range []string{bodySentinel, bui28Friend, ownerWordsSentinel} {
		if strings.Contains(detailRaw, secret) {
			t.Errorf("audit detail leaked %q: %s", secret, detailRaw)
		}
	}

	// Cancel before claim: voids it so it can never be claimed.
	can, err := e.mcp.CancelDraft(ctx(t), d1.ID, ashOwnerActor)
	if err != nil || !can.OK || can.State != "cancelled" {
		t.Fatalf("cancel before claim: %+v %v", can, err)
	}
	if c := e.bui28Claim(t); c.Code != "none" {
		t.Fatalf("after cancel: claim = %+v, want none", c)
	}

	// 2. Class A and Class F drafts: approve -> immediate claim succeeds (BUI-33 / 067), no notice queued, 0 orphans.
	for i, class := range []string{"A", "F"} {
		d := e.ashDraft(t, class, "email_new")
		ev := nextEvidence(int64(2501 + i))
		r, err := e.mcp.ApproveOwnerWords(ctx(t), d.ID, d.ContentSHA256, ashOwnerActor, ev, ev.Timestamp)
		if err != nil || !r.OK {
			t.Fatalf("approve class %s: %+v %v", class, r, err)
		}
		c := e.bui28Claim(t)
		if c.Code != "ok" || c.ID != d.ID {
			t.Fatalf("class %s immediate claim: claim = %+v, want ok for %s", class, c, d.ID)
		}
		if n := e.count(t, `SELECT count(*) FROM outbox.send_notices WHERE draft_id = $1::uuid`, d.ID); n != 0 {
			t.Errorf("class %s queued %d notices, want 0 (059 notice_policy off)", class, n)
		}
		if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'approval_consumed' AND detail->>'method' = 'owner_words' AND detail->>'notice' = 'not_required'`, d.ID); n != 1 {
			t.Errorf("class %s approval_consumed event count = %d, want 1", class, n)
		}
	}

	// Retention orphan checks and audit chain verification stay completely clean.
	orph, err := e.retention.ApprovalOrphans(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	for k, n := range orph {
		if n != 0 {
			t.Errorf("orphan %s = %d", k, n)
		}
	}
	ver, err := e.retention.AuditVerify(ctx(t), nil)
	if err != nil || !ver.OK {
		t.Fatalf("audit verify: %+v %v", ver, err)
	}
}

func TestBUI28OwnerWords_ActorOwnershipHashClassAndGates(t *testing.T) {
	e, _ := bui28Env(t)

	// Another client's draft -> not_found (and no audit row revealing its existence).
	otherDraft := e.bui28Draft(t, "A", "email_new", bui28Friend)
	auditBefore := e.count(t, `SELECT count(*) FROM send_audit.events`)
	ev2600 := nextEvidence(2600)
	r, err := e.mcp.ApproveOwnerWords(ctx(t), otherDraft.ID, otherDraft.ContentSHA256, ashOwnerActor, ev2600, ev2600.Timestamp)
	if err != nil || r.OK || r.Code != "not_found" {
		t.Fatalf("other client's draft: %+v %v, want not_found", r, err)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events`); n != auditBefore {
		t.Errorf("not_found on other client's draft wrote %d audit events", n-auditBefore)
	}

	// Wrong actor -> not_permitted even on their own draft.
	for _, actor := range []string{"grokbot-drafter", "owner-approver", "other-bot"} {
		ev := nextEvidence(2601)
		r, err := e.mcp.ApproveOwnerWords(ctx(t), otherDraft.ID, otherDraft.ContentSHA256, actor, ev, ev.Timestamp)
		if err != nil || r.OK || r.Code != "not_permitted" {
			t.Errorf("actor %s: %+v %v, want not_permitted", actor, r, err)
		}
	}
	if can, err := e.mcp.CancelDraft(ctx(t), otherDraft.ID, "grokbot-drafter"); err != nil || !can.OK {
		t.Fatalf("cancel otherDraft: %+v %v", can, err)
	}

	// Prefix-only hash -> invalid_argument; wrong 64-hex -> hash_mismatch.
	d := e.ashDraft(t, "A", "email_new")
	ev2602 := nextEvidence(2602)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), d.ID, d.ContentSHA256[:8], ashOwnerActor, ev2602, ev2602.Timestamp); err != nil || r.OK || r.Code != "invalid_argument" {
		t.Errorf("prefix hash: %+v %v, want invalid_argument", r, err)
	}
	ev2603 := nextEvidence(2603)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), d.ID, bui28Hex(64, 'f'), ashOwnerActor, ev2603, ev2603.Timestamp); err != nil || r.OK || r.Code != "hash_mismatch" {
		t.Errorf("wrong hash: %+v %v, want hash_mismatch", r, err)
	}

	// Tampered draft (payload changed after hash taken) -> hash_mismatch.
	e.replica(t, `UPDATE outbox.items SET payload = jsonb_set(payload, '{subject}', '"edited"') WHERE id = '`+d.ID+`'::uuid`)
	ev2604 := nextEvidence(2604)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), d.ID, d.ContentSHA256, ashOwnerActor, ev2604, ev2604.Timestamp); err != nil || r.OK || r.Code != "hash_mismatch" {
		t.Errorf("edited draft: %+v %v, want hash_mismatch", r, err)
	}
	if can, err := e.mcp.CancelDraft(ctx(t), d.ID, ashOwnerActor); err != nil || !can.OK {
		t.Fatalf("cancel tampered draft: %+v %v", can, err)
	}

	// Class E and G drafts -> class_a_only (061: class B is accepted; see bui28_r11_test.go).
	for i, tc := range []struct{ class, kind string }{{"E", "email_forward"}, {"G", "email_new"}} {
		db := e.ashDraft(t, tc.class, tc.kind)
		ev := nextEvidence(int64(2610 + i))
		if r, err := e.mcp.ApproveOwnerWords(ctx(t), db.ID, db.ContentSHA256, ashOwnerActor, ev, ev.Timestamp); err != nil || r.OK || r.Code != "class_a_only" {
			t.Errorf("class %s: %+v %v, want class_a_only", tc.class, r, err)
		}
		if can, err := e.mcp.CancelDraft(ctx(t), db.ID, ashOwnerActor); err != nil || !can.OK {
			t.Fatalf("cancel class %s draft: %+v %v", tc.class, can, err)
		}
	}

	// Kill switch (channel disabled), class A gate closed, R gate closed.
	good := e.ashDraft(t, "A", "email_new")
	if _, err := e.retention.ControlDisable(ctx(t), "email", "context_retention", "test_off"); err != nil {
		t.Fatal(err)
	}
	ev2620 := nextEvidence(2620)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), good.ID, good.ContentSHA256, ashOwnerActor, ev2620, ev2620.Timestamp); err != nil || r.OK || r.Code != "channel_disabled" {
		t.Errorf("channel disabled: %+v %v, want channel_disabled", r, err)
	}
	e.enable(t, "email")

	if _, err := e.owner.ClassAGateSet(ctx(t), false, "owner_cli", "test_close"); err != nil {
		t.Fatal(err)
	}
	ev2621 := nextEvidence(2621)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), good.ID, good.ContentSHA256, ashOwnerActor, ev2621, ev2621.Timestamp); err != nil || r.OK || r.Code != "class_a_gate_closed" {
		t.Errorf("class A gate closed: %+v %v, want class_a_gate_closed", r, err)
	}
	if _, err := e.owner.ClassAGateSet(ctx(t), true, "owner_cli", "test_reopen"); err != nil {
		t.Fatal(err)
	}

	if _, err := e.owner.RGateSet(ctx(t), false, "", "owner_cli"); err != nil {
		t.Fatal(err)
	}
	ev2622 := nextEvidence(2622)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), good.ID, good.ContentSHA256, ashOwnerActor, ev2622, ev2622.Timestamp); err != nil || r.OK || r.Code != "r_not_enabled" {
		t.Errorf("R gate closed: %+v %v, want r_not_enabled", r, err)
	}
	if _, err := e.owner.RGateSet(ctx(t), true, "test fixture reopen", "owner_cli"); err != nil {
		t.Fatal(err)
	}

	// Expired draft -> draft_expired.
	expDraft := e.ashDraft(t, "A", "email_new")
	e.replica(t, `UPDATE outbox.items SET expires_at = now() - interval '1 minute' WHERE id = '`+expDraft.ID+`'::uuid`)
	ev2623 := nextEvidence(2623)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), expDraft.ID, expDraft.ContentSHA256, ashOwnerActor, ev2623, ev2623.Timestamp); err != nil || r.OK || r.Code != "draft_expired" {
		t.Errorf("expired draft: %+v %v, want draft_expired", r, err)
	}
}

func TestBUI28OwnerWords_VerifiedByValidationAndReuse(t *testing.T) {
	e, _ := bui28Env(t)
	d := e.ashDraft(t, "A", "email_new")
	nowTS := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	badRaw := []struct {
		name    string
		raw     string
		wordsAt any
		want    string
	}{
		{"null", "null", nowTS, "verified_by_invalid"},
		{"empty object", "{}", nowTS, "verified_by_invalid"},
		{"extra key", fmt.Sprintf(`{"ash_position":1,"timestamp":%q,"exact_words":"yes","extra":1}`, nowTS), nowTS, "verified_by_invalid"},
		{"zero pos", fmt.Sprintf(`{"ash_position":0,"timestamp":%q,"exact_words":"yes"}`, nowTS), nowTS, "verified_by_invalid"},
		{"neg pos", fmt.Sprintf(`{"ash_position":-5,"timestamp":%q,"exact_words":"yes"}`, nowTS), nowTS, "verified_by_invalid"},
		{"float pos", fmt.Sprintf(`{"ash_position":1.5,"timestamp":%q,"exact_words":"yes"}`, nowTS), nowTS, "verified_by_invalid"},
		{"string pos", fmt.Sprintf(`{"ash_position":"1","timestamp":%q,"exact_words":"yes"}`, nowTS), nowTS, "verified_by_invalid"},
		{"no tz", `{"ash_position":1,"timestamp":"2026-12-11T12:14:10","exact_words":"yes"}`, nowTS, "verified_by_invalid"},
		{"blank words", fmt.Sprintf(`{"ash_position":1,"timestamp":%q,"exact_words":"   \n\t "}`, nowTS), nowTS, "verified_by_invalid"},
		{"too long words", fmt.Sprintf(`{"ash_position":1,"timestamp":%q,"exact_words":%q}`, nowTS, strings.Repeat("a", 501)), nowTS, "verified_by_invalid"},
		{"control char", fmt.Sprintf(`{"ash_position":1,"timestamp":%q,"exact_words":"yes\u0007"}`, nowTS), nowTS, "verified_by_invalid"},
		{"bidi char", fmt.Sprintf(`{"ash_position":1,"timestamp":%q,"exact_words":"yes \u202eno"}`, nowTS), nowTS, "verified_by_invalid"},
		{"zwsp char", fmt.Sprintf(`{"ash_position":1,"timestamp":%q,"exact_words":"yes\u200b"}`, nowTS), nowTS, "verified_by_invalid"},
		{"null words_at", fmt.Sprintf(`{"ash_position":1,"timestamp":%q,"exact_words":"yes"}`, nowTS), nil, "words_at_required"},
		{"blank words_at", fmt.Sprintf(`{"ash_position":1,"timestamp":%q,"exact_words":"yes"}`, nowTS), "   ", "words_at_required"},
		{"words_at no tz", fmt.Sprintf(`{"ash_position":1,"timestamp":%q,"exact_words":"yes"}`, nowTS), "2026-12-11T12:14:10", "words_at_invalid"},
		{"future words_at", fmt.Sprintf(`{"ash_position":1,"timestamp":%q,"exact_words":"yes"}`, nowTS), time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339), "words_at_future"},
		{"too old words_at", fmt.Sprintf(`{"ash_position":1,"timestamp":%q,"exact_words":"yes"}`, nowTS), time.Now().UTC().Add(-25 * time.Hour).Format(time.RFC3339), "words_at_too_old"},
	}
	for _, tc := range badRaw {
		var ok bool
		var code string
		var state *string
		var exp, hold *time.Time
		if err := e.mcp.Pool.QueryRow(ctx(t),
			`SELECT ok, code, state, approved_expires_at, hold_until FROM outbox.outbox_approve_owner_words($1::uuid, $2, $3, $4::jsonb, $5)`,
			d.ID, d.ContentSHA256, ashOwnerActor, tc.raw, tc.wordsAt).Scan(&ok, &code, &state, &exp, &hold); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if ok || code != tc.want {
			t.Errorf("%s: got (ok=%v, code=%q), want (false, %q)", tc.name, ok, code, tc.want)
		}
	}

	// Valid approval using a specific (ash_position, timestamp).
	tsZ := time.Now().UTC().Truncate(time.Second).Format("2006-01-02T15:04:05Z")
	tsPlus := strings.Replace(tsZ, "Z", "+00:00", 1)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), d.ID, d.ContentSHA256, ashOwnerActor, store.OwnerWordsEvidence{
		AshPosition: 2700, Timestamp: tsZ, ExactWords: "yes, send it",
	}, tsZ); err != nil || !r.OK {
		t.Fatalf("first approve: %+v %v", r, err)
	}

	// Reusing the exact same (ash_position, timestamp) on another draft -> words_reused.
	d2 := e.ashDraft(t, "A", "email_new")
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), d2.ID, d2.ContentSHA256, ashOwnerActor, store.OwnerWordsEvidence{
		AshPosition: 2700, Timestamp: tsZ, ExactWords: "yes, send it",
	}, tsZ); err != nil || r.OK || r.Code != "words_reused" {
		t.Errorf("exact reuse: %+v %v, want words_reused", r, err)
	}
	// Reusing the same instant formatted with +00:00 instead of Z -> also words_reused.
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), d2.ID, d2.ContentSHA256, ashOwnerActor, store.OwnerWordsEvidence{
		AshPosition: 2700, Timestamp: tsPlus, ExactWords: "yes, send it",
	}, tsPlus); err != nil || r.OK || r.Code != "words_reused" {
		t.Errorf("equivalent-tz reuse: %+v %v, want words_reused", r, err)
	}
}

func TestBUI28OwnerWords_SharedDailyCap(t *testing.T) {
	e, appr := bui28Env(t)

	// --- Part 1: other approval methods (card tap, passkey, token, selfchat) count against owner_words ---
	// 1. Card tap (evidence R)
	dCard := e.bui28Draft(t, "A", "email_new", bui28Friend)
	if _, tap := e.bui28Tap(t, appr, dCard); !tap.OK {
		t.Fatalf("card tap: %+v", tap)
	}
	// 2. Passkey (evidence P) — seed a credential, request, and approval row as superuser.
	dPass := e.bui28Draft(t, "A", "email_new", bui28Friend)
	var credID, reqPassID string
	if err := e.admin.Pool.QueryRow(ctx(t), `INSERT INTO outbox.passkey_credentials (credential_id, credential, label, enrolled_via)
		VALUES (decode(repeat('ab', 16), 'hex'), '{"id":"test"}'::jsonb, 'test_key', gen_random_uuid()) RETURNING id::text`).Scan(&credID); err != nil {
		t.Fatal(err)
	}
	seq++
	pnh, plh := fmt.Sprintf("%064x", seq), fmt.Sprintf("%063x2", seq)
	if err := e.admin.Pool.QueryRow(ctx(t), `INSERT INTO outbox.approval_requests (draft_id, draft_digest, content_hash, nonce_hash, link_hash, method, requested_by, expires_at, state, decided_at)
		SELECT id, content_sha256, content_sha256, $2, $3, 'P', 'grokbot-drafter', now() + interval '10 minutes', 'approved', now()
		FROM outbox.items WHERE id = $1::uuid RETURNING id::text`, dPass.ID, pnh, plh).Scan(&reqPassID); err != nil {
		t.Fatal(err)
	}
	e.exec(t, `INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash, credential_ref, evidence_type, auth_method, approval_channel, sign_count, hold_until)
		SELECT r.id, r.draft_id, r.draft_digest, r.content_hash, r.nonce_hash, $2::uuid, 'P', 'webauthn', 'grok_app_link', 1, NULL
		FROM outbox.approval_requests r WHERE r.id = $1::uuid`, reqPassID, credID)
	e.replica(t, `UPDATE outbox.items SET state = 'approved', approved_by = 'owner_passkey', approval_path = 'owner_passkey', approved_at = now(), approved_expires_at = now() + interval '1 hour' WHERE id = '`+dPass.ID+`'::uuid`)
	// 3. Token approval (owner_token)
	dTok := e.bui28Draft(t, "A", "email_new", bui28Friend)
	e.replica(t, `UPDATE outbox.items SET state = 'approved', approved_by = 'owner-approver', approval_path = 'owner_token', approved_at = now(), approved_expires_at = now() + interval '1 hour' WHERE id = '`+dTok.ID+`'::uuid`)
	// 4. Self-chat approval (owner_selfchat)
	dSelf := e.bui28Draft(t, "A", "email_new", bui28Friend)
	e.replica(t, `UPDATE outbox.items SET state = 'approved', approved_by = 'dispatcher', approval_path = 'owner_selfchat', approved_at = now(), approved_expires_at = now() + interval '1 hour' WHERE id = '`+dSelf.ID+`'::uuid`)

	// Cancel pending drafts so pending_cap (5) does not interfere with creating new drafts.
	// Note: the 4 above are already in state='approved', so pending count is 0.

	// 5th approval of the day via owner_words succeeds (4 + 1 = 5 == r_daily_cap).
	dOW5 := e.ashDraft(t, "A", "email_new")
	ev2800 := nextEvidence(2800)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), dOW5.ID, dOW5.ContentSHA256, ashOwnerActor, ev2800, ev2800.Timestamp); err != nil || !r.OK {
		t.Fatalf("5th approval via owner_words: %+v %v", r, err)
	}
	// 6th approval via owner_words is refused with r_daily_cap.
	dOW6 := e.ashDraft(t, "A", "email_new")
	ev2801 := nextEvidence(2801)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), dOW6.ID, dOW6.ContentSHA256, ashOwnerActor, ev2801, ev2801.Timestamp); err != nil || r.OK || r.Code != "r_daily_cap" {
		t.Fatalf("6th approval via owner_words: %+v %v, want r_daily_cap", r, err)
	}

	// --- Part 2: owner_words approvals count toward the cap seen by card tap & R requests & claim ---
	// Move earlier rows to 2 days ago so today starts at 0.
	e.replica(t,
		`UPDATE outbox.approval_requests SET created_at = created_at - interval '2 days', expires_at = expires_at - interval '2 days', decided_at = decided_at - interval '2 days'`,
		`UPDATE outbox.approvals SET approved_at = approved_at - interval '2 days', hold_until = hold_until - interval '2 days', consumed_at = consumed_at - interval '2 days'`,
		`UPDATE outbox.items SET state = 'cancelled', approved_at = approved_at - interval '2 days', claimed_at = claimed_at - interval '2 days' WHERE state IN ('draft', 'approved', 'sending')`)

	// Make 5 approvals via owner_words and claim all 5 after their holds.
	for i := 0; i < 5; i++ {
		d := e.ashDraft(t, "A", "email_new")
		ev := nextEvidence(int64(2900 + i))
		if r, err := e.mcp.ApproveOwnerWords(ctx(t), d.ID, d.ContentSHA256, ashOwnerActor, ev, ev.Timestamp); err != nil || !r.OK {
			t.Fatalf("ow %d approve: %+v %v", i, r, err)
		}
		e.bui28PastHold(t, d.ID)
		if c := e.bui28Claim(t); c.Code != "ok" || c.ID != d.ID {
			t.Fatalf("ow %d claim: %+v", i, c)
		}
		// Keep email hourly send cap out of the way.
		e.replica(t, `UPDATE outbox.items SET claimed_at = now() - interval '2 days' WHERE id = '`+d.ID+`'::uuid`)
	}

	// Now a 6th draft cannot be approved by owner_words, cannot request an R card, and cannot be tapped on a card.
	d6 := e.bui28Draft(t, "A", "email_new", bui28Friend)
	if req, _ := e.bui28Tap(t, appr, d6); req.OK || req.Code != "r_daily_cap" {
		t.Fatalf("R request after 5 owner_words: %+v, want r_daily_cap", req)
	}
	// Seed a pending R request directly to verify ApproveCardTap itself sees the 5 owner_words approvals.
	seq++
	nh, lh := fmt.Sprintf("%064x", seq), fmt.Sprintf("%063x3", seq)
	var reqID string
	if err := e.admin.Pool.QueryRow(ctx(t), `INSERT INTO outbox.approval_requests (draft_id, draft_digest, content_hash, nonce_hash, link_hash, method, requested_by, expires_at)
		SELECT id, content_sha256, content_sha256, $2, $3, 'R', 'grokbot-drafter', now() + interval '10 minutes'
		FROM outbox.items WHERE id = $1::uuid RETURNING id::text`, d6.ID, nh, lh).Scan(&reqID); err != nil {
		t.Fatal(err)
	}
	if tap, err := appr.ApproveCardTap(ctx(t), reqID, nh, d6.ContentSHA256); err != nil || tap.OK || tap.Code != "r_daily_cap" {
		t.Fatalf("card tap after 5 owner_words: %+v %v, want r_daily_cap", tap, err)
	}
	// Backdate approved_at / created_at (leaving consumed_at today): tap now succeeds, but OutboxClaim refuses with r_daily_cap.
	e.replica(t,
		`UPDATE outbox.approval_requests SET created_at = created_at - interval '2 days', expires_at = expires_at - interval '2 days', decided_at = decided_at - interval '2 days' WHERE id <> '`+reqID+`'::uuid`,
		`UPDATE outbox.approvals SET approved_at = approved_at - interval '2 days', hold_until = hold_until - interval '2 days'`)
	if tap, err := appr.ApproveCardTap(ctx(t), reqID, nh, d6.ContentSHA256); err != nil || !tap.OK {
		t.Fatalf("card tap after backdating approved_at: %+v %v", tap, err)
	}
	e.bui28PastHold(t, d6.ID)
	if c := e.bui28Claim(t); c.Code != "r_daily_cap" {
		t.Fatalf("claim after 5 consumed owner_words: %+v, want r_daily_cap", c)
	}
}

// SA-RPT-123 MF-1: the replay key is ash_position alone. The same position with a
// timestamp one second later, or the same instant in another text form, is words_reused,
// and the second draft stays in draft.
func TestBUI28OwnerWords_MF1_ReplayKeyIsPositionAlone(t *testing.T) {
	e, _ := bui28Env(t)
	d1 := e.ashDraft(t, "A", "email_new")
	at := time.Now().UTC().Truncate(time.Second)
	tsZ := at.Format("2006-01-02T15:04:05Z")
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), d1.ID, d1.ContentSHA256, ashOwnerActor, store.OwnerWordsEvidence{
		AshPosition: 2900, Timestamp: tsZ, ExactWords: "yes, send it",
	}, tsZ); err != nil || !r.OK {
		t.Fatalf("first approve: %+v %v", r, err)
	}
	d2 := e.ashDraft(t, "A", "email_new")
	for _, tc := range []struct {
		name string
		ts   string
	}{
		{"same position +1 s", at.Add(time.Second).Format("2006-01-02T15:04:05Z")},
		{"same position, same instant as +00:00", strings.Replace(tsZ, "Z", "+00:00", 1)},
		{"same position, same instant with space separator", at.Format("2006-01-02 15:04:05+00")},
	} {
		r, err := e.mcp.ApproveOwnerWords(ctx(t), d2.ID, d2.ContentSHA256, ashOwnerActor, store.OwnerWordsEvidence{
			AshPosition: 2900, Timestamp: tc.ts, ExactWords: "yes, send it",
		}, tsZ)
		if err != nil || r.OK || r.Code != "words_reused" {
			t.Errorf("%s: %+v %v, want words_reused", tc.name, r, err)
		}
		var st string
		if err := e.admin.Pool.QueryRow(ctx(t), "SELECT state FROM outbox.items WHERE id = $1::uuid", d2.ID).Scan(&st); err != nil {
			t.Fatal(err)
		}
		if st != "draft" {
			t.Errorf("%s: second draft state %q, want draft", tc.name, st)
		}
	}
	// A different position with the same timestamp is a different yes: allowed.
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), d2.ID, d2.ContentSHA256, ashOwnerActor, store.OwnerWordsEvidence{
		AshPosition: 2901, Timestamp: tsZ, ExactWords: "yes, send it",
	}, tsZ); err != nil || !r.OK {
		t.Errorf("new position: %+v %v, want ok", r, err)
	}
}

// SA-RPT-123 MF-2 updated by migration 064 (BUI-28 r13 follow-up): seconds and timezone
// remain required on both verified_by.timestamp and words_at; the +/-60 s window on
// verified_by.timestamp and words_before_draft are replaced by the 24 h window on words_at.
func TestBUI28OwnerWords_MF2_SecondsRequiredAnd24hWordsWindow(t *testing.T) {
	e, _ := bui28Env(t)
	call := func(d store.OutboxDraft, pos int64, vts, wordsAt string) (bool, string) {
		raw := fmt.Sprintf("{\"ash_position\":%d,\"timestamp\":%q,\"exact_words\":\"yes\"}", pos, vts)
		var ok bool
		var code string
		var state *string
		var exp, hold *time.Time
		if err := e.mcp.Pool.QueryRow(ctx(t),
			"SELECT ok, code, state, approved_expires_at, hold_until FROM outbox.outbox_approve_owner_words($1::uuid, $2, $3, $4::jsonb, $5)",
			d.ID, d.ContentSHA256, ashOwnerActor, raw, wordsAt).Scan(&ok, &code, &state, &exp, &hold); err != nil {
			t.Fatalf("call: %v", err)
		}
		return ok, code
	}
	const fmtMicro = "2006-01-02T15:04:05.000000Z"
	nowMicro := time.Now().UTC().Format(fmtMicro)

	d1 := e.ashDraft(t, "A", "email_new")
	// words_at older than 24 h -> words_at_too_old; 23 h old -> accepted (even though before draft created_at).
	if ok, code := call(d1, 3001, nowMicro, time.Now().UTC().Add(-24*time.Hour-time.Minute).Format(fmtMicro)); ok || code != "words_at_too_old" {
		t.Errorf("-24h1m words_at: ok=%v code=%q, want words_at_too_old", ok, code)
	}
	if ok, code := call(d1, 3002, nowMicro, time.Now().UTC().Add(-23*time.Hour).Format(fmtMicro)); !ok || code != "ok" {
		t.Errorf("-23h words_at: ok=%v code=%q, want ok", ok, code)
	}

	d2 := e.ashDraft(t, "A", "email_new")
	// Future words_at -> words_at_future.
	if ok, code := call(d2, 3003, nowMicro, time.Now().UTC().Add(time.Minute).Format(fmtMicro)); ok || code != "words_at_future" {
		t.Errorf("+1m future words_at: ok=%v code=%q, want words_at_future", ok, code)
	}
	// Seconds are still required on verified_by.timestamp and words_at.
	if ok, code := call(d2, 3004, time.Now().UTC().Format("2006-01-02T15:04Z"), nowMicro); ok || code != "verified_by_invalid" {
		t.Errorf("HH:MM without seconds (verified_by): ok=%v code=%q, want verified_by_invalid", ok, code)
	}
	if ok, code := call(d2, 3005, time.Now().UTC().Format("2006-01-02 15:04+00"), nowMicro); ok || code != "verified_by_invalid" {
		t.Errorf("HH:MM without seconds (verified_by space form): ok=%v code=%q, want verified_by_invalid", ok, code)
	}
	if ok, code := call(d2, 3006, nowMicro, time.Now().UTC().Format("2006-01-02T15:04Z")); ok || code != "words_at_invalid" {
		t.Errorf("HH:MM without seconds (words_at): ok=%v code=%q, want words_at_invalid", ok, code)
	}
	if ok, code := call(d2, 3007, nowMicro, time.Now().UTC().Format("2006-01-02 15:04+00")); ok || code != "words_at_invalid" {
		t.Errorf("HH:MM without seconds (words_at space form): ok=%v code=%q, want words_at_invalid", ok, code)
	}
}
