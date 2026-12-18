package fit

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// Round 101 / t422u (migration 052): the one-time email retry hook is flag-gated, unset by
// default, set only on the migrate job, and adds no VM metadata gate.
func TestR101T422uEmailRetryHookIsFlagGatedAndUnsetByDefault(t *testing.T) {
	hook := read(t, "cmd/context/t422u_email_retry.go")
	mustContain(t, "t422u_email_retry.go", hook, `getenv(envT422uEmailRetry) != "true"`, `t422uEmailRetryActor         = "context_migrator"`,
		`n < 3 || n > 200 || strings.ContainsAny(v, "\r\n")`, `slog.Info("t422u_email_retry", "ok", ok, "reason", reason)`)
	mustNotContain(t, "t422u_email_retry.go code", regexp.MustCompile(`(?m)//.*$`).ReplaceAllString(hook, ""), "database-url-owner", "DATABASE_URL_OWNER",
		"outbox_approve_card_tap", "outbox_create_draft", "outbox_control_enable(", "outbox_cancel(", "verifiedBy)\n\tslog", `"verified_by"`)
	main := read(t, "cmd/context/main.go")
	// Round 102 appended the 053 hook after this one, so 052's call is no longer the return.
	mustContain(t, "main.go", main, "if err := runT422uEmailRetry(ctx, os.Getenv, st); err != nil", "if err := runT422uSlotRearm(ctx, os.Getenv, st); err != nil")
	if strings.Index(main, "runT422uSlotRearm(ctx") > strings.Index(main, "runT422uEmailRetry(ctx") {
		t.Error("main.go: the 052 hook must run after the 049 hook")
	}
	mustContain(t, "commands.go", read(t, "cmd/context/commands.go"), "t422uEmailRetryRequest(os.Getenv)")

	vars := read(t, "infra/terraform/variables.tf")
	mustContain(t, "t422u_email_retry", block(t, vars, `variable "t422u_email_retry"`), "type        = bool", "default     = false")
	mustContain(t, "t422u_email_retry_verified_by", block(t, vars, `variable "t422u_email_retry_verified_by"`), `default     = ""`)
	run := read(t, "infra/terraform/run.tf")
	mig := block(t, run, `resource "google_cloud_run_v2_job" "migrate"`)
	if n := strings.Count(mig, "for_each = var.t422u_email_retry ? [1] : []"); n != 2 {
		t.Errorf("migrate job: %d email-retry env blocks gated on the variable, want 2", n)
	}
	if strings.Count(run, `"T422U_EMAIL_RETRY"`) != 1 || strings.Count(run, `"T422U_EMAIL_RETRY_VERIFIED_BY"`) != 1 ||
		strings.Count(run, "var.t422u_email_retry ?") != 2 {
		t.Error("run.tf: T422U_EMAIL_RETRY* must appear once each, on the migrate job, behind the variable")
	}
	for name, body := range tfFiles(t) {
		if strings.Contains(body, "T422U_EMAIL_RETRY") && name != "run.tf" && name != "variables.tf" {
			t.Errorf("%s sets T422U_EMAIL_RETRY", name)
		}
	}
	for name, body := range map[string]string{
		"approval": read(t, "infra/terraform/approval.tf"),
		"mcp":      block(t, run, `resource "google_cloud_run_v2_service" "mcp"`),
		"worker":   read(t, "infra/terraform/vm.tf"),
		"ops":      read(t, "infra/terraform/ops.tf"),
	} {
		if strings.Contains(body, "T422U_EMAIL_RETRY") || strings.Contains(body, "t422u_email_retry") {
			t.Errorf("%s carries the t422u email retry flag", name)
		}
	}

	raw := read(t, "migrations/052_t422u_email_retry.sql")
	mustContain(t, "052", raw, "interval '120 minutes'", "interval '60 minutes'",
		"RAISE EXCEPTION 'retry_not_eligible'", "RAISE EXCEPTION 'retry_exhausted'",
		"GRANT EXECUTE ON FUNCTION outbox.outbox_t422u_email_retry(text, text) TO context_migrator, context_owner",
		"WHERE c.channel = 'email' FOR UPDATE")
	code := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(raw, "")
	for _, bad := range []string{"TO PUBLIC", "outbox_approve_card_tap(uuid", "outbox_create_draft(text",
		"outbox_control_enable(text, text, text) TO", "outbox_cancel(uuid", "database-url-owner",
		"'whatsapp'", "reaction", "t279s938", "r_daily_cap =", "UPDATE outbox.limits", "GRANT SELECT", "GRANT INSERT",
		"outbox_t422u_slot_rearm(", "outbox_t422u_slot_preapprove("} {
		if strings.Contains(code, bad) {
			t.Errorf("052 code contains %q", bad)
		}
	}

	// No file outside the documented RUNBOOK plan turns the flag on.
	_ = filepath.WalkDir(root(t), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.Contains(p, "/.git/") || strings.Contains(p, "/.terraform/") {
			return nil
		}
		if strings.HasSuffix(p, ".tfvars") || strings.HasSuffix(p, ".yml") || strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".sh") {
			b, _ := os.ReadFile(p)
			s := string(b)
			if regexp.MustCompile(`t422u_email_retry\s*=\s*true`).MatchString(s) ||
				regexp.MustCompile(`T422U_EMAIL_RETRY\s*[:=]\s*"?true`).MatchString(s) {
				rel, _ := filepath.Rel(root(t), p)
				t.Errorf("%s turns on the Round 101 t422u email retry flag", rel)
			}
		}
		return nil
	})
}

// No context-* VM metadata key was added by Round 101; any key added later must be on both
// alert deny-lists (bridge_vm_notice_clause and bridge_vm_pin_add_clause).
func TestR101NoNewVMMetadataGateOrItIsOnBothDenyLists(t *testing.T) {
	known := map[string]bool{
		"context-release": true, "context-worker-enabled": true, "context-dav-enabled": true,
		"context-processor-rate": true, "context-notes-enabled": true, "context-reconcile-enabled": true,
		"context-notes-embedder": true, "context-imap-mailboxes": true, "context-mail-dispatch-enabled": true,
		"context-whatsapp-dispatch-enabled": true, "context-send-from-address": true,
	}
	vm := read(t, "infra/terraform/vm.tf")
	meta := block(t, vm, "metadata = {")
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
	sort.Strings(found)
	if len(found) < len(known) {
		t.Fatalf("metadata scan looks vacuous: %v", found)
	}
	for _, f := range []string{"t422u_email_retry.go", "t422u_email_retry_test.go"} {
		if s := read(t, "cmd/context/"+f); strings.Contains(s, "metadata") {
			t.Errorf("%s reads VM metadata", f)
		}
	}
}

// heredoc returns the body of `<header>` up to its closing EOT line.
func heredoc(t *testing.T, src, header string) string {
	t.Helper()
	i := strings.Index(src, header)
	if i < 0 {
		t.Fatalf("heredoc %q not found", header)
	}
	body := src[i+len(header):]
	j := strings.Index(body, "\n  EOT")
	if j < 0 {
		t.Fatalf("heredoc %q is unterminated", header)
	}
	return body[:j]
}
