package fit

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/mcp"
)

// VL-00 (Security Reviewer SA-001): per-client MCP tool scopes, default deny.

func TestFFVL20_NotesTemplatesHoldNoMailTool(t *testing.T) {
	for name, sc := range mcp.Templates() {
		if name == mcp.TemplateExisting {
			continue
		}
		for _, tool := range sc.Tools {
			if slices.Contains(mcp.MailTools, tool) {
				t.Errorf("template %s grants mail/WhatsApp-class tool %s", name, tool)
			}
		}
	}
	existing := mcp.Templates()[mcp.TemplateExisting]
	for _, tool := range existing.Tools {
		if mcp.IsRestrictedTool(tool) {
			t.Errorf("existing template grants notes/reconcile tool %s", tool)
		}
	}
}

// Security Reviewer via Architect, 24 Nov 2026: reconcile runs on the weekly schedule
// only, so no interactive notes client may trigger sync_now(reconcile).
func TestFFVL20_NotesTemplatesCannotSyncReconcile(t *testing.T) {
	for _, name := range []string{mcp.TemplateGrokbotBox, mcp.TemplateClaudeCode} {
		sc, ok := mcp.Templates()[name]
		if !ok {
			t.Fatalf("template %s missing", name)
		}
		if slices.Contains(sc.SyncSources, "reconcile") {
			t.Errorf("template %s grants sync_now(reconcile)", name)
		}
		if !slices.Equal(sc.SyncSources, []string{"notes"}) {
			t.Errorf("template %s sync_sources = %v, want [notes]", name, sc.SyncSources)
		}
	}
}

func TestFFVL20_EveryRegisteredToolIsClassified(t *testing.T) {
	re := regexp.MustCompile(`Tool\{\s*Name:\s*"([a-z_]+)"`)
	var registered []string
	for name, src := range goFiles(t, "internal/mcp", false) {
		_ = name
		for _, m := range re.FindAllStringSubmatch(src, -1) {
			registered = append(registered, m[1])
		}
	}
	if len(registered) < 11 {
		t.Fatalf("found %d registered tools, expected at least 11: the check is vacuous", len(registered))
	}
	existing := mcp.ExistingTools()
	for _, tool := range registered {
		// MS-02 adds the send-side classes (draft, approve, audit; media is a
		// disabled stub with no registered tool). They are never in the existing
		// template, so today's tokens gain nothing.
		if !slices.Contains(existing, tool) && !mcp.IsRestrictedTool(tool) && !mcp.IsSendTool(tool) {
			t.Errorf("tool %s is registered but is in neither the existing template nor a notes/reconcile/send class: classify it in internal/mcp/scopes.go", tool)
		}
	}
	for _, tool := range existing {
		if !slices.Contains(registered, tool) {
			t.Errorf("existing template lists %s but no such tool is registered", tool)
		}
	}
	for _, tool := range slices.Concat(mcp.DraftTools, mcp.ApproveTools, mcp.OwnerWordsTools, mcp.AuditTools) {
		if !slices.Contains(registered, tool) {
			t.Errorf("send class lists %s but no such tool is registered", tool)
		}
	}
	for _, tool := range mcp.MediaTools {
		if slices.Contains(registered, tool) {
			t.Errorf("%s is registered: media tools are a disabled stub until MS-06/07", tool)
		}
	}
	if len(existing) != 12 {
		t.Errorf("existing template has %d tools, want 12 (11 prior + sent_check)", len(existing))
	}
}

func scriptList(t *testing.T, script, name string) []string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^` + name + `="([^"]*)"$`).FindStringSubmatch(script)
	if m == nil {
		t.Fatalf("scripts/rotate-mcp-token.sh has no %s", name)
	}
	if m[1] == "" {
		return nil
	}
	return strings.Split(m[1], ",")
}

func sorted(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}

