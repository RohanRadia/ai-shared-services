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
	"time"

	"github.com/example-org/ai-context-layer/internal/mcp"
)

// BUI-28 r6 (Security Reviewer SA-RPT-122): static fitness checks for migration 060,
// the primary-bot-drafter template in rotate-mcp-token.sh, and docs.

func TestBUI28OwnerWords_Migration060Shape(t *testing.T) {
	sql := read(t, "migrations/060_owner_words_approval.sql")
	code := regexp.MustCompile(`(?m)^\s*--.*$`).ReplaceAllString(sql, "")

	mustContain(t, "060", norm(code),
		"SET LOCAL ROLE context_outbox_owner;",
		"CREATE FUNCTION outbox.outbox_approve_owner_words(p_draft_id uuid, p_content_sha256 text, p_actor text, p_verified_by jsonb)",
		"SECURITY DEFINER",
		"SET search_path = pg_catalog, outbox, pg_temp",
		"IF p_actor <> 'primary-bot-drafter' THEN",
		"REVOKE ALL ON FUNCTION outbox.outbox_approve_owner_words(uuid, text, text, jsonb) FROM PUBLIC;",
		"GRANT EXECUTE ON FUNCTION outbox.outbox_approve_owner_words(uuid, text, text, jsonb) TO context_mcp;",
		"outbox.outbox_approve_token(uuid, text, text)",
		"approve_token_still_executable",
	)
	if regexp.MustCompile(`(?i)GRANT\s+(ALL|SELECT|INSERT|UPDATE|DELETE|TRUNCATE|REFERENCES|TRIGGER)[^;]*\bON\s+(TABLE|ALL TABLES|outbox\.|send_audit\.)`).MatchString(code) {
		t.Error("060 grants a table privilege")
	}
	if regexp.MustCompile(`(?i)GRANT[^;]*\bTO\s+PUBLIC`).MatchString(code) {
		t.Error("060 grants to PUBLIC")
	}
	if regexp.MustCompile(`(?i)GRANT[^;]*outbox_approve_token`).MatchString(code) {
		t.Error("060 re-grants outbox_approve_token")
	}
	if regexp.MustCompile(`(?i)\bCREATE\s+(ROLE|USER)`).MatchString(code) {
		t.Error("060 creates a role")
	}
	if strings.Contains(code, "outbox_claim") || strings.Contains(code, "outbox_approve_card_tap") || strings.Contains(code, "outbox.limits") {
		// outbox._limit('r_daily_cap') / outbox._limit('r_hold_seconds') are fine; direct table writes are not.
		if strings.Contains(code, "UPDATE outbox.limits") || strings.Contains(code, "INSERT INTO outbox.limits") {
			t.Error("060 modifies outbox.limits")
		}
	}
	// Pure ASCII: no raw invisible bidi/zero-width runes in the migration source.
	for i, r := range sql {
		if r > 0x7f {
			t.Errorf("060 contains non-ASCII rune U+%04X at byte %d", r, i)
			break
		}
	}
}

