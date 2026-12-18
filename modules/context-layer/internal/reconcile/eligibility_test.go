package reconcile

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
)

func TestReconcilePathExcluded(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"artifacts/x.md", true},
		{"artifacts/deep/nested/x.md", true},
		{"Artifacts/Report.md", true},
		{"/ARTIFACTS/x.md", true},
		{`artifacts\x.md`, true},
		{"docs/guide.md", true},
		{"DOCS/a/b.md", true},
		{"docs/README.md", true},
		{"README.md", true},
		{"readme.MD", true},
		{"60-knowledge/README.md", true},
		{"_system/templates/workstream.md", true},
		{"_system/templates/README.md", true},
		{"_System/Templates/x.md", true},
		{"_system/rules/x.md", true},
		{"50-people/bob.md", true},
		{"60-knowledge/old-1.md", false},
		{"70-workstreams/ws.md", false},
		{"80-logs/agents/eng/2026-11.md", false},
		{"00-inbox/note.md", false},
		{"60-knowledge/readme-notes.md", false},
		{"60-knowledge/docs/x.md", false},
	}
	for _, c := range cases {
		if got := ReconcilePathExcluded(c.path); got != c.want {
			t.Errorf("%q: got %v want %v", c.path, got, c.want)
		}
	}
}

func TestExcludedPathsNeverCandidates(t *testing.T) {
	f := newFixture(t)
	mid := time.Now().Add(-90 * 24 * time.Hour)
	old := mid.Add(-30 * 24 * time.Hour)
	newer := mid.Add(30 * 24 * time.Hour)
	body := func(tag string) string {
		return tag + " alpha beta gamma delta epsilon zeta eta theta iota kappa"
	}
	f.add("60-knowledge/anchor.md", "anchor", "normal", "normal", "", body("ANCHOR"), mid, mid)
	// Each excluded path appears once as an older partner and once as a newer one.
	olds := []string{"artifacts/report.md", "docs/guide.md", "60-knowledge/README.md", "_system/templates/workstream.md"}
	news := []string{"artifacts/report2.md", "docs/guide2.md", "60-knowledge/sub/README.md", "_system/templates/other.md"}
	for i, p := range olds {
		f.add(p, fmt.Sprintf("exo-%d", i), "normal", "normal", "", body("SECRETOLD"), old, old)
	}
	for i, p := range news {
		f.add(p, fmt.Sprintf("exn-%d", i), "normal", "normal", "", body("SECRETNEW"), newer, newer)
	}
	r := f.runner(&fakeJudge{})
	pairs, err := r.candidates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pairs {
		if ReconcilePathExcluded(p.Old.Path) || ReconcilePathExcluded(p.New.Path) {
			t.Errorf("excluded path is a candidate: %s -> %s", p.Old.Path, p.New.Path)
		}
	}
	j := &fakeJudge{}
	if _, err := f.runner(j).Run(context.Background(), store.ReconcileTriggerWeekly); err != nil {
		t.Fatal(err)
	}
	for _, s := range j.seen {
		if strings.Contains(s, "SECRET") {
			t.Errorf("excluded note reached the judge: %q", s[:40])
		}
	}
}
