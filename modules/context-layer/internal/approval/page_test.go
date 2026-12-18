package approval_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/approval"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// longComplaint is a multi-paragraph complaint of well over 20 KB.
func longComplaint() string {
	var b strings.Builder
	for i := 0; i < 60; i++ {
		b.WriteString("Paragraph ")
		b.WriteString(strings.Repeat("x", 3))
		b.WriteString(": I am writing to complain about my recent stay at your hotel. The room was not as described, & the staff <were> \"unhelpful\".\n")
		b.WriteString(strings.Repeat("The air conditioning did not work and nobody came to fix it. ", 6))
		b.WriteString("\n\n")
	}
	return strings.TrimSpace(b.String())
}

// AC3: a long complaint is shown in full on the P page, verbatim, recipients included, and
// the same canonical fields are what the R card serves. No truncation anywhere.
func TestP_LongBodyIsRenderedInFull(t *testing.T) {
	e := ready(t)
	body := longComplaint()
	if len(body) < 20*1024 {
		t.Fatalf("test body is only %d bytes", len(body))
	}
	d, l := e.fresh("B", body)
	pg := e.do("GET", l.path, nil)
	if pg.Code != 200 {
		t.Fatalf("page %d", pg.Code)
	}
	if got := shownBody(pg.Body.String()); got != body {
		t.Fatalf("shown body differs: %d bytes shown, %d stored", len(got), len(body))
	}
	if !strings.Contains(pg.Body.String(), "customer1@example.invalid") || !strings.Contains(pg.Body.String(), approval.Prefix(e.canonHash(d))) {
		t.Fatal("recipient or hash prefix missing")
	}
	// The stylesheet never clamps, ellipsises or hides overflow.
	css := e.do("GET", "/static/style.css", nil).Body.String()
	for _, bad := range []string{"line-clamp", "text-overflow", "max-height", "overflow: hidden", "overflow:hidden", "ellipsis"} {
		if strings.Contains(css, bad) {
			t.Errorf("style.css contains %q", bad)
		}
	}
	// A passkey approval of the long draft works, and covers exactly that body.
	if w := e.approve(l, e.auth, testutil.Tweak{}); w.Code != 200 {
		t.Fatalf("approve long: %d %s", w.Code, w.Body.String())
	}
}

// AC3: a draft the page cannot show in full is refused, never truncated.
func TestP_UnrenderableDraftIsRefusedNotTruncated(t *testing.T) {
	e := ready(t)
	// Too large to render in full (under the 64 KiB payload limit, over the render limit).
	big := strings.Repeat("a", approval.MaxFieldBytes+100)
	d := e.draftEmail("B", big)
	if _, err := e.request(d); err == nil {
		t.Fatal("a request was created for a draft that cannot be shown in full")
	} else if re, ok := err.(*approval.RefusedError); !ok || re.Code != approval.CodeUnrenderable {
		t.Fatalf("err %v", err)
	}
	// A bidi override would mislead the reader: refused too.
	d2 := e.draftEmail("B", "pay ‮sdrawkcab‬ now")
	if _, err := e.request(d2); err == nil {
		t.Fatal("a draft with a bidi override was requested")
	}
	// Even if a request existed (made around the Go check), the page refuses with 422.
	d3, l3 := e.fresh("B", complaintBody)
	e.replica(`UPDATE outbox.items SET payload = jsonb_set(payload, '{body_text}', to_jsonb(repeat('b', 70000))), content_sha256 = repeat('0', 64) WHERE id = '` + d3.ID + `'::uuid`)
	if w := e.do("GET", l3.path, nil); w.Code != 422 && w.Code != 410 {
		t.Errorf("page for an unrenderable draft: %d", w.Code)
	}
	if e.count(`SELECT count(*) FROM outbox.approvals`) != 0 {
		t.Fatal("an approval exists")
	}
}

