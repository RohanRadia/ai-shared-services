package mcp_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/mcp"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// Counsel DPIA v3: over MCP, mail marked deleted (the 2-year hold) is hidden
// from search, list_recent, get_thread and get_document. Live mail is not.
func TestMS11cMCPHidesDeletedMailByDefault(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	ins := func(id, thread string, deleted bool) string {
		var doc string
		err := st.Pool.QueryRow(ctx, `
			WITH r AS (INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
			           VALUES ('email', $1, '{}', $1, now(), 'done') RETURNING id)
			INSERT INTO documents (raw_item_id, source, source_id, kind, thread_id, title, body, occurred_at, deleted_at)
			SELECT r.id, 'email', $1, 'email', $2, 'wombat '||$1, 'wombat quarterly', now(),
			       CASE WHEN $3 THEN now() END FROM r RETURNING id::text`, id, thread, deleted).Scan(&doc)
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	liveID := ins("mid:live", "th1", false)
	delID := ins("mid:del", "th1", true)

	srv := &http.Server{Handler: mcp.New(st, embed.Hash{}, mcp.AuthConfig{Clients: []mcp.ClientCredential{e2eClient("tok")}}).Handler()}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	})
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test", Version: "0"}, nil)
	sess, err := client.Connect(ctx, &mcpsdk.StreamableClientTransport{
		Endpoint: "http://" + ln.Addr().String() + "/mcp", DisableStandaloneSSE: true,
		HTTPClient: &http.Client{Transport: bearer("tok")},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// No tool offers a way to include deleted mail.
	tools, err := sess.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		raw, _ := json.Marshal(tl.InputSchema)
		var sch struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		_ = json.Unmarshal(raw, &sch)
		for k := range sch.Properties {
			if strings.Contains(strings.ToLower(k), "deleted") || strings.Contains(strings.ToLower(k), "hold") {
				t.Errorf("tool %s exposes %q", tl.Name, k)
			}
		}
	}
	call := func(name string, args map[string]any) string {
		res, err := sess.CallTool(ctx, &mcpsdk.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			return "ERR " + err.Error()
		}
		if res.IsError {
			return "ERR " + resultText(t, res)
		}
		return resultText(t, res)
	}
	for name, args := range map[string]map[string]any{
		"search":      {"query": "wombat"},
		"list_recent": {},
		"get_thread":  {"thread_id": "th1"},
	} {
		out := call(name, args)
		if !strings.Contains(out, liveID) || strings.Contains(out, delID) {
			t.Errorf("%s: live shown=%v deleted shown=%v\n%s", name, strings.Contains(out, liveID), strings.Contains(out, delID), out)
		}
	}
	if out := call("get_document", map[string]any{"id": delID}); !strings.HasPrefix(out, "ERR") {
		t.Errorf("get_document returned deleted mail: %s", out)
	}
	if out := call("get_document", map[string]any{"id": liveID}); strings.HasPrefix(out, "ERR") {
		t.Errorf("get_document of live mail failed: %s", out)
	}
}
