package tidyup_test

import (
	"context"
	"crypto/sha256"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/mcp"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/internal/tidyup"
)

// MC1: the box writer reads and records proposals with the box-reconcile
// token only, through the real MCP server and the context_mcp grants.
func TestMCPProposalsBoxReconcileScope(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	run, err := admin.StartReconcileRun(ctx, store.ReconcileTriggerWeekly)
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.SaveReconcileResults(ctx, run, []store.ReconcileProposal{{Op: "ARCHIVE", OldNoteID: "old-1", OldBlob: strings.Repeat("a", 40),
		NewNoteID: "new-1", NewBlob: strings.Repeat("b", 40), Relation: "SUPERSEDES", Confidence: 0.95, Evidence: map[string]any{}}}, nil); err != nil {
		t.Fatal(err)
	}
	mcpStore := testutil.OpenRole(t, "context_mcp", 3)
	sum := sha256.Sum256([]byte("rec-token"))
	other := sha256.Sum256([]byte("box-token"))
	tpl := mcp.Templates()
	s := mcp.New(mcpStore, embed.Hash{}, mcp.AuthConfig{Clients: []mcp.ClientCredential{
		{Name: "box-reconcile", Hash: sum[:], Tools: tpl[mcp.TemplateBoxReconcile].Tools, ExpiresAt: time.Now().Add(time.Hour)},
		{Name: "grokbot-box", Hash: other[:], Tools: tpl[mcp.TemplateGrokbotBox].Tools, ExpiresAt: time.Now().Add(time.Hour)},
	}, RatePerMinute: 1000, IPRatePerMinute: 1000})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: s.Handler()}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	base := "http://" + ln.Addr().String()

	wrong, err := tidyup.DialMCP(ctx, base, "box-token")
	if err == nil {
		if _, err := wrong.ListProposed(ctx); err == nil {
			t.Fatal("grokbot-box token listed proposals")
		}
		_ = wrong.Close()
	}
	p, err := tidyup.DialMCP(ctx, base, "rec-token")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	list, err := p.ListProposed(ctx)
	if err != nil || len(list) != 1 || list[0].OldNoteID != "old-1" || list[0].Op != "ARCHIVE" {
		t.Fatalf("%+v %v", list, err)
	}
	if err := p.Record(ctx, list[0].ID, "applied", "https://github.com/example-org/ai-context/commit/abc"); err != nil {
		t.Fatal(err)
	}
	if err := p.Record(ctx, list[0].ID, "rejected", ""); err == nil {
		t.Fatal("second decision accepted")
	}
	if list, _ := p.ListProposed(ctx); len(list) != 0 {
		t.Fatalf("still proposed: %+v", list)
	}
	if _, err := tidyup.DialMCP(ctx, "http://example.com", "rec-token"); err == nil {
		t.Fatal("plain-http remote MCP URL accepted")
	}
}
