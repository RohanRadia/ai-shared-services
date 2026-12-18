package notes

import (
	"path"
	"strings"
)

// Excluded reports a path the indexer must not store, before front matter is
// considered. PDFs are skipped (the markdown sibling is indexed instead).
func Excluded(p string) bool {
	p = strings.ToLower(strings.ReplaceAll(p, "\\", "/"))
	p = strings.TrimPrefix(p, "/")
	switch {
	case strings.HasPrefix(p, ".obsidian/"), p == ".obsidian":
		return true
	case strings.HasPrefix(p, ".smart-env/"), p == ".smart-env":
		return true
	case strings.HasPrefix(p, ".trash/"), p == ".trash":
		return true
	case strings.HasPrefix(p, "raw/"), p == "raw":
		return true
	case strings.HasSuffix(p, ".pdf"):
		return true
	}
	// _system/bots/*/profile.json
	if strings.HasPrefix(p, "_system/bots/") && strings.HasSuffix(p, "/profile.json") {
		rest := strings.TrimPrefix(p, "_system/bots/")
		dir, file := path.Split(rest)
		if file == "profile.json" && dir != "" && !strings.Contains(strings.TrimSuffix(dir, "/"), "/") {
			return true
		}
	}
	return false
}

// IndexablePath reports a tree path the indexer may fetch (markdown).
func IndexablePath(p string) bool {
	if Excluded(p) {
		return false
	}
	return strings.HasSuffix(strings.ToLower(p), ".md")
}
