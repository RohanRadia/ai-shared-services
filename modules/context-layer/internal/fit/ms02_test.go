package fit

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/mcp"
)

// MS-02 (MCP draft / approve / audit tools, the class policy, the owner CLI):
// static checks. The behaviour is tested in internal/mcp, internal/sendpolicy,
// internal/identityjoin and internal/mailcompose.

// 50-r1 C4 / AC6b: the policy package does not import or query the identity-level
// confirmed flag, people, person_id, a merge, or resolve_person. It imports only
// the standard library, so it has no database and no store to ask; the single
// question it puts to a handle goes through the Eligibility seam.
func TestMS02PolicyIsBlindToPeople(t *testing.T) {
	files := goFiles(t, "internal/sendpolicy", false)
	if len(files) == 0 {
		t.Fatal("no policy files")
	}
	forbidden := regexp.MustCompile(`(?i)(confirmed|person_?id|\bpeople\b|person_?merges?|resolve_?person|find_?person|identities|owner_confirmed_at|PersonView|\bmerge)`)
	for rel := range files {
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root(t), rel), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			if strings.Contains(p, ".") { // not the standard library
				t.Errorf("%s imports %s: the policy package must import only the standard library", rel, p)
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch v := n.(type) {
			case *ast.Ident:
				if forbidden.MatchString(v.Name) {
					t.Errorf("%s names %q: the policy must not see people, person ids, merges or the confirmed flag", rel, v.Name)
				}
			case *ast.BasicLit:
				if v.Kind == token.STRING && forbidden.MatchString(v.Value) {
					t.Errorf("%s has the string %s: the policy must not query identity or people data", rel, v.Value)
				}
			}
			return true
		})
	}
	// The one thing it does call is the seam.
	mustContain(t, "internal/sendpolicy/policy.go", files["internal/sendpolicy/policy.go"], "ClassAEligibleIdentity", "ClassAGateOpen")
	// And the MCP package wires the policy to the store, not to a list of people.
	srv := read(t, "internal/mcp/server.go")
	mustContain(t, "internal/mcp/server.go", srv, "sendpolicy.Engine{Eligible: st, Gate: st}")
	draft := read(t, "internal/mcp/draft.go")
	for _, bad := range []string{"FindPerson(", "PersonViews(", "ClassAEligibleIdentity(", "PersonID"} {
		if strings.Contains(draft, bad) {
			t.Errorf("internal/mcp/draft.go uses %s: eligibility is the policy's seam only", bad)
		}
	}
}

