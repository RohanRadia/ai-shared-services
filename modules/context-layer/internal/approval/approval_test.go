package approval_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/approval"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// fresh makes a draft and a live request for it (class B email unless told otherwise).
func (e *env) fresh(class, body string) (store.OutboxDraft, link) {
	e.t.Helper()
	d := e.draftEmail(class, body)
	return d, e.mustRequest(d)
}

// done closes a draft and its request so the global pending caps do not accumulate.
func (e *env) done(d store.OutboxDraft) {
	e.t.Helper()
	_, _ = e.mcp.CancelDraft(bg(), d.ID, "grokbot-drafter")
	e.replica(`UPDATE outbox.approval_requests SET state = 'expired' WHERE draft_id = '` + d.ID + `'::uuid AND state = 'pending'`)
}

func (e *env) canonHash(d store.OutboxDraft) string {
	e.t.Helper()
	g, ok, err := e.mcp.GetDraft(bg(), d.ID, "grokbot-drafter")
	if err != nil || !ok {
		e.t.Fatalf("get draft: %v %v", ok, err)
	}
	c, err := approval.Build(g.ID, g.Channel, g.Kind, g.Target, g.Payload)
	if err != nil {
		e.t.Fatal(err)
	}
	return c.Hash()
}

func (e *env) auditEvents(draftID string) []map[string]any {
	e.t.Helper()
	rows, err := e.admin.Pool.Query(bg(), `SELECT event, actor_class, content_sha256, detail FROM send_audit.events WHERE draft_id = $1::uuid ORDER BY id`, draftID)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var ev, cls string
		var sha *string
		var detail []byte
		if err := rows.Scan(&ev, &cls, &sha, &detail); err != nil {
			e.t.Fatal(err)
		}
		m := map[string]any{}
		_ = json.Unmarshal(detail, &m)
		m["event"], m["actor_class"] = ev, cls
		out = append(out, m)
	}
	return out
}

func eventOf(evs []map[string]any, name string) map[string]any {
	for _, m := range evs {
		if m["event"] == name {
			return m
		}
	}
	return nil
}

func ready(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.enableChannel("email")
	e.enrol(e.auth)
	return e
}

