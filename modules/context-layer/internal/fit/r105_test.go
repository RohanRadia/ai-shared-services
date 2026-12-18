package fit

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// Round 105 / t422u (migration 054): the single-use hook that arms ONE more test email is
// flag-gated, unset by default, set only on the migrate job, changes no earlier guard, never
// names WhatsApp, adds no VM metadata gate, and never touches a post-send notice.
func TestR105T422uEmailTest3HookIsFlagGatedAndUnsetByDefault(t *testing.T) {
	hook := read(t, "cmd/context/t422u_email_test3.go")
	mustContain(t, "t422u_email_test3.go", hook, `getenv(envT422uEmailTest3) != "true"`,
		`t422uEmailTest3Actor         = "context_migrator"`,
		`n < 3 || n > 200 || strings.ContainsAny(v, "\r\n")`, `slog.Info("t422u_email_test3", "ok", ok, "reason", reason)`)
	mustNotContain(t, "t422u_email_test3.go code", regexp.MustCompile(`(?m)//.*$`).ReplaceAllString(hook, ""),
		"database-url-owner", "DATABASE_URL_OWNER", "outbox_approve_card_tap", "outbox_create_draft",
		"outbox_control_enable(", "outbox_cancel(", `"verified_by"`, "metadata")

	main := read(t, "cmd/context/main.go")
	mustContain(t, "main.go", main, "if err := runT422uEmailTest3(ctx, os.Getenv, st); err != nil",
		"if err := runT422uEmailRetry2(ctx, os.Getenv, st); err != nil")
	i49, i52, i53, i54 := strings.Index(main, "runT422uSlotRearm(ctx"), strings.Index(main, "runT422uEmailRetry(ctx"),
		strings.Index(main, "runT422uEmailRetry2(ctx"), strings.Index(main, "runT422uEmailTest3(ctx")
	if !(i49 < i52 && i52 < i53 && i53 < i54) {
		t.Errorf("main.go: hooks must run 049, 052, 053, then 054 (got %d, %d, %d, %d)", i49, i52, i53, i54)
	}
	cmds := read(t, "cmd/context/commands.go")
	mustContain(t, "commands.go", cmds, "t422uEmailTest3Request(os.Getenv)")
	if strings.Index(cmds, "t422uEmailTest3Request(os.Getenv)") > strings.Index(cmds, "applyMigrations(ctx") {
		t.Error("commands.go: the 054 request must be validated before migrations are applied")
	}

	vars := read(t, "infra/terraform/variables.tf")
	v1 := block(t, vars, `variable "t422u_email_test3"`)
	v2 := block(t, vars, `variable "t422u_email_test3_verified_by"`)
	mustContain(t, "t422u_email_test3", v1, "type        = bool", "default     = false")
	mustContain(t, "t422u_email_test3_verified_by", v2, `default     = ""`, `!can(regex("[\r\n]", var.t422u_email_test3_verified_by))`)
	for name, b := range map[string]string{"t422u_email_test3": v1, "t422u_email_test3_verified_by": v2} {
		if strings.Contains(strings.ToLower(b), "smtp") {
			t.Errorf("variable %s mentions smtp (only mail_smtp_egress_enabled may)", name)
		}
	}
	run := read(t, "infra/terraform/run.tf")
	mig := block(t, run, `resource "google_cloud_run_v2_job" "migrate"`)
	if n := strings.Count(mig, "for_each = var.t422u_email_test3 ? [1] : []"); n != 2 {
		t.Errorf("migrate job: %d test3 env blocks gated on the variable, want 2", n)
	}
	if strings.Count(run, `"T422U_EMAIL_TEST3"`) != 1 || strings.Count(run, `"T422U_EMAIL_TEST3_VERIFIED_BY"`) != 1 ||
		strings.Count(run, "var.t422u_email_test3 ?") != 2 || strings.Count(mig, "T422U_EMAIL_TEST3") != 2 {
		t.Error("run.tf: T422U_EMAIL_TEST3* must appear once each, on the migrate job, behind the variable")
	}
	for name, body := range tfFiles(t) {
		if (strings.Contains(body, "T422U_EMAIL_TEST3") || strings.Contains(body, "t422u_email_test3")) && name != "run.tf" && name != "variables.tf" {
			t.Errorf("%s carries the t422u email test3 flag", name)
		}
	}
	for name, body := range map[string]string{
		"approval": read(t, "infra/terraform/approval.tf"),
		"mcp":      block(t, run, `resource "google_cloud_run_v2_service" "mcp"`),
		"worker":   read(t, "infra/terraform/vm.tf"),
		"ops":      read(t, "infra/terraform/ops.tf"),
	} {
		if strings.Contains(body, "T422U_EMAIL_TEST3") || strings.Contains(body, "t422u_email_test3") {
			t.Errorf("%s carries the t422u email test3 flag", name)
		}
	}

	raw := read(t, "migrations/054_t422u_email_test3.sql")
	mustContain(t, "054", raw, "interval '120 minutes'", "interval '60 minutes'",
		"RAISE EXCEPTION 'retry_not_eligible'", "RAISE EXCEPTION 'retry_exhausted'", "'notice_queued'::text",
		"'cap_reached'::text", "outbox._limit('r_daily_cap')", "outbox._london_day_start()",
		"GRANT EXECUTE ON FUNCTION outbox.outbox_t422u_email_test3(text, text) TO context_migrator, context_owner",
		"REVOKE ALL ON FUNCTION outbox.outbox_t422u_email_test3(text, text) FROM PUBLIC",
		"WHERE c.channel = 'email' FOR UPDATE",
		"VALUES (3, v_appr, 'email', 'email_new', 'email', v_to, 'new', NULL, NULL)",
		"DELETE FROM outbox.test_window_slots t WHERE t.slot = 3 AND t.draft_id = v_old3.draft_id")
	code := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(raw, "")
	for _, bad := range []string{"TO PUBLIC", "outbox_approve_card_tap(uuid", "outbox_create_draft(text",
		"outbox_control_enable(text, text, text) TO", "outbox_cancel(uuid", "_cancel(", "database-url-owner",
		"whatsapp", "reaction", "UPDATE outbox.limits", "INSERT INTO outbox.limits", "GRANT SELECT", "GRANT INSERT",
		"outbox_t422u_slot_rearm(", "outbox_t422u_slot_preapprove(", "outbox_t422u_email_retry(", "outbox_t422u_email_retry2(",
		"UPDATE outbox.send_notices", "DELETE FROM outbox.send_notices", "INSERT INTO outbox.send_notices",
		"outbox_notice_mark", "slot BETWEEN", "CREATE OR REPLACE", "ALTER TABLE", "DROP ", "TRIGGER outbox.",
		"WHERE t.slot = 2 FOR UPDATE", "WHERE t.slot IN (2, 3) ORDER BY t.slot FOR UPDATE",
		"DELETE FROM outbox.test_window_slots t WHERE t.slot = 2", "DELETE FROM outbox.test_window_slots t WHERE t.slot = 1",
		"UPDATE outbox.test_window_slots", "UPDATE outbox.approvals", "UPDATE outbox.test_window "} {
		if strings.Contains(code, bad) {
			t.Errorf("054 code contains %q", bad)
		}
	}
	// Exactly one slot row is inserted, and it is slot 3: never a fourth slot.
	if n := strings.Count(code, "INSERT INTO outbox.test_window_slots "); n != 1 {
		t.Errorf("054 inserts %d slot rows, want 1", n)
	}
	// The lock order is 048, 049, 052, 053, 054.
	var locks []int
	for _, k := range []string{"t422u_preapprove", "t422u_rearm", "t422u_email_retry'", "t422u_email_retry2'", "t422u_email_test3'"} {
		locks = append(locks, strings.Index(code, "hashtextextended('outbox."+k))
	}
	if !sort.IntsAreSorted(locks) || locks[0] < 0 {
		t.Errorf("054 advisory lock order: %v", locks)
	}

	// No file turns the flag on.
	_ = filepath.WalkDir(root(t), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.Contains(p, "/.git/") || strings.Contains(p, "/.terraform/") {
			return nil
		}
		if strings.HasSuffix(p, ".tfvars") || strings.HasSuffix(p, ".yml") || strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".sh") {
			b, _ := os.ReadFile(p)
			s := string(b)
			if regexp.MustCompile(`t422u_email_test3\s*=\s*true`).MatchString(s) ||
				regexp.MustCompile(`T422U_EMAIL_TEST3\s*[:=]\s*"?true`).MatchString(s) {
				rel, _ := filepath.Rel(root(t), p)
				t.Errorf("%s turns on the Round 105 t422u email test3 flag", rel)
			}
		}
		return nil
	})
}

