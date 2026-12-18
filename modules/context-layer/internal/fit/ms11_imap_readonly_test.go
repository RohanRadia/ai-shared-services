package fit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// MS-11 AC5: a static allow-list for the IMAP commands the ingest and worker
// read path can issue. It extends the MS-03 write-path test (ms03_imap_allowlist_test.go,
// which covers sent.go and imapbox.go only) to every non-test file of the read
// path, by walking the syntax tree:
//
//   - no call to Store, UidStore, Expunge, UidExpunge, Move, UidMove, Copy,
//     UidCopy, Create, Delete, Rename, Subscribe, Unsubscribe, Append, except
//     Append in the one isolated sent-copy file;
//   - Select only with a literal true read-only argument (EXAMINE, never SELECT);
//   - no non-PEEK body fetch: no FetchRFC822 or FetchRFC822Text identifier, no
//     "RFC822" / "RFC822.TEXT" / "BODY[...]" literal (PEEK, RFC822.HEADER and
//     RFC822.SIZE are fine), and every BodySectionName literal sets Peek: true.
//
// The checker is name based (no type information), so it is deliberately
// strict: a new method with one of these names anywhere in these directories
// fails until it is reviewed and listed in imapCheckExceptions.

// The read path: everything that can reach the IMAP client during ingest or in
// the worker, plus the dispatcher's mailbox helper and the isolated sent-copy file.
var imapCheckDirs = []string{
	"internal/sources/imap", "internal/ingest", "internal/worker", "cmd/context", "internal/maildispatch",
}

// sentCopyFile is the one file allowed to call Append.
const sentCopyFile = "internal/sources/imap/sentcopy/sentcopy.go"

var imapForbiddenCalls = map[string]bool{
	"Store": true, "UidStore": true, "Expunge": true, "UidExpunge": true,
	"Move": true, "UidMove": true, "Copy": true, "UidCopy": true,
	"Create": true, "Delete": true, "Rename": true,
	"Subscribe": true, "Unsubscribe": true, "Append": true,
}

// imapCheckExceptions are reviewed calls that share a forbidden name but are
// not IMAP commands: "path:receiver.Method" -> reason. The receiver expression
// is part of the key, so an IMAP client's Store in the same file still fails.
// A "Store" exception also needs its receiver declared as a sync/atomic type
// in that file (atomicDecls). Keep it empty if you can.
var imapCheckExceptions = map[string]string{
	"internal/maildispatch/dispatch.go:d.Mail.Append": "the dispatcher's own Mailbox interface (d.Mail.Append): behind the inert dispatch gate, and its only implementation, imapbox.go, reaches APPEND through the isolated sentcopy package",
	"internal/worker/supervisor.go:tooMany.Store":     "sync/atomic Bool.Store on the supervisor's too-many-panics flag, not an IMAP command (the receiver must be declared as a sync/atomic type in the same file)",
}

// relName makes a path repo-relative with forward slashes, for the exceptions.
func relName(p string) string {
	p = filepath.ToSlash(p)
	for _, d := range imapCheckDirs {
		if i := strings.Index(p, d+"/"); i >= 0 {
			return p[i:]
		}
	}
	return p
}

