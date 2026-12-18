package fit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/worker"
)

// MS-04 (WhatsApp dispatcher): static checks. Behaviour is tested in
// internal/bridge/ms04_test.go (FF-DD-WA-1 to 8, FF-MS-03, the signals, caps,
// no quiet hours since Round 104, the anti-ban path), internal/identityjoin/ms04_claim_test.go (the
// claim-time re-check) and internal/outboxfit.

type srcFile struct {
	rel  string
	file *ast.File
	fset *token.FileSet
}

// productionGo parses every non-test Go file in the module.
func productionGo(t *testing.T) []srcFile {
	t.Helper()
	var out []srcFile
	base := root(t)
	err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == ".git" || n == "node_modules" || n == "billingcap" && filepath.Dir(p) == filepath.Join(base, "infra") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil // another test owns syntax
		}
		rel, _ := filepath.Rel(base, p)
		out = append(out, srcFile{rel: filepath.ToSlash(rel), file: f, fset: fset})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func imports(f *ast.File, path string) bool {
	for _, im := range f.Imports {
		if strings.Trim(im.Path.Value, `"`) == path {
			return true
		}
	}
	return false
}

// FF-DD-WA-6 and FF-MS-02: only the dispatcher package calls SendMessage, always
// as the one call that passes SendRequestExtra{ID: <row>.ProviderID}.
func TestMS04OnlyTheDispatcherCallsSendMessageWithTheOutboxID(t *testing.T) {
	calls := 0
	for _, sf := range productionGo(t) {
		ast.Inspect(sf.file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "SendMessage" {
				return true
			}
			calls++
			if !strings.HasPrefix(sf.rel, "internal/wadispatch/") {
				t.Errorf("%s calls SendMessage; only internal/wadispatch may", sf.rel)
				return true
			}
			if len(call.Args) != 4 {
				t.Errorf("SendMessage call has %d arguments; want ctx, chat, message and SendRequestExtra", len(call.Args))
				return true
			}
			lit, ok := call.Args[3].(*ast.CompositeLit)
			if !ok {
				t.Error("SendMessage is not given a SendRequestExtra literal")
				return true
			}
			if ts, ok := lit.Type.(*ast.SelectorExpr); !ok || ts.Sel.Name != "SendRequestExtra" {
				t.Error("SendMessage's last argument is not whatsmeow.SendRequestExtra")
			}
			found := false
			for _, el := range lit.Elts {
				kv, ok := el.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "ID" {
					// types.MessageID(row.ProviderID)
					if conv, ok := kv.Value.(*ast.CallExpr); ok && len(conv.Args) == 1 {
						if s, ok := conv.Args[0].(*ast.SelectorExpr); ok && s.Sel.Name == "ProviderID" {
							found = true
						}
					}
				}
			}
			if !found {
				t.Error("SendRequestExtra.ID is not read from the claimed outbox row (row.ProviderID)")
			}
			return true
		})
	}
	// MS-05 adds exactly one more: sendSelf in selfchat.go, which sends only to the
	// account's own chat (pinned by TestMS05...). The customer-facing call is still
	// the one in dispatch.go.
	if calls != 2 {
		t.Fatalf("%d SendMessage call sites in production code, want exactly 2 (send, and sendSelf to the owner's own chat)", calls)
	}
}

// FF-MS-02: who imports the send client and the dispatcher.
func TestMS04ImportsOfTheSendClientAndTheDispatcher(t *testing.T) {
	const wm = "go.mau.fi/whatsmeow"
	const disp = "github.com/example-org/ai-context-layer/internal/wadispatch"
	allowedWM := map[string]bool{"internal/bridge": true, "internal/wadispatch": true, "cmd/context": true}
	for _, sf := range productionGo(t) {
		dir := filepath.ToSlash(filepath.Dir(sf.rel))
		if imports(sf.file, wm) && !allowedWM[dir] {
			t.Errorf("%s imports the whatsmeow client", sf.rel)
		}
		if strings.HasPrefix(dir, "internal/mcp") && (imports(sf.file, wm) || imports(sf.file, disp)) {
			t.Errorf("%s: internal/mcp must import neither whatsmeow nor the dispatcher", sf.rel)
		}
		if imports(sf.file, disp) && dir != "cmd/context" {
			t.Errorf("%s imports the dispatcher; only cmd/context wires it", sf.rel)
		}
		// The dispatcher has nothing to do with iCloud: no mail, DAV or secret code.
		if dir == "internal/wadispatch" {
			for _, im := range sf.file.Imports {
				p := strings.Trim(im.Path.Value, `"`)
				for _, bad := range []string{"smtpsend", "maildispatch", "sources/imap", "gcpsecret", "internal/worker", "internal/mcp"} {
					if strings.Contains(p, bad) {
						t.Errorf("%s imports %s", sf.rel, p)
					}
				}
			}
		}
	}
}

func funcDecl(f *ast.File, name string) *ast.FuncDecl {
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == name {
			return fd
		}
	}
	return nil
}

func callPositions(fd *ast.FuncDecl, method string) []token.Pos {
	var out []token.Pos
	ast.Inspect(fd, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if s, ok := c.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == method {
				out = append(out, c.Pos())
			}
		}
		return true
	})
	return out
}

