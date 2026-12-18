package fit

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// Round 102 / t422u (migration 053): the second, single-use email retry hook is flag-gated,
// unset by default, set only on the migrate job, adds no VM metadata gate, and never touches a
// post-send notice.
func TestR102T422uEmailRetry2HookIsFlagGatedAndUnsetByDefault(t *testing.T) {
	hook := read(t, "cmd/context/t422u_email_retry2.go")
	mustContain(t, "t422u_email_retry2.go", hook, `getenv(envT422uEmailRetry2) != "true"`,
		`t422uEmailRetry2Actor         = "context_migrator"`,
		`n < 3 || n > 200 || strings.ContainsAny(v, "\r\n")`, `slog.Info("t422u_email_retry2", "ok", ok, "reason", reason)`)
	mustNotContain(t, "t422u_email_retry2.go code", regexp.MustCompile(`(?m)//.*$`).ReplaceAllString(hook, ""),
		"database-url-owner", "DATABASE_URL_OWNER", "outbox_approve_card_tap", "outbox_create_draft",
		"outbox_control_enable(", "outbox_cancel(", `"verified_by"`, "metadata")

	main := read(t, "cmd/context/main.go")
	// Round 106 appended the 055 hook after this one, so 053's call is no longer the return.
	mustContain(t, "main.go", main, "if err := runT422uEmailRetry2(ctx, os.Getenv, st); err != nil",
		"if err := runT422uEmailRetry(ctx, os.Getenv, st); err != nil",
		"if err := runT422uSlotRearm(ctx, os.Getenv, st); err != nil")
	i49, i52, i53 := strings.Index(main, "runT422uSlotRearm(ctx"), strings.Index(main, "runT422uEmailRetry(ctx"), strings.Index(main, "runT422uEmailRetry2(ctx")
	if !(i49 < i52 && i52 < i53) {
		t.Errorf("main.go: hooks must run 049, then 052, then 053 (got %d, %d, %d)", i49, i52, i53)
	}
	cmds := read(t, "cmd/context/commands.go")
	mustContain(t, "commands.go", cmds, "t422uEmailRetry2Request(os.Getenv)")
	if strings.Index(cmds, "t422uEmailRetry2Request(os.Getenv)") > strings.Index(cmds, "applyMigrations(ctx") {
		t.Error("commands.go: the 053 request must be validated before migrations are applied")
	}

	vars := read(t, "infra/terraform/variables.tf")
	v1 := block(t, vars, `variable "t422u_email_retry2"`)
	v2 := block(t, vars, `variable "t422u_email_retry2_verified_by"`)
	mustContain(t, "t422u_email_retry2", v1, "type        = bool", "default     = false")
	mustContain(t, "t422u_email_retry2_verified_by", v2, `default     = ""`, `!can(regex("[\r\n]", var.t422u_email_retry2_verified_by))`)
	for name, b := range map[string]string{"t422u_email_retry2": v1, "t422u_email_retry2_verified_by": v2} {
		if strings.Contains(strings.ToLower(b), "smtp") {
			t.Errorf("variable %s mentions smtp (only mail_smtp_egress_enabled may)", name)
		}
	}
	run := read(t, "infra/terraform/run.tf")
	mig := block(t, run, `resource "google_cloud_run_v2_job" "migrate"`)
	if n := strings.Count(mig, "for_each = var.t422u_email_retry2 ? [1] : []"); n != 2 {
		t.Errorf("migrate job: %d retry2 env blocks gated on the variable, want 2", n)
	}
	if strings.Count(run, `"T422U_EMAIL_RETRY2"`) != 1 || strings.Count(run, `"T422U_EMAIL_RETRY2_VERIFIED_BY"`) != 1 ||
		strings.Count(run, "var.t422u_email_retry2 ?") != 2 || strings.Count(mig, "T422U_EMAIL_RETRY2") != 2 {
		t.Error("run.tf: T422U_EMAIL_RETRY2* must appear once each, on the migrate job, behind the variable")
	}
	for name, body := range tfFiles(t) {
		if (strings.Contains(body, "T422U_EMAIL_RETRY2") || strings.Contains(body, "t422u_email_retry2")) && name != "run.tf" && name != "variables.tf" {
			t.Errorf("%s carries the t422u email retry2 flag", name)
		}
	}
	for name, body := range map[string]string{
		"approval": read(t, "infra/terraform/approval.tf"),
		"mcp":      block(t, run, `resource "google_cloud_run_v2_service" "mcp"`),
		"worker":   read(t, "infra/terraform/vm.tf"),
		"ops":      read(t, "infra/terraform/ops.tf"),
	} {
		if strings.Contains(body, "T422U_EMAIL_RETRY2") || strings.Contains(body, "t422u_email_retry2") {
			t.Errorf("%s carries the t422u email retry2 flag", name)
		}
	}

	raw := read(t, "migrations/053_t422u_email_retry2.sql")
	mustContain(t, "053", raw, "interval '120 minutes'", "interval '60 minutes'",
		"RAISE EXCEPTION 'retry_not_eligible'", "RAISE EXCEPTION 'retry_exhausted'", "'notice_queued'::text",
		"GRANT EXECUTE ON FUNCTION outbox.outbox_t422u_email_retry2(text, text) TO context_migrator, context_owner",
		"WHERE c.channel = 'email' FOR UPDATE",
		"hashtextextended('outbox.t422u_preapprove', 0)", "hashtextextended('outbox.t422u_email_retry2', 0)")
	code := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(raw, "")
	for _, bad := range []string{"TO PUBLIC", "outbox_approve_card_tap(uuid", "outbox_create_draft(text",
		"outbox_control_enable(text, text, text) TO", "outbox_cancel(uuid", "database-url-owner",
		"'whatsapp'", "reaction", "r_daily_cap", "UPDATE outbox.limits", "GRANT SELECT", "GRANT INSERT",
		"outbox_t422u_slot_rearm(", "outbox_t422u_slot_preapprove(", "outbox_t422u_email_retry(",
		"UPDATE outbox.send_notices", "DELETE FROM outbox.send_notices", "INSERT INTO outbox.send_notices",
		"outbox_notice_mark", "slot BETWEEN", "DROP TRIGGER", "DROP TABLE", "DROP FUNCTION"} {
		if strings.Contains(code, bad) {
			t.Errorf("053 code contains %q", bad)
		}
	}
	// The lock order is 048, 049, 052, 053.
	var locks []int
	for _, k := range []string{"t422u_preapprove", "t422u_rearm", "t422u_email_retry'", "t422u_email_retry2'"} {
		locks = append(locks, strings.Index(code, "hashtextextended('outbox."+k))
	}
	if !sort.IntsAreSorted(locks) || locks[0] < 0 {
		t.Errorf("053 advisory lock order: %v", locks)
	}

	// No file outside the documented RUNBOOK plan turns the flag on.
	_ = filepath.WalkDir(root(t), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.Contains(p, "/.git/") || strings.Contains(p, "/.terraform/") {
			return nil
		}
		if strings.HasSuffix(p, ".tfvars") || strings.HasSuffix(p, ".yml") || strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".sh") {
			b, _ := os.ReadFile(p)
			s := string(b)
			if regexp.MustCompile(`t422u_email_retry2\s*=\s*true`).MatchString(s) ||
				regexp.MustCompile(`T422U_EMAIL_RETRY2\s*[:=]\s*"?true`).MatchString(s) {
				rel, _ := filepath.Rel(root(t), p)
				t.Errorf("%s turns on the Round 102 t422u email retry2 flag", rel)
			}
		}
		return nil
	})
}

