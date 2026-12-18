package fit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Brief 07: budget, kill switch and alerts. Owner decision: GBP 20 is guidance,
// GBP 35 is a REAL hard cap (soft-stop actions, no billing unlink).

func tfBlock(t *testing.T, src, header string) string {
	t.Helper()
	i := strings.Index(src, header)
	if i < 0 {
		t.Fatalf("billing.tf has no %s", header)
	}
	rest := src[i+len(header):]
	if j := strings.Index(rest, "\nresource \""); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

func TestBillingDefaultsAreTheOwnerDecision(t *testing.T) {
	vars := read(t, "infra/terraform/variables.tf")
	for name, want := range map[string]string{
		"manage_billing_cap":        "false",
		"billing_cap_action":        "\"stop_spend\"",
		"billing_cap_dry_run":       "false",
		"billing_cap_hard_stop_gbp": "35",
	} {
		m := regexp.MustCompile(`(?s)variable "` + name + `" \{.*?default\s*=\s*(\S+)`).FindStringSubmatch(vars)
		if m == nil || m[1] != want {
			t.Errorf("variable %s default = %v, want %s", name, m, want)
		}
	}
	varsNorm := norm(vars)
	if strings.Contains(varsNorm, `variable "billing_cap_action"`) && strings.Contains(block(t, vars, `variable "billing_cap_action"`), `default     = "unlink"`) {
		t.Error("billing_cap_action default must not be unlink")
	}
	mustContain(t, "billing_cap_action", norm(block(t, vars, `variable "billing_cap_action"`)), `default = "stop_spend"`, `"unlink"`, `"alert_only"`)
	b := read(t, "infra/terraform/billing.tf")
	mustContain(t, "derived enabled", b, `billing_cap_enabled         = var.billing_cap_action != "alert_only"`)
	mustContain(t, "derived unlink", b, `billing_cap_disable_billing = var.billing_cap_action == "unlink"`)
	mustContain(t, "source bucket PAP", b, `public_access_prevention    = "enforced"`, "uniform_bucket_level_access = true")
	mustContain(t, "archive", b, `data "archive_file" "billing_cap"`, "precondition")
}

func TestBillingResourcesCannotBeDestroyed(t *testing.T) {
	src := read(t, "infra/terraform/billing.tf")
	for _, h := range []string{
		`resource "google_billing_budget" "cap" {`,
		`resource "google_pubsub_topic" "billing_cap" {`,
		`resource "google_cloudfunctions2_function" "billing_cap" {`,
		`resource "google_service_account" "billing_cap" {`,
	} {
		mustContain(t, h, tfBlock(t, src, h), "prevent_destroy = true")
	}
}

func TestLiveBudgetIsRepresentedExactly(t *testing.T) {
	src := read(t, "infra/terraform/billing.tf")
	b := tfBlock(t, src, `resource "google_billing_budget" "cap" {`)
	mustContain(t, "budget", b, `"INCLUDE_ALL_CREDITS"`, `"GBP"`, "var.billing_cap_hard_stop_gbp", "threshold_percent = 1.0", "threshold_rules.value / var.billing_cap_hard_stop_gbp", "google_pubsub_topic.billing_cap[0].id")
	mustNotContain(t, "budget", b, "EXCLUDE_ALL_CREDITS")
	mustContain(t, "billing.tf", src, "cap_alert_gbp = [10, 15, 18, 20]")
	mustContain(t, "variables.tf", read(t, "infra/terraform/variables.tf"), "00000000-0000-0000-0000-000000000000")
}

func TestBillingIAMIsScopedAndNeedsNoActAs(t *testing.T) {
	src := read(t, "infra/terraform/billing.tf")
	mustContain(t, "billing.tf", src, "google_compute_instance_iam_member", "google_cloud_run_v2_service_iam_member\" \"billing_cap_mcp\"", "resource.name ==")
	// No project-wide stop or Cloud Run permission, and no actAs for the function.
	for _, bad := range []string{"run.services.update", "run.services.list", "compute.instances.list", "roles/run.admin", "roles/compute.instanceAdmin", "cloudscheduler.jobs.list"} {
		mustNotContain(t, "billing.tf", src, bad)
	}
	mustNotContain(t, "billing.tf", strings.ReplaceAll(src, "billing_cap_gcf_user", ""), "serviceAccountUser\"\n  member   = \"serviceAccount:${google_service_account.billing_cap[0].email}\"")
	vm := tfBlock(t, src, `resource "google_project_iam_custom_role" "billing_cap_vm" {`)
	mustContain(t, "vm role", vm, "compute.instances.stop")
}

func TestKillSwitchCodeShape(t *testing.T) {
	act := read(t, "infra/billingcap/act.go")
	dec := read(t, "infra/billingcap/decide.go")
	// VM first, then MCP, then schedulers.
	i, j, k := strings.Index(act, `{"stop_vm"`), strings.Index(act, `{"mcp_offline"`), strings.Index(act, `{"pause_schedulers"`)
	if !(i >= 0 && i < j && j < k) {
		t.Fatalf("steps are not ordered VM, MCP, schedulers (%d %d %d)", i, j, k)
	}
	mustContain(t, "act.go", act, "errors.Join", "allUsers")
	// The comment explains the 100 trap; the code must not send it.
	for _, bad := range []string{`"maxInstanceCount":0`, "template.scaling.maxInstanceCount"} {
		mustNotContain(t, "act.go", act, bad)
	}
	mustContain(t, "decide.go", dec, "HardStopGBP", "n.CostAmount < stop", "ActionAlertOnly")
	mustContain(t, "act.go", act, `envBool(getenv("BILLING_CAP_ENABLED"))`, "DryRun")
}

func TestDeployCarriesBillingFlagsAndPreChecks(t *testing.T) {
	sh := read(t, "scripts/deploy.sh")
	mustContain(t, "deploy.sh", sh, `MANAGE_BILLING_CAP="${MANAGE_BILLING_CAP:-false}"`, `BILLING_CAP_ACTION="${BILLING_CAP_ACTION:-stop_spend}"`, `-var="manage_billing_cap=${MANAGE_BILLING_CAP}"`, `-var="billing_cap_action=${BILLING_CAP_ACTION}"`, "google_billing_budget.cap")
	wf := read(t, "github-workflows/deploy.yml")
	mustContain(t, "deploy.yml", wf, "vars.MANAGE_BILLING_CAP || 'false'", "vars.BILLING_CAP_ACTION || 'stop_spend'", "MANAGE_BILLING_CAP", "override_spend_cap", "TERMINATED|STOPPING", "allUsers")
	vm := read(t, "infra/terraform/vm.tf")
	mustContain(t, "vm.tf", vm, "ignore_changes = [desired_status")
	mustNotContain(t, "vm.tf", vm, `desired_status = "RUNNING"`, `desired_status  = "RUNNING"`)
}

func TestFreeHealthAlertsExist(t *testing.T) {
	a := read(t, "infra/terraform/alerts.tf")
	mustContain(t, "alerts.tf", a,
		"condition_absent", "compute.googleapis.com/instance/uptime", `duration = "600s"`,
		"agent.googleapis.com/memory/percent_used",
		"google_logging_metric\" \"bridge_access_config_changes", "google_logging_metric\" \"firewall_changes")
}

func TestOneYearCommitmentIsNeverCreated(t *testing.T) {
	for name, src := range tfFiles(t) {
		mustNotContain(t, name, src, "google_compute_region_commitment", "google_compute_commitment")
	}
}

func TestRepoADRsKeepSupersededCopies(t *testing.T) {
	mustContain(t, "ADR-0001", read(t, "docs/adr/ADR-0001-stage-bridge-to-fit-monthly-cap.md"), "Status: superseded by ADR-0005")
	mustContain(t, "ADR-0003", read(t, "docs/adr/ADR-0003-cloud-run-job-cadence.md"), "Status: superseded by ADR-0005")
	mustContain(t, "ADR-0005", read(t, "docs/adr/ADR-0005-option-c-always-on-worker.md"), "Status: accepted")
	mustContain(t, "ADR-0006", read(t, "docs/adr/ADR-0006-sync-now-postgres-notify.md"), "Status: accepted")
}

func TestKillSwitchDocsStateTheOwnerRules(t *testing.T) {
	rb := read(t, "docs/runbooks/billing-disabled.md")
	mustContain(t, "runbook", rb, "GBP 20 a month is guidance", "GBP 10, 15, 18 and 20", "GBP 35", "real, not alert-only", "keep billing after a trip", "14 days", "30 days", "prevent_destroy", "opt-in")
	mustContain(t, "AGENTS.md", read(t, "AGENTS.md"), "billing_cap_action", "manage_billing_cap")
}

// SA-408: one invoker address (moved from the PR #13 one), no projectManager,
// no leftover billing_cap_invoker.tf.
func TestBillingInvokerMovedAndNoProjectManager(t *testing.T) {
	if _, err := os.Stat(filepath.Join(root(t), "infra/terraform/billing_cap_invoker.tf")); err == nil {
		t.Error("billing_cap_invoker.tf must be deleted (moved to billing.tf)")
	}
	mv := read(t, "infra/terraform/moved.tf")
	mustContain(t, "moved.tf", mv,
		"google_cloud_run_v2_service_iam_member.billing_cap_trigger[0]",
		"google_cloud_run_v2_service_iam_member.billing_cap_invoker[0]")
	for name, src := range tfFiles(t) {
		mustNotContain(t, name, src, "billing.projectManager")
	}
	mustContain(t, "runbook", read(t, "docs/runbooks/billing-disabled.md"), "remove-iam-policy-binding", "roles/billing.projectManager")
}

func TestObserverAbsenceAlertExists(t *testing.T) {
	a := read(t, "infra/terraform/audit.tf")
	mustContain(t, "audit.tf", a, `resource "google_logging_metric" "housekeeping_observe_ok"`, `"housekeeping observe ok"`, `resource.type="cloud_run_job"`,
		`resource "google_logging_metric" "housekeeping_observe_ran"`, `"housekeeping observe ran"`,
		`resource "google_monitoring_alert_policy" "housekeeping_observe_absent"`, "condition_absent", `duration = "10800s"`, "var.manage_alerts ? 1 : 0")
	// 22b: the absence policy keys only on the _ran heartbeat. The _ok metric
	// and the exact _ran filter (jsonPayload.msg) stay as 22a left them.
	ran := block(t, a, `resource "google_logging_metric" "housekeeping_observe_ran"`)
	mustContain(t, "ran metric", ran, `name        = "housekeeping_observe_ran"`, `resource.type="cloud_run_job"`,
		`resource.labels.job_name="housekeeping-observe"`, `jsonPayload.msg="housekeeping observe ran"`)
	policy := block(t, a, `resource "google_monitoring_alert_policy" "housekeeping_observe_absent"`)
	mustContain(t, "absent policy", policy, "logging.googleapis.com/user/housekeeping_observe_ran",
		`No 'housekeeping observe ran' heartbeat for 3 hours`, `notification_prompts = ["OPENED"]`)
	mustNotContain(t, "absent policy", policy, "user/housekeeping_observe_ok")
}

// SA-408 / P5-1: the Cloud Run step must never patch scaling.
func TestKillSwitchNeverPatchesCloudRunScaling(t *testing.T) {
	src := read(t, "infra/billingcap/act.go")
	mustNotContain(t, "act.go", src, "maxInstanceCount", "manualInstanceCount")
}

// act.go reads the project from GOOGLE_CLOUD_PROJECT or GCP_PROJECT and the
// Cloud Functions gen2 Go runtime sets neither, so billing.tf must set it.
// Without it every stop-spend run fails with "billing-cap project is empty".
func TestBillingCapFunctionSetsProjectEnv(t *testing.T) {
	src := read(t, "infra/terraform/billing.tf")
	mustContain(t, "billing.tf", src, "GOOGLE_CLOUD_PROJECT       = var.project_id")
}

// Cloud Run job deletion protection is explicit on every job Terraform keeps.
func TestCloudRunJobsDeletionProtectionExplicit(t *testing.T) {
	for _, f := range []string{"infra/terraform/run.tf", "infra/terraform/housekeeping.tf", "infra/terraform/ops.tf"} {
		src := read(t, f)
		jobs := strings.Count(src, `resource "google_cloud_run_v2_job"`)
		if n := strings.Count(src, "deletion_protection = true"); n != jobs {
			t.Errorf("%s: %d jobs but %d explicit deletion_protection = true", f, jobs, n)
		}
	}
}

// The Ops Agent install must not stop at a dpkg conffile prompt.
func TestStartupOpsAgentInstallNonInteractive(t *testing.T) {
	s := read(t, "infra/vm/startup.sh.tftpl")
	mustContain(t, "startup", s, "--force-confold", "--force-confdef", "DEBIAN_FRONTEND=noninteractive bash \"$tmp/add-ops-agent-repo.sh\"")
}

// SA-430: an instance's IAM policy is deleted with the instance. These members
// are keyed by instance name, so Terraform sees no change when the VM is
// replaced and the binding silently disappears (the kill switch could then not
// stop the VM). Every instance-scoped or IAP-tunnel IAM resource must be
// re-created whenever the instance is replaced.
func TestInstanceScopedIAMIsRecreatedWithTheInstance(t *testing.T) {
	re := regexp.MustCompile(`resource "(google_(?:compute_instance|iap_tunnel_instance)_iam_[a-z_]+)" "([^"]+)"`)
	found := 0
	for name, src := range tfFiles(t) {
		for _, m := range re.FindAllStringSubmatch(src, -1) {
			found++
			b := block(t, src, m[0])
			lc := regexp.MustCompile(`(?s)lifecycle\s*\{[^{}]*replace_triggered_by\s*=\s*\[[^\]]*google_compute_instance\.bridge\.id[^\]]*\]`)
			if !lc.MatchString(b) {
				t.Errorf("%s: %s.%s must have lifecycle { replace_triggered_by = [google_compute_instance.bridge.id] } (SA-430)", name, m[1], m[2])
			}
		}
	}
	if found < 3 {
		t.Errorf("found %d instance-scoped IAM resources, want at least 3 (billing_cap_vm, operator_os_login, operator_tunnel)", found)
	}
}
