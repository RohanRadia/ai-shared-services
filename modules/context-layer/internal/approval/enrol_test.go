package approval_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/approval"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// AC18 (M5): the first key needs the short code shown only on the owner's terminal.
func TestEnrolFirstKeyNeedsTheCode(t *testing.T) {
	e := newEnv(t)
	tok, code := e.mintToken(2)
	for _, bad := range []string{"", "AAAA-AAAA", "short", "ZZZZZZZZ"} {
		if w := e.do("POST", "/enrol/begin", map[string]any{"token": tok, "code": bad}); w.Code != 403 || errCode(w) != "code_invalid" {
			t.Errorf("code %q: %d %s", bad, w.Code, w.Body.String())
		}
	}
	// Five misses lock the token, even for the right code afterwards.
	e.do("POST", "/enrol/begin", map[string]any{"token": tok, "code": "BBBB-BBBB"})
	if w := e.do("POST", "/enrol/begin", map[string]any{"token": tok, "code": code}); w.Code != 403 || errCode(w) != "code_locked" {
		t.Fatalf("after five misses: %d %s", w.Code, w.Body.String())
	}
	if e.count(`SELECT count(*) FROM outbox.passkey_credentials`) != 0 {
		t.Fatal("a credential exists")
	}
	// A fresh token with the right code works; the code is accepted in either case/format.
	tok2, code2 := e.mintToken(2)
	if w := e.enrolWith(e.auth, tok2, " "+lower(code2)+" ", testutil.Tweak{}); w.Code != 200 {
		t.Fatalf("enrol with the code: %d %s", w.Code, w.Body.String())
	}
	// The code is not in the database in clear.
	if e.count(`SELECT count(*) FROM outbox.enrolment_tokens WHERE code_hash = $1`, approval.CodeHash(code2)) != 1 {
		t.Fatal("code hash not stored")
	}
}

func lower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

// AC8/AC18: a first-key token allows the first key and ONE backup in the same sitting; a
// token is single-use beyond that and expires.
func TestEnrolFirstKeyAndOneBackup(t *testing.T) {
	e := newEnv(t)
	tok, code := e.mintToken(2)
	second, third := testutil.NewSoftAuth(rpID, origin), testutil.NewSoftAuth(rpID, origin)
	for i, a := range []*testutil.SoftAuth{e.auth, second} {
		w := e.enrolWith(a, tok, code, testutil.Tweak{})
		if w.Code != 200 {
			t.Fatalf("key %d: %d %s", i, w.Code, w.Body.String())
		}
		var j struct{ Remaining int }
		_ = json.Unmarshal(w.Body.Bytes(), &j)
		if j.Remaining != 1-i {
			t.Errorf("remaining after key %d = %d", i, j.Remaining)
		}
	}
	if w := e.enrolWith(third, tok, code, testutil.Tweak{}); w.Code == 200 {
		t.Fatal("a third key was enrolled on a two-use token")
	}
	if e.count(`SELECT count(*) FROM outbox.passkey_credentials WHERE revoked_at IS NULL`) != 2 {
		t.Fatal("expected exactly two credentials")
	}
	// The same authenticator cannot be registered twice.
	tok2, code2 := e.mintToken(1)
	if w := e.enrolWith(e.auth, tok2, code2, testutil.Tweak{}); w.Code == 200 {
		t.Fatal("a duplicate credential was stored")
	}
	// Expired.
	tok3, code3 := e.mintToken(1)
	e.replica(`UPDATE outbox.enrolment_tokens SET created_at = now() - interval '20 minutes', expires_at = now() - interval '10 minutes'`)
	if w := e.enrolWith(third, tok3, code3, testutil.Tweak{}); w.Code == 200 {
		t.Fatal("an expired token enrolled a key")
	}
	// A TTL over 15 minutes is refused by the database.
	_, th := newToken(t)
	if _, _, _, err := e.owner.EnrolTokenCreate(bg(), th, approval.CodeHash("ABCDEFGH"), "owner", 1, 16*time.Minute); err == nil {
		t.Fatal("a 16 minute enrolment token was created")
	}
	if _, _, _, err := e.owner.EnrolTokenCreate(bg(), th, approval.CodeHash("ABCDEFGH"), "owner", 3, 5*time.Minute); err == nil {
		t.Fatal("a 3-use token was created")
	}
}

