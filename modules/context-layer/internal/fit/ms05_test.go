package fit

import (
	"go/ast"
	"go/token"
	"strings"
	"testing"
)

// MS-05 (owner approval over the WhatsApp self-chat): static checks. Behaviour is
// tested in internal/bridge/ms05_test.go, internal/outboxfit/ms05_test.go and
// internal/selfchat.

func ms05File(t *testing.T, rel string) *ast.File {
	t.Helper()
	for _, sf := range productionGo(t) {
		if sf.rel == rel {
			return sf.file
		}
	}
	t.Fatalf("%s not found", rel)
	return nil
}

// identCalls are the positions of plain calls f(...) (not method calls).
func identCalls(fd *ast.FuncDecl, name string) []int {
	var out []int
	ast.Inspect(fd, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if id, ok := c.Fun.(*ast.Ident); ok && id.Name == name {
				out = append(out, int(c.Pos()))
			}
		}
		return true
	})
	return out
}

// The self-chat provider call: exactly one, in sendSelf, to the account's own JID
// (a local read from d.selfJID()), with the write-ahead id of an outbox preview
// row, after the control row and the halt flag were re-checked.
func TestMS05SelfChatSendIsOneCallToTheOwnChat(t *testing.T) {
	f := ms05File(t, "internal/wadispatch/selfchat.go")
	send := funcDecl(f, "sendSelf")
	if send == nil {
		t.Fatal("sendSelf missing")
	}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd == send {
			continue
		}
		if len(callPositions(fd, "SendMessage")) > 0 {
			t.Errorf("%s calls SendMessage; only sendSelf may", fd.Name.Name)
		}
	}
	sm := callPositions(send, "SendMessage")
	if len(sm) != 1 {
		t.Fatalf("sendSelf has %d SendMessage calls, want 1", len(sm))
	}
	if ce := callPositions(send, "ControlEnabled"); len(ce) != 1 || ce[0] > sm[0] {
		t.Error("sendSelf must re-check the control row before SendMessage")
	}
	if h := callPositions(send, "Load"); len(h) == 0 || h[0] > sm[0] {
		t.Error("sendSelf must check the halt flag before SendMessage")
	}
	var selfFromOwnJID, toIsSelf, idFromRow bool
	ast.Inspect(send, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range v.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && id.Name == "self" && i < len(v.Rhs) {
					if c, ok := v.Rhs[i].(*ast.CallExpr); ok {
						if s, ok := c.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "selfJID" {
							selfFromOwnJID = true
						}
					}
				}
			}
		case *ast.CallExpr:
			if s, ok := v.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "SendMessage" && len(v.Args) == 4 {
				if id, ok := v.Args[1].(*ast.Ident); ok && id.Name == "self" {
					toIsSelf = true
				}
				if lit, ok := v.Args[3].(*ast.CompositeLit); ok {
					for _, el := range lit.Elts {
						if kv, ok := el.(*ast.KeyValueExpr); ok {
							if conv, ok := kv.Value.(*ast.CallExpr); ok && len(conv.Args) == 1 {
								if s, ok := conv.Args[0].(*ast.SelectorExpr); ok && s.Sel.Name == "ProviderID" {
									idFromRow = true
								}
							}
						}
					}
				}
			}
		}
		return true
	})
	if !selfFromOwnJID || !toIsSelf {
		t.Error("sendSelf must send to a local `self` read from d.selfJID(), never to a parameter")
	}
	if !idFromRow {
		t.Error("sendSelf must pass the write-ahead id of the preview row (pv.ProviderID)")
	}
}