// The P happy path end to end, and AC7: request, approve, consume audited on the chain
// with the required fields and no IP or user agent.
func TestP_HappyPathAndAudit(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	e := ready(t)
	e.openGate()
	// Migration 063 (BUI-28 r12, SA-RPT-128 C1): passkey claims are class A / F only.
	d, l := e.fresh("A", complaintBody)

	pg := e.do("GET", l.path, nil)
	if pg.Code != 200 || shownBody(pg.Body.String()) != complaintBody {
		t.Fatalf("page %d, body shown %q", pg.Code, shownBody(pg.Body.String()))
	}
	if !contains(pg.Body.String(), approval.Prefix(e.canonHash(d)), "customer1@example.invalid") {
		t.Fatal("page lacks the hash prefix or the recipient")
	}
	if w := e.approve(l, e.auth, testutil.Tweak{}); w.Code != 200 {
		t.Fatalf("approve: %d %s", w.Code, w.Body.String())
	}
	if e.state(d.ID) != "approved" {
		t.Fatalf("state %s", e.state(d.ID))
	}
	var path, by string
	_ = e.admin.Pool.QueryRow(bg(), `SELECT approval_path, approved_by FROM outbox.items WHERE id = $1::uuid`, d.ID).Scan(&path, &by)
	if path != "owner_passkey" || by != "owner_passkey" {
		t.Fatalf("path %s by %s", path, by)
	}
	// Claim consumes the approval atomically; a second claim finds nothing.
	c, err := e.dispatch.OutboxClaim(bg(), "email", "mid-00000001@example.invalid", 5*time.Minute)
	if err != nil || c.Code != "ok" || c.ID != d.ID {
		t.Fatalf("claim: %+v %v", c, err)
	}
	if c2, _ := e.dispatch.OutboxClaim(bg(), "email", "mid-00000002@example.invalid", 5*time.Minute); c2.Code != "none" {
		t.Fatalf("second claim: %+v", c2)
	}
	if e.count(`SELECT count(*) FROM outbox.approvals WHERE draft_id = $1::uuid AND consumed_at IS NOT NULL`, d.ID) != 1 {
		t.Fatal("approval not consumed at claim")
	}
	evs := e.auditEvents(d.ID)
	for _, name := range []string{"approval_requested", "approved", "approval_consumed"} {
		m := eventOf(evs, name)
		if m == nil {
			t.Fatalf("no %s audit event: %v", name, evs)
		}
		if m["evidence"] != "P" || m["approval_channel"] != "grok_app_link" || m["jti"] == nil || m["req"] != l.id {
			t.Errorf("%s detail %v", name, m)
		}
		for _, banned := range []string{"ip", "ua", "user_agent", "remote_addr", "nonce"} {
			if _, ok := m[banned]; ok {
				t.Errorf("%s carries %s", name, banned)
			}
		}
	}
	ap := eventOf(evs, "approved")
	if ap["method"] != "webauthn" || ap["cred"] == nil || ap["actor_class"] != "approval_service" {
		t.Errorf("approved detail %v", ap)
	}
	if res, _ := e.owner.AuditVerify(bg(), nil); !res.OK {
		t.Fatalf("audit chain: %+v", res)
	}
	// No body, address, nonce or token in any log line.
	text := logs.String()
	nonce := l.nonce
	token := strings.TrimPrefix(l.path, "/a/")
	for _, bad := range []string{"complain", "customer1", "example.invalid", nonce, token} {
		if bad != "" && strings.Contains(text, bad) {
			t.Errorf("log contains %q:\n%s", bad, text)
		}
	}
}

