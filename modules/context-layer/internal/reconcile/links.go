package reconcile

import (
	"path"
	"regexp"
	"strings"

	"github.com/example-org/ai-context-layer/internal/sources/notes"
)

// Active-link exclusion (ADR-0012 3b): a note linked from an active
// workstream or task is never archived. Links are front-matter string values
// (ids or paths, at any depth) and [[wikilinks]] or markdown links in the
// body. Matching is generous on purpose: a false match only protects a note.

var (
	wikiLinkRe = regexp.MustCompile(`\[\[([^\[\]\n]{1,300})\]\]`)
	mdLinkRe   = regexp.MustCompile(`\]\(([^()\s]{1,300})\)`)
)

// ClosedStatuses end a workstream or task's protection of what it links to.
var ClosedStatuses = map[string]bool{
	"done": true, "abandoned": true, "archived": true, "superseded": true, "cancelled": true,
}

// IsActiveLinker reports an active workstream or task note (by type or by
// folder). An unknown or empty status counts as active.
func IsActiveLinker(p string, m notes.FrontMatter) bool {
	lower := strings.ToLower(strings.TrimPrefix(p, "/"))
	typ := strings.ToLower(strings.TrimSpace(m.Type))
	linker := typ == "workstream" || typ == "task" ||
		strings.HasPrefix(lower, "70-workstreams/") || strings.HasPrefix(lower, "75-tasks/")
	if !linker {
		return false
	}
	return !ClosedStatuses[strings.ToLower(strings.TrimSpace(m.Status))]
}

// LinkIndex holds every target named by the active linkers.
type LinkIndex struct {
	targets map[string]bool
	// Complete is false when at least one active linker's text could not be
	// read; callers on the authoritative path must then treat every
	// note as linked (unknown).
	Complete bool
}

// NewLinkIndex returns an empty, complete index.
func NewLinkIndex() *LinkIndex { return &LinkIndex{targets: map[string]bool{}, Complete: true} }

// Add records the links of one active linker. selfPath and selfID are
// skipped so a note never protects itself.
func (ix *LinkIndex) Add(fm notes.FrontMatter, body string) {
	var vals []string
	collectStrings(fm.Extra, &vals)
	for _, m := range wikiLinkRe.FindAllStringSubmatch(body, -1) {
		vals = append(vals, m[1])
	}
	for _, m := range mdLinkRe.FindAllStringSubmatch(body, -1) {
		vals = append(vals, m[1])
	}
	for _, v := range vals {
		for _, k := range linkKeys(v) {
			ix.targets[k] = true
		}
	}
}

// AddRaw parses a linker from raw note bytes. A parse failure marks the index
// incomplete (fail closed).
func (ix *LinkIndex) AddRaw(p string, raw []byte) {
	parsed, err := notes.ParseFrontMatter(raw)
	if err != nil {
		ix.Complete = false
		return
	}
	if IsActiveLinker(p, parsed.Matter) {
		ix.Add(parsed.Matter, parsed.Body)
	}
}

// Linked reports whether a note (by path or id) is a link target.
func (ix *LinkIndex) Linked(p, noteID string) bool {
	if ix == nil {
		return true
	}
	keys := []string{}
	if id := strings.ToLower(strings.TrimSpace(noteID)); id != "" {
		keys = append(keys, "id:"+id)
	}
	lp := normPath(p)
	if lp != "" {
		keys = append(keys, "path:"+lp, "path:"+strings.TrimSuffix(lp, ".md"), "stem:"+strings.TrimSuffix(path.Base(lp), ".md"))
	}
	for _, k := range keys {
		if ix.targets[k] {
			return true
		}
	}
	return false
}

func collectStrings(v any, out *[]string) {
	switch t := v.(type) {
	case string:
		*out = append(*out, t)
	case []any:
		for _, e := range t {
			collectStrings(e, out)
		}
	case map[string]any:
		for k, e := range t {
			if strings.EqualFold(k, "provenance") || strings.EqualFold(k, "updated_by") {
				continue
			}
			collectStrings(e, out)
		}
	}
}

func normPath(p string) string {
	p = strings.ToLower(strings.TrimSpace(strings.ReplaceAll(p, "\\", "/")))
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimPrefix(p, "/")
	return p
}

// linkKeys turns one link value into lookup keys: as an id, as a path (with
// and without .md) and as an Obsidian stem.
func linkKeys(v string) []string {
	v = strings.TrimSpace(v)
	if i := strings.IndexAny(v, "|#"); i >= 0 {
		v = v[:i]
	}
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 300 {
		return nil
	}
	lv := strings.ToLower(v)
	keys := []string{"id:" + lv}
	lp := normPath(v)
	trim := strings.TrimSuffix(lp, ".md")
	keys = append(keys, "path:"+lp, "path:"+trim, "path:"+trim+".md", "stem:"+path.Base(trim))
	return keys
}
