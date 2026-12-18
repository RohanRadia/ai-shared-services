package fit

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// ADR-0016 confirmation: the R gate opener (.RGateSet() is called only by cmd/ops; every
// product command, the MCP server, the worker and the approval service still contain none.
func TestOpsOnlyCmdOpsCallsRGateSet(t *testing.T) {
	var callers []string
	_ = filepath.WalkDir(root(t), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), ".RGateSet(") {
			rel, _ := filepath.Rel(root(t), p)
			callers = append(callers, rel)
		}
		return nil
	})
	if len(callers) != 1 || callers[0] != "cmd/ops/main.go" {
		t.Errorf(".RGateSet( callers = %v, want only cmd/ops/main.go", callers)
	}
	for _, dir := range []string{"cmd/context", "cmd/ctx-approve", "internal/mcp", "internal/worker", "internal/approval", "internal/approvalmail"} {
		for name, src := range goFiles(t, dir, false) {
			mustNotContain(t, name, src, ".RGateSet(", "outbox_r_gate_set", "NoticeSelftestBegin", "outbox_notice_selftest")
		}
	}
	// The ops binary reaches neither the class A gate, channels, drafts, claims, approvals
	// nor the R notice queue, and does not import the mailer, the dispatchers or the bridge.
	src := read(t, "cmd/ops/main.go")
	mustNotContain(t, "cmd/ops", src, "ClassAGate", "class_a_gate", "OutboxControl", "outbox_control", "OutboxClaim", "OutboxCreate",
		"NoticePending", "NoticeMarkSent", "NoticeMarkUnconfirmed", "send_notices", "ApprovePasskey", "ApproveCardTap",
		`internal/approvalmail"`, `internal/maildispatch"`, `internal/wadispatch"`, `internal/bridge"`, `internal/mcp"`,
		`internal/approval"`, `internal/config"`, `"net/smtp"`, `"flag"`, "os.Stdin", "DATABASE_URL\"", "openOwnerStore", "RoleOwner")
}

// ADR-0016 confirmation: the self-test recipient is APPROVAL_NOTICE_TO only. There is one
// SMTP call, its recipient list is exactly the loaded To, and To comes from that env var.
// Round 80: To is checked against the shared allowlist (internal/noticeto, the same check as
// the approval mailer) and is no longer required to equal From; From must equal the SMTP user.
func TestOpsSelftestSMTPPathIsNarrow(t *testing.T) {
	src := read(t, "cmd/ops/main.go")
	if n := strings.Count(src, "d.Send("); n != 1 {
		t.Errorf("cmd/ops has %d SMTP calls, want 1", n)
	}
	mustContain(t, "cmd/ops", src, "d.Send(ctx, scfg, c.Creds, c.From, []string{c.To}, raw)",
		`raw := getenv("APPROVAL_NOTICE_TO")`, "if len(args) != 1 {", "noticeto.Check(raw) != nil", "to := noticeto.Allowed()",
		"user != from", `internal/noticeto"`,
		// begin (one attempt ever) comes before the send.
		"st.NoticeSelftestBegin(ctx, SelftestActor)", `"Context layer approval notice self-test"`)
	if strings.Index(src, "st.NoticeSelftestBegin(") > strings.Index(src, "d.Send(") {
		t.Error("the self-test must claim its one attempt before the SMTP call")
	}
	if strings.Count(src, `"APPROVAL_NOTICE_TO"`) != 1 {
		t.Error("APPROVAL_NOTICE_TO must be read in exactly one place")
	}
	// The old To == From == user rule (t220u) is gone; no local copy of the allowlisted address.
	mustNotContain(t, "cmd/ops", src, "from != to", "user != to", "must equal APPROVAL_NOTICE_TO", "owner-alerts@example.com", "owner@example.com")
	// One shared package: the approval mailer applies the same allowlist and holds no copy.
	ml := read(t, "internal/approvalmail/mailer.go")
	mustContain(t, "approvalmail", ml, `internal/noticeto"`, "noticeto.Check(m.cfg.To) != nil", "[]string{m.cfg.To}")
	mustNotContain(t, "approvalmail", ml, "owner-alerts@example.com", "owner@example.com")
	nt := read(t, "internal/noticeto/noticeto.go")
	mustContain(t, "noticeto", nt, `const EnvVar = "NOTICE_TO_EMAIL"`, "func Allowed() string", "if !isBareLowerEmail(want) || raw != want {")
	// Terraform validates a bare lower-case email for a non-empty approval_notice_to (empty stays the
	// fail-closed default).
	v := block(t, tfFiles(t)["approval.tf"], `variable "approval_notice_to"`)
	mustContain(t, "approval_notice_to", v, "default     = \"\"", "validation {",
		`condition     = var.approval_notice_to == "" || can(regex(`)
	// No log line names an address, subject or body (fixed messages, codes only).
	for _, m := range regexp.MustCompile(`slog\.(Info|Error|Warn)\(([^\n]*)\)`).FindAllStringSubmatch(src, -1) {
		for _, bad := range []string{"c.To", "c.From", "raw", "Creds", "Subject", "vb"} {
			if strings.Contains(m[2], bad) {
				t.Errorf("log call carries %s: %s", bad, m[0])
			}
		}
	}
}

