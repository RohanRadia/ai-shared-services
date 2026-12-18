package mcp_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/example-org/ai-context-layer/internal/devimap"
	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/mcp"
	"github.com/example-org/ai-context-layer/internal/normalize"
	imap "github.com/example-org/ai-context-layer/internal/sources/imap"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

func TestEmailIngestIsSearchableOverMCP(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()

	_, ln, err := devimap.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	host, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	var portN int
	if _, err := fmt.Sscan(port, &portN); err != nil {
		t.Fatal(err)
	}

	src := &imap.Source{
		Host: host, Port: portN, TLS: false,
		Username: devimap.Username, Password: devimap.Password,
		Mailboxes: []string{"INBOX"}, Batch: 50,
		AllowPlaintext: true, // the fixture server has no TLS
	}
	runner := &ingest.Runner{Store: st}
	if err := runner.Run(ctx, src); err != nil {
		t.Fatal(err)
	}
	if err := runner.Run(ctx, src); err != nil {
		t.Fatal(err)
	}
	n, err := st.CountRaw(ctx, "email")
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("ingested %d emails, want 3 (the second pull must not duplicate)", n)
	}

	owner := map[string]bool{"owner@example.com": true}
	proc := &ingest.Processor{
		Store:    st,
		Embedder: embed.Hash{},
		Normalizers: map[string]ingest.Normalizer{
			"email": normalize.Email{Owner: normalize.Owner{Emails: owner}},
		},
	}
	done, err := proc.Once(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if done != 3 {
		t.Fatalf("processed %d, want 3", done)
	}

	httpSrv := &http.Server{Handler: mcp.New(st, embed.Hash{}, mcp.AuthConfig{Clients: []mcp.ClientCredential{e2eClient("test-token")}}).Handler()}
	mcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = httpSrv.Serve(mcpLn) }()
	t.Cleanup(func() {
		shut, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shut)
	})

	unauth, err := http.Get("http://" + mcpLn.Addr().String() + "/mcp")
	if err != nil {
		t.Fatal(err)
	}
	unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status %d", unauth.StatusCode)
	}
	health, err := http.Get("http://" + mcpLn.Addr().String() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	health.Body.Close()
	if health.StatusCode != http.StatusOK {
		t.Fatalf("health status %d", health.StatusCode)
	}

	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(ctx, &mcpsdk.StreamableClientTransport{
		Endpoint:             "http://" + mcpLn.Addr().String() + "/mcp",
		DisableStandaloneSSE: true,
		HTTPClient:           &http.Client{Transport: bearer("test-token")},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	result, err := session.CallTool(ctx, &mcpsdk.CallToolParams{
		Name:      "search",
		Arguments: map[string]any{"query": "loft project"},
	})
	if err != nil {
		t.Fatal(err)
	}
	text := resultText(t, result)
	var payload struct {
		Documents []struct {
			Title    string `json:"title"`
			ThreadID string `json:"thread_id"`
		} `json:"documents"`
	}
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		t.Fatalf("decode %s: %v", text, err)
	}
	if len(payload.Documents) < 2 {
		t.Fatalf("search returned %d documents, want the loft thread: %s", len(payload.Documents), text)
	}

	thread, err := session.CallTool(ctx, &mcpsdk.CallToolParams{
		Name:      "get_thread",
		Arguments: map[string]any{"thread_id": "loft-1@example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	threadText := resultText(t, thread)
	if !strings.Contains(threadText, "allocate someone") || !strings.Contains(threadText, "team manager") {
		t.Fatalf("thread missing both messages: %s", threadText)
	}

	hotel, err := session.CallTool(ctx, &mcpsdk.CallToolParams{
		Name:      "search",
		Arguments: map[string]any{"query": "points refund", "source": "email"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resultText(t, hotel), "points refund") {
		t.Fatalf("hotel mail not found: %s", resultText(t, hotel))
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (r roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return r(req) }

func bearer(token string) http.RoundTripper {
	return roundTripper(func(req *http.Request) (*http.Response, error) {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+token)
		return http.DefaultTransport.RoundTrip(req)
	})
}

func resultText(t *testing.T, res *mcpsdk.CallToolResult) string {
	t.Helper()
	if res == nil || len(res.Content) == 0 {
		t.Fatal("empty tool result")
	}
	text, ok := res.Content[0].(*mcpsdk.TextContent)
	if !ok {
		t.Fatalf("content type %T", res.Content[0])
	}
	return text.Text
}

// e2eClient is a named client with the migration (existing) scope. The legacy
// MCP_AUTH_TOKEN is deny-all since VL-00 (Security Reviewer C1), so tests use named tokens.
func e2eClient(token string) mcp.ClientCredential {
	sum := sha256.Sum256([]byte(token))
	sc := mcp.Templates()[mcp.TemplateExisting]
	return mcp.ClientCredential{Name: "e2e", Hash: sum[:], Tools: sc.Tools, SyncSources: sc.SyncSources}
}