// AC11 / C-09 pattern: the class A gate can be opened by one code path, the
// owner CLI, and no MCP code reaches it. It is a database row, not a metadata key.
func TestMS02ClassAGateIsOwnerCLIOnly(t *testing.T) {
	var callers []string
	_ = filepath.Walk(root(t), func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.Contains(path, "/.git/") {
			return nil
		}
		b, _ := os.ReadFile(path)
		if strings.Contains(string(b), ".ClassAGateSet(") {
			rel, _ := filepath.Rel(root(t), path)
			callers = append(callers, rel)
		}
		return nil
	})
	if len(callers) != 1 || callers[0] != "cmd/context/classagate.go" {
		t.Fatalf("ClassAGateSet callers = %v, want only cmd/context/classagate.go (the owner CLI)", callers)
	}
	cli := read(t, "cmd/context/classagate.go")
	mustContain(t, "classagate.go", cli, "requireApproval(", "con.IsTTY()", `openControlStore(ctx, strings.TrimPrefix(action, "class-a-"))`, `"class-a-open"`)
	for rel, src := range goFiles(t, "internal/mcp", false) {
		for _, bad := range []string{"ClassAGateSet", "class_a_gate_set", "outbox_class_a_gate"} {
			if strings.Contains(src, bad) {
				t.Errorf("%s mentions %s: the MCP package has no path to the class A gate", rel, bad)
			}
		}
	}
	for rel, src := range goFiles(t, "internal/sendpolicy", false) {
		if strings.Contains(src, "GateSet") {
			t.Errorf("%s can set the gate", rel)
		}
	}
	// Migration 028: seeded closed, owner-only opener, no table privilege, no
	// PUBLIC, pinned search_path, no metadata key.
	sql := read(t, "migrations/028_policy_gate_outbound_history.sql")
	code := regexp.MustCompile(`(?m)^\s*--.*$`).ReplaceAllString(sql, "")
	mustContain(t, "028", norm(code),
		"VALUES ('class_a', false, 'default_closed', 'migration')",
		"IF session_user <> 'context_owner' THEN RAISE EXCEPTION 'not_permitted'",
		"SET LOCAL ROLE context_outbox_owner")
	if regexp.MustCompile(`(?i)GRANT\s+(ALL|SELECT|INSERT|UPDATE|DELETE|TRUNCATE)[^;]*\bON\s+(TABLE|ALL TABLES|outbox\.|send_audit\.)`).MatchString(code) ||
		regexp.MustCompile(`(?i)GRANT[^;]*\bTO\s+PUBLIC`).MatchString(code) {
		t.Error("028 grants a table privilege or grants to PUBLIC")
	}
	if regexp.MustCompile(`(?i)CREATE\s+(ROLE|USER)`).MatchString(code) {
		t.Error("028 creates a role")
	}
	if n := len(regexp.MustCompile(`(?i)SECURITY DEFINER\s+SET search_path = pg_catalog, outbox, pg_temp`).FindAllString(code, -1)); n != 3 {
		t.Errorf("028 has %d pinned SECURITY DEFINER functions, want 3", n)
	}
	// Class A stays the outbox.policy_gates row. Round 85 adds context-send-from-address
	// (the iCloud From pin), not a class-A metadata gate.
	vm := tfFiles(t)["vm.tf"]
	stripped := strings.ReplaceAll(vm, "context-send-from-address", "")
	for _, key := range []string{"context-class-a", "context-send", "context-approve", "class-a"} {
		if strings.Contains(stripped, key) {
			t.Errorf("vm.tf adds the metadata gate %q; the class A gate is the outbox.policy_gates row", key)
		}
	}
}

// R51-F2 (a)-(c): the draft and approve handlers take the caller from the
// authenticated request, never from an argument, and never take the class from
// the client. Approve tools check the approver name at the handler as well as
// in the registry and the database.
func TestMS02HandlersTakeActorAndClassFromTheServer(t *testing.T) {
	src := read(t, "internal/mcp/draft.go")
	f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root(t), "internal/mcp/draft.go"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	banned := map[string]bool{"client": true, "actor": true, "created_by": true, "approved_by": true, "risk_class": true, "class": true,
		"approver": true, "requester": true, "channel": true, "state": false}
	ast.Inspect(f, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok || !strings.HasSuffix(ts.Name.Name, "In") {
			return true
		}
		st, ok := ts.Type.(*ast.StructType)
		if !ok {
			return true
		}
		for _, fld := range st.Fields.List {
			if fld.Tag == nil {
				continue
			}
			name := strings.Split(strings.Trim(strings.Split(fld.Tag.Value, `json:"`)[1], "`"), ",")[0]
			name = strings.TrimSuffix(name, `"`)
			if banned[name] {
				t.Errorf("tool input %s has the argument %q: the caller and the class come from the server", ts.Name.Name, name)
			}
		}
		return true
	})
	mustContain(t, "draft.go", src,
		"client := store.Actor(ctx)",
		"s.Policy.ClassifyEmail(",
		"s.Store.CreateDraft(ctx, client, in.IdempotencyKey, \"email\", kindFor(in.Mode), d.Class,",
		"requireApprover(tool, client)",
		`const OwnerApproverClient = "owner-approver"`)
	// BUI-28 M3: approve_draft is off for every client; the other two approve tools keep the
	// name check (and no registry entry can hold them).
	if n := strings.Count(src, "requireApprover(tool, client)"); n != 2 {
		t.Errorf("requireApprover is called %d times, want once in get_draft_for_approval and reject_draft", n)
	}
	if strings.Contains(src, "s.Store.ApproveToken(") || strings.Contains(src, "in.Confirm") {
		t.Error("draft.go still reaches the token approval path or reads confirm")
	}
	mustContain(t, "draft.go", src, "return toolErr(tool, tokenApprovalDisabled)")
	// The remaining approve tools pass the authenticated name, never an argument, to the database.
	mustContain(t, "draft.go", src, "s.Store.RejectDraft(ctx, id.String(), client, reason)", "s.Store.GetForApproval(ctx, id.String(), client)")
	// No raw outbox access from the MCP package (the TestMS01 scan, kept explicit here).
	for rel, s := range goFiles(t, "internal/mcp", false) {
		for _, bad := range []string{"outbox.items", "send_audit.", "audit_append", "grokbot-" + "approver"} {
			if strings.Contains(s, bad) {
				t.Errorf("%s mentions %s", rel, bad)
			}
		}
	}
}

