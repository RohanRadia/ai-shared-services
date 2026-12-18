package fit

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// MS-10 fitness tests: the approval service holds no send code or credential, Option P and R
// are inert by default, there is no Safari fallback, no cookie, and the Terraform is
// count-gated, least-privilege and opens nothing public.

func approvalGoFiles(t *testing.T) map[string]string {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(root(t), "internal/approval/*.go"))
	more, _ := filepath.Glob(filepath.Join(root(t), "internal/approval/assets/*"))
	out := map[string]string{}
	for _, f := range append(files, more...) {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		rel, _ := filepath.Rel(root(t), f)
		out[rel] = read(t, rel)
	}
	if len(out) < 5 {
		t.Fatalf("approval files not found: %v", out)
	}
	return out
}

// AC8/AC19: the approval package, with everything it imports, has no send code: no SMTP
// client, no dispatcher, no whatsmeow, no bridge.
func TestMS10ApprovalServiceImportsNoSendCode(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go tool")
	}
	cmd := exec.Command("go", "list", "-deps", "-f", "{{.ImportPath}}", "./internal/approval/", "./internal/agentbox/")
	cmd.Dir = root(t)
	b, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	for _, dep := range strings.Fields(string(b)) {
		for _, bad := range []string{"internal/smtpsend", "internal/maildispatch", "internal/wadispatch", "internal/bridge", "internal/mailfake",
			"internal/sources/imap", "internal/selfchat", "go.mau.fi/whatsmeow", "net/smtp", "internal/mcp"} {
			if strings.Contains(dep, bad) {
				t.Errorf("internal/approval depends on %s", dep)
			}
		}
	}
	for rel, src := range approvalGoFiles(t) {
		if strings.HasSuffix(rel, ".go") {
			mustNotContain(t, rel, src, "SendMessage", "smtp.", "AppendSent")
		}
	}
}

// AC8: no "open in Safari" or system-browser fallback anywhere in the service (owner's choice).
func TestMS10NoSafariFallback(t *testing.T) {
	for rel, src := range approvalGoFiles(t) {
		l := strings.ToLower(src)
		for _, bad := range []string{"safari", "system browser", "open in browser", "target=\"_blank\""} {
			if strings.Contains(l, bad) {
				t.Errorf("%s mentions %q", rel, bad)
			}
		}
	}
	mustNotContain(t, "approval.tf", tfFiles(t)["approval.tf"], "Safari", "safari")
}

// AC17: the stylesheet never clamps the draft; no cookie is ever set (nothing to forge, so no CSRF token).
func TestMS10PageHasNoClampAndNoCookies(t *testing.T) {
	files := approvalGoFiles(t)
	css := files["internal/approval/assets/style.css"]
	if css == "" {
		t.Fatal("no stylesheet")
	}
	for _, bad := range []string{"line-clamp", "text-overflow", "max-height", "overflow: hidden", "overflow:hidden", "ellipsis", "max-lines"} {
		if strings.Contains(css, bad) {
			t.Errorf("style.css contains %q", bad)
		}
	}
	for rel, src := range files {
		if strings.HasSuffix(rel, ".go") {
			mustNotContain(t, rel, src, "SetCookie", "Set-Cookie", "http.Cookie")
		}
		if strings.HasSuffix(rel, ".js") {
			mustNotContain(t, rel, src, "document.cookie", "innerHTML", "eval(", "localStorage")
		}
	}
}

// AC17: every page value goes through html/template; the service never builds HTML by hand.
func TestMS10PageUsesHTMLTemplateOnly(t *testing.T) {
	src := approvalGoFiles(t)["internal/approval/server.go"]
	mustContain(t, "server.go", src, `"html/template"`)
	mustNotContain(t, "server.go", src, `"text/template"`, "template.HTML(", "template.JS(", "template.URL(", "io.WriteString(w, \"<")
}

// AC2: the self-chat surface is wired only through selfChatDB(cfg.SelfChatApproval, ...).
func TestMS10SelfChatWiredOnlyBehindTheFlag(t *testing.T) {
	src := read(t, "cmd/context/worker_wadispatch.go")
	mustContain(t, "worker_wadispatch.go", src, "selfChatDB(cfg.SelfChatApproval", "if d.Self != nil {")
	mustNotContain(t, "worker_wadispatch.go", src, "Self: disp}", "Self: disp,")
	mustContain(t, "config.go", read(t, "internal/config/config.go"), `getenvBool("SELFCHAT_APPROVAL_ENABLED", false)`,
		`getenvBool("APPROVAL_P_ENABLED", false)`, `getenvBool("APPROVAL_R_ENABLED", false)`)
}

