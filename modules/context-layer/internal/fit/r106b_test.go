package fit

import (
	"regexp"
	"sort"
	"strings"
	"testing"
)

func TestR106bCloudTestHookDefaultsOffAndLockOrder(t *testing.T) {
	vars := read(t, "infra/terraform/variables.tf")
	vTest := block(t, vars, `variable "ms08c_cloud_test"`)
	vVer := block(t, vars, `variable "ms08c_cloud_test_verified_by"`)
	vParts := block(t, vars, `variable "ms08c_cloud_test_parts"`)
	mustContain(t, "ms08c_cloud_test", vTest, "type        = bool", "default     = false")
	mustContain(t, "ms08c_cloud_test_verified_by", vVer, `default     = ""`, `!can(regex("[\r\n]", var.ms08c_cloud_test_verified_by))`)
	mustContain(t, "ms08c_cloud_test_parts", vParts, `default     = ""`, `!can(regex("[\r\n]", var.ms08c_cloud_test_parts))`)

	run := read(t, "infra/terraform/run.tf")
	mig := block(t, run, `resource "google_cloud_run_v2_job" "migrate"`)
	if n := strings.Count(mig, "for_each = var.ms08c_cloud_test ? [1] : []"); n != 3 {
		t.Errorf("migrate job: %d ms08c_cloud_test env blocks, want 3", n)
	}
	vm := read(t, "infra/terraform/vm.tf")
	for name, body := range map[string]string{
		"approval": read(t, "infra/terraform/approval.tf"),
		"mcp":      block(t, run, `resource "google_cloud_run_v2_service" "mcp"`),
		"worker":   vm,
		"ops":      read(t, "infra/terraform/ops.tf"),
	} {
		if strings.Contains(body, "MS08C_CLOUD_TEST") || strings.Contains(body, "ms08c_cloud_test") {
			t.Errorf("%s carries ms08c_cloud_test flag", name)
		}
	}

	raw056 := read(t, "migrations/056_ms08c_cloud_test.sql")
	mustContain(t, "056 subject", raw056, "Cloud test: inline photo and PDF, please ignore")
	mustNotContain(t, "056 subject", raw056, "Test from the owner's assistant: inline photo and PDF, please ignore")
	code056 := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(raw056, "")
	var locks []int
	for _, k := range []string{"t422u_preapprove'", "t422u_rearm'", "t422u_email_retry'", "t422u_email_retry2'", "t422u_email_test3'", "ms08c_test'", "ms08c_cloud_test'"} {
		locks = append(locks, strings.Index(code056, "hashtextextended('outbox."+k))
	}
	if !sort.IntsAreSorted(locks) || locks[0] < 0 {
		t.Errorf("056 advisory lock order: %v", locks)
	}
}