func TestFFVL20_RotateScriptTemplatesMatchGo(t *testing.T) {
	script := read(t, "scripts/rotate-mcp-token.sh")
	tpl := mcp.Templates()
	check := func(what string, got, want []string) {
		t.Helper()
		if !slices.Equal(sorted(got), sorted(want)) {
			t.Errorf("%s: script %v, Go %v", what, got, want)
		}
	}
	check("notes tools", scriptList(t, script, "T_NOTES_TOOLS"), tpl[mcp.TemplateGrokbotBox].Tools)
	check("notes tools (claude-code)", scriptList(t, script, "T_NOTES_TOOLS"), tpl[mcp.TemplateClaudeCode].Tools)
	check("notes sync", scriptList(t, script, "T_NOTES_SYNC"), tpl[mcp.TemplateGrokbotBox].SyncSources)
	check("notes sync (claude-code)", scriptList(t, script, "T_NOTES_SYNC"), tpl[mcp.TemplateClaudeCode].SyncSources)
	check("reconcile tools", scriptList(t, script, "T_RECONCILE_TOOLS"), tpl[mcp.TemplateBoxReconcile].Tools)
	check("existing tools", scriptList(t, script, "T_EXISTING_TOOLS"), tpl[mcp.TemplateExisting].Tools)
	check("existing sync", scriptList(t, script, "T_EXISTING_SYNC"), tpl[mcp.TemplateExisting].SyncSources)
	check("restricted tools", scriptList(t, script, "RESTRICTED_TOOLS"), slices.Concat(mcp.NotesTools, mcp.ReconcileTools))
	// MS-02 templates and classes.
	check("drafter tools", scriptList(t, script, "T_DRAFTER_TOOLS"), tpl[mcp.TemplateGrokbotDrafter].Tools)
	check("primary-bot-drafter tools", scriptList(t, script, "T_ASH_OWNER_DRAFTER_TOOLS"), tpl[mcp.TemplateAshOwnerDrafter].Tools)
	check("owner-words tools (class)", scriptList(t, script, "OWNER_WORDS_TOOLS"), mcp.OwnerWordsTools)
	check("approver tools", scriptList(t, script, "T_APPROVER_TOOLS"), tpl[mcp.TemplateOwnerApprover].Tools)
	check("approver tools (class)", scriptList(t, script, "T_APPROVER_TOOLS"), mcp.ApproveTools)
	check("audit tools", scriptList(t, script, "T_AUDIT_TOOLS"), tpl[mcp.TemplateOwnerAudit].Tools)
	check("draft tools", scriptList(t, script, "DRAFT_TOOLS"), mcp.DraftTools)
	check("media tools", scriptList(t, script, "MEDIA_TOOLS"), mcp.MediaTools)
	if len(tpl[mcp.TemplateBoxReconcile].SyncSources) != 0 {
		t.Error("box-reconcile must have no sync sources")
	}
}