// FF-MS-03: the provider call is reachable only through send, which only RunOnce
// calls, after the claim; the control row is re-read inside send before the call.
func TestMS04ProviderCallIsReachableOnlyAfterTheClaim(t *testing.T) {
	var f *ast.File
	for _, sf := range productionGo(t) {
		if sf.rel == "internal/wadispatch/dispatch.go" {
			f = sf.file
		}
	}
	if f == nil {
		t.Fatal("dispatch.go not found")
	}
	send, run := funcDecl(f, "send"), funcDecl(f, "RunOnce")
	if send == nil || run == nil {
		t.Fatal("send or RunOnce missing")
	}
	// SendMessage only in send.
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd == send {
			continue
		}
		if len(callPositions(fd, "SendMessage")) > 0 {
			t.Errorf("%s calls SendMessage", fd.Name.Name)
		}
		// send is called only from RunOnce.
		if fd != run && len(callPositions(fd, "send")) > 0 {
			t.Errorf("%s calls send", fd.Name.Name)
		}
	}
	claim, sendCall := callPositions(run, "OutboxClaim"), callPositions(run, "send")
	if len(claim) != 1 || len(sendCall) != 1 || claim[0] > sendCall[0] {
		t.Fatalf("RunOnce must call OutboxClaim once, before send (%v, %v)", claim, sendCall)
	}
	// RunOnce reads the control row before it claims (no quiet hours, Round 104).
	if ce := callPositions(run, "ControlEnabled"); len(ce) != 1 || ce[0] > claim[0] {
		t.Error("RunOnce must check the control row before the claim")
	}
	// In send: the claimed row's id is checked, the control row is re-read, and the
	// halt flag is checked, all before the one SendMessage.
	sm := callPositions(send, "SendMessage")
	ce := callPositions(send, "ControlEnabled")
	dc := callPositions(send, "OutboxDispatchCheck")
	if len(sm) != 1 || len(ce) != 1 || ce[0] > sm[0] {
		t.Fatalf("send must re-check the control row once, before SendMessage (%v, %v)", ce, sm)
	}
	if len(dc) != 1 || dc[0] < ce[0] || dc[0] > sm[0] {
		t.Fatalf("send must call OutboxDispatchCheck once, after ControlEnabled and before SendMessage (%v, %v, %v)", ce, dc, sm)
	}
	if h := callPositions(send, "Load"); len(h) == 0 || h[0] > sm[0] {
		t.Error("send must check the halt flag before SendMessage")
	}
	// The post-send marks come after the call.
	if ms := callPositions(send, "MarkSent"); len(ms) != 1 || ms[0] < sm[0] {
		t.Error("MarkSent must come after SendMessage")
	}
}

// AC4: the --only=whatsapp unit still refuses any iCloud variable, with the
// dispatcher attached or not (a code invariant, not deployed isolation: F04 / D9).
func TestMS04WhatsAppUnitStillRefusesICloudVariables(t *testing.T) {
	for _, k := range []string{"ICLOUD_USERNAME", "ICLOUD_APP_PASSWORD", "IMAP_USERNAME", "IMAP_PASSWORD"} {
		env := map[string]string{k: "fake-value", "WHATSAPP_DISPATCH_ENABLED": "true"}
		if err := worker.CheckUnitEnv(worker.UnitWhatsApp, func(n string) string { return env[n] }); err == nil {
			t.Errorf("--only=whatsapp accepted %s", k)
		}
	}
	// The bootstrap and migrator URLs are refused for every worker unit.
	for _, k := range []string{"DATABASE_URL_BOOTSTRAP", "DATABASE_URL_MIGRATOR"} {
		if err := worker.CheckEnv(func(n string) string {
			if n == k {
				return "fake"
			}
			return ""
		}); err == nil {
			t.Errorf("worker accepted %s", k)
		}
	}
}

// Inert by default: the attach switch defaults to false. The VM surface is
// the metadata key context-whatsapp-dispatch-enabled (default false), never
// the startup script or unit (ForceNew). The kill switch stays a database row.
func TestMS04IsInertByDefaultAndAddsNoMetadataGate(t *testing.T) {
	mustContain(t, "config.go", read(t, "internal/config/config.go"), `getenvBool("WHATSAPP_DISPATCH_ENABLED", false)`)
	mustContain(t, ".env.example", read(t, ".env.example"), "WHATSAPP_DISPATCH_ENABLED=false")
	mustContain(t, "vm.tf", tfFiles(t)["vm.tf"], "context-whatsapp-dispatch-enabled = tostring(var.whatsapp_dispatch_enabled)")
	mustNotContain(t, "startup script", read(t, "infra/vm/startup.sh.tftpl"), "WHATSAPP_DISPATCH")
	mustNotContain(t, "unit", read(t, "infra/vm/context-worker.service"), "WHATSAPP_DISPATCH")
	// The attach function does nothing unless the switch is on, and shares the
	// budgeted dispatcher pools rather than opening its own.
	w := read(t, "cmd/context/worker_wadispatch.go")
	mustContain(t, "worker_wadispatch.go", w, "if !cfg.WhatsAppDispatch {", "acquireDispatchStores(")
	mustNotContain(t, "worker_wadispatch.go", w, "openStoreAt(")
	// Class C and approval stay out: no WhatsApp approve path in the dispatcher.
	d := read(t, "internal/wadispatch/dispatch.go")
	mustNotContain(t, "dispatch.go", d, "ApproveSelfChat", "ApproveToken", "ControlEnable(", "ClassAGateSet")
}
