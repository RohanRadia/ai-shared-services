package fit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// MS-11b AC c: no folder name in a log line, a logged error or a source_health
// detail. A folder name can be personal. The check is syntactic and pragmatic:
//
//  1. a logger call (slog.X, log.X, or a method named Debug/Info/Warn/Error and
//     their Context forms, Log, Printf, Println) that passes a key named
//     mailbox, folder, box, mbox or name (also the *_name forms) with a value
//     that is not a string literal or a call to a labelling helper (of, roleOf,
//     roleOrUnknown, label), fails;
//  2. fmt.Errorf, errors.New, ingest.Degrade and Store.Record* calls whose
//     arguments mention a variable, parameter or field called mailbox, box,
//     folder, mbox (any case) outside such a helper call, fail. Errors in these
//     packages end up in logs and in source_health, so this is the
//     "reaches a logger" approximation: it flags the construction site;
//  3. a call named scrub (the labeler's) is the approved way to wrap an error
//     that can carry a server-echoed name.
//
// It does NOT cover: names inside server error text that never pass through
// labeler.scrub (go-imap errors from a call that does not take a folder);
// values reached through a struct passed whole to a logger; or logs in packages
// outside the list below. ingest_quarantine.mailbox (a database column, not a
// log) keeps the name on purpose.

var folderNameDirs = []string{
	"internal/sources/imap", "internal/sources/imap/sentcopy", "internal/ingest",
	"internal/maildispatch", "internal/worker", "cmd/context",
}

var folderKeys = map[string]bool{
	"mailbox": true, "folder": true, "box": true, "mbox": true, "name": true,
	"mailbox_name": true, "folder_name": true,
}

var folderIdents = map[string]bool{"mailbox": true, "box": true, "folder": true, "mbox": true}

var labelHelpers = map[string]bool{"of": true, "roleOf": true, "roleOrUnknown": true, "label": true}

var loggerMethods = map[string]bool{
	"Debug": true, "Info": true, "Warn": true, "Error": true,
	"DebugContext": true, "InfoContext": true, "WarnContext": true, "ErrorContext": true,
	"Log": true, "Printf": true, "Println": true, "Print": true, "Fatalf": true,
}

// folderNameExceptions: "path:key" reviewed uses of a key that is not a folder.
var folderNameExceptions = map[string]string{
	"internal/worker/notesembedder.go:name": "the notes embedder's own name (hash or vertex), not a mailbox",
}

func folderRel(p string) string {
	p = filepath.ToSlash(p)
	for _, d := range folderNameDirs {
		if i := strings.Index(p, d+"/"); i >= 0 {
			return p[i:]
		}
	}
	return p
}

// mentionsFolder reports whether e contains a folder-named identifier or field
// outside a labelling helper call.
func mentionsFolder(e ast.Expr) bool {
	found := false
	var walk func(n ast.Node)
	walk = func(n ast.Node) {
		switch x := n.(type) {
		case nil:
			return
		case *ast.CallExpr:
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok && (labelHelpers[sel.Sel.Name] || sel.Sel.Name == "scrub") {
				return
			}
			if id, ok := x.Fun.(*ast.Ident); ok && labelHelpers[id.Name] {
				return
			}
			walk(x.Fun)
			for _, a := range x.Args {
				walk(a)
			}
		case *ast.Ident:
			if folderIdents[strings.ToLower(x.Name)] {
				found = true
			}
		case *ast.SelectorExpr:
			if folderIdents[strings.ToLower(x.Sel.Name)] {
				found = true
			}
			walk(x.X)
		case *ast.BinaryExpr:
			walk(x.X)
			walk(x.Y)
		case *ast.ParenExpr:
			walk(x.X)
		case *ast.IndexExpr:
			walk(x.X)
			walk(x.Index)
		case *ast.UnaryExpr:
			walk(x.X)
		}
	}
	walk(e)
	return found
}

