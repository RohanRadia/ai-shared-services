package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const (
	hash64 = "ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12"
	draft  = "11111111-2222-3333-4444-555555555555"
)

// fakeMCP answers tools/call like the server does and records what it was asked.
type fakeMCP struct {
	mu     sync.Mutex
	calls  []string
	args   []map[string]any
	tokens []string
	class  string
	state  string
	prev   string
}

func (f *fakeMCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		} `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	f.mu.Lock()
	f.calls = append(f.calls, req.Params.Name)
	f.args = append(f.args, req.Params.Arguments)
	f.tokens = append(f.tokens, r.Header.Get("Authorization"))
	f.mu.Unlock()
	var out any
	switch req.Params.Name {
	case "get_draft_for_approval":
		out = map[string]any{"preview": f.prev, "content_sha256": hash64, "risk_class": f.class, "expires_at": "2026-11-29T10:00:00Z", "state": f.state}
		if f.class == "A" {
			out.(map[string]any)["class_a_routes"] = []map[string]any{
				{"recipient": "alice@example.invalid", "route": "email_in_contacts", "route_label": "on a contact card"},
				{"recipient": "bob@example.invalid", "route": "outbound_history", "route_label": "outbound to this address in the last 90 days\x1b[31m"}}
		}
	case "approve_draft":
		out = map[string]any{"state": "approved"}
	case "reject_draft":
		out = map[string]any{"state": "cancelled"}
	}
	b, _ := json.Marshal(out)
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"content": []map[string]any{{"type": "text", "text": string(b)}}}})
}

func testEnv(t *testing.T, tty bool, input string, f *fakeMCP) (env, *bytes.Buffer) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	var out bytes.Buffer
	return env{
		In: strings.NewReader(input), Out: &out, Err: &out,
		IsTTY:  func() bool { return tty },
		Getenv: func(k string) string { return map[string]string{"CTX_APPROVE_URL": srv.URL + "/mcp"}[k] },
		HTTP:   srv.Client(),
		Token:  func(func(string) string) (string, error) { return "owner-token-value", nil },
	}, &out
}

func newFake() *fakeMCP {
	return &fakeMCP{class: "A", state: "draft", prev: "EMAIL (reply)\nFrom: owner@example.invalid\nTo: alice@example.invalid\nSubject: Re: lunch\n\nThursday works.\n"}
}

// AC9: human-run. Without a terminal nothing is called, not even the preview.
func TestRefusesWithoutATerminal(t *testing.T) {
	f := newFake()
	e, _ := testEnv(t, false, hash64[:4]+"\n", f)
	err := run(context.Background(), []string{"approve", draft}, e)
	if err == nil || !strings.Contains(err.Error(), "interactive terminal") {
		t.Fatalf("no TTY: %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("a call was made without a terminal: %v", f.calls)
	}
}

func TestApprovesOnlyAfterTypingTheHashPrefix(t *testing.T) {
	f := newFake()
	e, out := testEnv(t, true, "AB12\n", f) // case-insensitive
	if err := run(context.Background(), []string{"approve", draft}, e); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 2 || f.calls[0] != "get_draft_for_approval" || f.calls[1] != "approve_draft" {
		t.Fatalf("calls %v", f.calls)
	}
	if f.args[1]["content_sha256"] != hash64 || f.args[1]["draft_id"] != draft {
		t.Fatalf("approve args %v", f.args[1])
	}
	if _, has := f.args[1]["confirm"]; has || len(f.args[1]) != 2 {
		t.Fatalf("approve must send only the id and the full hash: %v", f.args[1])
	}
	for _, tok := range f.tokens {
		if tok != "Bearer owner-token-value" {
			t.Fatalf("auth header %q", tok)
		}
	}
	for _, want := range []string{"To: alice@example.invalid", "Hash " + hash64, "Class A", "approved"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "owner-token-value") {
		t.Fatal("the token was printed")
	}
}

// ADR-0013 C-3 / R53-F3: the card says which class A route applied, per recipient.
func TestPrintsTheClassARoutePerRecipient(t *testing.T) {
	f := newFake()
	e, out := testEnv(t, true, "AB12\n", f)
	if err := run(context.Background(), []string{"approve", draft}, e); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Why class A, per recipient:", "alice@example.invalid: on a contact card",
		"bob@example.invalid: outbound to this address in the last 90 days"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "\x1b") {
		t.Fatal("a control character from the server reached the terminal")
	}
}

func TestWrongOrEmptyAnswerApprovesNothing(t *testing.T) {
	for _, answer := range []string{"\n", "yes\n", "ab13\n", hash64 + "\n", "a\n"} {
		f := newFake()
		e, _ := testEnv(t, true, answer, f)
		err := run(context.Background(), []string{"approve", draft}, e)
		if err == nil || !strings.Contains(err.Error(), "not approved") {
			t.Errorf("answer %q: %v", answer, err)
		}
		if slicesContains(f.calls, "approve_draft") {
			t.Errorf("answer %q: approve_draft was called", answer)
		}
	}
	// No input at all (closed stdin).
	f := newFake()
	e, _ := testEnv(t, true, "", f)
	if err := run(context.Background(), []string{"approve", draft}, e); err == nil || slicesContains(f.calls, "approve_draft") {
		t.Fatalf("closed stdin approved: %v %v", err, f.calls)
	}
}

func TestClassAboveAIsNotApprovedHere(t *testing.T) {
	for _, class := range []string{"B", "E", "G", "C"} {
		f := newFake()
		f.class = class
		e, _ := testEnv(t, true, "ab12\n", f)
		err := run(context.Background(), []string{"approve", draft}, e)
		if err == nil || !strings.Contains(err.Error(), "self-chat") {
			t.Errorf("class %s: %v", class, err)
		}
		if slicesContains(f.calls, "approve_draft") {
			t.Errorf("class %s: approve_draft was called", class)
		}
	}
}

func TestOnlyDraftsAwaitingApprovalAreShown(t *testing.T) {
	f := newFake()
	f.state = "approved"
	e, _ := testEnv(t, true, "ab12\n", f)
	if err := run(context.Background(), []string{"approve", draft}, e); err == nil || slicesContains(f.calls, "approve_draft") {
		t.Fatalf("approved draft: %v %v", err, f.calls)
	}
}

// The preview is untrusted text from the server (and, through it, from a
// received mail): terminal escapes and bidi characters are removed before printing.
func TestPreviewIsCleanedBeforePrinting(t *testing.T) {
	f := newFake()
	f.prev = "Subject: hi\x1b[2J\x1b]0;pwned\x07 \u202egnp.exe\u200b\n\nbody"
	e, out := testEnv(t, true, "x\n", f)
	_ = run(context.Background(), []string{"approve", draft}, e)
	if strings.ContainsAny(out.String(), "\x1b\x07\u202e\u200b") {
		t.Fatalf("control or bidi characters reached the terminal: %q", out.String())
	}
}

func TestReject(t *testing.T) {
	f := newFake()
	e, _ := testEnv(t, true, "", f)
	if err := run(context.Background(), []string{"reject", draft, "--reason", "not_wanted"}, e); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 1 || f.calls[0] != "reject_draft" || f.args[0]["reason"] != "not_wanted" {
		t.Fatalf("calls %v %v", f.calls, f.args)
	}
	e, _ = testEnv(t, true, "", newFake())
	if err := run(context.Background(), []string{"reject", draft, "--reason", "Not now!"}, e); err == nil {
		t.Fatal("free-text reason accepted")
	}
	e, _ = testEnv(t, false, "", newFake())
	if err := run(context.Background(), []string{"reject", draft}, e); err == nil {
		t.Fatal("reject without a terminal")
	}
}

func TestArgumentAndURLChecks(t *testing.T) {
	f := newFake()
	e, _ := testEnv(t, true, "", f)
	for _, args := range [][]string{nil, {"approve"}, {"approve", "not-a-uuid"}, {"bogus", draft}, {"approve", draft, "extra"}} {
		if err := run(context.Background(), args, e); err == nil {
			t.Errorf("args %v accepted", args)
		}
	}
	for _, u := range []string{"", "http://mcp.example.invalid/mcp", "ftp://x/mcp", "https://user:pw@mcp.example.invalid/mcp"} {
		if _, err := checkURL(u); err == nil {
			t.Errorf("url %q accepted", u)
		}
	}
	for _, u := range []string{"https://mcp.example.invalid/mcp", "http://127.0.0.1:8080/mcp", "http://localhost:8080/mcp"} {
		if _, err := checkURL(u); err != nil {
			t.Errorf("url %q refused: %v", u, err)
		}
	}
}

func TestTokenFileMustBePrivate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tok")
	if err := os.WriteFile(path, []byte("secret-token\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	get := func(k string) string { return map[string]string{"CTX_APPROVE_TOKEN_FILE": path}[k] }
	if _, err := loadToken(get); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("world-readable token file: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if tok, err := loadToken(get); err != nil || tok != "secret-token" {
		t.Fatalf("0600 token file: %q %v", tok, err)
	}
	// The token is never read from the environment.
	t.Setenv("CTX_APPROVE_TOKEN", "from-env")
	if _, err := loadToken(func(string) string { return "" }); err == nil {
		t.Fatal("a token was taken from the environment")
	}
	if err := os.WriteFile(path, []byte("two words\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadToken(get); err == nil {
		t.Fatal("malformed token accepted")
	}
}

// Server refusals come back as a code, never the server's text.
func TestRefusalsShowOnlyTheCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"{\"error\":\"not_permitted\",\"message\":\"x\\u001b[31m secret@example.invalid\"}"}]}}`))
	}))
	defer srv.Close()
	c := &client{http: srv.Client(), url: srv.URL, token: "t"}
	_, err := c.call(context.Background(), "approve_draft", nil)
	if err == nil || err.Error() != "refused: not_permitted" {
		t.Fatalf("refusal: %v", err)
	}
	for status, want := range map[int]string{401: "rejected the token", 403: "not_permitted"} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		c = &client{http: s.Client(), url: s.URL, token: "t"}
		if _, err := c.call(context.Background(), "approve_draft", nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("status %d: %v", status, err)
		}
		s.Close()
	}
}

func slicesContains(l []string, v string) bool {
	for _, x := range l {
		if x == v {
			return true
		}
	}
	return false
}

// MS-10 AC18/AC10: ctx-approve refuses on a machine agents drive, before it reads the token
// or calls the server.
func TestRefusesOnTheAgentBox(t *testing.T) {
	f := newFake()
	e, _ := testEnv(t, true, hash64[:4]+"\n", f)
	e.AgentBox = func() []string { return []string{"user:box", "path:/workspace"} }
	tokenRead := false
	e.Token = func(func(string) string) (string, error) { tokenRead = true; return "t", nil }
	err := run(context.Background(), []string{"approve", draft}, e)
	if err == nil || !strings.Contains(err.Error(), "agents drive") {
		t.Fatalf("err = %v", err)
	}
	if tokenRead || len(f.calls) != 0 {
		t.Fatalf("token read=%v calls=%v on the agent box", tokenRead, f.calls)
	}
}