// No context-* VM metadata key was added by Round 105; any key added later must be on both
// alert deny-lists (bridge_vm_notice_clause and bridge_vm_pin_add_clause).
func TestR105NoNewVMMetadataGateOrItIsOnBothDenyLists(t *testing.T) {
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
	for _, f := range []string{"migrations/054_t422u_email_test3.sql", "cmd/context/t422u_email_test3.go", "cmd/context/t422u_email_test3_test.go"} {
		if strings.Contains(read(t, f), "context-mail-dispatch-enabled") {
			t.Errorf("%s names a VM metadata key", f)
		}
	}
}

// Round 105: the pre-flight also prints the version part of context-release (read from the
// same instances describe call), never the SHA-256 or the raw value, and adds no gcloud call.
func TestR105PreflightPrintsOnlyTheReleaseVersion(t *testing.T) {
	sh := read(t, "scripts/preflight-email-window.sh")
	mustContain(t, "preflight-email-window.sh", sh, `context-release) release="$val" ;;`,
		`version="${release#version=}"`, `version="${version%% *}"`, `^[A-Za-z0-9._-]{1,64}$`,
		`echo "INFO: context-release version $version"`)
	mustNotContain(t, "preflight-email-window.sh", sh, `echo "INFO: context-release version $release"`, "sha256=")
	if n := strings.Count(sh, "$(gcloud "); n != 3 {
		t.Errorf("preflight-email-window.sh: %d gcloud calls, want 3", n)
	}
	mustContain(t, "preflight-email-window_test.sh", read(t, "scripts/preflight-email-window_test.sh"),
		"INFO: context-release version 20261202-62ebe15", "INFO: context-release version unreadable")
}