// AC18/AC10: ctx-approve and the enrolment command carry the agent-box guard.
func TestMS10AgentBoxGuardIsWired(t *testing.T) {
	mustContain(t, "ctx-approve", read(t, "cmd/ctx-approve/main.go"), "agentbox.Markers(agentbox.OS())", "e.AgentBox()")
	src := read(t, "cmd/context/approval.go")
	mustContain(t, "approval.go", src, "agentbox.Markers(d.Probe)", "Probe: agentbox.OS()", "IsTTY()", "requireApproval(")
	// The guard runs before the owner credential is opened.
	if strings.Index(src, "agentbox.Markers(d.Probe)") > strings.Index(src, "d.Open(ctx)\n\tif err != nil {\n\t\treturn fmt.Errorf") {
		t.Error("the agent-box guard must run before the owner store is opened")
	}
	// No MCP tool or other command reaches the passkey or R write paths.
	mcp, _ := filepath.Glob(filepath.Join(root(t), "internal/mcp/*.go"))
	for _, f := range mcp {
		rel, _ := filepath.Rel(root(t), f)
		mustNotContain(t, rel, read(t, rel), "ApprovePasskey", "ApproveCardTap", "EnrolTokenCreate", "PasskeyRevoke", "RGateSet", "EnrolFinish")
	}
	for _, f := range []string{"cmd/context/commands.go", "cmd/context/worker.go", "cmd/context/worker_mail.go", "cmd/context/worker_wadispatch.go"} {
		mustNotContain(t, f, read(t, f), "ApprovePasskey", "ApproveCardTap", "RGateSet(")
	}
}

// AC6/AC19: migration 036 grants no table privilege on the outbox or audit schemas, and the
// only table-level grants are the two column SELECTs the eligibility question needs.
func TestMS10MigrationGrantsNoTablePrivilege(t *testing.T) {
	src := read(t, "migrations/036_grok_app_approval.sql")
	grant := regexp.MustCompile(`(?im)^\s*GRANT\s+(?:SELECT|INSERT|UPDATE|DELETE|TRUNCATE|ALL)[^;]*;`)
	var got []string
	for _, g := range grant.FindAllString(src, -1) {
		got = append(got, strings.Join(strings.Fields(g), " "))
	}
	want := []string{
		"GRANT SELECT (kind, value, owner_confirmed_at) ON identities TO context_approval;",
		"GRANT SELECT (source, metadata, occurred_at) ON documents TO context_approval;",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("table grants in 036:\n got  %v\n want %v", got, want)
	}
	mustNotContain(t, "036", src, "ON ALL TABLES", "TO PUBLIC", "TO context_approval WITH GRANT")
	// Seeded closed: R gate off, no evidence enabled by the migration.
	mustContain(t, "036", src, "INSERT INTO outbox.approval_method_gates (method, enabled, changed_by) VALUES ('R', false, 'migration')")
	mustNotContain(t, "036", src, "UPDATE outbox.control", "UPDATE outbox.policy_gates", "enabled = true")
}