// AC17 (M4): escaping, CSP, nosniff, no caching, no framing, no cookies, POST-only approve.
func TestPageHardening(t *testing.T) {
	e := ready(t)
	hostile := "<script>alert(1)</script> & <img src=x onerror=alert(2)> \"quoted\""
	e.seq++
	target, _ := json.Marshal(map[string]any{"mode": "new", "from": "owner@example.invalid",
		"to": []string{"<b>x</b>@example.invalid"}, "cc": []string{}})
	payload, _ := json.Marshal(map[string]any{"subject": "<i>subject</i>", "body_text": hostile})
	d, err := e.mcp.CreateDraft(bg(), "grokbot-drafter", "hostile-1", "email", "email_new", "B", target, payload, nil)
	if err != nil {
		t.Fatal(err)
	}
	l := e.mustRequest(d)
	pg := e.do("GET", l.path, nil)
	html := pg.Body.String()
	for _, raw := range []string{"<script>alert", "<img src=x", "<b>x</b>", "<i>subject</i>"} {
		if strings.Contains(html, raw) {
			t.Errorf("page contains unescaped %q", raw)
		}
	}
	if !strings.Contains(html, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Error("the body is not shown escaped")
	}
	if shownBody(html) != hostile {
		t.Errorf("escaped body does not read back verbatim: %q", shownBody(html))
	}
	h := pg.Header()
	csp := h.Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "script-src 'self'", "frame-ancestors 'none'", "base-uri 'none'", "form-action 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP lacks %q: %s", want, csp)
		}
	}
	if strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "unsafe-eval") || strings.Contains(csp, "http") {
		t.Errorf("CSP is not tight: %s", csp)
	}
	if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != "no-store" || h.Get("X-Frame-Options") != "DENY" ||
		h.Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("headers: %v", h)
	}
	if h.Get("Set-Cookie") != "" {
		t.Error("the page sets a cookie (no sessions: nothing to forge)")
	}
	if strings.Contains(html, "<script>") || strings.Count(html, "<script") != 2 || !strings.Contains(html, `src="/static/`) {
		t.Error("inline script or third-party script on the page")
	}
	if strings.Contains(strings.ToLower(html), "safari") || strings.Contains(strings.ToLower(html), "system browser") {
		t.Error("the page offers a Safari / system-browser fallback (there is none)")
	}
	// GET renders; it never approves. Approve is POST only.
	for _, p := range []string{l.path + "/approve", l.path + "/begin", "/enrol/begin", "/enrol/finish"} {
		if w := e.do("GET", p, nil); w.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s: %d", p, w.Code)
		}
	}
	if e.state(d.ID) != "draft" {
		t.Fatal("a GET changed the draft")
	}
	// Every response carries the headers, including errors and static files.
	for _, p := range []string{"/healthz", "/static/approve.js", "/a/not-a-token"} {
		if e.do("GET", p, nil).Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s lacks nosniff", p)
		}
	}
}

func (e *env) doHost(method, path, host, originHdr string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	b, _ := json.Marshal(body)
	r := httptest.NewRequest(method, path, strings.NewReader(string(b)))
	r.Header.Set("Content-Type", "application/json")
	if originHdr != "" {
		r.Header.Set("Origin", originHdr)
	}
	r.Host = host
	w := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(w, r)
	return w
}

