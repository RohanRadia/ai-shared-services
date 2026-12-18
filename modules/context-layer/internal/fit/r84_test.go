package fit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Round 84 / t422u (Security Reviewer r83-r1): test-window allowlist, self-chat revoke, migrator-only
// class A open, the dispatcher secret without a version and the 587 variable. Static checks;
// the behaviour is tested in internal/outboxfit, internal/approval, internal/bridge,
// internal/maildispatch, internal/testwindow and cmd/context.

func TestR84MigrationIsNarrow(t *testing.T) {
	m := read(t, "migrations/046_test_window_allowlist.sql")
	code := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(m, "")
	mustContain(t, "046", m, "SET LOCAL ROLE context_outbox_owner", "RESET ROLE;",
		"INSERT INTO outbox.test_window (singleton, enforced) VALUES (true, true);",
		"'whatsapp_lid', '10000000000000@lid'", "'email', 'owner-alerts@example.com'",
		"'Test from the owner''s assistant, please ignore'",
		"Engineering Lead chat t422u, 1 Dec 2026 10:21 Europe/London",
		"CREATE OR REPLACE FUNCTION outbox.outbox_claim(p_channel text, p_provider_id text, p_lease_seconds integer DEFAULT 300)",
		"v_tcode := outbox._test_window_check(v);",
		"IF session_user NOT IN ('context_migrator', 'context_owner') THEN",
		"FROM context_dispatcher, PUBLIC;")
	// Exactly two allowlist rows and three slots are seeded.
	if n := strings.Count(code, "INSERT INTO outbox.test_allowlist (kind, value, approval_id) SELECT"); n != 2 {
		t.Errorf("046 seeds %d allowlist rows, want 2", n)
	}
	if n := regexp.MustCompile(`\(\d::smallint, '(whatsapp|email)'`).FindAllString(code, -1); len(n) != 3 {
		t.Errorf("046 seeds %d slots, want 3", len(n))
	}
	// No limit, approval, channel, R gate or owner-gate grant; no table privilege; nothing to PUBLIC.
	mustNotContain(t, "046 code", code, "outbox.limits", "INSERT INTO outbox.approvals", "UPDATE outbox.control",
		"approval_method_gates SET", "TO PUBLIC", "outbox_class_a_gate_set(boolean, text, text) TO", "SELFCHAT_APPROVAL_ENABLED")
	if regexp.MustCompile(`(?i)GRANT\s+(SELECT|INSERT|UPDATE|DELETE|TRUNCATE|ALL)\b`).MatchString(code) {
		t.Error("046 grants a table privilege")
	}
	if regexp.MustCompile(`(?i)GRANT[^;]*outbox_(approve|reject)_selfchat`).MatchString(code) {
		t.Error("046 grants self-chat approval back")
	}
	// The class A open function does not pin the t422u words: the hook passes them in.
	fn := code[strings.Index(code, "CREATE FUNCTION outbox.outbox_class_a_gate_open_allowlist"):]
	fn = fn[:strings.Index(fn, "$$;")]
	mustNotContain(t, "open function", fn, "t422u", "Engineering Lead chat", "outbox_control_enable", "approval_method_gates")
	// Grants: exactly the three listed.
	if n := strings.Count(code, "GRANT "); n != 2 {
		t.Errorf("046: %d GRANT statements, want 2", n)
	}
	mustContain(t, "046 grants", code,
		"GRANT EXECUTE ON FUNCTION outbox.outbox_test_window_enforced(), outbox.outbox_test_allowlist_has(text, text) TO context_dispatcher;",
		"outbox.outbox_class_a_gate_open_allowlist(text, text) TO context_migrator, context_owner;")
}

func TestR84ClassAHookIsFlagGatedAndUnsetByDefault(t *testing.T) {
	hook := read(t, "cmd/context/classa_allowlist.go")
	mustContain(t, "classa_allowlist.go", hook, `getenv(envClassAAllowlistOpen) != "true"`, `classAAllowlistActor             = "context_migrator"`,
		`n < 3 || n > 200 || strings.ContainsAny(v, "\r\n")`)
	mustNotContain(t, "classa_allowlist.go code", regexp.MustCompile(`(?m)//.*$`).ReplaceAllString(hook, ""), "t422u", "ClassAGateSet", "database-url-owner", "DATABASE_URL_OWNER")
	mustContain(t, "main.go", read(t, "cmd/context/main.go"), "if err := runClassAAllowlistOpen(ctx, os.Getenv, st); err != nil {")
	mustContain(t, "commands.go", read(t, "cmd/context/commands.go"), "classAAllowlistRequest(os.Getenv)")
	vars := read(t, "infra/terraform/variables.tf")
	mustContain(t, "class_a_allowlist_open", block(t, vars, `variable "class_a_allowlist_open"`), "type        = bool", "default     = false")
	mustContain(t, "class_a_allowlist_open_verified_by", block(t, vars, `variable "class_a_allowlist_open_verified_by"`), `default     = ""`)
	run := read(t, "infra/terraform/run.tf")
	mig := block(t, run, `resource "google_cloud_run_v2_job" "migrate"`)
	if n := strings.Count(mig, "for_each = var.class_a_allowlist_open ? [1] : []"); n != 2 {
		t.Errorf("migrate job: %d class A env blocks gated on the variable, want 2", n)
	}
	// Only the migrate job carries the variables; no committed file turns them on.
	for name, body := range tfFiles(t) {
		if strings.Contains(body, "CLASS_A_ALLOWLIST_OPEN") && name != "run.tf" && name != "variables.tf" { // variables.tf: descriptions only
			t.Errorf("%s sets CLASS_A_ALLOWLIST_OPEN", name)
		}
	}
	if strings.Count(run, "CLASS_A_ALLOWLIST_OPEN\"") != 1 || strings.Count(run, "var.class_a_allowlist_open ?") != 2 {
		t.Error("run.tf: CLASS_A_ALLOWLIST_OPEN must appear once, on the migrate job, behind the variable")
	}
	_ = filepath.WalkDir(root(t), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.Contains(p, "/.git/") || strings.Contains(p, "/.terraform/") {
			return nil
		}
		if strings.HasSuffix(p, ".tfvars") || strings.HasSuffix(p, ".yml") || strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".sh") {
			b, _ := os.ReadFile(p)
			s := string(b)
			if strings.Contains(s, "class_a_allowlist_open") || strings.Contains(s, "CLASS_A_ALLOWLIST_OPEN") ||
				strings.Contains(s, "mail_smtp_egress_enabled") || regexp.MustCompile(`SELFCHAT_APPROVAL_ENABLED\s*[:=]\s*"?true`).MatchString(s) {
				rel, _ := filepath.Rel(root(t), p)
				t.Errorf("%s turns on a Round 84 variable", rel)
			}
		}
		return nil
	})
}