// AC8, AC21 and the PR's Terraform rules.
func TestMS10TerraformIsInertAndLeastPrivilege(t *testing.T) {
	tf := tfFiles(t)
	src := tf["approval.tf"]
	if src == "" {
		t.Fatal("approval.tf missing")
	}
	code := hashStrip(src)
	for _, kind := range []string{"google_service_account", "google_secret_manager_secret", "google_secret_manager_secret_iam_member",
		"google_cloud_run_v2_service", "google_logging_metric", "google_monitoring_alert_policy"} {
		re := regexp.MustCompile(`resource "` + kind + `" "[a-z_]+" \{\n\s+count\s+=\s+(local\.approval_on[^\n]*)\n`)
		n := strings.Count(code, `resource "`+kind+`" "`)
		if got := len(re.FindAllString(code, -1)); got != n {
			t.Errorf("%s: %d of %d resources are count-gated on local.approval_on", kind, got, n)
		}
	}
	mustContain(t, "approval.tf", code,
		`variable "approval_service_enabled" {`+"\n  type        = bool\n  default     = false",
		`variable "approval_p_enabled" {`+"\n  type        = bool\n  default     = false",
		`variable "approval_r_enabled" {`+"\n  type        = bool\n  default     = false",
		`variable "approval_r_risk_acceptance_verified_by" {`+"\n  type        = string\n  default     = \"\"",
		`variable "approval_notice_to" {`+"\n  type        = string\n  default     = \"\"",
		`variable "approval_notice_from" {`+"\n  type        = string\n  default     = \"\"",
		`variable "approval_notice_smtp_username" {`+"\n  type        = string\n  default     = \"\"",
		`variable "approval_notice_enabled" {`+"\n  type        = bool\n  default     = true",
		"approval_on = var.approval_service_enabled && local.deploy_apps",
		"min_instance_count = var.approval_min_instances", "max_instance_count = 1", "cpu_idle = true", `egress = "ALL_TRAFFIC"`, `tags       = ["context-approval"`,
		`default     = "INGRESS_TRAFFIC_INTERNAL_ONLY"`, "location = var.region", `args  = ["approval-serve"]`,
		`name  = "APPROVAL_R_ENABLED"`, `value = var.approval_r_enabled ? "true" : "false"`,
		`name  = "APPROVAL_NOTICE_TO"`, "var.approval_notice_to",
		`name  = "NOTICE_TO_EMAIL"`,
		`name  = "APPROVAL_NOTICE_ENABLED"`, `value = var.approval_notice_enabled ? "true" : "false"`,
		`name  = "SMTP_EHLO"`, "local.smtp_ehlo")
	mustNotContain(t, "approval.tf", code, "allUsers", "allAuthenticatedUsers", "run.invoker", "google_cloud_run_v2_service_iam",
		"google_vpc_access_connector", "vpc_access_connector", "connector", "google_project_iam", "iam_binding", "iam_policy",
		"imap", "icloud", "dispatcher", "whatsapp", "bridge", "metadata", "_ENABLED\"\n        value = \"true\"")
	// approval.tf grants nothing itself. The one Secret Manager binding (the service's own database
	// URL, secrets.tf like every other secret grant) is count-gated and names exactly that secret.
	mustNotContain(t, "approval.tf", code, "secretmanager.secretAccessor")
	sec := hashStrip(tf["secrets.tf"])
	i := strings.Index(sec, `resource "google_secret_manager_secret_iam_member" "approval_db_url" {`)
	if i < 0 {
		t.Fatal("secrets.tf lacks the approval accessor")
	}
	blk := sec[i:]
	if j := strings.Index(blk[10:], "\nresource "); j > 0 {
		blk = blk[:j+10]
	}
	mustContain(t, "approval accessor", blk, "count     = local.approval_on ? 1 : 0", "google_secret_manager_secret.database_url_approval[0].id",
		"google_service_account.approval[0].email", "roles/secretmanager.secretAccessor")
	// MS-10c (R-70-2): exactly two accessors for the approval account in secrets.tf: its database
	// URL and the notice mailer's dedicated password. Both are secret-level, count-gated and name
	// the approval account only; no version resource exists for the dedicated secret.
	if strings.Count(sec, "google_service_account.approval") != 2 {
		t.Error("the approval service account must be granted exactly its database URL and the notice password in secrets.tf")
	}
	j := strings.Index(sec, `resource "google_secret_manager_secret_iam_member" "approval_notice" {`)
	if j < 0 {
		t.Fatal("secrets.tf lacks the approval notice accessor")
	}
	nblk := sec[j:]
	if k := strings.Index(nblk[10:], "\nresource "); k > 0 {
		nblk = nblk[:k+10]
	}
	mustContain(t, "approval notice accessor", nblk, "count     = local.approval_on ? 1 : 0", "google_secret_manager_secret.approval_notice.id",
		"google_service_account.approval[0].email", "roles/secretmanager.secretAccessor")
	mustNotContain(t, "approval notice accessor", nblk, "project", "icloud", "bridge")
	mustContain(t, "secrets.tf", sec, `resource "google_secret_manager_secret" "approval_notice" {`+"\n  secret_id = \"approval-notice-smtp-password\"")
	for name, body := range tf {
		code := hashStrip(body)
		for _, blk := range strings.Split(code, "\nresource ")[1:] {
			if strings.HasPrefix(blk, `"google_secret_manager_secret_version"`) &&
				(strings.Contains(blk, "approval_notice") || strings.Contains(blk, "approval-notice")) {
				t.Errorf("%s: a version resource for the approval notice secret (Terraform must never hold the value)", name)
			}
		}
		// ADR-0016: ops.tf mounts the same secret on the notice self-test job only
		// (TestOpsJobsShape pins it to that one block).
		if name != "secrets.tf" && name != "approval.tf" && name != "ops.tf" {
			mustNotContain(t, name, code, "approval_notice", "approval-notice-smtp-password")
		}
		// The shared SMTP and IMAP secrets never reach the approval account or its service.
		if name == "approval.tf" {
			mustNotContain(t, name, code, "icloud_smtp", "icloud-smtp", "icloud_app_password", "icloud-app-password")
		}
	}
	// The service mounts the dedicated secret as exactly one env var, latest version.
	mustContain(t, "approval.tf", code, `name = "APPROVAL_NOTICE_SMTP_PASSWORD"`,
		"google_secret_manager_secret.approval_notice.secret_id", "google_secret_manager_secret_iam_member.approval_notice")
	if strings.Count(code, "secret_key_ref") != 2 {
		t.Error("the approval service mounts a secret other than its database URL and the notice password")
	}
	// No other file gives the approval account anything. network.tf holds the
	// tag-scoped notice egress rules (name prefix context-approval-egress-*),
	// but must not bind the account or its secrets.
	for name, body := range tf {
		if name == "approval.tf" || name == "secrets.tf" { // secrets.tf: the one checked accessor above
			continue
		}
		if name == "network.tf" {
			mustNotContain(t, name, body, "google_service_account.approval", "database_url_approval")
			continue
		}
		if name == "ops.tf" {
			// ADR-0016: the notice self-test job reuses the context-approval network tag
			// (TestOpsJobsShape: that one job only); it never binds the approval account.
			mustNotContain(t, name, body, "google_service_account.approval", "database_url_approval")
			continue
		}
		mustNotContain(t, name, body, "google_service_account.approval", "database_url_approval", "context-approval")
	}
	// The pool constant and the service's instance cap agree: one connection, one instance.
	mustContain(t, "store.go", read(t, "internal/store/store.go"), "ApprovalPoolMaxConns = 1")
	// A new gating metadata key would have to join the alert-bridge deny-list; this PR adds none.
	mustContain(t, "alerts.tf", tf["alerts.tf"], `"context-reconcile-enabled" OR "context-notes-embedder"`)
	// Template deploy.yml keeps all approval and send gates at their safe
	// Terraform defaults (false/empty) with no hardcoded live overrides.
	dep := read(t, "github-workflows/deploy.yml")
	mustNotContain(t, "deploy.yml", dep,
		`TF_VAR_approval_service_enabled: "true"`,
		`TF_VAR_approval_r_enabled: "true"`,
		`TF_VAR_approval_r_risk_acceptance_verified_by`,
		`TF_VAR_approval_notice_to`,
		`TF_VAR_approval_notice_from`,
		`TF_VAR_approval_notice_smtp_username`,
		`TF_VAR_approval_notice_enabled`,
		`TF_VAR_ops_jobs_enabled`,
		"MAIL_DISPATCH_ENABLED", "IMAP_MAILBOX_SYNC", "APPROVAL_P_ENABLED: \"true\"")
}

