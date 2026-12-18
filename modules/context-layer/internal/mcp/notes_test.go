package mcp

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/sources/notes"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/pgvector/pgvector-go"
)

func seedMCPNote(t *testing.T, st *store.Store, path, title, body, sensitivity string) {
	t.Helper()
	ctx := context.Background()
	var sens any
	if sensitivity != "" {
		sens = sensitivity
	}
	blob := fmt.Sprintf("%x", sha1.Sum([]byte(path+"\n"+body)))
	vecs, err := embed.Hash{}.Embed(ctx, []string{body})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO note_files (path, blob_sha, commit_sha, title, sensitivity, audience, status, present)
		VALUES ($1, $2, 'c1', $3, $4, '{all}', 'active', true)`,
		path, blob, title, sens); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO note_chunks (blob_sha, ordinal, embed_model, heading, content, content_sha, tokens_est, embedding)
		VALUES ($1, 0, $2, $3, $4, $5, 8, $6)`,
		blob, store.HashEmbedModel, title, body, fmt.Sprintf("%x", sha1.Sum([]byte(body))), pgvector.NewVector(vecs[0])); err != nil {
		t.Fatal(err)
	}
}

func TestNotesTokenCanReachOnlySearchNotes(t *testing.T) {
	notes := Templates()[TemplateGrokbotBox]
	s := New(nil, embed.Hash{}, AuthConfig{Clients: []ClientCredential{
		scopedClient("grokbot-box", "notes-token", notes, time.Now().Add(time.Hour)),
	}, RatePerMinute: 1000, IPRatePerMinute: 1000})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	if !strings.EqualFold(strings.Join(notes.Tools, ","), "search_notes") {
		t.Fatalf("default notes tools %v, want only search_notes", notes.Tools)
	}
	for _, tool := range []string{"search", "get_note_meta", "sync_now", "get_document"} {
		status, body := rpc(t, srv.URL, "notes-token", callBody(tool))
		if status != http.StatusForbidden || !strings.Contains(body, "tool_not_permitted") {
			t.Fatalf("notes token reached %s: %d %s", tool, status, body)
		}
	}
	_, list := rpc(t, srv.URL, "notes-token", listBody)
	got := listedTools(t, list)
	if len(got) != 1 || got[0] != "search_notes" {
		t.Fatalf("tools/list = %v, want [search_notes]", got)
	}
}

func TestSearchNotesToolFindsVisibleNoteAndLogsHash(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	st := testutil.Store(t)
	seedMCPNote(t, st, "10-personal/ok.md", "AlphaNote", "uniquegamma paraphrase of the target note", "personal")
	seedMCPNote(t, st, "20-finance/budget.md", "Budget", "uniquegamma also in a finance path", "normal")

	s := New(st, embed.Hash{}, AuthConfig{Clients: []ClientCredential{
		scopedClient("grokbot-box", "notes-token", Templates()[TemplateGrokbotBox], time.Now().Add(time.Hour)),
	}, RatePerMinute: 1000, IPRatePerMinute: 1000})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	query := "uniquegamma"
	status, body := rpc(t, srv.URL, "notes-token", callBodyArgs("search_notes", map[string]any{"query": query}))
	if status != http.StatusOK {
		t.Fatalf("status %d %s", status, body)
	}
	if !strings.Contains(body, "10-personal/ok.md") || !strings.Contains(body, `"blob_sha"`) {
		t.Fatalf("missing hit: %s", body)
	}
	if strings.Contains(body, "20-finance/budget.md") {
		t.Fatalf("finance path leaked: %s", body)
	}
	sum := sha256.Sum256([]byte(query))
	wantHash := fmt.Sprintf("%x", sum[:])
	logs := buf.String()
	if strings.Contains(logs, query) && strings.Count(logs, query) > 0 {
		// The query string must not appear as a log field value. The hex
		// hash may contain overlapping hex, so check the raw query token.
		if strings.Contains(logs, `"query"`) || strings.Contains(logs, "uniquegamma") {
			t.Fatalf("query text logged: %s", logs)
		}
	}
	if !strings.Contains(logs, "search_notes") || !strings.Contains(logs, wantHash) {
		t.Fatalf("expected tool name and query hash in logs: %s", logs)
	}
}