// ADR-0016: the two jobs' Terraform shape. Gate job: PRIVATE_RANGES_ONLY, no tag, no secret.
// Self-test job: ALL_TRAFFIC with the context-approval tag, exactly the notice password, no
// database URL. Both: IAM database users with no password, no invoker, no scheduler,
// default off, and nothing about the owner credential.
func TestOpsJobsShape(t *testing.T) {
	tf := tfFiles(t)
	ops := tf["ops.tf"]
	code := hashStrip(ops)
	mustContain(t, "ops.tf", ops, `variable "ops_jobs_enabled" {`+"\n  type        = bool\n  default     = false",
		"ops_on = var.ops_jobs_enabled && local.deploy_apps",
		`ops_r_gate_verified_by = "Engineering Lead chat t220u, 30 Nov 2026 20:36 Europe/London"`,
		`ops_r_gate_actor       = "builder_r64_t220u"`)
	mustNotContain(t, "ops.tf", code, "database_url_owner", "database-url-owner", "context_owner", "random_password", "password ",
		"run.invoker", "google_cloud_scheduler_job", "google_cloud_run_v2_job_iam", "allUsers", "owner@example.com", "owner-alerts@example.com",
		"DATABASE_URL", "secret_data", "google_secret_manager_secret_version", "cloudsql.client", "metadata")
	gate := block(t, ops, `resource "google_cloud_run_v2_job" "ops_r_gate"`)
	mustContain(t, "ops_r_gate", gate, `name     = "context-ops-r-gate"`, `egress = "PRIVATE_RANGES_ONLY"`, `command = ["/ops"]`,
		"args    = [var.ops_r_gate_action]", "max_retries     = 0", "google_service_account.ops_r_gate[0].email",
		"google_sql_user.ops_r_gate[0].name", "local.ops_r_gate_verified_by", "local.ops_r_gate_actor", "deletion_protection = true")
	mustNotContain(t, "ops_r_gate", gate, "ALL_TRAFFIC", "tags", "secret_key_ref", "APPROVAL_", "SMTP_EHLO", "ops_notice_selftest", "context-approval")
	self := block(t, ops, `resource "google_cloud_run_v2_job" "ops_notice_selftest"`)
	mustContain(t, "ops_notice_selftest", self, `name     = "context-ops-notice-selftest"`, `egress = "ALL_TRAFFIC"`,
		`tags       = ["context-approval"]`, `args    = ["notice-selftest"]`, "max_retries     = 0",
		"google_service_account.ops_notice_selftest[0].email", "google_sql_user.ops_notice_selftest[0].name",
		"value = var.approval_notice_to", "google_secret_manager_secret.approval_notice.secret_id", "condition     = local.approval_on")
	mustNotContain(t, "ops_notice_selftest", self, "OPS_R_GATE", "ops_r_gate", "PRIVATE_RANGES_ONLY")
	mustContain(t, "ops_notice_selftest SMTP_EHLO", self, `name  = "SMTP_EHLO"`, "local.smtp_ehlo")
	if n := strings.Count(self, "secret_key_ref"); n != 1 {
		t.Errorf("the self-test job mounts %d secrets, want 1 (the notice password)", n)
	}
	for _, u := range []string{"ops_r_gate", "ops_notice_selftest"} {
		b := block(t, ops, `resource "google_sql_user" "`+u+`"`)
		mustContain(t, u, b, `type     = "CLOUD_IAM_SERVICE_ACCOUNT"`, "count    = local.ops_on ? 1 : 0")
		mustNotContain(t, u, b, "password")
	}
	login := block(t, ops, `resource "google_project_iam_member" "ops_sql_login"`)
	mustContain(t, "ops_sql_login", login, `role    = "roles/cloudsql.instanceUser"`, "condition {", `resource.name == \"projects/${var.project_id}/instances/${google_sql_database_instance.main.name}\"`)
	// Secrets: the self-test account gets exactly the notice password; the gate account none.
	sec := hashStrip(tf["secrets.tf"])
	if strings.Count(sec, "google_service_account.ops_notice_selftest") != 1 || strings.Contains(sec, "google_service_account.ops_r_gate") {
		t.Error("secrets.tf: the self-test account reads only the notice password; the gate account reads nothing")
	}
	mustContain(t, "secrets.tf", block(t, tf["secrets.tf"], `resource "google_secret_manager_secret_iam_member" "ops_notice_selftest"`),
		"google_secret_manager_secret.approval_notice.id", "count     = local.ops_on ? 1 : 0")
	for name, body := range tf {
		if name == "ops.tf" || name == "secrets.tf" {
			continue
		}
		mustNotContain(t, name, hashStrip(body), "google_service_account.ops_", "google_sql_user.ops_")
	}
	// The context-approval tag on a workload: the approval service and the self-test job only.
	n := 0
	for name, body := range tf {
		c := strings.Count(body, `tags       = ["context-approval"]`)
		n += c
		if c > 0 && name != "approval.tf" && name != "ops.tf" {
			t.Errorf("%s attaches the context-approval tag", name)
		}
	}
	if n != 2 {
		t.Errorf("context-approval tag attached %d times, want 2", n)
	}
	// MCP, the worker, migrate and housekeeping stay PRIVATE_RANGES_ONLY.
	for _, f := range []string{"run.tf", "housekeeping.tf"} {
		mustNotContain(t, f, tf[f], "ALL_TRAFFIC")
	}
	// IAM database auth is on only with the ops jobs.
	mustContain(t, "sql.tf", tf["sql.tf"], `for_each = local.ops_on ? ["on"] : []`, `name  = "cloudsql.iam_authentication"`)
	// SA-RPT-79 / r67: do not add TF_VAR_ops_jobs_enabled keep-on until a C3'd
	// jobs plan is live. The image builds /ops; the alert-bridge deny-list is
	// unchanged (no new gating metadata key: the gate is a database row).
	mustNotContain(t, "deploy.yml", read(t, "github-workflows/deploy.yml"), `TF_VAR_ops_jobs_enabled`)
	mustContain(t, "Dockerfile", read(t, "Dockerfile"), "-o /out/ops ./cmd/ops", "COPY --from=build /out/ops /ops", `ENTRYPOINT ["/context"]`)
	mustContain(t, "alerts.tf", tf["alerts.tf"], `"context-reconcile-enabled" OR "context-notes-embedder"`)
}