// No context-* VM metadata key was added by Round 102; any key added later must be on both
// alert deny-lists (bridge_vm_notice_clause and bridge_vm_pin_add_clause).
func TestR102NoNewVMMetadataGateOrItIsOnBothDenyLists(t *testing.T) {
	known := map[string]bool{
		"context-release": true, "context-worker-enabled": true, "context-dav-enabled": true,
		"context-processor-rate": true, "context-notes-enabled": true, "context-reconcile-enabled": true,
		"context-notes-embedder": true, "context-imap-mailboxes": true, "context-mail-dispatch-enabled": true,
		"context-whatsapp-dispatch-enabled": true, "context-send-from-address": true,
	}
	meta := block(t, read(t, "infra/terraform/vm.tf"), "metadata = {")
	alerts := read(t, "infra/terraform/alerts.tf")
	notice := heredoc(t, alerts, "bridge_vm_notice_clause = <<-EOT")
	pin := heredoc(t, alerts, "bridge_vm_pin_add_clause = <<-EOT")
	var found []string
	for _, m := range regexp.MustCompile(`(?m)^\s*(context-[a-z0-9-]+)\s*=`).FindAllStringSubmatch(meta, -1) {
		found = append(found, m[1])
		if known[m[1]] {
			continue
		}
		q := `"` + m[1] + `"`
		if !strings.Contains(notice, q) || !strings.Contains(pin, q) {
			t.Errorf("new VM metadata key %s is not on both bridge_vm_notice_clause and bridge_vm_pin_add_clause", m[1])
		}
	}
	if len(found) < len(known) {
		t.Fatalf("metadata scan looks vacuous: %v", found)
	}
	for _, f := range []string{"migrations/053_t422u_email_retry2.sql", "cmd/context/t422u_email_retry2_test.go"} {
		if strings.Contains(read(t, f), "context-mail-dispatch-enabled") {
			t.Errorf("%s names a VM metadata key", f)
		}
	}
}

