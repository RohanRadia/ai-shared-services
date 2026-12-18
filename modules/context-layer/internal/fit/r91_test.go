package fit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestR91T422uRearmHookIsFlagGatedAndUnsetByDefault(t *testing.T) {
	hook := read(t, "cmd/context/t422u_rearm.go")
	mustContain(t, "t422u_rearm.go", hook, `getenv(envT422uSlotRearm) != "true"`, `t422uSlotRearmActor         = "context_migrator"`,
		`n < 3 || n > 200 || strings.ContainsAny(v, "\r\n")`)
	mustNotContain(t, "t422u_rearm.go code", regexp.MustCompile(`(?m)//.*$`).ReplaceAllString(hook, ""), "database-url-owner", "DATABASE_URL_OWNER", "outbox_approve_card_tap", "outbox_create_draft", "outbox_control_enable(", "outbox_cancel(")
	mustContain(t, "main.go", read(t, "cmd/context/main.go"), "if err := runT422uSlotRearm(ctx, os.Getenv, st); err != nil", "runT422uSlotPreapprove(ctx, os.Getenv, st)")
	mustContain(t, "commands.go", read(t, "cmd/context/commands.go"), "t422uSlotRearmRequest(os.Getenv)")
	vars := read(t, "infra/terraform/variables.tf")
	mustContain(t, "t422u_slot_rearm", block(t, vars, `variable "t422u_slot_rearm"`), "type        = bool", "default     = false")
	mustContain(t, "t422u_slot_rearm_verified_by", block(t, vars, `variable "t422u_slot_rearm_verified_by"`), `default     = ""`)
	run := read(t, "infra/terraform/run.tf")
	mig := block(t, run, `resource "google_cloud_run_v2_job" "migrate"`)
	if n := strings.Count(mig, "for_each = var.t422u_slot_rearm ? [1] : []"); n != 2 {
		t.Errorf("migrate job: %d t422u-rearm env blocks gated on the variable, want 2", n)
	}
	for name, body := range tfFiles(t) {
		if strings.Contains(body, "T422U_SLOT_REARM") && name != "run.tf" && name != "variables.tf" {
			t.Errorf("%s sets T422U_SLOT_REARM", name)
		}
	}
	if strings.Count(run, "T422U_SLOT_REARM\"") != 1 || strings.Count(run, "var.t422u_slot_rearm ?") != 2 {
		t.Error("run.tf: T422U_SLOT_REARM must appear once, on the migrate job, behind the variable")
	}
	for name, body := range map[string]string{
		"approval": read(t, "infra/terraform/approval.tf"),
		"mcp":      block(t, run, `resource "google_cloud_run_v2_service" "mcp"`),
		"worker":   read(t, "infra/terraform/vm.tf"),
		"ops":      read(t, "infra/terraform/ops.tf"),
	} {
		if strings.Contains(body, "T422U_SLOT_REARM") || strings.Contains(body, "t422u_slot_rearm") {
			t.Errorf("%s carries the t422u rearm flag", name)
		}
	}
	sql, err := os.ReadFile(filepath.Join(root(t), "migrations/049_t422u_slot_rearm.sql"))
	if err != nil {
		t.Fatal(err)
	}
	raw := string(sql)
	mustContain(t, "049", raw, "interval '180 minutes'", "interval '90 minutes'", "RAISE EXCEPTION 'slot_claimed'",
		"reason = 't422u_rearm'", "GRANT EXECUTE ON FUNCTION outbox.outbox_t422u_slot_rearm(text, text) TO context_migrator, context_owner")
	if strings.Contains(raw, "INSERT INTO outbox.test_window_slots") {
		t.Error("049 must never insert a fourth slot")
	}
	code := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(raw, "")
	for _, bad := range []string{"TO PUBLIC", "outbox_approve_card_tap(uuid", "outbox_create_draft(text",
		"outbox_control_enable(text, text, text) TO", "outbox_cancel(uuid", "database-url-owner"} {
		if strings.Contains(code, bad) {
			t.Errorf("049 contains %q", bad)
		}
	}
	_ = filepath.WalkDir(root(t), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.Contains(p, "/.git/") || strings.Contains(p, "/.terraform/") {
			return nil
		}
		if strings.HasSuffix(p, ".tfvars") || strings.HasSuffix(p, ".yml") || strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".sh") {
			b, _ := os.ReadFile(p)
			s := string(b)
			if regexp.MustCompile(`t422u_slot_rearm\s*=\s*true`).MatchString(s) ||
				regexp.MustCompile(`T422U_SLOT_REARM\s*[:=]\s*"?true`).MatchString(s) {
				rel, _ := filepath.Rel(root(t), p)
				t.Errorf("%s turns on the Round 91 t422u rearm flag", rel)
			}
		}
		return nil
	})
}