func folderNameViolations(t *testing.T, name string, src any) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var out []string
	add := func(n ast.Node, msg string) {
		out = append(out, fset.Position(n.Pos()).String()+": "+msg)
	}
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		recv := types.ExprString(sel.X)
		m := sel.Sel.Name
		switch {
		case loggerMethods[m]:
			for i, a := range call.Args {
				lit, ok := a.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING || i+1 >= len(call.Args) {
					continue
				}
				key, _ := strconv.Unquote(lit.Value)
				if !folderKeys[strings.ToLower(key)] {
					continue
				}
				if _, ok := folderNameExceptions[folderRel(name)+":"+strings.ToLower(key)]; ok {
					continue
				}
				switch v := call.Args[i+1].(type) {
				case *ast.BasicLit:
					// a string literal is not a variable name
				case *ast.CallExpr:
					if vs, ok := v.Fun.(*ast.SelectorExpr); ok && labelHelpers[vs.Sel.Name] {
						continue
					}
					if vi, ok := v.Fun.(*ast.Ident); ok && labelHelpers[vi.Name] {
						continue
					}
					add(call, "logger key "+strconv.Quote(key)+" with a non-label value")
				default:
					add(call, "logger key "+strconv.Quote(key)+" with a non-literal value")
				}
			}
			// A folder variable passed as a Printf argument.
			if m == "Printf" || m == "Fatalf" || m == "Println" || m == "Print" {
				for _, a := range call.Args {
					if mentionsFolder(a) {
						add(call, "log."+m+" argument names a folder variable")
					}
				}
			}
		case (recv == "fmt" && m == "Errorf") || (recv == "errors" && m == "New") ||
			(recv == "ingest" && m == "Degrade") || strings.HasPrefix(m, "RecordDegraded") ||
			strings.HasPrefix(m, "RecordFailure") || strings.HasPrefix(m, "RecordStatus"):
			for _, a := range call.Args {
				if mentionsFolder(a) {
					add(call, m+" carries a folder name (use the role label)")
					break
				}
			}
		}
		return true
	})
	return out
}

func TestMS11bNoFolderNameReachesALogOrError(t *testing.T) {
	var files []string
	for _, d := range folderNameDirs {
		ms, err := filepath.Glob(filepath.Join(root(t), d, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range ms {
			if !strings.HasSuffix(m, "_test.go") {
				files = append(files, m)
			}
		}
	}
	if len(files) < 25 {
		t.Fatalf("only %d files scanned; the directory list is wrong", len(files))
	}
	for _, f := range files {
		for _, v := range folderNameViolations(t, f, nil) {
			t.Errorf("%s", v)
		}
	}
}

// The checker must fail on a planted violation of each shape, and pass the
// approved forms.
func TestMS11bFolderNameCheckerCatchesPlantedViolations(t *testing.T) {
	bad := map[string]string{
		"logger key": `package p
import "log/slog"
func f(box string) { slog.Info("x", "mailbox", box) }`,
		"logger folder key selector": `package p
import "log/slog"
type T struct{ Mailbox string }
func f(t T) { slog.Warn("x", "folder", t.Mailbox) }`,
		"errorf": `package p
import "fmt"
func f(mailbox string, err error) error { return fmt.Errorf("select %s: %w", mailbox, err) }`,
		"degrade": `package p
import "ingest"
func f(ctx int, box string) { ingest.Degrade(ctx, "missing: "+box) }`,
		"name key": `package p
import "log/slog"
func f(n string) { slog.Info("x", "name", n) }`,
	}
	for what, src := range bad {
		if v := folderNameViolations(t, what+".go", src); len(v) == 0 {
			t.Errorf("%s: planted violation not caught", what)
		}
	}
	good := `package p
import ("fmt"; "log/slog")
type L struct{}
func (L) of(string) string { return "" }
func f(box string, lb L, err error) error {
	slog.Info("x", "folder", lb.of(box), "mailbox", "INBOX")
	return fmt.Errorf("select %s: %w", lb.of(box), err)
}`
	if v := folderNameViolations(t, "good.go", good); len(v) != 0 {
		t.Errorf("approved forms flagged: %v", v)
	}
}