// AC8: neither previews nor reply handling wait for quiet hours, and since
// Round 104 (the owner t299u) neither does RunOnce: there are none.
func TestMS05SelfChatPathIgnoresQuietHours(t *testing.T) {
	f := ms05File(t, "internal/wadispatch/selfchat.go")
	for _, name := range []string{"PreviewOnce", "HandleSelfChat", "sendSelf", "acknowledge"} {
		fd := funcDecl(f, name)
		if fd == nil {
			t.Fatalf("%s missing", name)
		}
		if len(callPositions(fd, "Quiet"))+len(identCalls(fd, "Quiet")) > 0 {
			t.Errorf("%s consults quiet hours; there are none (Round 104)", name)
		}
	}
	if run := funcDecl(ms05File(t, "internal/wadispatch/dispatch.go"), "RunOnce"); run == nil || len(identCalls(run, "Quiet")) != 0 {
		t.Error("RunOnce must not wait for quiet hours (Round 104)")
	}
}

// Who may reach the approve and reject functions and the preview writers: the
// store (their wrappers) and the dispatcher. Not MCP, not any CLI, not the bridge.
func TestMS05OnlyTheDispatcherDecidesAndNoMCPPath(t *testing.T) {
	names := []string{"ApproveSelfChat", "RejectSelfChat", "PreviewCreate", "AckCreate", "RecordSelf", "HandleSelfChat"}
	for _, sf := range productionGo(t) {
		dir := sf.rel[:strings.LastIndex(sf.rel, "/")+1]
		allowed := strings.HasPrefix(dir, "internal/store/") || strings.HasPrefix(dir, "internal/wadispatch/") ||
			strings.HasPrefix(dir, "internal/bridge/") || strings.HasPrefix(dir, "internal/selfchat/")
		ast.Inspect(sf.file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			for _, nm := range names {
				if sel.Sel.Name == nm && !allowed {
					t.Errorf("%s references %s; only the store, the dispatcher and the bridge hook may", sf.rel, nm)
				}
			}
			return true
		})
		if strings.HasPrefix(dir, "internal/mcp/") && imports(sf.file, "github.com/example-org/ai-context-layer/internal/selfchat") {
			t.Errorf("%s: MCP must not import the self-chat package (no approval path through MCP)", sf.rel)
		}
	}
	// The bridge never decides: it may not call the approve or reject wrappers.
	for _, sf := range productionGo(t) {
		if strings.HasPrefix(sf.rel, "internal/bridge/") {
			ast.Inspect(sf.file, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok && (sel.Sel.Name == "ApproveSelfChat" || sel.Sel.Name == "RejectSelfChat") {
					t.Errorf("%s calls %s; the bridge only reports facts", sf.rel, sel.Sel.Name)
				}
				return true
			})
		}
	}
}

// The pure package stays pure: no whatsmeow, no store, no database, no network.
func TestMS05SelfChatPackageIsPure(t *testing.T) {
	for _, sf := range productionGo(t) {
		if !strings.HasPrefix(sf.rel, "internal/selfchat/") {
			continue
		}
		for _, im := range sf.file.Imports {
			p := strings.Trim(im.Path.Value, `"`)
			if strings.Contains(p, ".") && !strings.HasPrefix(p, "github.com/example-org/ai-context-layer/internal/") {
				t.Errorf("%s imports %s", sf.rel, p)
			}
			for _, bad := range []string{"internal/store", "internal/bridge", "internal/wadispatch", "net/", "database/sql", "pgx"} {
				if strings.Contains(p, bad) {
					t.Errorf("%s imports %s", sf.rel, p)
				}
			}
		}
	}
}

// Land before act: the bridge hands a reply to the dispatcher only after the
// message was landed, and only for a live message.
func TestMS05BridgeActsOnlyAfterLanding(t *testing.T) {
	f := ms05File(t, "internal/bridge/own.go")
	li := funcDecl(f, "landInbound")
	if li == nil {
		t.Fatal("landInbound missing")
	}
	land, hs := identCalls(li, "Land"), callPositions(li, "handleSelfChat")
	if len(land) != 1 || len(hs) != 1 || hs[0] < token.Pos(land[0]) {
		t.Fatalf("landInbound must call handleSelfChat once, after Land (%v, %v)", land, hs)
	}
	if h := funcDecl(f, "handleSelfChat"); h == nil || len(callPositions(h, "RawItemID")) != 1 {
		t.Error("handleSelfChat must read the landed raw item id as evidence")
	}
}
