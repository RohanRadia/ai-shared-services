package reconcile

import "testing"

func TestLinkIndex(t *testing.T) {
	ix := NewLinkIndex()
	ws := "---\nid: ws-trip\ntype: workstream\nstatus: active\nrelates_to: [personal-nyc-trip]\n---\nSee [[60-knowledge/visa-notes]] and [budget](70-workstreams/budget.md) and [[Packing List|packing]].\n"
	ix.AddRaw("70-workstreams/trip.md", []byte(ws))
	done := "---\nid: ws-old\ntype: workstream\nstatus: done\n---\n[[60-knowledge/old-thing]]\n"
	ix.AddRaw("70-workstreams/old.md", []byte(done))
	task := "---\nid: T-1\ntype: task\nstatus: in_progress\ndepends_on: [kb-tax-2025]\n---\nbody\n"
	ix.AddRaw("75-tasks/T-1.md", []byte(task))
	for _, c := range []struct {
		path, id string
		want     bool
	}{
		{"60-knowledge/x.md", "personal-nyc-trip", true}, // front-matter id
		{"60-knowledge/visa-notes.md", "visa", true},     // wikilink path
		{"70-workstreams/budget.md", "b", true},          // markdown link
		{"60-knowledge/packing list.md", "p", true},      // wikilink stem with alias
		{"60-knowledge/old-thing.md", "old", false},      // linked only from a done workstream
		{"60-knowledge/tax.md", "kb-tax-2025", true},     // task depends_on
		{"60-knowledge/unrelated.md", "unrelated", false},
	} {
		if got := ix.Linked(c.path, c.id); got != c.want {
			t.Errorf("%s/%s: linked=%v want %v", c.path, c.id, got, c.want)
		}
	}
	if !ix.Complete {
		t.Error("index should be complete")
	}
	ix.AddRaw("70-workstreams/bad.md", []byte("---\nid: [\n---\n"))
	if ix.Complete {
		t.Error("an unreadable linker must make the index incomplete")
	}
	if activeLinked(ix, "60-knowledge/unrelated.md", "unrelated") != nil {
		t.Error("incomplete index must give unknown")
	}
	if (*LinkIndex)(nil).Linked("a.md", "a") != true {
		t.Error("nil index must protect everything")
	}
}