// ADR-0016 confirmation: migration 041 widens the opener to context_owner, context_r_gate and the
// exact r-gate IAM user (a member of context_r_gate); verified_by stays mandatory; it grants no
// table privilege and touches neither the class A gate nor the channels.
func TestOpsMigrationIsNarrow(t *testing.T) {
	m := read(t, "migrations/041_ops_r_gate_and_notice_selftest.sql")
	mustContain(t, "041", m,
		"SELECT session_user = 'context_owner'\n      OR session_user = 'context_r_gate'",
		`session_user ~ '^context-ops-r-gate@[a-z][a-z0-9-]{4,28}[a-z0-9]\.iam$'`,
		"pg_catalog.pg_has_role(session_user, 'context_r_gate', 'MEMBER')",
		"IF p_open AND NOT outbox._r_gate_opener() THEN", "RAISE EXCEPTION 'verified_by_required'",
		"NOT BETWEEN 3 AND 200", "TO context_r_gate;", "TO context_ops;", "SET LOCAL ROLE context_outbox_owner")
	sqlCode := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(m, "")
	mustNotContain(t, "041", sqlCode, "policy_gates", "outbox.control", "send_notices (", "INSERT INTO outbox.send_notices",
		"TO context_owner", "TO context_approval", "TO PUBLIC", "schema_migrations")
	grant := regexp.MustCompile(`(?im)^\s*GRANT\s+(?:SELECT|INSERT|UPDATE|DELETE|TRUNCATE|ALL)\b`)
	if grant.MatchString(sqlCode) {
		t.Error("041 grants a table privilege")
	}
	// The approval service's ready path does not read schema_migrations (R65 must-fix).
	ap := read(t, "cmd/context/approval.go")
	mustContain(t, "approval.go", ap, "store.OpenReady(ctx, cfg.DatabaseURL, store.ApprovalPoolMaxConns, cfg.DBReadyWait)")
	mustNotContain(t, "approval.go", ap, "openStoreAt(", "migrations.Ensure")
	mustNotContain(t, "store.go", read(t, "internal/store/store.go"), "migrations.")
}

