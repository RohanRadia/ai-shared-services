package fit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestR86ChannelEnableHookIsFlagGatedAndUnsetByDefault(t *testing.T) {
	hook := read(t, "cmd/context/channel_allowlist.go")
	mustContain(t, "channel_allowlist.go", hook, `getenv(envChannelEnableAllowlist) != "true"`, `channelEnableAllowlistActor         = "context_migrator"`,
		`n < 3 || n > 200 || strings.ContainsAny(v, "\r\n")`)
	mustNotContain(t, "channel_allowlist.go code", regexp.MustCompile(`(?m)//.*$`).ReplaceAllString(hook, ""), "t422u", "database-url-owner", "DATABASE_URL_OWNER", "outbox_control_enable(")
	mustContain(t, "main.go", read(t, "cmd/context/main.go"), "runChannelEnableAllowlist(ctx, os.Getenv, st)")
	mustContain(t, "commands.go", read(t, "cmd/context/commands.go"), "channelEnableAllowlistRequest(os.Getenv)")
	vars := read(t, "infra/terraform/variables.tf")
	mustContain(t, "channel_enable_allowlist", block(t, vars, `variable "channel_enable_allowlist"`), "type        = bool", "default     = false")
	mustContain(t, "channel_enable_allowlist_verified_by", block(t, vars, `variable "channel_enable_allowlist_verified_by"`), `default     = ""`)
	run := read(t, "infra/terraform/run.tf")
	mig := block(t, run, `resource "google_cloud_run_v2_job" "migrate"`)
	if n := strings.Count(mig, "for_each = var.channel_enable_allowlist ? [1] : []"); n != 2 {
		t.Errorf("migrate job: %d channel-enable env blocks gated on the variable, want 2", n)
	}
	for name, body := range tfFiles(t) {
		if strings.Contains(body, "CHANNEL_ENABLE_ALLOWLIST") && name != "run.tf" && name != "variables.tf" {
			t.Errorf("%s sets CHANNEL_ENABLE_ALLOWLIST", name)
		}
	}
	if strings.Count(run, "CHANNEL_ENABLE_ALLOWLIST\"") != 1 || strings.Count(run, "var.channel_enable_allowlist ?") != 2 {
		t.Error("run.tf: CHANNEL_ENABLE_ALLOWLIST must appear once, on the migrate job, behind the variable")
	}
	// Never on the approval service or the worker.
	for name, body := range map[string]string{
		"approval": read(t, "infra/terraform/approval.tf"),
		"mcp":      block(t, run, `resource "google_cloud_run_v2_service" "mcp"`),
		"worker":   read(t, "infra/terraform/vm.tf"),
		"ops":      read(t, "infra/terraform/ops.tf"),
	} {
		if strings.Contains(body, "CHANNEL_ENABLE_ALLOWLIST") || strings.Contains(body, "channel_enable_allowlist") {
			t.Errorf("%s carries the channel-enable flag", name)
		}
	}
	_ = filepath.WalkDir(root(t), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.Contains(p, "/.git/") || strings.Contains(p, "/.terraform/") {
			return nil
		}
		if strings.HasSuffix(p, ".tfvars") || strings.HasSuffix(p, ".yml") || strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".sh") {
			b, _ := os.ReadFile(p)
			s := string(b)
			if regexp.MustCompile(`channel_enable_allowlist\s*=\s*true`).MatchString(s) ||
				regexp.MustCompile(`CHANNEL_ENABLE_ALLOWLIST\s*[:=]\s*"?true`).MatchString(s) {
				rel, _ := filepath.Rel(root(t), p)
				t.Errorf("%s turns on the Round 86 channel-enable flag", rel)
			}
		}
		return nil
	})
}