// imapViolations parses one source file and returns a description (position
// and rule, never file content) per violation.
func imapViolations(t *testing.T, name string, src any) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	atomicDecls := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		if sel, ok := vs.Type.(*ast.SelectorExpr); ok {
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "atomic" {
				for _, nm := range vs.Names {
					atomicDecls[nm.Name] = true
				}
			}
		}
		return true
	})
	var out []string
	add := func(n ast.Node, msg string) {
		out = append(out, fset.Position(n.Pos()).String()+": "+msg)
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			sel, ok := x.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			m := sel.Sel.Name
			if imapForbiddenCalls[m] {
				if m == "Append" && strings.HasSuffix(filepath.ToSlash(name), sentCopyFile) {
					return true
				}
				recv := types.ExprString(sel.X)
				_, ok := imapCheckExceptions[relName(name)+":"+recv+"."+m]
				if ok && m == "Store" && !atomicDecls[recv] {
					ok = false
				}
				if !ok {
					add(x, "call to "+m+" (a write or state-changing IMAP command)")
				}
			}
			if m == "Select" && len(x.Args) == 2 {
				if id, ok := x.Args[1].(*ast.Ident); !ok || id.Name != "true" {
					add(x, "Select must pass a literal true read-only argument (EXAMINE)")
				}
			}
		case *ast.SelectorExpr:
			if x.Sel.Name == "FetchRFC822" || x.Sel.Name == "FetchRFC822Text" {
				add(x, x.Sel.Name+" is a non-PEEK body fetch")
			}
		case *ast.BasicLit:
			if x.Kind != token.STRING {
				return true
			}
			v, err := strconv.Unquote(x.Value)
			if err != nil {
				return true
			}
			u := strings.ToUpper(strings.TrimSpace(v))
			if u == "RFC822" || u == "RFC822.TEXT" || (strings.HasPrefix(u, "BODY[") && !strings.HasPrefix(u, "BODY.PEEK[")) {
				add(x, "non-PEEK body fetch item literal")
			}
		case *ast.CompositeLit:
			var typ string
			switch tt := x.Type.(type) {
			case *ast.SelectorExpr:
				typ = tt.Sel.Name
			case *ast.Ident:
				typ = tt.Name
			}
			if typ == "BodySectionName" {
				peek := false
				for _, e := range x.Elts {
					if kv, ok := e.(*ast.KeyValueExpr); ok {
						if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "Peek" {
							if v, ok := kv.Value.(*ast.Ident); ok && v.Name == "true" {
								peek = true
							}
						}
					}
				}
				if !peek {
					add(x, "BodySectionName without Peek: true")
				}
			}
		}
		return true
	})
	return out
}