// AC9: the CLI is human-run. It needs a terminal, holds no database credential,
// is not in any image or release, and its token is read from a 0600 file or the
// Keychain, never from an environment variable.
func TestMS02CtxApproveIsHumanRun(t *testing.T) {
	src := read(t, "cmd/ctx-approve/main.go")
	f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root(t), "cmd/ctx-approve/main.go"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, imp := range f.Imports {
		p := strings.Trim(imp.Path.Value, `"`)
		// internal/agentbox is the pure agent-box guard (MS-10 AC18): environment and path checks, no database.
		if (strings.Contains(p, "ai-context-layer") && !strings.HasSuffix(p, "/internal/agentbox")) || strings.Contains(p, "pgx") {
			t.Errorf("ctx-approve imports %s: it is an MCP client with no database access", p)
		}
	}
	mustContain(t, "ctx-approve", src, "never from a script or an agent", "e.IsTTY()", "CTX_APPROVE_TOKEN_FILE", "must be mode 0600", `"security", "find-generic-password"`,
		"hash[:4]", `"get_draft_for_approval"`, `"approve_draft"`, "class %s cannot be approved here")
	for _, bad := range []string{`Getenv("CTX_APPROVE_TOKEN")`, `os.Getenv("CTX_APPROVE_TOKEN")`, `"confirm"`} {
		if strings.Contains(src, bad) {
			t.Errorf("ctx-approve contains %s", bad)
		}
	}
	// Not shipped: not in the Dockerfile, any workflow, any Terraform file or the VM scripts.
	var shipped []string
	shipped = append(shipped, "Dockerfile")
	for _, g := range []string{"github-workflows/*", "infra/terraform/*.tf", "infra/vm/*", "scripts/*", "docker-compose.yml"} {
		m, _ := filepath.Glob(filepath.Join(root(t), g))
		for _, p := range m {
			rel, _ := filepath.Rel(root(t), p)
			shipped = append(shipped, rel)
		}
	}
	for _, rel := range shipped {
		b, err := os.ReadFile(filepath.Join(root(t), rel))
		if err == nil && strings.Contains(string(b), "ctx-approve") && !strings.HasSuffix(rel, "rotate-mcp-token.sh") {
			t.Errorf("%s mentions ctx-approve: the owner CLI is built and run by the owner, never shipped", rel)
		}
	}
	// Documented as human-run, token not issued to any bot.
	rb := read(t, "docs/RUNBOOK.md")
	mustContain(t, "RUNBOOK", rb, "ctx-approve", "human-run", "never issued to a bot", "outbox-control class-a-open", "Owner credential")
	mustContain(t, "AGENTS.md", read(t, "AGENTS.md"), "MS-02", "ctx-approve", "class_a_gate_closed")
	// No template and no doc offers a bot approver.
	for _, rel := range []string{"scripts/rotate-mcp-token.sh", "internal/mcp/scopes.go"} {
		if strings.Contains(read(t, rel), "grokbot-"+"approver") {
			t.Errorf("%s has a bot approver template", rel)
		}
	}
}