func TestGetNoteMetaRequiresGrant(t *testing.T) {
	st := testutil.Store(t)
	seedMCPNote(t, st, "10-personal/ok.md", "OK", "meta body", "personal")
	granted := Scope{Tools: []string{"search_notes", "get_note_meta"}}
	s := New(st, embed.Hash{}, AuthConfig{Clients: []ClientCredential{
		scopedClient("reader", "tok", granted, time.Now().Add(time.Hour)),
	}, RatePerMinute: 1000, IPRatePerMinute: 1000})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	status, body := rpc(t, srv.URL, "tok", callBodyArgs("get_note_meta", map[string]any{"path": "10-personal/ok.md"}))
	if status != http.StatusOK || !strings.Contains(body, "10-personal/ok.md") || !strings.Contains(body, "blob_sha") {
		t.Fatalf("granted meta: %d %s", status, body)
	}
}

func callBodyArgs(tool string, args map[string]any) string {
	raw, _ := json.Marshal(args)
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, raw)
}

// silence unused if test helpers already exist in package
var _ = context.Background

func TestSearchNotesQueryExceedsThousandChars(t *testing.T) {
	st := testutil.Store(t)
	s := New(st, embed.Hash{}, AuthConfig{Clients: []ClientCredential{
		scopedClient("grokbot-box", "notes-token", Templates()[TemplateGrokbotBox], time.Now().Add(time.Hour)),
	}, RatePerMinute: 1000, IPRatePerMinute: 1000})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	q := strings.Repeat("q", 1001)
	status, body := rpc(t, srv.URL, "notes-token", callBodyArgs("search_notes", map[string]any{"query": q}))
	if status != http.StatusOK || !strings.Contains(body, "1000") || !strings.Contains(body, `"semantic":false`) {
		t.Fatalf("1001-char query: %d %s", status, body)
	}
}

func TestThirdPartyDefaultEmptyIsFalse(t *testing.T) {
	t.Setenv("NOTES_THIRD_PARTY_CLIENTS", "")
	if thirdPartyAllowed("grokbot-box") {
		t.Fatal("empty env must be false")
	}
	t.Setenv("NOTES_THIRD_PARTY_CLIENTS", "other")
	if thirdPartyAllowed("grokbot-box") {
		t.Fatal("unlisted client must be false")
	}
}

func TestCallerAudienceExactTemplatesOnly(t *testing.T) {
	got := callerAudience("claude-workshop")
	for _, a := range got {
		if a == "claude-code" {
			t.Fatalf("prefix must not map to claude-code: %v", got)
		}
	}
	got = callerAudience("claude-code")
	ok := false
	for _, a := range got {
		if a == "claude-code" {
			ok = true
		}
	}
	if !ok {
		t.Fatalf("exact template: %v", got)
	}
}