// Round 72 (migration 042): the one notice self-test retry. Only context_migrator and
// context_owner may execute the allow function; only definite pre-DATA network codes reopen
// the row; the migrate hook calls it only on the exact literal "true", and nothing in
// Terraform, compose, a workflow or deploy.sh sets that variable.
func TestNoticeSelftestRetryIsNarrow(t *testing.T) {
	m := read(t, "migrations/042_notice_selftest_one_retry.sql")
	mustContain(t, "042", m, "SET LOCAL ROLE context_outbox_owner",
		"REVOKE ALL ON FUNCTION outbox.outbox_notice_selftest_allow_one_retry(text, text) FROM PUBLIC;",
		"GRANT EXECUTE ON FUNCTION outbox.outbox_notice_selftest_allow_one_retry(text, text) TO context_migrator, context_owner;",
		"GRANT USAGE ON SCHEMA outbox TO context_migrator;",
		"retry_count integer NOT NULL DEFAULT 0 CHECK (retry_count IN (0, 1))",
		"v_row.result_code NOT IN ('smtp_timeout', 'connection_lost')",
		"IF v_row.state <> 'failed' THEN", "IF v_row.retry_count <> 0 THEN",
		"NOT BETWEEN 3 AND 200", "RAISE EXCEPTION 'verified_by_required'",
		"WHERE s.singleton AND s.state = 'retry_pending' AND s.retry_count = 1;",
		"ON CONFLICT (singleton) DO NOTHING")
	sqlCode := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(m, "")
	mustNotContain(t, "042", sqlCode, "context_ops", "context_r_gate", "context_approval", "context_dispatcher", "context_mcp",
		"context_retention", "TO PUBLIC", "policy_gates", "outbox.control", "send_notices", "approval_method_gates",
		"DELETE FROM", "TRUNCATE outbox", "auth_failed", "schema_migrations", "outbox_notice_selftest_finish")
	if n := strings.Count(sqlCode, "GRANT "); n != 2 {
		t.Errorf("042: %d GRANT statements, want 2 (EXECUTE + USAGE for context_migrator)", n)
	}
	grant := regexp.MustCompile(`(?im)^\s*GRANT\s+(?:SELECT|INSERT|UPDATE|DELETE|TRUNCATE|ALL)\b`)
	if grant.MatchString(sqlCode) {
		t.Error("042 grants a table privilege")
	}

	hook := read(t, "cmd/context/selftest_retry.go")
	mustContain(t, "selftest_retry.go", hook, `getenv(envSelftestRetry) != "true"`, `selftestRetryActor = "context_migrator"`,
		`n < 3 || n > 200 || strings.ContainsAny(v, "\r\n")`)
	mustContain(t, "main.go", read(t, "cmd/context/main.go"), "if err := runSelftestRetry(ctx, os.Getenv, st); err != nil")
	mustContain(t, "commands.go", read(t, "cmd/context/commands.go"), "selftestRetryRequest(os.Getenv)")
	var callers []string
	_ = filepath.WalkDir(root(t), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), "outbox_notice_selftest_allow_one_retry") || strings.Contains(string(b), "NoticeSelftestAllowOneRetry(") {
			rel, _ := filepath.Rel(root(t), p)
			callers = append(callers, rel)
		}
		return nil
	})
	if got := strings.Join(callers, ","); got != "cmd/context/selftest_retry.go,internal/store/ops.go" {
		t.Errorf("allow-one-retry references = %s, want only cmd/context/selftest_retry.go and internal/store/ops.go", got)
	}
	// cmd/ops (context_ops) cannot reach it.
	mustNotContain(t, "cmd/ops", read(t, "cmd/ops/main.go"), "AllowOneRetry", "allow_one_retry", "NOTICE_SELFTEST_ALLOW_RETRY")

	// Default: nothing sets the flag or the verified_by variable.
	for name, src := range tfFiles(t) {
		mustNotContain(t, name, src, "NOTICE_SELFTEST_ALLOW_RETRY")
	}
	for _, f := range []string{"docker-compose.yml", "github-workflows/ci.yml", "github-workflows/deploy.yml", "scripts/deploy.sh"} {
		mustNotContain(t, f, read(t, f), "NOTICE_SELFTEST_ALLOW_RETRY")
	}
}

