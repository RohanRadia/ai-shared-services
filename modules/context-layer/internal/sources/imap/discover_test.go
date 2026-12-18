package imap

import (
	"reflect"
	"strings"
	"testing"
)

func fi(name string, attrs ...string) FolderInfo {
	return FolderInfo{Name: name, Delimiter: "/", Attrs: attrs}
}

// AC1: the allowlist rules.
func TestMS11AllowlistRules(t *testing.T) {
	all := []FolderInfo{
		fi("Zeta"), fi("INBOX"), fi("Sent Messages", `\Sent`), fi("Archive", `\Archive`), fi("Projects"),
		fi("Junk", `\Junk`), fi("Trash", `\Trash`), fi("Old", `\Deleted`), fi("Drafts", `\Drafts`),
		fi("All Mail", `\All`), fi("Starred", `\Flagged`), fi("Important", `\Important`),
		fi("Spam"), fi("Bulk Mail"), fi("Deleted Messages"), fi("Deleted Items"), fi("Bin"), fi("DRAFTS"), fi("TRASH"),
		fi("Ghost", `\Noselect`), fi("Gone", `\NonExistent`),
		fi("Projects/Junk"), fi("Projects/Alpha"), fi("Trash/Keep"), fi("Junk/Sub/Deep"),
		fi("Weird*Name"), fi("Pct%"), fi(""),
		fi("Customer Trash Talk"), // name contains, but is not equal to, an excluded name
	}
	set := ComputeAllowlist(all)
	want := []string{"INBOX", "Archive", "Customer Trash Talk", "Projects", "Projects/Alpha", "Sent Messages", "Zeta"}
	if !reflect.DeepEqual(set.Folders, want) {
		t.Fatalf("allowlist = %v\nwant %v", set.Folders, want)
	}
	for _, f := range set.Folders {
		if strings.ContainsAny(f, "*%") || f == "" {
			t.Errorf("wildcard or empty name in the allowlist: %q", f)
		}
	}
	if set.Roles["inbox"] != 1 || set.Roles["sent"] != 1 || set.Roles["archive"] != 1 || set.Roles["user"] != 4 {
		t.Errorf("roles = %v", set.Roles)
	}
}

// A server flag decides before the name does: a folder flagged \Archive keeps
// its place whatever it is called, and a flagged \Junk folder is out whatever
// it is called.
func TestMS11SpecialUseBeatsName(t *testing.T) {
	set := ComputeAllowlist([]FolderInfo{fi("INBOX"), fi("Bin", `\Archive`), fi("Mail", `\Junk`)})
	if !reflect.DeepEqual(set.Folders, []string{"INBOX", "Bin"}) {
		t.Fatalf("allowlist = %v", set.Folders)
	}
}

func TestMS11AllowlistIsBoundedAndDeterministic(t *testing.T) {
	var all []FolderInfo
	for i := 0; i < MaxDiscoveredFolders+20; i++ {
		all = append(all, fi("f"+strings.Repeat("x", i%7)+string(rune('a'+i%26))+strings.Repeat("y", i/26)))
	}
	a := ComputeAllowlist(all)
	b := ComputeAllowlist(all)
	if len(a.Folders) > MaxDiscoveredFolders || !reflect.DeepEqual(a.Folders, b.Folders) {
		t.Fatalf("len %d, deterministic %v", len(a.Folders), reflect.DeepEqual(a.Folders, b.Folders))
	}
}

func TestMS11FolderCap(t *testing.T) {
	s := &Source{}
	if s.folderCap() != 0 {
		t.Fatal("list mode has no default cap")
	}
	s.FolderMode = "discover"
	if s.folderCap() <= 0 {
		t.Fatal("discover mode needs a default cap")
	}
	s.FolderCap = 5
	if s.folderCap() != 5 {
		t.Fatal("explicit cap ignored")
	}
	got := capUIDs([]uint32{9, 3, 7, 1, 5}, 3)
	if !reflect.DeepEqual(got, []uint32{1, 3, 5}) {
		t.Fatalf("capUIDs keeps the lowest: %v", got)
	}
}