func TestR84DispatcherSecretHasNoVersionAndOnlyTheBridgeReadsIt(t *testing.T) {
	all := tfFiles(t)
	sec := all["secrets.tf"]
	mustContain(t, "dispatcher secret", block(t, sec, `resource "google_secret_manager_secret" "database_url_dispatcher"`),
		`secret_id = "database-url-dispatcher"`, "location = var.region")
	refs := regexp.MustCompile(`google_secret_manager_secret\.database_url_dispatcher\b`).FindAllStringIndex(sec, -1)
	if len(refs) != 1 {
		t.Errorf("secrets.tf refers to the dispatcher secret %d times, want 1 (its one accessor)", len(refs))
	}
	acc := block(t, sec, `resource "google_secret_manager_secret_iam_member" "dispatcher_db_url"`)
	mustContain(t, "dispatcher accessor", acc, `member    = "serviceAccount:${google_service_account.bridge.email}"`, `role      = "roles/secretmanager.secretAccessor"`)
	mustNotContain(t, "dispatcher accessor", acc, "for_each", "count ", "count=")
	for _, local := range []string{"secret_accessors = merge(", "migrate_accessors = merge("} {
		i := strings.Index(sec, local)
		j := strings.Index(sec[i:], "\n  }")
		if i < 0 || strings.Contains(sec[i:i+j], "database_url_dispatcher") {
			t.Errorf("the dispatcher secret is in %s", local)
		}
	}
	for name, body := range all {
		code := strings.Join(regexp.MustCompile(`(?m)^[^#\n]*`).FindAllString(body, -1), "\n")
		if name != "secrets.tf" && strings.Contains(code, "database_url_dispatcher") {
			t.Errorf("%s refers to the dispatcher secret", name)
		}
		if regexp.MustCompile(`google_secret_manager_secret_version"\s+"[a-z_]*dispatch`).MatchString(code) ||
			regexp.MustCompile(`secret\s*=\s*google_secret_manager_secret\.database_url_dispatcher`).MatchString(code) {
			t.Errorf("%s holds a version of the dispatcher secret", name)
		}
		if regexp.MustCompile(`resource "google_sql_user"[^{]*\{[^}]*context_dispatcher`).MatchString(code) ||
			regexp.MustCompile(`resource "random_password"\s+"[a-z_]*dispatch`).MatchString(code) {
			t.Errorf("%s creates a SQL user or password for context_dispatcher", name)
		}
	}
}

// Both dispatchers ask the allowlist themselves, before the provider call.
func TestR84DispatchersCheckTheAllowlistBeforeTheProvider(t *testing.T) {
	mail := read(t, "internal/maildispatch/dispatch.go")
	i, j := strings.Index(mail, "testwindow.Email(ctx, d.DB, row.Target)"), strings.Index(mail, "user, pass, err := d.Creds(ctx)")
	if i < 0 || j < 0 || i > j || strings.Index(mail, "smtpsend.Send(") < i {
		t.Error("maildispatch: the allowlist check must come after the claim and before the credential and SMTP")
	}
	wa := read(t, "internal/wadispatch/dispatch.go")
	i, j = strings.Index(wa, "testwindow.WhatsApp(ctx, d.DB"), strings.Index(wa, "d.Announce(ctx)")
	if i < 0 || j < 0 || i > j || strings.Index(wa, "c.SendMessage(") < i {
		t.Error("wadispatch: the allowlist check must come before any presence or SendMessage")
	}
	self := read(t, "internal/wadispatch/selfchat.go")
	i, j = strings.Index(self, "testwindow.SelfChat(ctx, d.DB)"), strings.Index(self, "c.SendMessage(")
	if i < 0 || i > j {
		t.Error("wadispatch: the self-chat send must ask the window first")
	}
	for _, f := range []string{"internal/testwindow/testwindow.go"} {
		src := read(t, f)
		mustNotContain(t, f, src, "slog", "fmt.Errorf", "store\"", "pgx")
	}
}
