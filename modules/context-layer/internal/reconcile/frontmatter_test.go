package reconcile

import (
	"context"
	"crypto/sha1"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/pgvector/pgvector-go"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/sources/notes"
	"github.com/example-org/ai-context-layer/internal/store"
)

func TestLiftTopicKeys(t *testing.T) {
	tests := []struct {
		name string
		in   map[string]any
		want map[string]any
	}{
		{"lifts all four",
			map[string]any{"Extra": map[string]any{"relates_to": []any{"a"}, "tags": []any{"x", "y"}, "workstream": "ws", "valid_from": "2026-01-02"}},
			map[string]any{"Extra": map[string]any{"relates_to": []any{"a"}, "tags": []any{"x", "y"}, "workstream": "ws", "valid_from": "2026-01-02"},
				"relates_to": []any{"a"}, "tags": []any{"x", "y"}, "workstream": "ws", "valid_from": "2026-01-02"}},
		{"does not overwrite top level",
			map[string]any{"workstream": "top", "Extra": map[string]any{"workstream": "nested", "tags": []any{"t"}}},
			map[string]any{"workstream": "top", "tags": []any{"t"}, "Extra": map[string]any{"workstream": "nested", "tags": []any{"t"}}}},
		{"ignores other keys",
			map[string]any{"Extra": map[string]any{"sensitivity": "personal", "audience": []any{"me"}, "owner": "x", "workstream": "ws"}},
			map[string]any{"workstream": "ws", "Extra": map[string]any{"sensitivity": "personal", "audience": []any{"me"}, "owner": "x", "workstream": "ws"}}},
		{"no extra", map[string]any{"a": 1}, map[string]any{"a": 1}},
		{"non-map extra", map[string]any{"Extra": "nope"}, map[string]any{"Extra": "nope"}},
		{"null extra", map[string]any{"Extra": nil}, map[string]any{"Extra": nil}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			liftTopicKeys(tc.in)
			if !reflect.DeepEqual(tc.in, tc.want) {
				t.Fatalf("got %#v want %#v", tc.in, tc.want)
			}
		})
	}
}

// addIndexed seeds a note_files row the way the indexer does: real note text
// through ParseFrontMatter and FrontMatterJSON, plus chunk 0.
func (f *fixture) addIndexed(path, id, header, body string) {
	t := f.t
	ctx := context.Background()
	raw := []byte("---\nid: " + id + "\ntype: knowledge\nstatus: active\nsensitivity: normal\n" + header + "---\n" + body + "\n")
	parsed, err := notes.ParseFrontMatter(raw)
	if err != nil {
		t.Fatal(err)
	}
	sha := GitBlobSHA(raw)
	updated := time.Now().Add(-90 * 24 * time.Hour)
	vecs, err := embed.Hash{}.Embed(ctx, []string{body})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Pool.Exec(ctx, `
		INSERT INTO note_files (path, blob_sha, commit_sha, note_id, note_type, status, sensitivity, title, front_matter, note_updated)
		VALUES ($1, $2, 'c1', $3, 'knowledge', 'active', 'normal', $3, $4, $5)`,
		path, sha, id, notes.FrontMatterJSON(parsed.Matter), updated); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Pool.Exec(ctx, `
		INSERT INTO note_chunks (blob_sha, ordinal, embed_model, heading, content, content_sha, tokens_est, embedding)
		VALUES ($1, 0, $2, '', $3, $4, 8, $5) ON CONFLICT DO NOTHING`,
		sha, store.HashEmbedModel, body, fmt.Sprintf("%x", sha1.Sum([]byte(body))), pgvector.NewVector(vecs[0])); err != nil {
		t.Fatal(err)
	}
}

const similarBody = "Planning item alpha beta gamma delta epsilon zeta eta theta iota kappa"

func TestCandidatesSeeWorkstreamFromIndexedFrontMatter(t *testing.T) {
	f := newFixture(t)
	f.addIndexed("60-knowledge/old.md", "ws-old", "workstream: Launch-X\nvalid_from: 2026-01-01\n", similarBody)
	f.addIndexed("60-knowledge/new.md", "ws-new", "workstream: launch-x\nvalid_from: 2026-03-01\n", "NEWER "+similarBody)
	got, err := f.runner(nil).candidates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Old.Path != "60-knowledge/old.md" || got[0].New.Path != "60-knowledge/new.md" {
		t.Fatalf("want the one workstream pair, got %+v", got)
	}
}

func TestExcludedPathsWithMatchingWorkstreamYieldNoCandidates(t *testing.T) {
	f := newFixture(t)
	hdr := "workstream: launch-x\nvalid_from: %s\n"
	f.addIndexed("60-knowledge/anchor.md", "anchor", fmt.Sprintf(hdr, "2026-03-01"), similarBody)
	for i, p := range []string{"50-people/p.md", "_system/s.md", "artifacts/a.md", "docs/d.md", "60-knowledge/README.md"} {
		f.addIndexed(p, fmt.Sprintf("ex-%d", i), fmt.Sprintf(hdr, "2026-01-01"), "OLDER "+similarBody)
	}
	got, err := f.runner(nil).candidates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("excluded paths produced candidates: %+v", got)
	}
}
