package imap

import (
	"fmt"
	"sort"
	"strings"

	"github.com/emersion/go-imap/client"
)

// Folder discovery (MS-11, IMAP_FOLDER_MODE=discover). LIST "*" is used for
// discovery only; what is ingested is an explicit list of folder names computed
// here. Read-only: LIST changes nothing on the server.

// MaxDiscoveredFolders bounds the computed allowlist.
const MaxDiscoveredFolders = 500

// excludedUse are SPECIAL-USE attributes (RFC 6154) whose folders are never
// ingested: \Junk, \Trash, and the non-RFC \Deleted some servers send;
// \Drafts (unsent work, and our own previews); \All (a virtual view of every
// message, so ingesting it would duplicate everything); \Flagged and
// \Important (virtual views).
var excludedUse = map[string]bool{
	`\junk`: true, `\trash`: true, `\deleted`: true, `\drafts`: true,
	`\all`: true, `\flagged`: true, `\important`: true,
}

// specialUse are the attributes that say what a folder is for. A folder with
// none of them is classified by name.
var specialUse = map[string]bool{
	`\sent`: true, `\archive`: true, `\junk`: true, `\trash`: true, `\deleted`: true,
	`\drafts`: true, `\all`: true, `\flagged`: true, `\important`: true,
}

// excludedNames apply (case-insensitively, to the whole name or its last path
// component) only to a folder that carries no special-use attribute.
var excludedNames = map[string]bool{
	"junk": true, "spam": true, "bulk mail": true, "trash": true,
	"deleted messages": true, "deleted items": true, "bin": true, "drafts": true,
}

// FolderInfo is one LIST entry, reduced to what the allowlist needs.
type FolderInfo struct {
	Name      string
	Delimiter string
	Attrs     []string
}

// DiscoveredSet is the computed allowlist plus the roles of what was kept, for
// a log line that carries no folder name.
type DiscoveredSet struct {
	Folders  []string
	Excluded int
	Roles    map[string]int // inbox, sent, archive, user
	// RoleOf is the role of each kept folder, by name (RoleFor). The puller
	// stores it with each location and uses it in log labels (MS-11b).
	RoleOf map[string]string
}

// ListFolders runs LIST "" "*".
func ListFolders(c *client.Client) ([]FolderInfo, error) {
	boxes, err := listMailboxes(c, "", "*")
	if err != nil {
		return nil, fmt.Errorf("list: %w", err)
	}
	var out []FolderInfo
	for _, mi := range boxes {
		out = append(out, FolderInfo{Name: mi.Name, Delimiter: mi.Delimiter, Attrs: append([]string(nil), mi.Attributes...)})
	}
	return out, nil
}

func hasAttr(attrs []string, want string) bool {
	for _, a := range attrs {
		if strings.EqualFold(a, want) {
			return true
		}
	}
	return false
}

func nameExcluded(f FolderInfo) bool {
	for _, a := range f.Attrs {
		if specialUse[strings.ToLower(a)] {
			return false // flagged by the server: the flag decides, not the name
		}
	}
	n := strings.ToLower(strings.TrimSpace(f.Name))
	if excludedNames[n] {
		return true
	}
	if f.Delimiter != "" {
		if i := strings.LastIndex(n, strings.ToLower(f.Delimiter)); i >= 0 && excludedNames[n[i+len(f.Delimiter):]] {
			return true
		}
	}
	return false
}

// ComputeAllowlist applies the MS-11 rules to a LIST result. A folder is
// excluded when it is \Noselect or \NonExistent, carries an excluded
// special-use attribute, matches an excluded name (when it has no special-use
// attribute), has a name with an IMAP wildcard or control character, or sits
// below an excluded folder. INBOX is always kept when selectable. The result is
// sorted with INBOX first and every entry is an exact name.
func ComputeAllowlist(all []FolderInfo) DiscoveredSet {
	bad := map[string]bool{} // excluded folder names (lower case), for descendants
	var kept []FolderInfo
	reject := func(f FolderInfo) bool {
		if strings.TrimSpace(f.Name) == "" || strings.ContainsAny(f.Name, "*%") {
			return true
		}
		for _, r := range f.Name {
			if r < 0x20 || r == 0x7f {
				return true
			}
		}
		for _, a := range f.Attrs {
			la := strings.ToLower(a)
			if la == `\noselect` || la == `\nonexistent` || excludedUse[la] {
				return true
			}
		}
		return nameExcluded(f)
	}
	for _, f := range all {
		if reject(f) {
			bad[strings.ToLower(f.Name)] = true
		}
	}
	set := DiscoveredSet{Roles: map[string]int{}, RoleOf: map[string]string{}}
	for _, f := range all {
		low := strings.ToLower(f.Name)
		excluded := bad[low]
		if !excluded && f.Delimiter != "" {
			for p := range bad {
				if strings.HasPrefix(low, p+strings.ToLower(f.Delimiter)) {
					excluded = true
					break
				}
			}
		}
		if excluded {
			set.Excluded++
			continue
		}
		kept = append(kept, f)
	}
	sort.SliceStable(kept, func(i, j int) bool {
		ii, jj := strings.EqualFold(kept[i].Name, "INBOX"), strings.EqualFold(kept[j].Name, "INBOX")
		if ii != jj {
			return ii
		}
		return kept[i].Name < kept[j].Name
	})
	seen := map[string]bool{}
	for _, f := range kept {
		if seen[f.Name] {
			continue
		}
		seen[f.Name] = true
		if len(set.Folders) >= MaxDiscoveredFolders {
			set.Excluded++
			continue
		}
		set.Folders = append(set.Folders, f.Name)
		role := RoleFor(f.Name, f.Attrs)
		set.Roles[role]++
		set.RoleOf[f.Name] = role
	}
	return set
}