func hashStrip(s string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

// Option R defaults stay off: approval.tf may wire the env names to variables whose
// defaults are false/empty, and Deploy.yml may hold the reviewed keep-on literals.
// No other Terraform file, unit file or compose file turns R on.
func TestMS10OptionRIsInertEverywhere(t *testing.T) {
	for name, body := range tfFiles(t) {
		code := hashStrip(body)
		if name == "approval.tf" {
			mustContain(t, name, code,
				`variable "approval_r_enabled" {`+"\n  type        = bool\n  default     = false",
				`value = var.approval_r_enabled ? "true" : "false"`)
			mustNotContain(t, name, code, "_ENABLED\"\n        value = \"true\"", "icloud", "owner@example.com")
			continue
		}
		mustNotContain(t, name, code, "APPROVAL_R_ENABLED", "APPROVAL_R_RISK_ACCEPTANCE_VERIFIED_BY")
	}
	for _, f := range []string{"docker-compose.yml", ".env.example", "infra/vm/context-worker.service"} {
		body := read(t, f)
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			if strings.Contains(line, "APPROVAL_R_") || strings.Contains(line, "APPROVAL_P_ENABLED=true") || strings.Contains(line, "SELFCHAT_APPROVAL_ENABLED=true") {
				t.Errorf("%s turns something on: %s", f, line)
			}
		}
	}
	// No command, worker task or tool calls the R gate opener (AC13 is not built).
	for _, dir := range []string{"cmd/context", "cmd/ctx-approve", "internal/mcp", "internal/worker", "internal/approval"} {
		files, _ := filepath.Glob(filepath.Join(root(t), dir, "*.go"))
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			rel, _ := filepath.Rel(root(t), f)
			mustNotContain(t, rel, read(t, rel), ".RGateSet(")
		}
	}
}

