package fit

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// SA-RPT-36: the deploy gate. Image-only plans auto-apply; everything else needs
// a named, hashed plan; the worker release is a separate explicit step.

func runScriptTest(t *testing.T, name string) {
	t.Helper()
	r := root(t)
	cmd := exec.Command("bash", filepath.Join(r, "scripts", name))
	cmd.Dir = r
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s failed: %v\n%s", name, err, out.String())
	}
	reportCI(name + ": PASS")
}

// AC1, AC2, AC5: fixtures for the image-only checker (incident plans fail).
func TestImageOnlyCheckScript(t *testing.T) { runScriptTest(t, "check-plan-image-only_test.sh") }

// AC3, AC6: the pure gate logic.
func TestDeployGateScript(t *testing.T) { runScriptTest(t, "deploy_gate_test.sh") }

// AC3, AC4(a), AC5: every plan deploy.sh applies, in both modes, is checked.
func TestDeployRunsEveryCheckerOnEveryPlan(t *testing.T) {
	sh := read(t, "scripts/deploy.sh")
	if strings.Contains(sh, "--allow") {
		t.Error("deploy.sh must never pass --allow to a plan checker")
	}

	// Normal mode: checked_plan runs scheduler + safety, checked_apply then runs
	// the image-only gate before apply. Registry, migrate-target and main applies
	// all go through checked_apply (tf_apply wraps it).
	cp := block(t, sh, "checked_plan()")
	mustContain(t, "checked_plan", cp, `scripts/check-scheduler-plan.sh "${plan}.json"`, `scripts/check-plan-safety.sh "${plan}.json"`)
	mustContain(t, "require_image_only", block(t, sh, "require_image_only()"), `scripts/check-plan-image-only.sh "${plan}.json"`)
	ca := block(t, sh, "checked_apply()")
	iCP, iIO, iApply := strings.Index(ca, "checked_plan"), strings.Index(ca, "require_image_only"), strings.Index(ca, "terraform -chdir=infra/terraform apply")
	if iCP < 0 || iIO < 0 || iApply < 0 || !(iCP < iIO && iIO < iApply) {
		t.Errorf("checked_apply must run checked_plan, then require_image_only, then apply (got %d, %d, %d)", iCP, iIO, iApply)
	}
	mustContain(t, "tf_apply", block(t, sh, "tf_apply()"), "checked_apply")
	// The migrate-target and registry applies are reached through the gate; the
	// only other apply is the approved plan, which never replans.
	mustContain(t, "deploy.sh", sh, `tf_apply "${extra[@]}" -target=google_cloud_run_v2_job.migrate`, "-target=google_artifact_registry_repository.repo")
	if n := strings.Count(sh, "\n  tf_apply \"${extra[@]}\"\n"); n != 1 {
		t.Errorf("deploy.sh main apply via tf_apply appears %d times, want 1", n)
	}

	// Approved mode: hash verified, both checkers, apply that file, exit; none of
	// build, push, migrate execute, worker publish or activation.
	ap := block(t, sh, "run_approved_plan()")
	mustContain(t, "run_approved_plan", ap,
		"validate_approved_inputs", "verify_plan_sha256", `gs://${TF_STATE_BUCKET}/approved-plans/${APPROVED_PLAN_NAME}`,
		`scripts/check-scheduler-plan.sh "${plan}.json"`, `scripts/check-plan-safety.sh "${plan}.json"`,
		`terraform -chdir=infra/terraform apply -input=false "${plan}"`, "exit 0")
	mustNotContain(t, "run_approved_plan", ap, "terraform -chdir=infra/terraform plan", "docker ", "publish_worker_binary", "activate_worker_release", "jobs execute", "--allow")
	iShaCheck, iShow, iAp := strings.Index(ap, "verify_plan_sha256"), strings.Index(ap, "show -json"), strings.Index(ap, "apply -input=false")
	if !(iShaCheck < iShow && iShow < iAp) {
		t.Error("approved mode must verify the hash before show -json, and show before apply")
	}
	// The mode switch precedes every build step.
	iMode := strings.Index(sh, `if [[ "${GATE_MODE}" == "approved" ]]; then`)
	iBuild := strings.Index(sh, "docker build")
	iPub := strings.Index(sh, "\npublish_worker_binary\n")
	if iMode < 0 || iBuild < 0 || iPub < 0 || iMode > iBuild || iMode > iPub {
		t.Errorf("approved mode must be dispatched before docker build and publish_worker_binary (%d, %d, %d)", iMode, iBuild, iPub)
	}
	// Inputs reach the script through env, not interpolated into a shell line.
	wf := read(t, "github-workflows/deploy.yml")
	mustContain(t, "deploy.yml", wf,
		"approved_plan_name:", "approved_plan_sha256:", "activate_worker_release_version:",
		"APPROVED_PLAN_NAME: ${{ inputs.approved_plan_name }}",
		"APPROVED_PLAN_SHA256: ${{ inputs.approved_plan_sha256 }}",
		"ACTIVATE_WORKER_RELEASE_VERSION: ${{ inputs.activate_worker_release_version }}")
	mustNotContain(t, "deploy.yml", wf, "run: bash scripts/deploy.sh ${{")
	ci := read(t, "github-workflows/ci.yml")
	mustContain(t, "ci.yml", ci, "scripts/deploy_gate.sh", "scripts/deploy_gate_test.sh", "scripts/check-plan-image-only.sh", "scripts/check-plan-image-only_test.sh")
}

