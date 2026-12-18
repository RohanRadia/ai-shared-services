package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

const secretArg = "super-secret-argument-phrase"

func scopedClient(name, token string, sc Scope, exp time.Time) ClientCredential {
	sum := sha256.Sum256([]byte(token))
	return ClientCredential{Name: name, Hash: sum[:], Tools: sc.Tools, SyncSources: sc.SyncSources, ExpiresAt: exp}
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func auditLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(buf.String(), "\n") {
		if !strings.Contains(line, `"mcp.audit"`) {
			continue
		}
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	return out
}

func rpc(t *testing.T, url, token, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func callBody(tool string) string {
	return `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"` + tool + `","arguments":{"query":"` + secretArg + `"}}}`
}

const listBody = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`

func listedTools(t *testing.T, body string) []string {
	t.Helper()
	var resp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("tools/list body %q: %v", body, err)
	}
	var names []string
	for _, tl := range resp.Result.Tools {
		names = append(names, tl.Name)
	}
	return names
}

func TestFFVL20_NotesClientCannotCallMailTools(t *testing.T) {
	buf := captureLogs(t)
	notes := Templates()[TemplateGrokbotBox]
	s := New(nil, embed.Hash{}, AuthConfig{Clients: []ClientCredential{
		scopedClient("grokbot-box", "notes-token", notes, time.Now().Add(30*24*time.Hour)),
	}, RatePerMinute: 1000, IPRatePerMinute: 1000})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	for _, tool := range []string{"search", "get_thread", "get_document", "list_recent", "resolve_person"} {
		status, body := rpc(t, srv.URL, "notes-token", callBody(tool))
		if status != http.StatusForbidden || !strings.Contains(body, "tool_not_permitted") ||
			!strings.Contains(body, `"code":-32003`) || !strings.Contains(body, `"id":7`) {
			t.Fatalf("%s: status %d body %s", tool, status, body)
		}
	}
	status, body := rpc(t, srv.URL, "notes-token", listBody)
	if status != http.StatusOK {
		t.Fatalf("tools/list status %d: %s", status, body)
	}
	for _, name := range listedTools(t, body) {
		if slices.Contains(MailTools, name) {
			t.Fatalf("tools/list exposes %s to a notes client", name)
		}
	}
	rows := auditLines(t, buf)
	if len(rows) != 5 {
		t.Fatalf("audit rows %d: %s", len(rows), buf.String())
	}
	for _, row := range rows {
		if row["client"] != "grokbot-box" || row["status"] != float64(403) || row["tool"] == "" {
			t.Fatalf("audit row %v", row)
		}
	}
	if strings.Contains(buf.String(), secretArg) || strings.Contains(buf.String(), "notes-token") {
		t.Fatalf("log leaked arguments or token: %s", buf.String())
	}
}

func TestFFVL20_NoToolsMeansNoTools(t *testing.T) {
	raw := `{"tokens":[
	 {"name":"no-key","hash":"` + HashToken("t1") + `"},
	 {"name":"empty","hash":"` + HashToken("t2") + `","tools":[]},
	 {"name":"null","hash":"` + HashToken("t3") + `","tools":null}]}`
	clients, err := ParseTokenRegistry(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"t1", "t2", "t3"} {
		// Per-IP burst is capped at 30 requests; ClassifiedTools() now reaches 30,
		// so test tools/list on a fresh server instance to stay within burst without
		// relaxing the production cap.
		s := New(nil, embed.Hash{}, AuthConfig{Clients: clients, RatePerMinute: 1000, IPRatePerMinute: 1000})
		srv := httptest.NewServer(s.Handler())
		t.Cleanup(srv.Close)
		for _, tool := range ClassifiedTools() {
			if status, body := rpc(t, srv.URL, token, callBody(tool)); status != http.StatusForbidden {
				t.Fatalf("%s/%s: status %d %s", token, tool, status, body)
			}
		}
		sList := New(nil, embed.Hash{}, AuthConfig{Clients: clients, RatePerMinute: 1000, IPRatePerMinute: 1000})
		srvList := httptest.NewServer(sList.Handler())
		t.Cleanup(srvList.Close)
		status, body := rpc(t, srvList.URL, token, listBody)
		if status != http.StatusOK || len(listedTools(t, body)) != 0 {
			t.Fatalf("%s: tools/list %d %s", token, status, body)
		}
	}
}

func TestFFVL20_ExpiredEntryIs401AndAudited(t *testing.T) {
	buf := captureLogs(t)
	s := New(nil, embed.Hash{}, AuthConfig{Clients: []ClientCredential{
		scopedClient("old-client", "old-token", Templates()[TemplateExisting], time.Now().Add(-time.Minute)),
	}, RatePerMinute: 1000, IPRatePerMinute: 1000})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	status, _ := rpc(t, srv.URL, "old-token", callBody("search"))
	if status != http.StatusUnauthorized {
		t.Fatalf("status %d", status)
	}
	rows := auditLines(t, buf)
	if len(rows) != 1 || rows[0]["client"] != "old-client" || rows[0]["tool"] != "search" || rows[0]["status"] != float64(401) {
		t.Fatalf("audit %v", rows)
	}
	if strings.Contains(buf.String(), "old-token") || strings.Contains(buf.String(), secretArg) {
		t.Fatalf("log leaked: %s", buf.String())
	}
	// An unknown token is a plain 401 with no audit row.
	buf.Reset()
	if status, _ := rpc(t, srv.URL, "nope", callBody("search")); status != http.StatusUnauthorized || len(auditLines(t, buf)) != 0 {
		t.Fatalf("unknown token: %d %s", status, buf.String())
	}
}

func TestFFVL20_PermittedToolStillWorks(t *testing.T) {
	st := testutil.Store(t)
	s := New(st, embed.Hash{}, AuthConfig{Clients: []ClientCredential{
		scopedClient("migrated", "mig-token", Templates()[TemplateExisting], time.Time{}),
	}, LegacyToken: "legacy-tok", RatePerMinute: 1000, IPRatePerMinute: 1000})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	for _, token := range []string{"mig-token"} {
		status, body := rpc(t, srv.URL, token, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"source_health","arguments":{}}}`)
		if status != http.StatusOK || !strings.Contains(body, "sources") || strings.Contains(body, "tool_not_permitted") {
			t.Fatalf("%s: status %d body %s", token, status, body)
		}
		_, list := rpc(t, srv.URL, token, listBody)
		got := listedTools(t, list)
		slices.Sort(got)
		if !slices.Equal(got, ExistingTools()) {
			t.Fatalf("%s lists %v, want %v", token, got, ExistingTools())
		}
	}
}