// AC4, AC14, AC15, M3: every way an assertion or a request can be wrong fails closed and
// leaves the draft a draft.
func TestP_Negatives(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	e := ready(t)
	other := testutil.NewSoftAuth(rpID, origin) // never enrolled
	zero := uint32(0)

	cases := []struct {
		name string
		tw   testutil.Tweak
		who  *testutil.SoftAuth
	}{
		{"wrong origin", testutil.Tweak{Origin: "https://evil.example.invalid"}, e.auth},
		{"wrong rp id", testutil.Tweak{RPID: "evil.example.invalid"}, e.auth},
		{"uv flag missing (M1)", testutil.Tweak{NoUV: true}, e.auth},
		{"up flag missing", testutil.Tweak{NoUP: true}, e.auth},
		{"wrong challenge", testutil.Tweak{Challenge: []byte("0123456789abcdef0123456789abcdef")}, e.auth},
		{"wrong ceremony type", testutil.Tweak{ClientType: "webauthn.create"}, e.auth},
		{"signed by another key", testutil.Tweak{WrongKey: true}, e.auth},
		{"unknown credential", testutil.Tweak{}, other},
	}
	for _, c := range cases {
		d, l := e.fresh("B", complaintBody)
		w := e.approve(l, c.who, c.tw)
		if w.Code == 200 {
			t.Errorf("%s: approved", c.name)
		}
		if e.state(d.ID) != "draft" {
			t.Errorf("%s: draft moved to %s", c.name, e.state(d.ID))
		}
		e.done(d)
	}
	_ = zero

	// Challenge bound to this draft and nonce: an assertion over ANOTHER request's challenge.
	dA, lA := e.fresh("B", complaintBody)
	dB, lB := e.fresh("B", complaintBody+" two")
	nB, _ := approval.DecodeNonce(lB.nonce)
	chB, _ := approval.Challenge(e.canonHash(dB), nB)
	if w := e.approve(lA, e.auth, testutil.Tweak{Challenge: chB}); w.Code == 200 {
		t.Error("an assertion over another request's challenge was accepted")
	}
	// The right nonce but the other draft's content hash in the challenge.
	nA, _ := approval.DecodeNonce(lA.nonce)
	chBad, _ := approval.Challenge(e.canonHash(dB), nA)
	if w := e.approve(lA, e.auth, testutil.Tweak{Challenge: chBad}); w.Code == 200 {
		t.Error("a challenge not bound to this draft's hash was accepted")
	}
	// Missing and wrong nonce.
	if w := e.begin(lA, ""); w.Code != 403 || code(w) != "nonce_mismatch" {
		t.Errorf("missing nonce: %d %s", w.Code, w.Body.String())
	}
	wrong, _ := approval.NewNonce()
	if w := e.begin(lA, approval.EncodeNonce(wrong)); w.Code != 403 {
		t.Errorf("wrong nonce: %d", w.Code)
	}
	// B's nonce on A's request is also refused.
	if w := e.begin(lA, lB.nonce); w.Code != 403 {
		t.Errorf("another request's nonce: %d", w.Code)
	}
	if e.state(dA.ID) != "draft" || e.state(dB.ID) != "draft" {
		t.Fatal("a draft moved")
	}
	e.done(dA)
	e.done(dB)

	// Expiry (15 minutes at most): an expired request is refused at the page, at begin and in SQL.
	d, l := e.fresh("B", complaintBody)
	e.replica(`UPDATE outbox.approval_requests SET created_at = now() - interval '20 minutes', expires_at = now() - interval '10 minutes' WHERE id = '` + l.id + `'::uuid`)
	if w := e.do("GET", l.path, nil); w.Code != 410 {
		t.Errorf("expired page: %d", w.Code)
	}
	if w := e.begin(l, l.nonce); w.Code != 410 {
		t.Errorf("expired begin: %d", w.Code)
	}
	nn, _ := approval.DecodeNonce(l.nonce)
	r, err := e.approval.ApprovePasskey(bg(), l.id, approval.NonceHash(nn), e.canonHash(d), e.auth.CredID, 9)
	if err != nil || r.OK || r.Code != "request_expired" {
		t.Errorf("expired in SQL: %+v %v", r, err)
	}
	e.done(d)
	// The request table refuses a lifetime over 15 minutes.
	if _, err := e.admin.Pool.Exec(bg(), `UPDATE outbox.approval_requests SET expires_at = created_at + interval '16 minutes' WHERE id = $1::uuid`, l.id); err == nil {
		t.Error("a 16 minute request lifetime was accepted")
	}

	// One-shot: a second approve on the same request fails (page, begin and SQL).
	d, l = e.fresh("B", complaintBody)
	if w := e.approve(l, e.auth, testutil.Tweak{}); w.Code != 200 {
		t.Fatalf("approve: %d %s", w.Code, w.Body.String())
	}
	if w := e.approve(l, e.auth, testutil.Tweak{}); w.Code == 200 {
		t.Error("second approve succeeded")
	}
	nn, _ = approval.DecodeNonce(l.nonce)
	r, _ = e.approval.ApprovePasskey(bg(), l.id, approval.NonceHash(nn), e.canonHash(d), e.auth.CredID, 99)
	if r.OK || r.Code != "request_used" {
		t.Errorf("second approve in SQL: %+v", r)
	}
	if e.count(`SELECT count(*) FROM outbox.approvals WHERE draft_id = $1::uuid`, d.ID) != 1 {
		t.Error("more than one approval row for one request")
	}

	// M3 signCount: 0 is accepted (even repeatedly); a non-zero value must strictly increase.
	_ = logs
}