// R post-send notice mailer (038): lives in its own package, imported only by approval-serve;
// it sends nothing but the notice to the owner and reaches no draft, claim or dispatcher.
func TestMS10NoticeMailerIsIsolatedAndFailsClosed(t *testing.T) {
	var importers []string
	_ = filepath.WalkDir(root(t), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), `internal/approvalmail"`) {
			rel, _ := filepath.Rel(root(t), p)
			importers = append(importers, rel)
		}
		return nil
	})
	if len(importers) != 1 || importers[0] != "cmd/context/approval.go" {
		t.Errorf("approvalmail importers = %v, want only cmd/context/approval.go", importers)
	}
	src := read(t, "internal/approvalmail/mailer.go")
	mustNotContain(t, "approvalmail", src, "maildispatch", "wadispatch", "OutboxClaim", "OutboxCreate", "internal/bridge", "net/smtp\"", "Pool.Exec", "send_notices")
	mustContain(t, "approvalmail", src, "approval.notice.send_failed", "NoticeMarkUnconfirmed", "NoticePending")
	m := read(t, "migrations/038_r_notice_mailer.sql")
	mustContain(t, "038", m, "notice_unsent", "TO context_approval", "FROM context_dispatcher")
	mustNotContain(t, "038", m, "GRANT SELECT", "GRANT INSERT", "GRANT UPDATE", "GRANT DELETE", "ALTER TABLE")
	// Inert: no default, Terraform, unit or compose file sets the notice or R variables.
	for _, rel := range []string{"docker-compose.yml", ".env.example"} {
		if _, err := os.Stat(filepath.Join(root(t), rel)); err == nil {
			mustNotContain(t, rel, read(t, rel), "APPROVAL_NOTICE_", "APPROVAL_R_ENABLED=true")
		}
	}
	for name, src := range tfFiles(t) {
		// MS-10c: approval.tf mounts the one dedicated password as APPROVAL_NOTICE_SMTP_PASSWORD
		// (a secret reference, never a value). Recipient, sender, SMTP user and R flags may
		// be wired to variables whose defaults stay empty/false; the live literals live in
		// Deploy.yml and the reviewed named plan, not as hardcoded values in .tf files. The one
		// exception is the Round 80 validation on approval_notice_to, which pins the allowed
		// recipient (TestOpsSelftestSMTPPathIsNarrow); it sets no value.
		if name == "approval.tf" || name == "ops.tf" {
			// ADR-0016: ops.tf wires the same notice variables (never literals) into the
			// self-test job only; TestOpsJobsShape pins that.
			for _, n := range []string{
				"APPROVAL_NOTICE_SMTP_PASSWORD", "APPROVAL_NOTICE_TO", "APPROVAL_NOTICE_FROM",
				"APPROVAL_NOTICE_SMTP_USERNAME", "APPROVAL_NOTICE_ENABLED", "APPROVAL_R_ENABLED", "APPROVAL_R_RISK_ACCEPTANCE_VERIFIED_BY",
			} {
				src = strings.ReplaceAll(src, n, "")
			}
			mustNotContain(t, name, src, "icloud", "owner@example.com")
		}
		mustNotContain(t, name, src, "APPROVAL_NOTICE_", "APPROVAL_R_")
	}
}