// Layer a alone: the SDK handler with no HTTP check in front of it. A store
// of nil proves the tool handler never ran (it would panic).
func TestFFVL20_MiddlewareAloneDenies(t *testing.T) {
	notes := Templates()[TemplateGrokbotBox]
	s := New(nil, embed.Hash{}, AuthConfig{Clients: []ClientCredential{
		scopedClient("grokbot-box", "x", notes, time.Now().Add(time.Hour)),
	}})
	inner := mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return s.mcp },
		&mcpsdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	for _, tc := range []struct{ name, client string }{
		{"notes client", "grokbot-box"},
		{"unknown client", "ghost"},
		{"no client", ""},
	} {
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.client != "" {
				r = AnnotateRequest(r, tc.client)
			}
			inner.ServeHTTP(w, r)
		})
		for _, tool := range []string{"search", "get_document", "create_task"} {
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(callBody(tool)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if !strings.Contains(rec.Body.String(), "tool_not_permitted") || strings.Contains(rec.Body.String(), "documents") {
				t.Fatalf("%s/%s: %d %s", tc.name, tool, rec.Code, rec.Body.String())
			}
		}
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(listBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		for _, name := range listedTools(t, rec.Body.String()) {
			if slices.Contains(MailTools, name) {
				t.Fatalf("%s: tools/list exposes %s", tc.name, name)
			}
		}
	}
}

// Layer b alone: protect() with a handler that must never run.
func TestFFVL20_HTTPLayerAloneDenies(t *testing.T) {
	buf := captureLogs(t)
	s := &Server{gate: newGate(AuthConfig{Clients: []ClientCredential{
		scopedClient("grokbot-box", "x", Templates()[TemplateGrokbotBox], time.Now().Add(time.Hour)),
	}, RatePerMinute: 100, IPRatePerMinute: 100})}
	ran := false
	h := s.protect(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { ran = true }))
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"tools/call","params":{"name":"search"}}`))
	req.Header.Set("Authorization", "Bearer x")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if ran || rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"id":null`) {
		t.Fatalf("ran=%v code=%d body=%s", ran, rec.Code, rec.Body.String())
	}
	if rows := auditLines(t, buf); len(rows) != 1 || rows[0]["status"] != float64(403) {
		t.Fatalf("audit %v", rows)
	}
}