// Round 75 (migration 043): exactly one more privileged retry on the 042 path, and SMTP 250
// recorded as unconfirmed. Same function, no new function, no GRANT at all, 042's path kept,
// retry_count capped at 2. cmd/ops records unconfirmed / smtp_accepted, never sent / accepted,
// and EHLOs as a FQDN that is not an Apple domain.
func TestNoticeSelftestSecondRetryIsNarrow(t *testing.T) {
	m := read(t, "migrations/043_notice_selftest_second_retry.sql")
	mustContain(t, "043", m, "SET LOCAL ROLE context_outbox_owner",
		"CREATE OR REPLACE FUNCTION outbox.outbox_notice_selftest_allow_one_retry(p_actor text, p_verified_by text)",
		"CHECK (retry_count IN (0, 1, 2))",
		"CHECK (retry_from_code IN ('smtp_timeout', 'connection_lost', 'accepted', 'smtp_accepted'))",
		"OR (retry_count IN (1, 2) AND retry_actor IS NOT NULL AND retry_verified_by IS NOT NULL AND retry_allowed_at IS NOT NULL",
		"IF v_row.retry_count = 0 THEN", "IF v_row.state <> 'failed' THEN",
		"v_row.result_code NOT IN ('smtp_timeout', 'connection_lost')",
		"ELSIF v_row.retry_count = 1 THEN", "IF v_row.state NOT IN ('sent', 'unconfirmed')",
		"v_row.result_code NOT IN ('accepted', 'smtp_accepted')",
		"WHERE s.singleton AND s.state = 'retry_pending' AND s.retry_count IN (1, 2);",
		"NOT BETWEEN 3 AND 200", "RAISE EXCEPTION 'verified_by_required'", "ON CONFLICT (singleton) DO NOTHING")
	sqlCode := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(m, "")
	mustNotContain(t, "043", sqlCode, "GRANT ", "REVOKE ", "CREATE FUNCTION", "context_ops", "context_r_gate", "context_approval",
		"context_dispatcher", "context_mcp", "context_retention", "PUBLIC", "policy_gates", "outbox.control", "send_notices",
		"approval_method_gates", "DELETE FROM", "TRUNCATE outbox", "UPDATE outbox.notice_selftest SET",
		"schema_migrations", "retry_count = 3", "IN (0, 1, 2, 3)")
	if strings.Count(sqlCode, "retry_count = v_next") != 1 || strings.Count(sqlCode, "v_next := ") != 2 {
		t.Error("043: the allow function must set retry_count to 1 (path 1) or 2 (path 2) only")
	}

	ops := read(t, "cmd/ops/main.go")
	mustContain(t, "cmd/ops", ops, `SelftestResult = "unconfirmed"`, `SelftestCode   = "smtp_accepted"`,
		`const SelftestSubject = "Context layer approval notice self-test"`, "d.Send(ctx, scfg, c.Creds, c.From, []string{c.To}, raw)")
	mustNotContain(t, "cmd/ops", ops, `"sent", "accepted"`, `slog.Info("notice_selftest_sent")`, `"sent": true`,
		"X-Context-Test", `EHLO: "context-ops"`, "[TEST]")
}