// stubGcloud writes a gcloud that reads and writes one file.
func stubGcloud(t *testing.T) (binDir, store string) {
	t.Helper()
	dir := t.TempDir()
	store = filepath.Join(dir, "secret.json")
	if err := os.WriteFile(store, []byte(`{"tokens":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	stub := `#!/usr/bin/env bash
# secrets versions access latest ... | secrets versions add NAME ... --data-file F
if [[ "$1 $2 $3" == "secrets versions access" ]]; then cat "$STUB_SECRET"; exit 0; fi
if [[ "$1 $2 $3" == "secrets versions add" ]]; then
  while [[ $# -gt 0 ]]; do
    if [[ "$1" == "--data-file" ]]; then cp "$2" "$STUB_SECRET"; exit 0; fi
    shift
  done
fi
echo "stub gcloud: unexpected args" >&2; exit 9
`
	if err := os.WriteFile(filepath.Join(bin, "gcloud"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, store
}

func TestFFVL20_RotateScriptRoundTrip(t *testing.T) {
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
	parse := func() []mcp.ClientCredential {
		t.Helper()
		raw, err := os.ReadFile(store)
		if err != nil {
			t.Fatal(err)
		}
		c, err := mcp.ParseTokenRegistry(string(raw))
		if err != nil {
			t.Fatalf("registry does not parse: %v\n%s", err, raw)
		}
		return c
	}
	find := func(cs []mcp.ClientCredential, name string) *mcp.ClientCredential {
		for i := range cs {
			if cs[i].Name == name {
				return &cs[i]
			}
		}
		return nil
	}

	// add without a scope fails and writes nothing.
	if out, err := run("add", "useless"); err == nil {
		t.Fatalf("add without --template/--tools succeeded: %s", out)
	}
	if len(parse()) != 0 {
		t.Fatal("failed add wrote an entry")
	}
	// Notes templates: more than 90 days is refused; the default is 90 days.
	if out, err := run("add", "toolong", "2099-01-01T00:00:00Z", "--template", "grokbot-box"); err == nil {
		t.Fatalf("expiry beyond 90 days accepted: %s", out)
	}
	out, err := run("add", "grokbot-box", "--template", "grokbot-box")
	if err != nil {
		t.Fatalf("add template: %v\n%s", err, out)
	}
	tokenBytes, err := os.ReadFile(filepath.Join(tokDir, "tok-grokbot-box"))
	if err != nil {
		t.Fatal(err)
	}
	token := string(tokenBytes)
	if len(token) < 32 || strings.Contains(out, token) {
		t.Fatalf("add must write the token to the file and never print it: %q", out)
	}
	cs := parse()
	gb := find(cs, "grokbot-box")
	if gb == nil || gb.ExpiresAt.IsZero() || !slices.Equal(sorted(gb.Tools), sorted(mcp.Templates()[mcp.TemplateGrokbotBox].Tools)) {
		t.Fatalf("grokbot-box entry %+v", gb)
	}
	hash := mcp.HashToken(token)
	// A custom tool list.
	if out, err := run("add", "custom", "--tools", "search,get_thread", "--sync-sources", "icloud_mail"); err != nil {
		t.Fatalf("add --tools: %v\n%s", err, out)
	}
	// An old entry with no tools key, written by hand.
	raw, _ := os.ReadFile(store)
	var doc struct {
		Tokens []map[string]any `json:"tokens"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc.Tokens = append(doc.Tokens, map[string]any{"name": "oldclient", "hash": mcp.HashToken("old")})
	old, _ := json.Marshal(doc)
	if err := os.WriteFile(store, old, 0o600); err != nil {
		t.Fatal(err)
	}

	out, err = run("migrate-existing")
	if err != nil {
		t.Fatalf("migrate: %v\n%s", err, out)
	}
	if !strings.Contains(out, "oldclient") || strings.Contains(out, "grokbot-box") || strings.Contains(out, "custom") {
		t.Fatalf("migrate must name only changed entries: %q", out)
	}
	cs = parse()
	oc := find(cs, "oldclient")
	ex := mcp.Templates()[mcp.TemplateExisting]
	if oc == nil || !slices.Equal(sorted(oc.Tools), sorted(ex.Tools)) || !slices.Equal(sorted(oc.SyncSources), sorted(ex.SyncSources)) {
		t.Fatalf("oldclient after migrate: %+v", oc)
	}
	if g := find(cs, "grokbot-box"); g == nil || len(g.Tools) != len(mcp.Templates()[mcp.TemplateGrokbotBox].Tools) {
		t.Fatalf("migrate touched a scoped entry: %+v", g)
	}
	if out, _ := run("migrate-existing"); !strings.Contains(out, "Nothing changed") {
		t.Fatalf("second migrate: %q", out)
	}

	listOut, err := run("list")
	if err != nil {
		t.Fatalf("list: %v\n%s", err, listOut)
	}
	if !strings.Contains(listOut, "search_notes") || !strings.Contains(listOut, "expires=20") {
		t.Fatalf("list lacks tools or expiry: %q", listOut)
	}
	for _, secret := range []string{token, hash, mcp.HashToken("old")} {
		for _, o := range []string{listOut, out} {
			if strings.Contains(o, secret) {
				t.Fatalf("output leaked a token or hash: %q", o)
			}
		}
	}

	revokeOut, err := run("revoke", "grokbot-box")
	if err != nil {
		t.Fatalf("revoke: %v\n%s", err, revokeOut)
	}
	if strings.Contains(revokeOut, token) || strings.Contains(revokeOut, hash) {
		t.Fatalf("revoke leaked: %q", revokeOut)
	}
	if find(parse(), "grokbot-box") != nil {
		t.Fatal("revoked entry still present")
	}
}