func TestFFVL20_BatchCannotCallNonPermittedTool(t *testing.T) {
	notes := Templates()[TemplateGrokbotBox]
	s := New(nil, embed.Hash{}, AuthConfig{Clients: []ClientCredential{
		scopedClient("grokbot-box", "x", notes, time.Now().Add(time.Hour)),
	}, RatePerMinute: 1000, IPRatePerMinute: 1000})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	batch := `[` + listBody + `,` + callBody("search") + `]`
	if status, body := rpc(t, srv.URL, "x", batch); status != http.StatusForbidden || !strings.Contains(body, "tool_not_permitted") {
		t.Fatalf("batch via protect: %d %s", status, body)
	}
	// Layer a on its own, with a body the HTTP layer cannot classify.
	inner := mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return s.mcp },
		&mcpsdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	for _, body := range []string{batch, `[` + callBody("search") + `]`} {
		req := AnnotateRequest(httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body)), "grokbot-box")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		inner.ServeHTTP(rec, req)
		if strings.Contains(rec.Body.String(), "documents") {
			t.Fatalf("batch reached the handler: %s", rec.Body.String())
		}
	}
}

func TestFFVL20_SyncNowScope(t *testing.T) {
	f := &fakeSync{}
	s := newFakeServer(f)
	s.gate.replaceClients([]ClientCredential{
		existingClient("client-a"),
		scopedClient("grokbot-box", "a", Templates()[TemplateGrokbotBox], time.Now().Add(time.Hour)),
		scopedClient("claude-code", "c", Templates()[TemplateClaudeCode], time.Now().Add(time.Hour)),
		scopedClient("nosync", "b", Scope{Tools: []string{"sync_now"}}, time.Time{}),
	})
	for _, c := range []struct{ client, args string }{
		{"grokbot-box", `{"source":"icloud_mail"}`},
		{"grokbot-box", `{"source":"reconcile"}`},
		{"claude-code", `{"source":"reconcile"}`},
		{"nosync", `{"source":"icloud_mail"}`},
		{"ghost", `{"source":"icloud_mail"}`},
	} {
		res, err := callSync(s, c.client, c.args)
		if err != nil || !res.IsError || !strings.Contains(textOf(t, res), "source_not_permitted") {
			t.Fatalf("%s: %v %v", c.client, res, err)
		}
	}
	if f.created() != 0 {
		t.Fatalf("refused calls inserted %d rows", f.created())
	}
	// A permitted notes source passes scope and is a valid source since VL-01.
	if res, _ := callSync(s, "grokbot-box", `{"source":"notes"}`); strings.Contains(textOf(t, res), "source_not_permitted") || strings.Contains(textOf(t, res), "unsupported") {
		t.Fatalf("notes source: %q", textOf(t, res))
	}
	if res, _ := callSync(s, "client-a", `{"source":"icloud_mail"}`); strings.Contains(textOf(t, res), "source_not_permitted") {
		t.Fatalf("existing client refused: %q", textOf(t, res))
	}
}

// Security Reviewer C1: the legacy MCP_AUTH_TOKEN is deny-all. It still authenticates
// (so the refusal is audited), but it may call no tool, sees an empty
// tools/list, and may sync no source.
func TestFFVL20_LegacyTokenIsDenyAll(t *testing.T) {
	g := newGate(AuthConfig{LegacyToken: "tok"})
	if sc := g.scopeFor(LegacyClientName); len(sc.Tools) != 0 || len(sc.SyncSources) != 0 {
		t.Fatalf("legacy scope %v %v, want none", sc.Tools, sc.SyncSources)
	}
	buf := captureLogs(t)
	st := testutil.Store(t)
	s := New(st, embed.Hash{}, AuthConfig{LegacyToken: "legacy-tok", RatePerMinute: 1000, IPRatePerMinute: 1000})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	for _, tool := range append(ExistingTools(), "search_notes") {
		status, body := rpc(t, srv.URL, "legacy-tok", callBody(tool))
		if status != http.StatusForbidden || !strings.Contains(body, "tool_not_permitted") {
			t.Fatalf("legacy %s: status %d body %s", tool, status, body)
		}
	}
	if _, list := rpc(t, srv.URL, "legacy-tok", listBody); len(listedTools(t, list)) != 0 {
		t.Fatalf("legacy tools/list not empty: %s", list)
	}
	if strings.Contains(buf.String(), secretArg) {
		t.Fatal("arguments logged")
	}
	for _, row := range auditLines(t, buf) {
		if row["client"] != LegacyClientName || row["status"] != float64(http.StatusForbidden) {
			t.Fatalf("audit row %v", row)
		}
	}
}