// Round 80 (migration 045): exactly one more privileged retry after 8f98l. Same function, same
// grants (none in the file), paths 1 and 2 kept, retry_count capped at 3, begin consumes 3.
func TestNoticeSelftestThirdRetryIsNarrow(t *testing.T) {
	m := read(t, "migrations/045_notice_selftest_third_retry.sql")
	mustContain(t, "045", m, "SET LOCAL ROLE context_outbox_owner", "RESET ROLE;",
		"CREATE OR REPLACE FUNCTION outbox.outbox_notice_selftest_allow_one_retry(p_actor text, p_verified_by text)",
		"CREATE OR REPLACE FUNCTION outbox.outbox_notice_selftest_begin(p_actor text)",
		"CHECK (retry_count IN (0, 1, 2, 3))",
		"OR (retry_count IN (1, 2, 3) AND retry_actor IS NOT NULL AND retry_verified_by IS NOT NULL AND retry_allowed_at IS NOT NULL",
		"IF v_row.retry_count = 0 THEN", "IF v_row.state <> 'failed' THEN",
		"v_row.result_code NOT IN ('smtp_timeout', 'connection_lost')",
		"ELSIF v_row.retry_count = 1 THEN", "ELSIF v_row.retry_count = 2 THEN", "IF v_row.state NOT IN ('sent', 'unconfirmed')",
		"v_row.result_code NOT IN ('accepted', 'smtp_accepted')",
		"WHERE s.singleton AND s.state = 'retry_pending' AND s.retry_count IN (1, 2, 3);",
		"NOT BETWEEN 3 AND 200", "RAISE EXCEPTION 'verified_by_required'", "ON CONFLICT (singleton) DO NOTHING",
		"Round 80", "t242u/t243u/t244u", "8f98l")
	sqlCode := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(m, "")
	mustNotContain(t, "045", sqlCode, "GRANT ", "REVOKE ", "CREATE FUNCTION", "context_ops", "context_r_gate", "context_approval",
		"context_dispatcher", "context_mcp", "context_retention", "PUBLIC", "policy_gates", "outbox.control", "send_notices",
		"approval_method_gates", "DELETE FROM", "TRUNCATE outbox", "UPDATE outbox.notice_selftest SET", "INSERT INTO send_audit",
		"schema_migrations", "retry_count = 4", "IN (0, 1, 2, 3, 4)", "outbox_notice_selftest_finish", "events_event_check",
		"@", "t242u")
	if strings.Count(sqlCode, "retry_count = v_next") != 1 || strings.Count(sqlCode, "v_next := ") != 3 {
		t.Error("045: the allow function must set retry_count to 1, 2 or 3 only")
	}
	// Exactly one UPDATE in the allow function and one in begin; no statement outside them
	// touches the row, so applying 045 cannot reopen it.
	if n := strings.Count(sqlCode, "UPDATE outbox.notice_selftest s"); n != 2 {
		t.Errorf("045: %d UPDATEs of the ledger, want 2 (inside the two functions)", n)
	}
	// The migrate hook is unchanged: exact "true" and a valid verified_by, set nowhere.
	hook := read(t, "cmd/context/selftest_retry.go")
	mustContain(t, "selftest_retry.go", hook, `getenv(envSelftestRetry) != "true"`, `n < 3 || n > 200 || strings.ContainsAny(v, "\r\n")`)
	mustNotContain(t, "selftest_retry.go", hook, "t242u", "Engineering Lead chat")
	for name, src := range tfFiles(t) {
		mustNotContain(t, name, src, "NOTICE_SELFTEST_ALLOW_RETRY", "t242u")
	}
}