// MS-10c (Security Reviewer 70-r1): the notice carries who and the subject, never the body; the audit
// records the mark; the mailer starts on R alone.
func TestMS10cNoticeHardening(t *testing.T) {
	m := read(t, "migrations/040_r_notice_hardening.sql")
	mustContain(t, "040", m, "'notice_sent'", "i.payload ->> 'subject'", "TO context_approval", "audit_append", "'approval_service'")
	mustNotContain(t, "040", m, "body_text", "raw_mime", "TO context_dispatcher", "TO context_mcp", "TO PUBLIC", "GRANT SELECT", "GRANT INSERT")
	src := read(t, "internal/approvalmail/mailer.go")
	mustNotContain(t, "approvalmail", src, "body_text", "BodyText", "raw_mime", "RawMIME", "icloud-smtp", "ICLOUD")
	st := read(t, "internal/store/approval.go")
	mustNotContain(t, "store.Notice", st, "payload ->>", "body_text")
	ap := read(t, "cmd/context/approval.go")
	mustContain(t, "approval.go", ap, "OpenDB: cfg.ApprovalP || cfg.ApprovalREnabled", "Mailer: cfg.ApprovalREnabled", "if plan.Mailer {")
	mustNotContain(t, "approval.go", ap, "icloud-smtp", "SMTP_APP_PASSWORD", "gcpsecret")
	// The mailer start is not inside the P block. Round 88: the server is built by
	// approvalServer for P or R, and the mailer starts after it with no P test in between.
	pi := strings.Index(ap, "srv, err = approvalServer(cfg, plan, st)")
	mi := strings.Index(ap, "if plan.Mailer {")
	if pi < 0 || mi < 0 || mi < pi || strings.Contains(ap[pi:mi], "ServeP") {
		t.Error("the mailer start must come after the server build, outside any P block")
	}
}

// Notice egress for context-approval only: tag-scoped allow-list + deny-all,
// and the unexpected-principal allowlist includes context-approval@.
func TestMS10NoticeEgressAndAllowlist(t *testing.T) {
	want := []string{
		"egress_approval_apple_587",
		"egress_approval_sql",
		"egress_approval_google_apis",
		"egress_approval_dns",
		"egress_approval_deny_all",
	}
	for _, name := range want {
		f := findFirewall(t, name)
		mustContain(t, name, f.body, "count              = local.approval_on ? 1 : 0", `target_tags        = ["context-approval"]`, `direction          = "EGRESS"`)
		mustNotContain(t, name, f.body, "context-bridge", "disabled")
	}
	mustContain(t, "approval 587", findFirewall(t, "egress_approval_apple_587").body, `destination_ranges = ["17.0.0.0/8"]`, `ports    = ["587"]`)
	mustContain(t, "approval deny", findFirewall(t, "egress_approval_deny_all").body, "priority           = 65000", `destination_ranges = ["0.0.0.0/0"]`, `protocol = "all"`)
	// The worker SMTP rule stays disabled; A does not flip it.
	mustContain(t, "worker smtp", findFirewall(t, "egress_apple_smtp").body, "disabled = !var.mail_smtp_egress_enabled", `target_tags        = ["context-bridge"]`)
	audit := tfFiles(t)["audit.tf"]
	mustContain(t, "audit.tf", audit, `principalEmail=~"^context-(mcp|migrator|bridge|housekeeping|approval|ops-notice-selftest)@"`)
	mustNotContain(t, "audit.tf", audit, `principalEmail=~"^context-(mcp|migrator|bridge|housekeeping)@"`)
	// MCP, worker path, and jobs stay PRIVATE_RANGES_ONLY. ALL_TRAFFIC: the approval service
	// and (ADR-0016) the one-shot notice self-test job, once each.
	nAll := 0
	for name, body := range tfFiles(t) {
		nAll += strings.Count(body, `egress = "ALL_TRAFFIC"`)
		if name != "approval.tf" && name != "ops.tf" && strings.Contains(body, `egress = "ALL_TRAFFIC"`) {
			t.Errorf("%s sets ALL_TRAFFIC; only the approval service and the notice self-test job may", name)
		}
	}
	if nAll != 2 {
		t.Errorf("ALL_TRAFFIC appears %d times, want 2 (approval service, notice self-test job)", nAll)
	}
	ops := tfFiles(t)["ops.tf"]
	if strings.Count(ops, `egress = "ALL_TRAFFIC"`) != 1 || !strings.Contains(block(t, ops, `resource "google_cloud_run_v2_job" "ops_notice_selftest"`), `egress = "ALL_TRAFFIC"`) {
		t.Error("ops.tf: ALL_TRAFFIC only on the notice self-test job")
	}
}
