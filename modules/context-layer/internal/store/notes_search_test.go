package store_test

import (
	"context"
	"crypto/sha1"
	"fmt"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/pgvector/pgvector-go"
)

func seedSearchNote(t *testing.T, st *store.Store, path, title, body string, sensitivity *string, audience []string, status string) {
	t.Helper()
	ctx := context.Background()
	if status == "" {
		status = "active"
	}
	if len(audience) == 0 {
		audience = []string{"all"}
	}
	blob := fmt.Sprintf("%x", sha1.Sum([]byte(path+"\n"+body)))
	vecs, err := embed.Hash{}.Embed(ctx, []string{body})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO note_files (path, blob_sha, commit_sha, title, sensitivity, audience, status, present)
		VALUES ($1, $2, 'c1', $3, $4, $5, $6, true)
		ON CONFLICT (path) DO UPDATE SET blob_sha = EXCLUDED.blob_sha, title = EXCLUDED.title,
			sensitivity = EXCLUDED.sensitivity, audience = EXCLUDED.audience, status = EXCLUDED.status, present = true`,
		path, blob, title, sensitivity, audience, status); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `DELETE FROM note_chunks WHERE blob_sha = $1`, blob); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO note_chunks (blob_sha, ordinal, embed_model, heading, content, content_sha, tokens_est, embedding)
		VALUES ($1, 0, $2, $3, $4, $5, 8, $6)`,
		blob, store.HashEmbedModel, title, body, fmt.Sprintf("%x", sha1.Sum([]byte(body))), pgvector.NewVector(vecs[0])); err != nil {
		t.Fatal(err)
	}
}

func ptr(s string) *string { return &s }

func defaultVis() store.NotesSearchQuery {
	return store.NotesSearchQuery{Text: "uniquealpha", EmbedModel: store.HashEmbedModel, Limit: 20}
}

func pathsOf(hits []store.NoteHit) []string {
	var out []string
	for _, h := range hits {
		out = append(out, h.Path)
	}
	return out
}

func hasPath(hits []store.NoteHit, path string) bool {
	for _, h := range hits {
		if h.Path == path {
			return true
		}
	}
	return false
}