// Security Reviewer S-2: a client-controlled tool name is logged only if it matches
// ^[a-z_]{1,64}$; anything else is logged as "invalid".
func TestFFVL20_LogToolNameSanitised(t *testing.T) {
	for in, want := range map[string]string{
		"search":                "search",
		"search_notes":          "search_notes",
		"":                      "invalid",
		"Search":                "invalid",
		"search1":               "invalid",
		"search\nforged=1":      "invalid",
		"a b":                   "invalid",
		strings.Repeat("a", 64): strings.Repeat("a", 64),
		strings.Repeat("a", 65): "invalid",
		"tool\u2028x":           "invalid",
	} {
		if got := logToolName(in); got != want {
			t.Errorf("logToolName(%q) = %q, want %q", in, got, want)
		}
	}
	// End to end: a refused call with a hostile tool name is audited as "invalid".
	buf := captureLogs(t)
	s := newFakeServer(&fakeSync{})
	s.gate.replaceClients([]ClientCredential{scopedClient("box", "box-tok", Templates()[TemplateGrokbotBox], time.Now().Add(time.Hour))})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	hostile := "Evil\\nclient=owner"
	status, _ := rpc(t, srv.URL, "box-tok", `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"`+hostile+`","arguments":{}}}`)
	if status != http.StatusForbidden {
		t.Fatalf("status %d", status)
	}
	rows := auditLines(t, buf)
	if len(rows) != 1 || rows[0]["tool"] != "invalid" {
		t.Fatalf("audit rows %v", rows)
	}
	if strings.Contains(buf.String(), "Evil") || strings.Contains(buf.String(), "client=owner") {
		t.Fatalf("raw tool name logged: %s", buf.String())
	}
}

// Security Reviewer S-1: a request the HTTP layer cannot parse still reaches the SDK
// check, which refuses it and writes an mcp.denied line (sanitised tool name,
// no arguments).
func TestFFVL20_SDKDenialIsAudited(t *testing.T) {
	buf := captureLogs(t)
	s := newFakeServer(&fakeSync{})
	s.gate.replaceClients([]ClientCredential{scopedClient("box", "box-tok", Templates()[TemplateGrokbotBox], time.Now().Add(time.Hour))})
	for _, tool := range []string{"search", "Bad Name!"} {
		ctx := store.WithActor(context.Background(), "box")
		_, err := s.scopeMiddleware(func(context.Context, string, mcpsdk.Request) (mcpsdk.Result, error) {
			t.Fatal("handler ran for a refused tool")
			return nil, nil
		})(ctx, "tools/call", &mcpsdk.CallToolRequest{Params: &mcpsdk.CallToolParamsRaw{Name: tool, Arguments: json.RawMessage(`{"query":"` + secretArg + `"}`)}})
		if err == nil || !strings.Contains(err.Error(), "tool_not_permitted") {
			t.Fatalf("%s: err %v", tool, err)
		}
	}
	var denied []map[string]any
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, `"mcp.denied"`) {
			var row map[string]any
			if err := json.Unmarshal([]byte(line), &row); err != nil {
				t.Fatal(err)
			}
			denied = append(denied, row)
		}
	}
	if len(denied) != 2 || denied[0]["tool"] != "search" || denied[1]["tool"] != "invalid" ||
		denied[0]["client"] != "box" || denied[0]["layer"] != "sdk" {
		t.Fatalf("mcp.denied rows %v", denied)
	}
	if strings.Contains(buf.String(), secretArg) {
		t.Fatal("arguments logged")
	}
}

func TestFFVL20_RegistryNinetyDayRule(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	h := HashToken("x")
	entry := func(name, extra string) string {
		return `{"name":"` + name + `","hash":"` + h + `",` + extra + `}`
	}
	notes := `"tools":["search_notes","sync_now"],"sync_sources":["notes"]`
	raw := `{"tokens":[` + strings.Join([]string{
		entry("ok-created", notes+`,"created_at":"2026-11-01T00:00:00Z","expires_at":"2027-01-30T00:00:00Z"`),
		entry("too-long-created", notes+`,"created_at":"2026-11-01T00:00:00Z","expires_at":"2027-02-05T00:00:00Z"`),
		entry("no-expiry", notes),
		entry("ok-no-created", notes+`,"expires_at":"2027-02-20T00:00:00Z"`),
		entry("too-long-no-created", notes+`,"expires_at":"2027-03-01T00:00:00Z"`),
		entry("reconcile-no-expiry", `"tools":["request_reconcile"]`),
		entry("mail-no-expiry", `"tools":["search"]`),
	}, ",") + `]}`
	clients, err := parseTokenRegistryAt(raw, now)
	if err != nil {
		t.Fatal(err)
	}
	granted := map[string]bool{}
	for _, c := range clients {
		granted[c.Name] = len(c.Tools) > 0
		if !granted[c.Name] && len(c.SyncSources) != 0 {
			t.Fatalf("%s kept sync sources", c.Name)
		}
	}
	want := map[string]bool{"ok-created": true, "too-long-created": false, "no-expiry": false,
		"ok-no-created": true, "too-long-no-created": false, "reconcile-no-expiry": false, "mail-no-expiry": true}
	for k, v := range want {
		if granted[k] != v {
			t.Errorf("%s granted=%v, want %v", k, granted[k], v)
		}
	}
}

