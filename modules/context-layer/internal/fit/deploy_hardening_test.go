package fit

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// SA-RPT-20261124-19 (WIF/Deploy review): H1, M1, L1, L2, L3 prerequisites, L4, M3.

type workflow struct {
	On          map[string]any `yaml:"on"`
	Permissions map[string]any `yaml:"permissions"`
	Jobs        map[string]struct {
		Permissions map[string]any `yaml:"permissions"`
		Uses        string         `yaml:"uses"`
		Steps       []struct {
			Uses string         `yaml:"uses"`
			With map[string]any `yaml:"with"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

func loadWorkflow(t *testing.T, rel string) workflow {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root(t), rel))
	if err != nil {
		t.Fatal(err)
	}
	var wf workflow
	if err := yaml.Unmarshal(b, &wf); err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	return wf
}

// M1 (SA-20261124-192): a merge to main never deploys. deploy.yml has exactly
// one trigger, workflow_dispatch. It is also not callable as a reusable
// workflow and calls none, so the OIDC workflow_ref that H1 pins identifies the
// jobs that run (job_workflow_ref equals workflow_ref).
func TestDeployWorkflowIsDispatchOnly(t *testing.T) {
	wf := loadWorkflow(t, "github-workflows/deploy.yml")
	if len(wf.On) != 1 {
		t.Errorf("deploy.yml triggers = %v, want only workflow_dispatch", keys(wf.On))
	}
	if _, ok := wf.On["workflow_dispatch"]; !ok {
		t.Error("deploy.yml has no workflow_dispatch trigger")
	}
	for _, bad := range []string{"push", "pull_request", "pull_request_target", "workflow_call", "workflow_run", "schedule", "repository_dispatch"} {
		if _, ok := wf.On[bad]; ok {
			t.Errorf("deploy.yml must not trigger on %s", bad)
		}
	}
	for name, job := range wf.Jobs {
		if job.Uses != "" {
			t.Errorf("deploy.yml job %s calls a reusable workflow (%s); H1 pins workflow_ref to deploy.yml itself", name, job.Uses)
		}
		for _, s := range job.Steps {
			if strings.HasPrefix(s.Uses, "./") {
				t.Errorf("deploy.yml job %s uses a local action %s", name, s.Uses)
			}
		}
	}
	// The workflow-side branch guard stays as a second layer behind WIF.
	mustContain(t, "deploy.yml", read(t, "github-workflows/deploy.yml"), "if: github.ref == 'refs/heads/main'")
}

// L1 + L4: only the deploy job can mint an OIDC token, and no checkout keeps
// the GITHUB_TOKEN in .git/config.
func TestDeployWorkflowOIDCScopedToDeployJob(t *testing.T) {
	wf := loadWorkflow(t, "github-workflows/deploy.yml")
	if v, ok := wf.Permissions["id-token"]; ok {
		t.Errorf("deploy.yml grants id-token: %v at workflow level; grant it on the deploy job only", v)
	}
	if v := wf.Permissions["contents"]; v != "read" {
		t.Errorf("deploy.yml workflow-level contents = %v, want read", v)
	}
	if len(wf.Permissions) != 1 {
		t.Errorf("deploy.yml workflow-level permissions = %v, want only contents: read", wf.Permissions)
	}
	for name, job := range wf.Jobs {
		idt := job.Permissions["id-token"]
		if name == "deploy" {
			if idt != "write" {
				t.Errorf("deploy job id-token = %v, want write", idt)
			}
			for k, v := range job.Permissions {
				if k != "id-token" && v != "read" {
					t.Errorf("deploy job permission %s = %v, want read", k, v)
				}
			}
		} else if idt != nil {
			t.Errorf("job %s has id-token: %v; only the deploy job may", name, idt)
		}
		for _, s := range job.Steps {
			if strings.HasPrefix(s.Uses, "actions/checkout@") {
				if v, ok := s.With["persist-credentials"]; !ok || v != false {
					t.Errorf("job %s: actions/checkout must set persist-credentials: false (got %v)", name, v)
				}
			}
		}
	}
	if _, ok := wf.Jobs["deploy"]; !ok {
		t.Fatal("deploy.yml has no deploy job")
	}
}

// H1 (SA-20261124-191): the WIF provider trusts deploy.yml on main, dispatched
// by hand, in this repository by immutable ID, and the deployer binding is on
// the repository ID. Nothing relies on the unenforced environment claim, and
// the provider stays disabled in code until step 10.
func TestWIFProviderIsPinnedToDeployWorkflowOnMain(t *testing.T) {
	src := read(t, "infra/bootstrap/main.tf")
	prov := norm(block(t, src, `resource "google_iam_workload_identity_pool_provider" "github"`))
	mustContain(t, "WIF provider", prov,
		`assertion.repository_id == \"${var.github_repository_id}\"`,
		`assertion.repository_owner_id == \"${var.github_repository_owner_id}\"`,
		`assertion.ref == \"refs/heads/main\"`,
		`assertion.event_name == \"workflow_dispatch\"`,
		`assertion.workflow_ref == \"${var.github_repo}/.github/workflows/deploy.yml@refs/heads/main\"`,
		`"attribute.repository_id" = "assertion.repository_id"`,
		`join(" && ", [`,
		"disabled = var.wif_provider_disabled",
	)
	mustNotContain(t, "WIF provider", prov, "assertion.environment", " || ")
	bind := norm(block(t, src, `resource "google_service_account_iam_member" "deployer_wif"`))
	mustContain(t, "deployer_wif", bind, "/attribute.repository_id/${var.github_repository_id}")
	mustNotContain(t, "deployer_wif", bind, "/attribute.repository/")
	mustContain(t, "github_repository_id", norm(block(t, src, `variable "github_repository_id"`)), `default = "0000000000"`)
	mustContain(t, "github_repository_owner_id", norm(block(t, src, `variable "github_repository_owner_id"`)), `default = "00000000"`)
	mustContain(t, "github_repo", norm(block(t, src, `variable "github_repo"`)), `default = "example-org/ai-context-layer"`)
	mustContain(t, "wif_provider_disabled", norm(block(t, src, `variable "wif_provider_disabled"`)), "default = true")
	// The docs must not claim an environment pin again.
	mustNotContain(t, "docs/SETUP.md", read(t, "docs/SETUP.md"), "and the environment is `production`")
}

// L4: the auth action's credential file never enters the build context.
func TestDockerignoreExcludesGHACredentials(t *testing.T) {
	mustContain(t, ".dockerignore", read(t, ".dockerignore"), "gha-creds-*.json")
}

// L2: base images by digest, deploys by digest, Dependabot keeps them current.
func TestImagesArePinnedByDigest(t *testing.T) {
	from := regexp.MustCompile(`(?m)^FROM\s+(\S+)`)
	ms := from.FindAllStringSubmatch(read(t, "Dockerfile"), -1)
	if len(ms) == 0 {
		t.Fatal("Dockerfile has no FROM")
	}
	for _, m := range ms {
		if !regexp.MustCompile(`@sha256:[0-9a-f]{64}$`).MatchString(m[1]) {
			t.Errorf("Dockerfile FROM %s is not pinned by digest", m[1])
		}
	}
	sh := read(t, "scripts/deploy.sh")
	mustContain(t, "deploy.sh", sh, `--format='value(image_summary.digest)'`, `^sha256:[0-9a-f]{64}$`, `IMAGE="${IMAGE%:*}@${digest}"`)
	if strings.Index(sh, `IMAGE="${IMAGE%:*}@${digest}"`) > strings.Index(sh, `tf_apply "${extra[@]}"`) {
		t.Error("deploy.sh must switch IMAGE to the digest before the main apply")
	}
	dep := read(t, ".github/dependabot.yml")
	mustContain(t, "dependabot", dep, "package-ecosystem: docker", "package-ecosystem: gomod", "/infra/billingcap")
}

// M3 (SA-20261124-194): the generic plan-safety check passes its fixtures, and
// every plan deploy.sh may apply is checked by it, never with --allow.
func TestPlanSafetyCheckScript(t *testing.T) {
	r := root(t)
	cmd := exec.Command("bash", filepath.Join(r, "scripts", "check-plan-safety_test.sh"))
	cmd.Dir = r
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("check-plan-safety_test.sh failed: %v\n%s", err, out.String())
	}
	reportCI("check-plan-safety_test.sh: PASS")

	sh := read(t, "scripts/deploy.sh")
	cp := block(t, sh, "checked_plan()")
	for _, want := range []string{`terraform -chdir=infra/terraform show -json "${plan}" > "${plan}.json"`, `scripts/check-scheduler-plan.sh "${plan}.json"`, `scripts/check-plan-safety.sh "${plan}.json"`} {
		if !strings.Contains(cp, want) {
			t.Errorf("deploy.sh checked_plan is missing %s", want)
		}
	}
	if strings.Contains(sh, "--allow") {
		t.Error("deploy.sh must never pass --allow to a plan checker")
	}
	ca := block(t, sh, "checked_apply()")
	if strings.Index(ca, "checked_plan") < 0 || strings.Index(ca, "checked_plan") > strings.Index(ca, "terraform -chdir=infra/terraform apply") {
		t.Error("deploy.sh checked_apply must run checked_plan before apply")
	}
	mustContain(t, "docs/RUNBOOK.md", read(t, "docs/RUNBOOK.md"), "scripts/check-plan-safety.sh <file>.json")
}

func keys(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