func TestSearchNotesFiltersSensitivityBeforeRanking(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	// The financial / special / unknown / confidential / unlabelled notes
	// share the distinctive token so they would rank if the filter ran after
	// scoring, or if it were omitted from the ranking CTEs.
	body := "uniquealpha token shared by every fixture note"
	seedSearchNote(t, st, "10-personal/ok.md", "OK", body, ptr("personal"), []string{"all"}, "active")
	seedSearchNote(t, st, "10-personal/normal.md", "Normal", body, ptr("normal"), []string{"all"}, "active")
	seedSearchNote(t, st, "10-personal/fin-label.md", "FinLabel", body, ptr("financial"), []string{"all"}, "active")
	seedSearchNote(t, st, "20-finance/budget.md", "Budget", body, ptr("normal"), []string{"all"}, "active")
	seedSearchNote(t, st, "10-personal/special.md", "Special", body, ptr("special-category"), []string{"all"}, "active")
	seedSearchNote(t, st, "10-personal/unknown.md", "Unknown", body, ptr("topsecret"), []string{"all"}, "active")
	seedSearchNote(t, st, "10-personal/conf.md", "Conf", body, ptr("confidential"), []string{"all"}, "active")
	seedSearchNote(t, st, "10-personal/null.md", "Null", body, nil, []string{"all"}, "active")
	seedSearchNote(t, st, "50-people/t.md", "Third", body, ptr("third-party"), []string{"all"}, "active")
	seedSearchNote(t, st, "10-personal/arch.md", "Arch", body, ptr("personal"), []string{"all"}, "archived")

	vecs, _ := embed.Hash{}.Embed(ctx, []string{"uniquealpha"})
	q := defaultVis()
	q.Vector = vecs[0]
	hits, err := st.SearchNotes(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPath(hits, "10-personal/ok.md") || !hasPath(hits, "10-personal/normal.md") {
		t.Fatalf("default allow-list missed a visible note: %v", pathsOf(hits))
	}
	for _, p := range []string{
		"10-personal/fin-label.md", "20-finance/budget.md", "10-personal/special.md",
		"10-personal/unknown.md", "10-personal/conf.md", "10-personal/null.md",
		"50-people/t.md", "10-personal/arch.md",
	} {
		if hasPath(hits, p) {
			t.Fatalf("default search leaked %s: %v", p, pathsOf(hits))
		}
	}

	q.IncludeFinancial = true
	hits, err = st.SearchNotes(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPath(hits, "10-personal/fin-label.md") || !hasPath(hits, "20-finance/budget.md") {
		t.Fatalf("financial opt-in missed path or label: %v", pathsOf(hits))
	}
	if hasPath(hits, "10-personal/special.md") || hasPath(hits, "10-personal/null.md") {
		t.Fatalf("financial opt-in leaked fail-closed rows: %v", pathsOf(hits))
	}

	q.IncludeFinancial = false
	q.ThirdPartyAllowed = true
	hits, err = st.SearchNotes(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPath(hits, "50-people/t.md") {
		t.Fatalf("third-party allow missed: %v", pathsOf(hits))
	}
}

func TestSearchNotesAudienceAndCaps(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	body := "uniquebeta audience probe"
	seedSearchNote(t, st, "10-personal/g.md", "G", body, ptr("personal"), []string{"grokbot"}, "active")
	seedSearchNote(t, st, "10-personal/c.md", "C", body, ptr("personal"), []string{"claude-code"}, "active")
	seedSearchNote(t, st, "10-personal/all.md", "All", body, ptr("personal"), []string{"all"}, "active")
	long := body + " " + strings.Repeat("x", 400)
	seedSearchNote(t, st, "10-personal/long.md", "Long", long, ptr("normal"), []string{"all"}, "active")

	q := store.NotesSearchQuery{Text: "uniquebeta", EmbedModel: store.HashEmbedModel, CallerAudience: []string{"grokbot-box", "grokbot"}, Limit: 20}
	hits, err := st.SearchNotes(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPath(hits, "10-personal/g.md") || !hasPath(hits, "10-personal/all.md") || hasPath(hits, "10-personal/c.md") {
		t.Fatalf("audience default: %v", pathsOf(hits))
	}

	q.IncludeOtherAudiences = true
	hits, err = st.SearchNotes(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	var ref bool
	for _, h := range hits {
		if h.Path == "10-personal/c.md" {
			ref = h.ReferenceOnly
		}
		if h.Path == "10-personal/long.md" && len(h.Snippet) > store.NotesSnippetMax {
			t.Fatalf("snippet length %d", len(h.Snippet))
		}
	}
	if !hasPath(hits, "10-personal/c.md") || !ref {
		t.Fatalf("include_other_audiences: %v ref=%v", pathsOf(hits), ref)
	}

	q.Limit = 100
	hits, err = st.SearchNotes(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) > store.NotesSearchMaxLimit {
		t.Fatalf("k cap: %d", len(hits))
	}
}

func TestGetNoteMetaRespectsVisibility(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	seedSearchNote(t, st, "10-personal/ok.md", "OK", "meta visible body", ptr("personal"), []string{"all"}, "active")
	seedSearchNote(t, st, "50-people/t.md", "Third", "meta hidden body", ptr("third-party"), []string{"all"}, "active")
	vis := store.NotesSearchQuery{}
	hit, err := st.GetNoteMeta(ctx, "10-personal/ok.md", "", vis)
	if err != nil || hit.Path != "10-personal/ok.md" || hit.BlobSHA == "" {
		t.Fatalf("visible meta: %+v %v", hit, err)
	}
	if _, err := st.GetNoteMeta(ctx, "50-people/t.md", "", vis); err == nil {
		t.Fatal("third-party meta visible with empty allow-list")
	}
	vis.ThirdPartyAllowed = true
	hit, err = st.GetNoteMeta(ctx, "50-people/t.md", "", vis)
	if err != nil || hit.Path != "50-people/t.md" {
		t.Fatalf("allowed third-party meta: %+v %v", hit, err)
	}
}

func TestGetNoteMetaVisibilityTable(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	body := "meta table body"
	seedSearchNote(t, st, "10-personal/ok.md", "OK", body, ptr("personal"), []string{"all"}, "active")
	seedSearchNote(t, st, "10-personal/null.md", "Null", body, nil, []string{"all"}, "active")
	seedSearchNote(t, st, "10-personal/unknown.md", "Unknown", body, ptr("Normal"), []string{"all"}, "active")
	seedSearchNote(t, st, "10-personal/conf.md", "Conf", body, ptr("confidential"), []string{"all"}, "active")
	seedSearchNote(t, st, "10-personal/special.md", "Special", body, ptr("special-category"), []string{"all"}, "active")
	seedSearchNote(t, st, "50-people/t.md", "Third", body, ptr("third-party"), []string{"all"}, "active")
	seedSearchNote(t, st, "20-finance/budget.md", "Budget", body, ptr("normal"), []string{"all"}, "active")
	seedSearchNote(t, st, "20-Finance/case.md", "Case", body, ptr("normal"), []string{"all"}, "active")
	seedSearchNote(t, st, "20-FINANCE/x.md", "X", body, ptr("normal"), []string{"all"}, "active")
	seedSearchNote(t, st, "10-personal/claude.md", "Claude", body, ptr("personal"), []string{"claude-code"}, "active")

	vis := store.NotesSearchQuery{}
	if _, err := st.GetNoteMeta(ctx, "10-personal/ok.md", "", vis); err != nil {
		t.Fatalf("visible personal: %v", err)
	}
	for _, p := range []string{
		"10-personal/null.md", "10-personal/unknown.md", "10-personal/conf.md",
		"10-personal/special.md", "50-people/t.md", "20-finance/budget.md",
		"20-Finance/case.md", "20-FINANCE/x.md", "10-personal/claude.md",
	} {
		if _, err := st.GetNoteMeta(ctx, p, "", vis); err == nil {
			t.Fatalf("default GetNoteMeta leaked %s", p)
		}
	}
	vis.IncludeFinancial = true
	for _, p := range []string{"20-finance/budget.md", "20-Finance/case.md", "20-FINANCE/x.md"} {
		if _, err := st.GetNoteMeta(ctx, p, "", vis); err != nil {
			t.Fatalf("financial opt-in missed %s: %v", p, err)
		}
	}
	vis = store.NotesSearchQuery{ThirdPartyAllowed: true}
	if _, err := st.GetNoteMeta(ctx, "50-people/t.md", "", vis); err != nil {
		t.Fatalf("third-party allow: %v", err)
	}
	vis = store.NotesSearchQuery{CallerAudience: []string{"claude-code"}}
	if _, err := st.GetNoteMeta(ctx, "10-personal/claude.md", "", vis); err != nil {
		t.Fatalf("audience allow: %v", err)
	}
}

func TestSearchNotesFinancePathIsCaseInsensitive(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	body := "uniquefinancecase token"
	seedSearchNote(t, st, "20-Finance/case.md", "Case", body, ptr("normal"), []string{"all"}, "active")
	seedSearchNote(t, st, "20-FINANCE/x.md", "X", body, ptr("normal"), []string{"all"}, "active")
	q := store.NotesSearchQuery{Text: "uniquefinancecase", EmbedModel: store.HashEmbedModel, Limit: 20}
	hits, err := st.SearchNotes(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if hasPath(hits, "20-Finance/case.md") || hasPath(hits, "20-FINANCE/x.md") {
		t.Fatalf("case-variant finance paths leaked by default: %v", pathsOf(hits))
	}
	q.IncludeFinancial = true
	hits, err = st.SearchNotes(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPath(hits, "20-Finance/case.md") || !hasPath(hits, "20-FINANCE/x.md") {
		t.Fatalf("financial opt-in missed case variants: %v", pathsOf(hits))
	}
}

func TestSearchNotesLimitAndSnippetCapsAreLiterals(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	body := "uniquelimitcap " + strings.Repeat("字", 400)
	for i := 0; i < 25; i++ {
		seedSearchNote(t, st, fmt.Sprintf("10-personal/n%02d.md", i), "N", body, ptr("personal"), []string{"all"}, "active")
	}
	q := store.NotesSearchQuery{Text: "uniquelimitcap", EmbedModel: store.HashEmbedModel, Limit: 21}
	hits, err := st.SearchNotes(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 20 {
		t.Fatalf("limit 21 must cap at 20, got %d", len(hits))
	}
	for _, h := range hits {
		if n := []rune(h.Snippet); len(n) > 300 {
			t.Fatalf("snippet runes %d want <= 300", len(n))
		}
	}
}