// M3 / AC16.
func TestP_SignCount(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	e := ready(t)
	try := func(n uint32) (int, string) {
		d, l := e.fresh("B", complaintBody)
		defer e.done(d)
		w := e.approve(l, e.auth, testutil.Tweak{SignCount: &n})
		return w.Code, code(w)
	}
	for _, n := range []uint32{0, 0} {
		if c, _ := try(n); c != 200 {
			t.Fatalf("sign count 0 refused (%d)", c)
		}
	}
	if c, _ := try(7); c != 200 {
		t.Fatalf("sign count 7 refused: %d", c)
	}
	if strings.Contains(logs.String(), approval.SignCountAlert) {
		t.Fatal("alert logged for a good count")
	}
	for _, n := range []uint32{7, 3} { // not strictly increasing
		if c, _ := try(n); c == 200 {
			t.Fatalf("sign count %d after 7 was accepted", n)
		}
	}
	if !logs.Has(t, approval.SignCountAlert) {
		t.Fatal("no approval.signcount.regressed alert line")
	}
	if c, _ := try(8); c != 200 {
		t.Fatalf("sign count 8 after 7 refused: %d", c)
	}
}

// AC3: the edit story. An edited draft has a new hash; the old request and approval are
// refused at the page, at approve (SQL) and at claim.
func TestP_EditedDraftRefusedAtApproveAndClaim(t *testing.T) {
	e := ready(t)
	tamper := func(id string) {
		e.replica(`UPDATE outbox.items SET payload = jsonb_set(payload, '{body_text}', '"edited after approval"'),
		    content_sha256 = outbox.content_digest(target, jsonb_set(payload, '{body_text}', '"edited after approval"'), ref_document_id)
		    WHERE id = '` + id + `'::uuid`)
	}
	// Before approve.
	d, l := e.fresh("B", complaintBody)
	oldHash := e.canonHash(d)
	tamper(d.ID)
	if e.canonHash(d) == oldHash {
		t.Fatal("edit did not change the canonical hash")
	}
	if w := e.do("GET", l.path, nil); w.Code != 410 {
		t.Errorf("edited page: %d", w.Code)
	}
	if w := e.approve(l, e.auth, testutil.Tweak{}); w.Code == 200 {
		t.Error("approved an edited draft")
	}
	nn, _ := approval.DecodeNonce(l.nonce)
	r, _ := e.approval.ApprovePasskey(bg(), l.id, approval.NonceHash(nn), oldHash, e.auth.CredID, 50)
	if r.OK || r.Code != "hash_mismatch" {
		t.Errorf("SQL approve of an edited draft: %+v", r)
	}
	e.done(d)
	// After approve, before claim.
	d, l = e.fresh("B", complaintBody)
	if w := e.approve(l, e.auth, testutil.Tweak{}); w.Code != 200 {
		t.Fatalf("approve: %d", w.Code)
	}
	tamper(d.ID)
	c, err := e.dispatch.OutboxClaim(bg(), "email", "mid-00000009@example.invalid", 5*time.Minute)
	if err != nil || c.Code != "hash_mismatch" || c.ID != "" {
		t.Fatalf("claim of an edited approved draft: %+v %v", c, err)
	}
	if e.state(d.ID) != "cancelled" {
		t.Fatalf("state %s", e.state(d.ID))
	}
}

// AC14/M1 at enrolment: a registration without user verification is refused.
func TestEnrolRequiresUserVerification(t *testing.T) {
	e := newEnv(t)
	tok, code := e.mintToken(2)
	w := e.enrolWith(e.auth, tok, code, testutil.Tweak{NoUV: true})
	if w.Code == 200 {
		t.Fatal("a registration without UV was accepted")
	}
	if e.count(`SELECT count(*) FROM outbox.passkey_credentials`) != 0 {
		t.Fatal("a credential was stored")
	}
	// Attestation "none" is accepted (the software authenticator sends fmt none).
	if w := e.enrolWith(e.auth, tok, code, testutil.Tweak{}); w.Code != 200 {
		t.Fatalf("attestation none refused: %d %s", w.Code, w.Body.String())
	}
}
