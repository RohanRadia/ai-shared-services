package fit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"testing"
)

// MS-03 AC11 (Architect 54-r1 S1): the mail write path may only issue the IMAP
// commands below on its client. A bare EXPUNGE, DELETE, RENAME, CREATE, MOVE,
// COPY, a flag change (STORE) or CLOSE (which expunges) fails this test.
// Receive-path / puller code is not covered: it lives in other files.
var imapWritePathFiles = []string{
	"../sources/imap/sent.go",
	"../maildispatch/imapbox.go",
}

// APPEND is the only write; the rest are read-only or session control.
// Capability is a read-only RFC 3501 query used by the send-time Sent copy
// diagnostic step (Round 106).
var imapAllowedClientCalls = map[string]bool{
	"Append": true, "Capability": true, "Select": true, "List": true, "UidSearch": true,
	"Fetch": true, "UidFetch": true, "Logout": true,
}

// clientCalls returns every method called on an identifier named c (the
// *client.Client in these files) in src.
func clientCalls(t *testing.T, name string, src any) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), name, src, 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == "c" {
			seen[sel.Sel.Name] = true
		}
		return true
	})
	var out []string
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func disallowed(calls []string) []string {
	var bad []string
	for _, c := range calls {
		if !imapAllowedClientCalls[c] {
			bad = append(bad, c)
		}
	}
	return bad
}

func TestMS03IMAPWritePathAllowList(t *testing.T) {
	for _, p := range imapWritePathFiles {
		calls := clientCalls(t, p, nil)
		if bad := disallowed(calls); len(bad) > 0 {
			t.Errorf("%s calls IMAP client methods outside the allow-list: %v", p, bad)
		}
	}
}

// The check itself must fail on each forbidden command.
func TestMS03IMAPAllowListCatchesForbiddenCommands(t *testing.T) {
	for _, m := range []string{"Expunge", "UidExpunge", "Delete", "Rename", "Create", "Store", "UidStore", "Move", "UidMove", "Copy", "UidCopy", "Close", "Execute"} {
		src := "package x\nfunc f(c *C) { c." + m + "() }\n"
		if bad := disallowed(clientCalls(t, "synthetic.go", src)); len(bad) != 1 || bad[0] != m {
			t.Errorf("%s not caught: %v", m, bad)
		}
	}
	if bad := disallowed(clientCalls(t, "synthetic.go", "package x\nfunc f(c *C) { c.Append(); c.Logout() }\n")); len(bad) != 0 {
		t.Errorf("allowed calls flagged: %v", bad)
	}
}