// Security Reviewer F1: the box-side pre-flight reads metadata only. It never asks Secret Manager for
// secret data, never adds a version, and uses gcloud as its only external tool.
func TestR102PreflightScriptIsMetadataOnly(t *testing.T) {
	sh := read(t, "scripts/preflight-email-window.sh")
	for _, bad := range []string{"versions access", "payload", "--data-file", "versions add",
		"curl", "jq", "python", "set-iam", "add-metadata", "update", "create", "delete"} {
		if strings.Contains(sh, bad) {
			t.Errorf("preflight-email-window.sh contains %q", bad)
		}
	}
	mustContain(t, "preflight-email-window.sh", sh, "set -euo pipefail",
		"gcloud secrets versions list \"$name\"", "--filter='state=ENABLED' --format='value(name)'",
		"gcloud compute firewall-rules describe \"$rule\"", "--format='value(disabled)'",
		"gcloud compute instances describe \"$instance\"", "context-mail-dispatch-enabled", "context-send-from-address",
		`project="${PROJECT:-example-gcp-project}"`)
	// Every gcloud call is one of the three reads above.
	for _, m := range regexp.MustCompile(`gcloud ([a-z-]+ [a-z-]+ [a-z-]+)`).FindAllStringSubmatch(sh, -1) {
		switch m[1] {
		case "secrets versions list", "compute firewall-rules describe", "compute instances describe":
		default:
			t.Errorf("preflight-email-window.sh calls gcloud %s", m[1])
		}
	}
	mustContain(t, "ci.yml", read(t, "github-workflows/ci.yml"), "scripts/preflight-email-window.sh",
		"bash scripts/preflight-email-window_test.sh")
	runScriptTest(t, "preflight-email-window_test.sh")
}

// Round 102: the F3 drain keeps the approval service warm for one reviewed window through a
// variable that defaults to scale-to-zero; nothing else about the service changes.
func TestR102ApprovalMinInstancesDefaultsToZero(t *testing.T) {
	approval := read(t, "infra/terraform/approval.tf")
	v := block(t, approval, `variable "approval_min_instances"`)
	mustContain(t, "approval_min_instances", v, "type        = number", "default     = 0",
		"var.approval_min_instances == 0 || var.approval_min_instances == 1")
	if n := strings.Count(approval, "var.approval_min_instances"); n != 3 {
		t.Errorf("approval.tf: approval_min_instances used %d times, want 3 (validation twice, scaling once)", n)
	}
	svc := block(t, approval, `resource "google_cloud_run_v2_service" "approval"`)
	mustContain(t, "approval service", svc, "min_instance_count = var.approval_min_instances", "max_instance_count = 1")
	for name, body := range tfFiles(t) {
		if strings.Contains(body, "approval_min_instances") && name != "approval.tf" {
			t.Errorf("%s references approval_min_instances", name)
		}
	}
}