// AC18 (M5): any later key needs an assertion by an enrolled passkey as well as the owner CLI.
func TestEnrolLaterKeyNeedsAnExistingPasskey(t *testing.T) {
	e := ready(t) // one key enrolled
	next := testutil.NewSoftAuth(rpID, origin)
	tok, code := e.mintToken(2) // a passkey exists now: the database makes it a one-key, assertion token
	var uses int
	var needs bool
	_ = e.admin.Pool.QueryRow(bg(), `SELECT max_uses, needs_assertion FROM outbox.enrolment_tokens ORDER BY created_at DESC LIMIT 1`).Scan(&uses, &needs)
	if uses != 1 || !needs {
		t.Fatalf("token: uses %d needs_assertion %v", uses, needs)
	}
	// The code alone is not enough.
	w := e.do("POST", "/enrol/begin", map[string]any{"token": tok, "code": code})
	if w.Code != 403 || errCode(w) != "assertion_required" {
		t.Fatalf("begin without an assertion: %d %s", w.Code, w.Body.String())
	}
	// Wrong code at the assertion step.
	if w := e.do("POST", "/enrol/assert/begin", map[string]any{"token": tok, "code": "ABCD-EFGH"}); w.Code != 403 {
		t.Errorf("assert begin with a wrong code: %d", w.Code)
	}
	ab := e.do("POST", "/enrol/assert/begin", map[string]any{"token": tok, "code": code})
	if ab.Code != 200 {
		t.Fatalf("assert begin: %d %s", ab.Code, ab.Body.String())
	}
	// A new, unenrolled key cannot vouch for itself; neither can a wrong-key signature.
	for _, bad := range []*testutil.SoftAuth{next, e.auth} {
		tw := testutil.Tweak{}
		if bad == e.auth {
			tw.WrongKey = true
		}
		as, _ := bad.Assert(ab.Body.Bytes(), tw)
		if w := e.do("POST", "/enrol/assert/finish", map[string]any{"token": tok, "assertion": json.RawMessage(as)}); w.Code == 200 {
			t.Fatal("an assertion by a key that is not enrolled was accepted")
		}
	}
	if w := e.enrolWith(next, tok, code, testutil.Tweak{}); w.Code == 200 {
		t.Fatal("a later key was enrolled without an assertion")
	}
	// Without UV the assertion is refused too.
	as, _ := e.auth.Assert(ab.Body.Bytes(), testutil.Tweak{NoUV: true})
	if w := e.do("POST", "/enrol/assert/finish", map[string]any{"token": tok, "assertion": json.RawMessage(as)}); w.Code == 200 {
		t.Fatal("an assertion without UV unlocked enrolment")
	}
	as, _ = e.auth.Assert(ab.Body.Bytes(), testutil.Tweak{})
	if w := e.do("POST", "/enrol/assert/finish", map[string]any{"token": tok, "assertion": json.RawMessage(as)}); w.Code != 200 {
		t.Fatalf("assert finish: %d %s", w.Code, w.Body.String())
	}
	if w := e.enrolWith(next, tok, code, testutil.Tweak{}); w.Code != 200 {
		t.Fatalf("enrol after the assertion: %d %s", w.Code, w.Body.String())
	}
	// One key only on that token.
	if w := e.enrolWith(testutil.NewSoftAuth(rpID, origin), tok, code, testutil.Tweak{}); w.Code == 200 {
		t.Fatal("a second later key on one token")
	}
	if e.count(`SELECT count(*) FROM outbox.passkey_credentials WHERE revoked_at IS NULL`) != 2 {
		t.Fatal("expected two credentials")
	}
}

