package fit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestR88T422uPreapproveHookIsFlagGatedAndUnsetByDefault(t *testing.T) {
	hook := read(t, "cmd/context/t422u_preapprove.go")
	mustContain(t, "t422u_preapprove.go", hook, `getenv(envT422uSlotPreapprove) != "true"`, `t422uSlotPreapproveActor         = "context_migrator"`,
		`n < 3 || n > 200 || strings.ContainsAny(v, "\r\n")`)
	mustNotContain(t, "t422u_preapprove.go code", regexp.MustCompile(`(?m)//.*$`).ReplaceAllString(hook, ""), "database-url-owner", "DATABASE_URL_OWNER", "outbox_approve_card_tap", "outbox_create_draft", "outbox_control_enable(")
	mustContain(t, "main.go", read(t, "cmd/context/main.go"), "runT422uSlotPreapprove(ctx, os.Getenv, st)")
	mustContain(t, "commands.go", read(t, "cmd/context/commands.go"), "t422uSlotPreapproveRequest(os.Getenv)")
	vars := read(t, "infra/terraform/variables.tf")
	mustContain(t, "t422u_slot_preapprove", block(t, vars, `variable "t422u_slot_preapprove"`), "type        = bool", "default     = false")
	mustContain(t, "t422u_slot_preapprove_verified_by", block(t, vars, `variable "t422u_slot_preapprove_verified_by"`), `default     = ""`)
	run := read(t, "infra/terraform/run.tf")
	mig := block(t, run, `resource "google_cloud_run_v2_job" "migrate"`)
	if n := strings.Count(mig, "for_each = var.t422u_slot_preapprove ? [1] : []"); n != 2 {
		t.Errorf("migrate job: %d t422u-preapprove env blocks gated on the variable, want 2", n)
	}
	for name, body := range tfFiles(t) {
		if strings.Contains(body, "T422U_SLOT_PREAPPROVE") && name != "run.tf" && name != "variables.tf" {
			t.Errorf("%s sets T422U_SLOT_PREAPPROVE", name)
		}
	}
	if strings.Count(run, "T422U_SLOT_PREAPPROVE\"") != 1 || strings.Count(run, "var.t422u_slot_preapprove ?") != 2 {
		t.Error("run.tf: T422U_SLOT_PREAPPROVE must appear once, on the migrate job, behind the variable")
	}
	for name, body := range map[string]string{
		"approval": read(t, "infra/terraform/approval.tf"),
		"mcp":      block(t, run, `resource "google_cloud_run_v2_service" "mcp"`),
		"worker":   read(t, "infra/terraform/vm.tf"),
		"ops":      read(t, "infra/terraform/ops.tf"),
	} {
		if strings.Contains(body, "T422U_SLOT_PREAPPROVE") || strings.Contains(body, "t422u_slot_preapprove") {
			t.Errorf("%s carries the t422u preapprove flag", name)
		}
	}
	_ = filepath.WalkDir(root(t), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.Contains(p, "/.git/") || strings.Contains(p, "/.terraform/") {
			return nil
		}
		if strings.HasSuffix(p, ".tfvars") || strings.HasSuffix(p, ".yml") || strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".sh") {
			b, _ := os.ReadFile(p)
			s := string(b)
			if regexp.MustCompile(`t422u_slot_preapprove\s*=\s*true`).MatchString(s) ||
				regexp.MustCompile(`T422U_SLOT_PREAPPROVE\s*[:=]\s*"?true`).MatchString(s) {
				rel, _ := filepath.Rel(root(t), p)
				t.Errorf("%s turns on the Round 88 t422u preapprove flag", rel)
			}
		}
		return nil
	})
}