func imapCheckFiles(t *testing.T) []string {
	t.Helper()
	var files []string
	for _, d := range imapCheckDirs {
		base := filepath.Join(root(t), d)
		err := filepath.WalkDir(base, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if e.IsDir() {
				// cmd/context and the others are walked whole; other cmd
				// directories are not part of the list.
				return nil
			}
			if strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") {
				files = append(files, p)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	sort.Strings(files)
	return files
}

func TestMS11ReadPathIssuesOnlyReadOnlyIMAPCommands(t *testing.T) {
	files := imapCheckFiles(t)
	if len(files) < 20 {
		t.Fatalf("only %d files scanned; the directory list is wrong", len(files))
	}
	var sawSentCopy bool
	for _, p := range files {
		rel, _ := filepath.Rel(root(t), p)
		if filepath.ToSlash(rel) == sentCopyFile {
			sawSentCopy = true
		}
		for _, v := range imapViolations(t, p, nil) {
			t.Errorf("%s", strings.TrimPrefix(v, root(t)+"/"))
		}
	}
	if !sawSentCopy {
		t.Fatalf("%s was not scanned", sentCopyFile)
	}
}

// The checker must catch each planted violation, and must not flag the allowed forms.
func TestMS11ReadOnlyCheckerCatchesPlantedViolations(t *testing.T) {
	bad := map[string]string{
		"Store":             "c.Store(a, b, c, d)",
		"UidStore":          "c.UidStore(a, b, c, d)",
		"Expunge":           "c.Expunge(nil)",
		"UidExpunge":        "c.UidExpunge(nil)",
		"Move":              "c.Move(a, b)",
		"UidMove":           "c.UidMove(a, b)",
		"Copy":              "c.Copy(a, b)",
		"UidCopy":           "c.UidCopy(a, b)",
		"Create":            "c.Create(a)",
		"Delete":            "c.Delete(a)",
		"Rename":            "c.Rename(a, b)",
		"Subscribe":         "c.Subscribe(a)",
		"Unsubscribe":       "c.Unsubscribe(a)",
		"Append":            "c.Append(a, nil, t, l)",
		"Select false":      "c.Select(a, false)",
		"Select variable":   "c.Select(a, ro)",
		"FetchRFC822":       "_ = goimap.FetchRFC822",
		"FetchRFC822Text":   "_ = goimap.FetchRFC822Text",
		"RFC822 literal":    `_ = goimap.FetchItem("RFC822")`,
		"BODY[] literal":    `_ = goimap.FetchItem("BODY[]")`,
		"BODY[1] literal":   `_ = goimap.FetchItem("body[1]")`,
		"non-peek section":  "_ = &goimap.BodySectionName{}",
		"peek false":        "_ = &goimap.BodySectionName{Peek: false}",
		"RFC822.TEXT":       `_ = "RFC822.TEXT"`,
		"Append outside ok": "c.Append(a, nil, t, l)",
	}
	for name, stmt := range bad {
		src := "package x\nfunc f() {\n" + stmt + "\n}\n"
		if v := imapViolations(t, "internal/sources/imap/other.go", src); len(v) == 0 {
			t.Errorf("%s: planted violation %q not caught", name, stmt)
		}
	}
	good := []string{
		"c.Select(a, true)",
		`_ = goimap.FetchItem("BODY.PEEK[]")`,
		`_ = goimap.FetchItem("RFC822.HEADER")`,
		`_ = goimap.FetchItem("RFC822.SIZE")`,
		"_ = goimap.FetchRFC822Header",
		"_ = goimap.FetchRFC822Size",
		"_ = &goimap.BodySectionName{Peek: true}",
		"c.List(a, b, ch)",
		"c.UidSearch(crit)",
		"c.UidFetch(s, items, ch)",
	}
	for _, stmt := range good {
		src := "package x\nfunc f() {\n" + stmt + "\n}\n"
		if v := imapViolations(t, "internal/sources/imap/other.go", src); len(v) != 0 {
			t.Errorf("allowed form %q flagged: %v", stmt, v)
		}
	}
	// APPEND is allowed in the isolated file and nowhere else.
	src := "package x\nfunc f() { c.Append(a, nil, t, l) }\n"
	if v := imapViolations(t, filepath.Join("repo", sentCopyFile), src); len(v) != 0 {
		t.Errorf("Append in the sent-copy file flagged: %v", v)
	}
	if v := imapViolations(t, "internal/maildispatch/other.go", src); len(v) == 0 {
		t.Error("Append outside the sent-copy file not caught")
	}
}

// The supervisor's Store exception is pinned to the receiver tooMany declared as
// a sync/atomic type; any other receiver (an IMAP client) in that file still fails.
func TestMS11SupervisorStoreExceptionIsPinnedToAtomicReceiver(t *testing.T) {
	name := "internal/worker/supervisor.go"
	ok := "package x\nimport \"sync/atomic\"\nfunc f() {\nvar tooMany atomic.Bool\ntooMany.Store(true)\n}\n"
	if v := imapViolations(t, name, ok); len(v) != 0 {
		t.Errorf("atomic tooMany.Store flagged: %v", v)
	}
	for label, src := range map[string]string{
		"imap client":        "package x\nfunc f() { c.Store(a, b, c, d) }\n",
		"other receiver":     "package x\nimport \"sync/atomic\"\nfunc f() {\nvar other atomic.Bool\nother.Store(true)\n}\n",
		"tooMany not atomic": "package x\nfunc f() {\nvar tooMany *client.Client\ntooMany.Store(a, b, c, d)\n}\n",
	} {
		if v := imapViolations(t, name, src); len(v) == 0 {
			t.Errorf("%s: Store not caught in supervisor.go", label)
		}
	}
	if v := imapViolations(t, "internal/worker/other.go", ok); len(v) == 0 {
		t.Error("exception applied to another file")
	}
}

// AC (isolation): the sent-copy package is imported only by the dispatcher, and
// AppendSent is called only from the dispatcher's mailbox helper, so the ingest
// reader cannot reach APPEND.
func TestMS11AppendIsIsolated(t *testing.T) {
	const pkg = `"github.com/example-org/ai-context-layer/internal/sources/imap/sentcopy"`
	var importers []string
	err := filepath.WalkDir(root(t), func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() {
			switch e.Name() {
			case ".git", "node_modules":
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil || !strings.Contains(string(b), "sources/imap/sentcopy") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), p, b, parser.ImportsOnly)
		if err != nil {
			return nil
		}
		for _, imp := range f.Imports {
			if imp.Path.Value == pkg {
				rel, _ := filepath.Rel(root(t), p)
				importers = append(importers, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(importers) != 1 || importers[0] != "internal/maildispatch/imapbox.go" {
		t.Fatalf("sentcopy imported by %v, want only internal/maildispatch/imapbox.go", importers)
	}
	// The ingest reader package must not define or call an APPEND helper.
	for _, p := range imapCheckFiles(t) {
		rel, _ := filepath.Rel(root(t), p)
		rel = filepath.ToSlash(rel)
		if rel == sentCopyFile || rel == "internal/maildispatch/imapbox.go" {
			continue
		}
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), ".AppendSent(") {
			t.Errorf("%s calls AppendSent", rel)
		}
	}
}