// AC7 at the script: the rotation script writes the same templates and expiry
// limits the server enforces.
func TestMS02RotateScriptSendTemplates(t *testing.T) {
	for _, tool := range []string{"bash", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	bin, store := stubGcloud(t)
	script := filepath.Join(root(t), "scripts", "rotate-mcp-token.sh")
	tokDir := t.TempDir()
	run := func(args ...string) (string, error) {
		args = addTokenFile(tokDir, args)
		cmd := exec.Command("bash", append([]string{script}, args...)...)
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "GCP_PROJECT_ID=p", "STUB_SECRET="+store)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	entries := func() map[string]map[string]any {
		raw, _ := os.ReadFile(store)
		var doc struct {
			Tokens []map[string]any `json:"tokens"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		out := map[string]map[string]any{}
		for _, e := range doc.Tokens {
			out[e["name"].(string)] = e
		}
		return out
	}
	days := func(name string) float64 {
		exp, _ := time.Parse(time.RFC3339, entries()[name]["expires_at"].(string))
		return time.Until(exp).Hours() / 24
	}
	// BUI-28 M3: token approval is disabled. The owner-approver template and any tool list
	// holding an approve tool are refused before a token is generated (no token file).
	for _, args := range [][]string{
		{"add", "owner-approver", "--template", "owner-approver"},
		{"add", "approver-long", "2099-01-01T00:00:00Z", "--template", "owner-approver"},
		{"add", "approver-only", "--tools", "approve_draft"},
		{"add", "approver-reject", "--tools", "reject_draft"},
		{"add", "approver-view", "--tools", " get_draft_for_approval"},
		{"add", "approver-mixed", "--tools", "approve_draft,search"},
		{"add", "approver-draft", "--tools", "draft_email,approve_draft"},
	} {
		out, err := run(args...)
		if err == nil || !strings.Contains(out, "token approval is disabled; use the R card") {
			t.Errorf("%v accepted or unclear: %v %s", args, err, out)
		}
		if _, statErr := os.Stat(filepath.Join(tokDir, "tok-"+args[1])); !os.IsNotExist(statErr) {
			t.Errorf("%v generated a token file", args)
		}
	}
	if out, err := run("add", "audit-mixed", "--tools", "list_send_audit,get_draft"); err == nil {
		t.Errorf("audit token with draft tools accepted: %s", out)
	}
	if out, err := run("add", "media-tok", "--tools", "get_media"); err == nil {
		t.Errorf("media tool token accepted: %s", out)
	}
	if out, err := run("add", "grokbot-drafter", "--template", "grokbot-drafter"); err != nil {
		t.Fatalf("drafter template: %v\n%s", err, out)
	}
	if d := days("grokbot-drafter"); d < 89 || d > 90.1 {
		t.Errorf("drafter default expiry %.1f days, want 90", d)
	}
	if out, err := run("add", "drafter-long", "2099-01-01T00:00:00Z", "--template", "grokbot-drafter"); err == nil {
		t.Errorf("drafter token beyond 90 days accepted: %s", out)
	}
	if out, err := run("add", "owner-audit", "--template", "owner-audit"); err != nil {
		t.Fatalf("audit template: %v\n%s", err, out)
	}
	// The registry the script wrote loads with every tool intact (not default-deny).
	raw, _ := os.ReadFile(store)
	cs, err := mcp.ParseTokenRegistry(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"grokbot-drafter": 4, "owner-audit": 1}
	for _, c := range cs {
		if len(c.Tools) != want[c.Name] {
			t.Errorf("%s loaded with %v, want %d tools", c.Name, c.Tools, want[c.Name])
		}
	}
	if len(cs) != 2 {
		t.Errorf("registry has %d entries, want 2 (every refused add must write nothing)", len(cs))
	}
}

// ADR-0013 C-1 (Security Reviewer 53-r1): the email class A card route trusts
// documents.source = 'contacts'. Nothing but the CardDAV puller may produce
// such a document. A contacts document exists only because a raw_items row
// with source 'contacts' was landed (store.Land, from ingest.Runner for a
// puller, or from the WhatsApp bridge with the literal "whatsapp") and the
// processor normalised it. So: (a) the only callers of Land are the runner and
// the bridge, (b) the string "contacts" appears in non-test code only in an
// allow-list of reviewed places, and the only puller that carries it is
// internal/sources/carddav, (c) no code outside internal/store inserts into
// documents or raw_items, and no migration inserts a contacts row.
func TestMS02OnlyTheCardDAVPullerWritesContactsDocuments(t *testing.T) {
	nonTest := map[string]string{}
	for _, dir := range []string{"cmd", "internal"} {
		_ = filepath.WalkDir(filepath.Join(root(t), dir), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(root(t), p)
			nonTest[rel] = read(t, rel)
			return nil
		})
	}
	if len(nonTest) < 50 {
		t.Fatalf("only %d source files found; the walk looks vacuous", len(nonTest))
	}
	landers := map[string]bool{"internal/ingest/runner.go": true, "internal/bridge/land.go": true}
	contactsLiteral := map[string]string{
		"cmd/context/housekeeping.go":         "stale threshold per source",
		"cmd/context/commands.go":             "processor registration: normalize.Contact",
		"internal/normalize/normalize.go":     "the contact normaliser tags its own identities",
		"internal/store/priority.go":          "claim priority",
		"internal/store/join.go":              "MS-00a sender join reads contacts identities",
		"internal/store/documents.go":         "derived phone rows",
		"internal/store/purge.go":             "erasure selectors",
		"internal/config/config.go":           "retention days",
		"internal/sources/carddav/carddav.go": "the CardDAV puller",
	}
	insert := regexp.MustCompile(`(?i)INSERT\s+INTO\s+(documents|raw_items)\b`)
	for rel, src := range nonTest {
		if strings.Contains(src, ".Land(") && !landers[rel] && !strings.HasPrefix(rel, "internal/store/") {
			t.Errorf("%s calls Land: only the ingest runner and the bridge may land raw items", rel)
		}
		if strings.Contains(src, `"contacts"`) && contactsLiteral[rel] == "" {
			t.Errorf(`%s names the source "contacts": a new writer of contacts documents breaks the class A card route (ADR-0013 C-1); review it and add it here`, rel)
		}
		if insert.MatchString(src) && !strings.HasPrefix(rel, "internal/store/") {
			t.Errorf("%s inserts into documents or raw_items outside internal/store", rel)
		}
	}
	// The bridge lands WhatsApp only; the runner lands what a puller names.
	mustContain(t, "internal/bridge/land.go", nonTest["internal/bridge/land.go"], `"whatsapp"`)
	mustNotContain(t, "internal/bridge/land.go", nonTest["internal/bridge/land.go"], `"contacts"`)
	// The puller that names itself contacts is the CardDAV one, and no other
	// puller does.
	mustContain(t, "internal/sources/carddav/carddav.go", nonTest["internal/sources/carddav/carddav.go"], `Source:   "contacts"`)
	for rel, src := range nonTest {
		if strings.HasPrefix(rel, "internal/sources/") && !strings.HasPrefix(rel, "internal/sources/carddav/") &&
			strings.Contains(src, `"contacts"`) {
			t.Errorf("%s names the contacts source but is not the CardDAV puller", rel)
		}
	}
	// No migration inserts a documents or raw_items row for contacts.
	ms, _ := filepath.Glob(filepath.Join(root(t), "migrations", "*.sql"))
	for _, m := range ms {
		rel, _ := filepath.Rel(root(t), m)
		body := read(t, rel)
		if insert.MatchString(body) && strings.Contains(body, "'contacts'") {
			t.Errorf("%s inserts rows and names 'contacts'", rel)
		}
	}
	// The class A card query stays tied to live documents of that source only.
	op := read(t, "internal/store/owner_people.go")
	mustContain(t, "internal/store/owner_people.go", op, "d.source = 'contacts'", "lower(e.v) = $1")
}