func TestBUI28OwnerWords_RotateScriptAshOwnerDrafter(t *testing.T) {
	for _, tool := range []string{"bash", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	script := read(t, "scripts/rotate-mcp-token.sh")
	// The name refusal must happen before a token is generated.
	if strings.Index(script, "approve_with_owner_words is restricted to the token named primary-bot-drafter") > strings.Index(script, "secrets.token_urlsafe") {
		t.Error("the primary-bot-drafter name check must run before secrets.token_urlsafe")
	}

	bin, store := stubGcloud(t)
	scriptPath := filepath.Join(root(t), "scripts", "rotate-mcp-token.sh")
	tokDir := t.TempDir()
	run := func(args ...string) (string, error) {
		args = addTokenFile(tokDir, args)
		cmd := exec.Command("bash", append([]string{scriptPath}, args...)...)
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "GCP_PROJECT_ID=p", "STUB_SECRET="+store)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// Refused before token generation: wrong name with template or tool, or sync_sources.
	for _, args := range [][]string{
		{"add", "grokbot-drafter", "--template", "primary-bot-drafter"},
		{"add", "other-bot", "--template", "primary-bot-drafter"},
		{"add", "grokbot-drafter", "--tools", "draft_email,approve_with_owner_words"},
		{"add", "other-bot", "--tools", "approve_with_owner_words"},
		{"add", "primary-bot-drafter", "--tools", "draft_email,approve_with_owner_words", "--sync-sources", "notes"},
	} {
		out, err := run(args...)
		if err == nil {
			t.Errorf("%v unexpectedly succeeded: %s", args, out)
		}
		if _, statErr := os.Stat(filepath.Join(tokDir, "tok-"+args[1])); !os.IsNotExist(statErr) {
			t.Errorf("%v created a token file", args)
		}
	}

	// Refused by policy: mixed with non-draft tool or expiry > 30 days (leaves no token file).
	for _, tc := range []struct {
		tag  string
		args []string
	}{
		{"mixed-search", []string{"add", "primary-bot-drafter", "--tools", "draft_email,approve_with_owner_words,search"}},
		{"mixed-audit", []string{"add", "primary-bot-drafter", "--tools", "draft_email,approve_with_owner_words,list_send_audit"}},
		{"too-long-60d", []string{"add", "primary-bot-drafter", time.Now().UTC().Add(60 * 24 * time.Hour).Format(time.RFC3339), "--template", "primary-bot-drafter"}},
	} {
		tf := filepath.Join(tokDir, "tok-"+tc.tag)
		args := append(append([]string{}, tc.args...), "--token-file", tf)
		if out, err := run(args...); err == nil {
			t.Errorf("%s unexpectedly succeeded: %s", tc.tag, out)
		}
		if _, statErr := os.Stat(tf); !os.IsNotExist(statErr) {
			t.Errorf("%s left a token file behind", tc.tag)
		}
	}

	// Valid: add primary-bot-drafter --template primary-bot-drafter -> 30-day default, parses intact.
	out, err := run("add", "primary-bot-drafter", "--template", "primary-bot-drafter")
	if err != nil {
		t.Fatalf("valid primary-bot-drafter add failed: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(store)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Tokens []map[string]any `json:"tokens"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Tokens) != 1 || doc.Tokens[0]["name"] != mcp.AshOwnerClient {
		t.Fatalf("unexpected registry tokens: %+v", doc.Tokens)
	}
	exp, err := time.Parse(time.RFC3339, doc.Tokens[0]["expires_at"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if days := time.Until(exp).Hours() / 24; days < 29 || days > 30.1 {
		t.Errorf("primary-bot-drafter default expiry = %.1f days, want ~30", days)
	}
	cs, err := mcp.ParseTokenRegistry(string(raw))
	if err != nil {
		t.Fatalf("ParseTokenRegistry: %v", err)
	}
	if len(cs) != 1 || !slices.Equal(sorted(cs[0].Tools), sorted(mcp.AshOwnerDrafterTools())) {
		t.Fatalf("parsed primary-bot-drafter = %+v, want %v", cs, mcp.AshOwnerDrafterTools())
	}
}

func TestBUI28OwnerWords_DocsAndAgentsUpdated(t *testing.T) {
	rbBytes, err := os.ReadFile(filepath.Join(root(t), "docs/RUNBOOK.md"))
	if err != nil {
		t.Fatal(err)
	}
	rb := string(rbBytes)
	mustContain(t, "docs/RUNBOOK.md", rb,
		"In-chat owner approval (approve_with_owner_words)",
		"SA-RPT-122",
		"primary-bot-drafter",
		"cancel_draft",
		"24h",
		"rotate-mcp-token.sh",
		"migration 060",
	)
	agBytes, err := os.ReadFile(filepath.Join(root(t), "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	ag := string(agBytes)
	mustContain(t, "AGENTS.md", ag,
		"OwnerWordsTools",
		"approve_with_owner_words",
		"primary-bot-drafter",
		"SA-RPT-122",
	)
}
