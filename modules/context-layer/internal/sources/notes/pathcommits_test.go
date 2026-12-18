package notes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"testing"
)

func commitsPage(n, offset int) []map[string]any {
	out := make([]map[string]any, n)
	for i := range out {
		out[i] = map[string]any{"sha": fmt.Sprintf("c%d", offset+i), "commit": map[string]any{
			"message": "m\n\nAgent: grokbot:primary", "committer": map[string]any{"date": "2026-10-01T10:00:00Z"}}}
	}
	return out
}

// VL-05: PathCommits is GET-only, paginates, and fails closed (truncated
// history is an error, not a short list that could hide a human commit).
func TestPathCommitsPaginatesGETOnlyAndFailsClosed(t *testing.T) {
	total := 250
	_, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/commits" || r.URL.Query().Get("path") != "60-knowledge/a.md" || r.URL.Query().Get("sha") != "main" {
			http.Error(w, "bad", 400)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		start := (page - 1) * 100
		n := total - start
		if n > 100 {
			n = 100
		}
		if n < 0 {
			n = 0
		}
		_ = json.NewEncoder(w).Encode(commitsPage(n, start))
	})
	got, err := c.PathCommits(context.Background(), "o", "r", "main", "60-knowledge/a.md")
	if err != nil || len(got) != 250 || got[0].Message == "" || got[0].Committed.IsZero() {
		t.Fatalf("got %d %v", len(got), err)
	}
	total = 301
	if _, err := c.PathCommits(context.Background(), "o", "r", "main", "60-knowledge/a.md"); !errors.Is(err, ErrHistoryTruncated) {
		t.Fatalf("over %d pages: %v", MaxPathCommitPages, err)
	}
	if _, err := c.PathCommits(context.Background(), "o", "r", "main", "../etc/passwd"); err == nil {
		t.Fatal("unsafe path accepted")
	}
}
