package reconcile

import "strings"

// ReconcilePathExcluded reports whether a note path is outside the reconcile
// candidate set (Architect 48-r1). It only narrows reconcile eligibility; the
// indexer still indexes and embeds these paths.
func ReconcilePathExcluded(path string) bool {
	p := strings.ToLower(strings.ReplaceAll(path, `\`, "/"))
	p = strings.TrimLeft(p, "/")
	for _, prefix := range []string{"_system/", "_system/templates/", "50-people/", "artifacts/", "docs/"} {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	base := p
	if i := strings.LastIndex(p, "/"); i >= 0 {
		base = p[i+1:]
	}
	return base == "readme.md"
}