// AC6: the worker release is never activated unconditionally.
func TestDeployActivatesWorkerOnlyOnExplicitVersion(t *testing.T) {
	sh := read(t, "scripts/deploy.sh")
	def := "activate_worker_release() {"
	body := block(t, sh, "activate_worker_release()")
	rest := strings.Replace(sh, def+body+"}", "", 1)
	calls := regexp.MustCompile(`(?m)^(.*)\bactivate_worker_release\b(.*)$`).FindAllStringSubmatchIndex(rest, -1)
	n := 0
	for _, c := range calls {
		line := rest[c[0]:c[1]]
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		n++
		if strings.TrimSpace(line) != "activate_worker_release" {
			continue
		}
		pre := rest[:c[0]]
		j := strings.LastIndex(pre, "should_activate_worker")
		if j < 0 || strings.Contains(pre[j:], "\nfi\n") || strings.Contains(pre[j:], "else") {
			t.Errorf("activate_worker_release call is not directly under `if should_activate_worker`: %q", line)
		}
	}
	if n != 1 {
		t.Errorf("deploy.sh calls activate_worker_release %d times, want exactly 1 (guarded)", n)
	}
	mustContain(t, "deploy.sh", sh,
		`should_activate_worker "${ACTIVATE_WORKER_RELEASE_VERSION}" "${RELEASE_VERSION}"`,
		"uploaded, NOT activated (activate_worker_release_version not set to it)")
}

// AC4(b): the migrate job depends on its own accessors only, and the bindings
// moved without being destroyed.
func TestMigrateJobDoesNotDependOnAllAccessors(t *testing.T) {
	tf := tfFiles(t)
	run := tf["run.tf"]
	i := strings.Index(run, `resource "google_cloud_run_v2_job" "migrate"`)
	if i < 0 {
		t.Fatal("migrate job not found")
	}
	job := run[i:]
	if j := strings.Index(job[1:], "\nresource "); j >= 0 {
		job = job[:j+1]
	}
	k := strings.Index(job, "depends_on")
	if k < 0 {
		t.Fatal("migrate job has no depends_on")
	}
	dep := job[k:]
	mustNotContain(t, "migrate depends_on", dep, "google_secret_manager_secret_iam_member.accessor")
	mustContain(t, "migrate depends_on", dep, "google_secret_manager_secret_iam_member.migrate_accessor")

	sec := tf["secrets.tf"]
	res := norm(block(t, sec, `resource "google_secret_manager_secret_iam_member" "migrate_accessor"`))
	mustContain(t, "migrate_accessor", res, "for_each = local.migrate_accessors", `role = "roles/secretmanager.secretAccessor"`)
	// Only the migrator account is named in the migrate-only set, and the keys
	// left the shared set.
	ma := sec[strings.Index(sec, "migrate_accessors = merge("):strings.Index(sec, "secret_accessors = merge(")]
	if n := strings.Count(ma, "google_service_account.migrator.email"); n != 2 {
		t.Errorf("migrate_accessors names the migrator %d times, want 2", n)
	}
	mustNotContain(t, "migrate_accessors", ma, "google_service_account.mcp", "google_service_account.bridge", "google_service_account.housekeeping")
	sa := sec[strings.Index(sec, "secret_accessors = merge("):strings.Index(sec, `resource "google_secret_manager_secret_iam_member" "accessor"`)]
	mustNotContain(t, "secret_accessors", sa, "migrator_db", "migrator_bootstrap", "google_service_account.migrator")

	mv := read(t, "infra/terraform/moved.tf")
	for _, key := range []string{"migrator_db", "migrator_bootstrap"} {
		mustContain(t, "moved.tf", mv,
			`from = google_secret_manager_secret_iam_member.accessor["`+key+`"]`,
			`to   = google_secret_manager_secret_iam_member.migrate_accessor["`+key+`"]`)
	}
}