func TestSearchNotesCostedQueryUsesEmbedQueryAndCaller(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	lg := store.NewLedger(st)
	inner := &notes.CountingEmbedder{Inner: embed.Hash{}}
	model := "vertex:gemini-embedding-001@768"
	qe := &notes.LedgerEmbedder{Inner: inner, Ledger: lg, Model: model, Purpose: store.PurposeEmbedQuery, ReserveUSD: 0.001}

	body := "uniquecostedquery finds this vertex note"
	vecs, err := embed.Hash{}.Embed(ctx, []string{body})
	if err != nil {
		t.Fatal(err)
	}
	blob := fmt.Sprintf("%x", sha1.Sum([]byte("10-personal/vx.md\n"+body)))
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO note_files (path, blob_sha, commit_sha, title, sensitivity, audience, status, present)
		VALUES ($1, $2, 'c1', 'VX', 'personal', '{all}', 'active', true)`,
		"10-personal/vx.md", blob); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO note_chunks (blob_sha, ordinal, embed_model, heading, content, content_sha, tokens_est, embedding)
		VALUES ($1, 0, $2, 'VX', $3, $4, 8, $5)`,
		blob, model, body, fmt.Sprintf("%x", sha1.Sum([]byte(body))), pgvector.NewVector(vecs[0])); err != nil {
		t.Fatal(err)
	}

	s := New(st, embed.Hash{}, AuthConfig{Clients: []ClientCredential{
		scopedClient("grokbot-box", "notes-token", Templates()[TemplateGrokbotBox], time.Now().Add(time.Hour)),
	}, RatePerMinute: 1000, IPRatePerMinute: 1000})
	s.NotesEmbedder = qe
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	for i := 0; i < 3; i++ {
		status, body := rpc(t, srv.URL, "notes-token", callBodyArgs("search_notes", map[string]any{"query": "uniquecostedquery"}))
		if status != http.StatusOK || !strings.Contains(body, "10-personal/vx.md") {
			t.Fatalf("search %d: %d %s", i, status, body)
		}
	}
	n, err := st.EmbedQueriesToday(ctx, "grokbot-box")
	if err != nil || n != 3 {
		t.Fatalf("EmbedQueriesToday=%d err=%v, want 3", n, err)
	}
	if inner.Calls != 3 {
		t.Fatalf("inner calls=%d want 3", inner.Calls)
	}
	var purpose, caller string
	if err := st.Pool.QueryRow(ctx, `SELECT purpose, caller FROM llm_spend WHERE purpose='embed_query' LIMIT 1`).Scan(&purpose, &caller); err != nil {
		t.Fatal(err)
	}
	if purpose != store.PurposeEmbedQuery || caller != "grokbot-box" {
		t.Fatalf("ledger purpose=%q caller=%q", purpose, caller)
	}
}

func TestSearchNotesCostedCeilingAndCountErrorFailClosed(t *testing.T) {
	st := testutil.Store(t)
	lg := store.NewLedger(st)
	inner := &notes.CountingEmbedder{Inner: embed.Hash{}}
	qe := &notes.LedgerEmbedder{Inner: inner, Ledger: lg, Model: "vertex:gemini-embedding-001@768", Purpose: store.PurposeEmbedQuery, ReserveUSD: 0.001}
	s := New(st, embed.Hash{}, AuthConfig{Clients: []ClientCredential{
		scopedClient("grokbot-box", "notes-token", Templates()[TemplateGrokbotBox], time.Now().Add(time.Hour)),
	}, RatePerMinute: 1000, IPRatePerMinute: 1000})
	s.NotesEmbedder = qe
	s.QueryCount = func(context.Context, string) (int, error) { return 2000, nil }
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	status, body := rpc(t, srv.URL, "notes-token", callBodyArgs("search_notes", map[string]any{"query": "anything"}))
	if status != http.StatusOK || !strings.Contains(body, `"semantic":false`) {
		t.Fatalf("at ceiling: %d %s", status, body)
	}
	if inner.Calls != 0 {
		t.Fatalf("inner calls at ceiling = %d, want 0", inner.Calls)
	}

	s.QueryCount = func(context.Context, string) (int, error) { return 0, fmt.Errorf("count failed") }
	status, body = rpc(t, srv.URL, "notes-token", callBodyArgs("search_notes", map[string]any{"query": "anything"}))
	if status != http.StatusOK || !strings.Contains(body, `"semantic":false`) {
		t.Fatalf("count error: %d %s", status, body)
	}
	if inner.Calls != 0 {
		t.Fatalf("inner calls on count error = %d, want 0", inner.Calls)
	}
}