func TestFFVL20_RegistryHashAlias(t *testing.T) {
	h := HashToken("abc")
	c, err := ParseTokenRegistry(`{"tokens":[{"name":"a","token_sha256":"` + h + `","tools":["search"]}]}`)
	if err != nil || len(c) != 1 || len(c[0].Hash) != 32 || !slices.Equal(c[0].Tools, []string{"search"}) {
		t.Fatalf("alias: %v %+v", err, c)
	}
	if _, err := ParseTokenRegistry(`{"tokens":[{"name":"a","hash":"` + h + `","token_sha256":"` + h + `"}]}`); err != nil {
		t.Fatalf("matching pair: %v", err)
	}
	if _, err := ParseTokenRegistry(`{"tokens":[{"name":"a","hash":"` + h + `","token_sha256":"` + HashToken("other") + `"}]}`); err == nil {
		t.Fatal("mismatched hash and token_sha256 accepted")
	}
	if _, err := ParseTokenRegistry(`{"tokens":[{"name":"legacy","hash":"` + h + `"}]}`); err == nil {
		t.Fatal("reserved name legacy accepted")
	}
}

func TestFFVL20_SameClientsSeesScopeChanges(t *testing.T) {
	base := scopedClient("a", "t", Scope{Tools: []string{"search"}, SyncSources: []string{"icloud_mail"}}, time.Time{})
	g := newGate(AuthConfig{Clients: []ClientCredential{base}})
	if !g.sameClients([]ClientCredential{base}) {
		t.Fatal("identical set reported as changed")
	}
	mut := []func(c *ClientCredential){
		func(c *ClientCredential) { c.Tools = []string{"search", "get_thread"} },
		func(c *ClientCredential) { c.Tools = nil },
		func(c *ClientCredential) { c.SyncSources = nil },
		func(c *ClientCredential) { c.ExpiresAt = time.Now().Add(time.Hour) },
		func(c *ClientCredential) { c.CreatedAt = time.Now() },
	}
	for i, m := range mut {
		c := base
		m(&c)
		if g.sameClients([]ClientCredential{c}) {
			t.Fatalf("change %d not detected", i)
		}
	}
}

func TestFFVL20_RegistryRejectsDuplicateNames(t *testing.T) {
	h := strings.Repeat("ab", 32)
	raw := `{"tokens":[{"name":"dup","hash":"` + h + `","tools":["search"]},{"name":"dup","hash":"` + strings.Repeat("cd", 32) + `","tools":[]}]}`
	if _, err := ParseTokenRegistry(raw); err == nil || !strings.Contains(err.Error(), "duplicate name") {
		t.Fatalf("duplicate names accepted: %v", err)
	}
}

// A registry entry named "legacy" must stop startup with an error that names
// the cause and the fix, and must not be loaded on a reload either.
func TestFFVL20_LegacyRegistryNameFailsStartup(t *testing.T) {
	raw := `{"tokens":[{"name":"legacy","hash":"` + strings.Repeat("ab", 32) + `","tools":["search"]}]}`
	_, err := ParseAuth("", raw, 0, 0, 0)
	if !errors.Is(err, ErrReservedLegacyName) {
		t.Fatalf("startup with a legacy registry entry: err = %v", err)
	}
	for _, want := range []string{`named "legacy"`, "reserved for the MCP_AUTH_TOKEN", "fix: rename or revoke"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	// Also with a legacy env token configured: still refused.
	if _, err := ParseAuth("some-legacy-token", raw, 0, 0, 0); !errors.Is(err, ErrReservedLegacyName) {
		t.Fatalf("with MCP_AUTH_TOKEN set: err = %v", err)
	}
	// A reload parses with the same function, so it errors and keeps the
	// previous set (reloadTokens returns before replaceClients).
	if _, perr := ParseTokenRegistry(raw); perr == nil {
		t.Fatal("reload accepted a legacy entry")
	}
}