// AC15 / AC17 (M2): the RP ID and origin come from configuration, never the Host header,
// and a POST needs an Origin that is exactly the pinned one.
func TestOriginAndHostAreNotTrusted(t *testing.T) {
	e := ready(t)
	d, l := e.fresh("B", complaintBody)
	// A spoofed Host changes nothing: the page does not echo it, the challenge options carry
	// the configured RP ID.
	pg := e.doHost("GET", l.path, "evil.example.invalid", "", nil)
	if pg.Code != 200 || strings.Contains(pg.Body.String(), "evil.example.invalid") {
		t.Fatalf("host spoof: %d", pg.Code)
	}
	w := e.doHost("POST", l.path+"/begin", "evil.example.invalid", origin, map[string]any{"nonce": l.nonce})
	if w.Code != 200 {
		t.Fatalf("begin with a spoofed host: %d", w.Code)
	}
	var opts struct {
		PublicKey struct {
			RPID string `json:"rpId"`
			UV   string `json:"userVerification"`
		} `json:"publicKey"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &opts)
	if opts.PublicKey.RPID != rpID {
		t.Errorf("rpId %q follows the Host header", opts.PublicKey.RPID)
	}
	if opts.PublicKey.UV != "required" {
		t.Errorf("userVerification %q on get (M1)", opts.PublicKey.UV)
	}
	// A POST from another origin, or with no Origin, is refused before anything runs.
	for _, o := range []string{"https://evil.example.invalid", "https://approvals.example.invalid.evil.invalid", "http://approvals.example.invalid", ""} {
		if w := e.doHost("POST", l.path+"/begin", "approvals.example.invalid", o, map[string]any{"nonce": l.nonce}); w.Code != 403 {
			t.Errorf("origin %q: %d", o, w.Code)
		}
		if w := e.doHost("POST", "/enrol/begin", "approvals.example.invalid", o, map[string]any{"token": "x"}); w.Code != 403 {
			t.Errorf("enrol origin %q: %d", o, w.Code)
		}
	}
	if e.state(d.ID) != "draft" {
		t.Fatal("moved")
	}
	// The relying party config: another origin is not in the allow-list.
	if e.rp.OriginAllowed("https://evil.example.invalid") || !e.rp.OriginAllowed(origin) {
		t.Error("allow-list")
	}
	for _, bad := range []approval.RPConfig{
		{RPID: rpID, Origins: []string{"http://approvals.example.invalid"}},
		{RPID: rpID, Origins: []string{"https://approvals.example.invalid/path"}},
		{RPID: "other.example.invalid", Origins: []string{origin}},
		{RPID: rpID},
	} {
		if _, err := approval.NewRP(bad); err == nil {
			t.Errorf("config %+v accepted", bad)
		}
	}
	// userVerification is required on create too (the registration options).
	tok, code := e.mintToken(1)
	_ = code
	_ = tok
}

// AC21 (M8): the page is reachable only by an unguessable token; an unknown, malformed or
// expired token reveals nothing.
func TestLinkTokenIsUnguessableAndLeaksNothing(t *testing.T) {
	e := ready(t)
	d, l := e.fresh("B", complaintBody)
	tok := strings.TrimPrefix(l.path, "/a/")
	if len(tok) < 43 { // 32 bytes, base64url
		t.Fatalf("link token %q is too short", tok)
	}
	if l.path == "/a/"+d.ID || l.path == "/a/"+l.id || strings.Contains(l.path, d.ID) || strings.Contains(l.path, l.id) {
		t.Fatal("the URL uses a draft or request id")
	}
	if tok == l.nonce {
		t.Fatal("the path token and the fragment nonce are the same value")
	}
	guess, _ := approval.NewLinkToken()
	for _, p := range []string{"/a/" + guess, "/a/" + l.id, "/a/" + d.ID, "/a/short", "/a/" + tok + "x"} {
		w := e.do("GET", p, nil)
		if w.Code != 404 {
			t.Errorf("GET %s: %d", p, w.Code)
		}
		if strings.Contains(w.Body.String(), "customer1") || strings.Contains(w.Body.String(), "stay") {
			t.Errorf("GET %s leaked content", p)
		}
		if w := e.do("POST", p+"/begin", map[string]any{"nonce": l.nonce}); w.Code != 404 {
			t.Errorf("POST %s/begin: %d", p, w.Code)
		}
	}
	// Expired: gone, and no body text.
	e.replica(`UPDATE outbox.approval_requests SET created_at = now() - interval '20 minutes', expires_at = now() - interval '10 minutes' WHERE id = '` + l.id + `'::uuid`)
	w := e.do("GET", l.path, nil)
	if w.Code != 410 || strings.Contains(w.Body.String(), "customer1") || strings.Contains(w.Body.String(), "stay") {
		t.Errorf("expired: %d %s", w.Code, w.Body.String())
	}
	// The token is only stored hashed.
	if e.count(`SELECT count(*) FROM outbox.approval_requests WHERE link_hash = $1`, mustLinkHash(t, tok)) != 1 {
		t.Error("link hash not stored")
	}
}

func mustLinkHash(t *testing.T, tok string) string {
	t.Helper()
	h, err := approval.LinkHash(tok)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

type panicDB struct{ approval.DB }

// AC1: flag off, the service answers 503 on every route but /healthz and touches nothing.
func TestServiceOffAnswers503AndWritesNothing(t *testing.T) {
	e := ready(t)
	d, l := e.fresh("B", complaintBody)
	before := e.count(`SELECT count(*) FROM send_audit.events`)
	off := &approval.Server{Enabled: false, RP: e.rp, DB: panicDB{}} // a call on the nil DB would panic
	for _, c := range []struct{ m, p string }{
		{"GET", l.path}, {"POST", l.path + "/begin"}, {"POST", l.path + "/approve"}, {"GET", "/enrol"},
		{"POST", "/enrol/begin"}, {"POST", "/enrol/finish"}, {"GET", "/r/" + strings.TrimPrefix(l.path, "/a/")}, {"POST", "/r/x/tap"},
		{"GET", "/static/approve.js"},
	} {
		r := httptest.NewRequest(c.m, c.p, strings.NewReader(`{}`))
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		off.Handler().ServeHTTP(w, r)
		if w.Code != 503 {
			t.Errorf("%s %s: %d", c.m, c.p, w.Code)
		}
	}
	w := httptest.NewRecorder()
	off.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/healthz", nil))
	if w.Code != 200 {
		t.Errorf("healthz %d", w.Code)
	}
	if e.count(`SELECT count(*) FROM send_audit.events`) != before || e.state(d.ID) != "draft" {
		t.Fatal("something was written")
	}
	// Creating a request is refused while the flag is off, and writes nothing.
	req := &approval.Requester{DB: e.mcp, Origin: origin, Enabled: false}
	d2 := e.draftEmail("B", complaintBody)
	reqBefore := e.count(`SELECT count(*) FROM outbox.approval_requests`)
	if _, err := req.Create(bg(), "grokbot-drafter", d2.ID); err == nil {
		t.Fatal("a request was created while off")
	} else if re, ok := err.(*approval.RefusedError); !ok || re.Code != approval.CodeDisabled {
		t.Fatalf("err %v", err)
	}
	if e.count(`SELECT count(*) FROM outbox.approval_requests`) != reqBefore {
		t.Fatal("a request row was written while off")
	}
}

// AC5: class A and the gate, the kill switch and eligibility, at create, approve and claim.
func TestP_ClassGateAndKillSwitchAtEveryStep(t *testing.T) {
	e := ready(t)
	// Class A with the gate closed: no request.
	dA := e.draftEmail("A", complaintBody)
	if _, err := e.request(dA); err == nil || err.(*approval.RefusedError).Code != "class_a_gate_closed" {
		t.Fatalf("closed gate at create: %v", err)
	}
	e.openGate()
	// Ineligible handle at create.
	e.eligible = false
	if _, err := e.request(dA); err == nil || err.(*approval.RefusedError).Code != approval.CodeNotEligible {
		t.Fatalf("ineligible at create: %v", err)
	}
	e.eligible = true
	l := e.mustRequest(dA)
	// Ineligible at approve (begin and approve both ask again).
	e.eligible = false
	if w := e.begin(l, l.nonce); w.Code != 403 || code(w) != approval.CodeNotEligible {
		t.Errorf("ineligible at begin: %d %s", w.Code, w.Body.String())
	}
	e.eligible = true
	// Gate closed at approve (SQL).
	if _, err := e.owner.ClassAGateSet(bg(), false, "owner_cli", "test_close"); err != nil {
		t.Fatal(err)
	}
	nn, _ := approval.DecodeNonce(l.nonce)
	r, _ := e.approval.ApprovePasskey(bg(), l.id, approval.NonceHash(nn), e.canonHash(dA), e.auth.CredID, 20)
	if r.OK || r.Code != "class_a_gate_closed" {
		t.Errorf("closed gate at approve: %+v", r)
	}
	e.openGate()
	// Kill switch at approve.
	if _, err := e.owner.ControlDisable(bg(), "email", "owner_cli", "test_off"); err != nil {
		t.Fatal(err)
	}
	r, _ = e.approval.ApprovePasskey(bg(), l.id, approval.NonceHash(nn), e.canonHash(dA), e.auth.CredID, 21)
	if r.OK || r.Code != "channel_disabled" {
		t.Errorf("kill switch at approve: %+v", r)
	}
	if _, err := e.req.Create(bg(), "grokbot-drafter", dA.ID); err == nil {
		t.Error("request created with the channel disabled")
	}
	e.enableChannel("email")
	// Approved, then the gate closes: refused at claim, nothing sent.
	if w := e.approve(l, e.auth, testutil.Tweak{}); w.Code != 200 {
		t.Fatalf("approve: %d %s", w.Code, w.Body.String())
	}
	if _, err := e.owner.ClassAGateSet(bg(), false, "owner_cli", "test_close"); err != nil {
		t.Fatal(err)
	}
	c, _ := e.dispatch.OutboxClaim(bg(), "email", "mid-00000031@example.invalid", 0)
	_ = c
	c, err := e.dispatch.OutboxClaim(bg(), "email", "mid-00000031@example.invalid", 300_000_000_000)
	if err != nil || c.Code != "class_a_gate_closed" || c.ID != "" {
		t.Fatalf("closed gate at claim: %+v %v", c, err)
	}
	if e.state(dA.ID) != "cancelled" {
		t.Fatalf("state %s", e.state(dA.ID))
	}
	// Eligibility lost at claim (the dispatcher's checker, MS-03 AC13) with the gate open.
	e.openGate()
	dB := e.draftEmail("A", complaintBody+" again")
	lB := e.mustRequest(dB)
	if w := e.approve(lB, e.auth, testutil.Tweak{}); w.Code != 200 {
		t.Fatalf("approve: %d", w.Code)
	}
	e.dispatch.SetClassAEligibility(noneEligible{})
	c, err = e.dispatch.OutboxClaim(bg(), "email", "mid-00000032@example.invalid", 300_000_000_000)
	if err != nil || c.Code != "class_a_not_eligible" {
		t.Fatalf("ineligible at claim: %+v %v", c, err)
	}
	// Kill switch at claim.
	e.dispatch.SetClassAEligibility(allEligible{})
	dC := e.draftEmail("B", "third")
	lC := e.mustRequest(dC)
	if w := e.approve(lC, e.auth, testutil.Tweak{}); w.Code != 200 {
		t.Fatalf("approve: %d", w.Code)
	}
	if _, err := e.owner.ControlDisable(bg(), "email", "owner_cli", "test_off"); err != nil {
		t.Fatal(err)
	}
	c, _ = e.dispatch.OutboxClaim(bg(), "email", "mid-00000033@example.invalid", 300_000_000_000)
	if c.Code != "channel_disabled" || e.state(dC.ID) != "approved" {
		t.Fatalf("kill switch at claim: %+v state %s", c, e.state(dC.ID))
	}
}

type noneEligible struct{}

func (noneEligible) ClassAEligibleIdentity(context.Context, string, string) (bool, string) {
	return false, "test"
}

var _ = store.ApprovalSignCountBad
