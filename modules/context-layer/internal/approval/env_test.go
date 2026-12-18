package approval_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/approval"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// MS-10 tests. Fake data only (example.invalid, +15550100xxx). The database is
// real; the authenticator is a software ECDSA P-256 key; the HTTP service is driven
// in process (httptest.ResponseRecorder, no listener). Nothing is sent anywhere.

const (
	rpID   = "approvals.example.invalid"
	origin = "https://approvals.example.invalid"
)

type env struct {
	t         *testing.T
	admin     *store.Store
	mcp       *store.Store
	owner     *store.Store
	approval  *store.Store
	dispatch  *store.Store
	retention *store.Store
	rp        *approval.RP
	srv       *approval.Server
	auth      *testutil.SoftAuth
	req       *approval.Requester
	eligible  bool
	seq       int
}

func bg() context.Context { return context.Background() }

func newEnv(t *testing.T) *env {
	t.Helper()
	admin := testutil.Store(t)
	e := &env{
		t: t, admin: admin,
		mcp:       testutil.OpenRole(t, "context_mcp", 3),
		owner:     testutil.OpenRole(t, "context_owner", 2),
		approval:  testutil.OpenRole(t, "context_approval", 2),
		dispatch:  testutil.OpenRole(t, "context_dispatcher", 3),
		retention: testutil.OpenRole(t, "context_retention", 2),
		eligible:  true,
	}
	rp, err := approval.NewRP(approval.RPConfig{RPID: rpID, Origins: []string{origin}})
	if err != nil {
		t.Fatal(err)
	}
	e.rp = rp
	recheck := func(context.Context, string, string, json.RawMessage) bool { return e.eligible }
	e.srv = &approval.Server{Enabled: true, RP: rp, DB: e.approval, Recheck: recheck}
	e.req = &approval.Requester{DB: e.mcp, Origin: origin, Enabled: true, Recheck: recheck}
	e.dispatch.SetClassAEligibility(allEligible{})
	e.auth = testutil.NewSoftAuth(rpID, origin)
	return e
}

type allEligible struct{}

func (allEligible) ClassAEligibleIdentity(context.Context, string, string) (bool, string) {
	return true, "test"
}