// Round 76 (SA-RPT-83): EHLO is the SMTP_EHLO IPv4 address literal of the reserved NAT IP, read
// and validated in one shared place (smtpsend), for the self-test and the real notice alike; From
// and the no-X-header rule are shared too. No host name EHLO remains anywhere in Go code.
func TestSMTPEHLOIsTheSharedNATLiteral(t *testing.T) {
	sm := read(t, "internal/smtpsend/ehlo.go")
	mustContain(t, "smtpsend/ehlo.go", sm, `const EHLOEnv = "SMTP_EHLO"`, "func ValidateEHLO(", "func EHLOFromEnv(",
		"func FromHeader(", `const OwnerFromName = "Context Owner"`, "func RefuseCustomHeaders(", "a.Is4()")
	send := read(t, "internal/smtpsend/smtpsend.go")
	mustContain(t, "smtpsend.go", send, "if err := ValidateEHLO(cfg.EHLO); err != nil {", "c.Hello(cfg.EHLO)")
	mustNotContain(t, "smtpsend.go", send, `ehlo = "localhost"`, `"localhost"`)
	if strings.Index(send, "ValidateEHLO(cfg.EHLO)") > strings.Index(send, "d.DialContext(") {
		t.Error("smtpsend.Send must refuse a bad EHLO before dialling")
	}
	ops := read(t, "cmd/ops/main.go")
	mustContain(t, "cmd/ops", ops, "smtpsend.EHLOFromEnv(getenv)", "scfg.EHLO = c.EHLO", "smtpsend.FromHeader(c.From)",
		"smtpsend.RefuseCustomHeaders(raw)")
	mustNotContain(t, "cmd/ops", ops, "SelftestEHLO", "SelftestFromName", "run.app", "EHLO: \"")
	if strings.Index(ops, "smtpsend.EHLOFromEnv(") > strings.Index(ops, "st.NoticeSelftestBegin(") {
		t.Error("cmd/ops must validate SMTP_EHLO before claiming its one attempt")
	}
	am := read(t, "internal/approvalmail/mailer.go")
	mustContain(t, "approvalmail", am, "smtpsend.ValidateEHLO(m.cfg.SMTP.EHLO)", "smtpsend.FromHeader(m.cfg.From)",
		"smtpsend.RefuseCustomHeaders(raw)", "NoticeMarkUnconfirmed",
		// The identifiable notice is kept: subject, body opening and Message-ID shape.
		`"A %s message was sent as you (%s): %s"`, "This is the post-send notice for a card-tap (Option R) approval.",
		`"<notice-"+n.ID+"@"+domain+">"`)
	mustNotContain(t, "approvalmail", am, `"context-approval"`, "NoticeMarkSent", "X-Context", `h("X-`)
	mustContain(t, "cmd/context/approval.go", read(t, "cmd/context/approval.go"), `EHLO: os.Getenv("SMTP_EHLO")`)
	wm := read(t, "cmd/context/worker_mail.go")
	mustContain(t, "worker_mail.go", wm, "smtpsend.EHLOFromEnv(os.Getenv)", "EHLO: ehlo}")
	mustNotContain(t, "worker_mail.go", wm, `"context-worker"}`)
	for _, dir := range []string{"cmd/context", "cmd/ops", "internal/approvalmail", "internal/maildispatch", "internal/smtpsend"} {
		for name, src := range goFiles(t, dir, false) {
			mustNotContain(t, name, src, "europe-west2.run.app", `EHLO: "`)
		}
	}
	// Terraform: SMTP_EHLO only on the approval service and the self-test job, from
	// local.smtp_ehlo; never on the worker VM, its startup script or its unit.
	all := tfFiles(t)
	mustContain(t, "versions.tf", all["versions.tf"], `format("[%s]", google_compute_address.direct_vpc_nat[0].address)`)
	for name, src := range all {
		if n := strings.Count(src, `name  = "SMTP_EHLO"`); n > 0 && name != "approval.tf" && name != "ops.tf" {
			t.Errorf("%s sets SMTP_EHLO", name)
		}
	}
	for _, rel := range []string{"infra/vm/startup.sh.tftpl", "infra/vm/context-worker.service"} {
		mustNotContain(t, rel, read(t, rel), "SMTP_EHLO")
	}
}

// Round 76 (migration 044): a real notice's SMTP 250 is recorded 'unconfirmed' through a new
// function for context_approval only; mark_sent loses its last grantee. 038's gate is untouched.
func TestRNoticeUnconfirmedMigrationIsNarrow(t *testing.T) {
	m := read(t, "migrations/044_r_notice_unconfirmed.sql")
	mustContain(t, "044", m, "SET LOCAL ROLE context_outbox_owner",
		"CHECK (state IN ('queued', 'sent', 'unconfirmed'))",
		"CREATE FUNCTION outbox.outbox_notice_mark_unconfirmed(p_id uuid) RETURNS boolean",
		"SET search_path = pg_catalog, outbox, pg_temp", "'notice_unconfirmed'", "'smtp_accepted'",
		"REVOKE ALL ON FUNCTION outbox.outbox_notice_mark_unconfirmed(uuid) FROM PUBLIC;",
		"GRANT EXECUTE ON FUNCTION outbox.outbox_notice_mark_unconfirmed(uuid) TO context_approval;",
		"REVOKE EXECUTE ON FUNCTION outbox.outbox_notice_mark_sent(uuid) FROM context_approval;")
	sqlCode := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(m, "")
	if strings.Count(sqlCode, "GRANT ") != 1 {
		t.Error("044: exactly one GRANT (mark_unconfirmed to context_approval)")
	}
	mustNotContain(t, "044", sqlCode, "context_dispatcher", "context_mcp", "context_ops", "context_writer", "context_retention",
		"TO PUBLIC", "outbox_claim", "outbox_notice_selftest", "outbox.notice_selftest", "policy_gates", "approval_method_gates", "DELETE FROM", "TRUNCATE", "GRANT SELECT",
		"GRANT UPDATE", "GRANT INSERT")
}