// A revoked credential fails at approval and at claim; with no active passkey a class B
// request cannot even be made (lost-passkey rule: re-enrol first, no bypass).
func TestRevocationAndLostPasskey(t *testing.T) {
	e := ready(t)
	second := testutil.NewSoftAuth(rpID, origin)
	e.addKey(e.auth, second)
	credID := func(a *testutil.SoftAuth) string {
		h := sha(string(a.CredID))
		_ = h
		var id string
		if err := e.admin.Pool.QueryRow(bg(), `SELECT id::text FROM outbox.passkey_credentials WHERE credential_id = $1`, a.CredID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// Approve with the second key, revoke it before claim: the claim refuses and nothing is sent.
	d, l := e.fresh("B", complaintBody)
	if w := e.approve(l, second, testutil.Tweak{}); w.Code != 200 {
		t.Fatalf("approve with the second key: %d %s", w.Code, w.Body.String())
	}
	if ok, err := e.owner.PasskeyRevoke(bg(), credID(second), "owner", "lost_device"); err != nil || !ok {
		t.Fatalf("revoke: %v %v", ok, err)
	}
	if ok, _ := e.owner.PasskeyRevoke(bg(), credID(second), "owner", "lost_device"); ok {
		t.Fatal("a second revoke reported a change")
	}
	c, err := e.dispatch.OutboxClaim(bg(), "email", "mid-00000041@example.invalid", 5*time.Minute)
	if err != nil || c.Code != "credential_revoked" || c.ID != "" {
		t.Fatalf("claim after revoke: %+v %v", c, err)
	}
	if e.state(d.ID) != "cancelled" {
		t.Fatalf("state %s", e.state(d.ID))
	}
	// The revoked key cannot approve a new request; the first key still can.
	d2, l2 := e.fresh("B", complaintBody+" two")
	if w := e.approve(l2, second, testutil.Tweak{}); w.Code == 200 {
		t.Fatal("a revoked key approved")
	}
	if w := e.approve(l2, e.auth, testutil.Tweak{}); w.Code != 200 {
		t.Fatalf("the first key: %d %s", w.Code, w.Body.String())
	}
	_ = d2
	// Revoke everything: no class B request, no approval (class A stays with ctx-approve).
	if _, err := e.owner.PasskeyRevoke(bg(), credID(e.auth), "owner", "lost_device"); err != nil {
		t.Fatal(err)
	}
	d3 := e.draftEmail("B", complaintBody+" later")
	if _, err := e.request(d3); err == nil || err.(*approval.RefusedError).Code != "no_passkey" {
		t.Fatalf("request with no active passkey: %v", err)
	}
	// With every key revoked a token is a first-key token again (no assertion possible).
	_, _ = e.mintToken(2)
	var needs bool
	_ = e.admin.Pool.QueryRow(bg(), `SELECT needs_assertion FROM outbox.enrolment_tokens ORDER BY created_at DESC LIMIT 1`).Scan(&needs)
	if needs {
		t.Fatal("a token minted with no active passkey still wants an assertion")
	}
}

// addKey enrols next using an assertion by signer (a later key).
func (e *env) addKey(signer, next *testutil.SoftAuth) {
	e.t.Helper()
	tok, code := e.mintToken(1)
	ab := e.do("POST", "/enrol/assert/begin", map[string]any{"token": tok, "code": code})
	if ab.Code != 200 {
		e.t.Fatalf("assert begin: %d %s", ab.Code, ab.Body.String())
	}
	as, _ := signer.Assert(ab.Body.Bytes(), testutil.Tweak{})
	if w := e.do("POST", "/enrol/assert/finish", map[string]any{"token": tok, "assertion": json.RawMessage(as)}); w.Code != 200 {
		e.t.Fatalf("assert finish: %d %s", w.Code, w.Body.String())
	}
	if w := e.enrolWith(next, tok, code, testutil.Tweak{}); w.Code != 200 {
		e.t.Fatalf("enrol: %d %s", w.Code, w.Body.String())
	}
}

// AC6/AC18: no bot, worker or approval-service database role can mint a token or insert a
// credential; only context_owner mints, and only the approval service completes a ceremony.
func TestBotRolesCannotEnrol(t *testing.T) {
	_ = testutil.Store(t) // migrations and the exclusive lock; the roles below are opened directly
	owner := testutil.OpenRole(t, "context_owner", 1)
	if _, _, _, err := owner.EnrolTokenCreate(bg(), strings.Repeat("c", 64), approval.CodeHash("ABCDEFGH"), "owner", 2, 5*time.Minute); err != nil {
		t.Fatalf("the owner cannot mint: %v", err)
	}
	_, th := newToken(t)
	ch := approval.CodeHash("ABCDEFGH")
	// Token creation: context_owner only (the function checks the session user and the grant).
	for _, role := range []string{"context_mcp", "context_dispatcher", "context_writer", "context_processor", "context_retention", "context_notes", "context_approval"} {
		st := testutil.OpenRole(t, role, 1)
		if _, _, _, err := st.EnrolTokenCreate(bg(), th, ch, "owner", 2, 5*time.Minute); err == nil {
			t.Errorf("%s minted an enrolment token", role)
		}
		if _, err := st.PasskeyRevoke(bg(), "00000000-0000-4000-8000-000000000001", "owner", "x"); err == nil {
			t.Errorf("%s revoked a credential", role)
		}
	}
	// Direct inserts into every approval table fail for every login role, the approval
	// service included (it has functions, not table privileges).
	stmts := []string{
		`INSERT INTO outbox.passkey_credentials (credential_id, credential, label, enrolled_via) VALUES ('\x00112233445566778899aabbccddeeff', '{}', 'x', gen_random_uuid())`,
		`INSERT INTO outbox.enrolment_tokens (token_hash, code_hash, created_by, expires_at, max_uses) VALUES (repeat('a',64), repeat('b',64), 'x', now() + interval '5 minutes', 1)`,
		`INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash, evidence_type, auth_method, approval_channel) VALUES (gen_random_uuid(), gen_random_uuid(), repeat('a',64), repeat('a',64), repeat('a',64), 'R', 'card_tap', 'grok_app_link')`,
		`INSERT INTO outbox.approval_requests (draft_id, draft_digest, content_hash, nonce_hash, link_hash, requested_by, expires_at) VALUES (gen_random_uuid(), repeat('a',64), repeat('a',64), repeat('a',64), repeat('a',64), 'x', now() + interval '5 minutes')`,
		`UPDATE outbox.approvals SET consumed_at = now()`,
		`UPDATE outbox.approval_requests SET state = 'approved'`,
		`UPDATE outbox.passkey_credentials SET revoked_at = NULL`,
		`DELETE FROM outbox.approvals`,
	}
	for _, role := range []string{"context_mcp", "context_dispatcher", "context_writer", "context_processor", "context_retention", "context_notes", "context_approval", "context_owner"} {
		st := testutil.OpenRole(t, role, 1)
		for _, q := range stmts {
			if _, err := st.Pool.Exec(bg(), q); err == nil {
				t.Errorf("%s ran %q", role, q)
			}
		}
	}
}