func (e *env) do(method, path string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	var r *http.Request
	if body != nil {
		b, _ := json.Marshal(body)
		r = httptest.NewRequest(method, path, bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	r.Header.Set("Origin", origin)
	w := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(w, r)
	return w
}

func (e *env) enableChannel(ch string) {
	e.t.Helper()
	if _, err := e.owner.ControlEnable(bg(), ch, "owner_cli", "test_enable"); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) openGate() {
	e.t.Helper()
	if _, err := e.owner.ClassAGateSet(bg(), true, "owner_cli", "test_open"); err != nil {
		e.t.Fatal(err)
	}
}

// enrol runs the whole enrolment ceremony for a.
func (e *env) enrol(a *testutil.SoftAuth) {
	e.t.Helper()
	tok, code := e.mintToken(2)
	if w := e.enrolWith(a, tok, code, testutil.Tweak{}); w.Code != 200 {
		e.t.Fatalf("enrol: %d %s", w.Code, w.Body.String())
	}
}

// mintToken is what `approve-passkey enrol` does on the owner's terminal: a token and a
// short code, hash only in the database.
func (e *env) mintToken(uses int) (token, code string) {
	e.t.Helper()
	tok, th := newToken(e.t)
	code, err := approval.NewEnrolCode()
	if err != nil {
		e.t.Fatal(err)
	}
	if _, _, _, err := e.owner.EnrolTokenCreate(bg(), th, approval.CodeHash(code), "owner", uses, 10*time.Minute); err != nil {
		e.t.Fatal(err)
	}
	return tok, code
}

func newToken(t *testing.T) (token, hash string) {
	t.Helper()
	n, err := approval.NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	token = approval.EncodeNonce(n)
	hash, err = approval.TokenHash(token)
	if err != nil {
		t.Fatal(err)
	}
	return token, hash
}

func (e *env) enrolWith(a *testutil.SoftAuth, token, code string, tw testutil.Tweak) *httptest.ResponseRecorder {
	e.t.Helper()
	w := e.do("POST", "/enrol/begin", map[string]any{"token": token, "code": code})
	if w.Code != 200 {
		return w
	}
	resp, err := a.Register(w.Body.Bytes(), tw)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.do("POST", "/enrol/finish", map[string]any{"token": token, "credential": json.RawMessage(resp)})
}

const complaintBody = "Dear Sir or Madam,\n\nI am writing to complain about my stay.\n\nThe room was not as described."

// draftEmail creates a draft through the real function (as context_mcp).
func (e *env) draftEmail(class, body string) store.OutboxDraft {
	e.t.Helper()
	e.seq++
	target, _ := json.Marshal(map[string]any{"mode": "new", "from": "owner@example.invalid",
		"to": []string{fmt.Sprintf("customer%d@example.invalid", e.seq)}, "cc": []string{}})
	payload, _ := json.Marshal(map[string]any{"subject": "Complaint", "body_text": body})
	d, err := e.mcp.CreateDraft(bg(), "grokbot-drafter", fmt.Sprintf("k-%d", e.seq), "email", "email_new", class, target, payload, nil)
	if err != nil {
		e.t.Fatalf("draft: %v", err)
	}
	return d
}

// link is a request as the card would carry it.
type link struct {
	id, nonce, path string
	l               approval.Link
}

func (e *env) request(d store.OutboxDraft) (link, error) {
	e.t.Helper()
	l, err := e.req.Create(bg(), "grokbot-drafter", d.ID)
	if err != nil {
		return link{}, err
	}
	u, perr := url.Parse(l.URL)
	if perr != nil {
		e.t.Fatal(perr)
	}
	if u.Scheme+"://"+u.Host != origin {
		e.t.Fatalf("link origin %s", u.Host)
	}
	return link{id: l.RequestID, nonce: u.Fragment, path: u.Path, l: l}, nil
}

func (e *env) mustRequest(d store.OutboxDraft) link {
	e.t.Helper()
	l, err := e.request(d)
	if err != nil {
		e.t.Fatalf("request: %v", err)
	}
	return l
}

func (e *env) begin(l link, nonce string) *httptest.ResponseRecorder {
	return e.do("POST", l.path+"/begin", map[string]any{"nonce": nonce})
}

func (e *env) approveRaw(l link, nonce string, assertion []byte) *httptest.ResponseRecorder {
	return e.do("POST", l.path+"/approve", map[string]any{"nonce": nonce, "assertion": json.RawMessage(assertion)})
}

// approve is the whole happy ceremony with one tweak applied to the assertion.
func (e *env) approve(l link, a *testutil.SoftAuth, tw testutil.Tweak) *httptest.ResponseRecorder {
	e.t.Helper()
	w := e.begin(l, l.nonce)
	if w.Code != 200 {
		return w
	}
	as, err := a.Assert(w.Body.Bytes(), tw)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.approveRaw(l, l.nonce, as)
}

func (e *env) state(id string) string {
	e.t.Helper()
	var s string
	if err := e.admin.Pool.QueryRow(bg(), `SELECT state FROM outbox.items WHERE id = $1::uuid`, id).Scan(&s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.admin.Pool.QueryRow(bg(), q, args...).Scan(&n); err != nil {
		e.t.Fatalf("%v\n%s", err, q)
	}
	return n
}

func (e *env) replica(stmts ...string) {
	e.t.Helper()
	tx, err := e.admin.Pool.Begin(bg())
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(bg()) }()
	if _, err := tx.Exec(bg(), `SET LOCAL session_replication_role = replica`); err != nil {
		e.t.Fatal(err)
	}
	for _, s := range stmts {
		if _, err := tx.Exec(bg(), s); err != nil {
			e.t.Fatalf("%v\n%s", err, s)
		}
	}
	if err := tx.Commit(bg()); err != nil {
		e.t.Fatal(err)
	}
}

func code(w *httptest.ResponseRecorder) string {
	var j struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &j)
	return j.Code
}

var preRe = regexp.MustCompile(`(?s)<pre class="block">\n(.*?)</pre>`)

// shownBody is the text a browser would display for the body block: the HTML
// unescaped, without the one newline an HTML parser drops after <pre>.
func shownBody(page string) string {
	m := preRe.FindStringSubmatch(page)
	if m == nil {
		return ""
	}
	return html.UnescapeString(m[1])
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func contains(s string, subs ...string) bool {
	for _, x := range subs {
		if !strings.Contains(s, x) {
			return false
		}
	}
	return true
}

func errCode(w *httptest.ResponseRecorder) string { return code(w) }
