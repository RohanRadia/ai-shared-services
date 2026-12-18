package fit

import (
	"strings"
	"testing"
)

// Step 10 (Deploy run 45467801696) plus SA-RPT-62: in steady mode deploy.sh
// first checks that the untargeted remaining plan is image-only, then points
// only the migrate job at the new image (targeted apply), runs it with --wait
// and fails the deploy if it fails, and only then runs the full apply that
// rolls context-mcp. Order: full-plan image-only preflight < targeted migrate
// apply < jobs execute --wait < full apply < activate_worker_release.
func TestDeployMigratesBeforeServiceUpdate(t *testing.T) {
	sh := read(t, "scripts/deploy.sh")
	steady := sh[strings.Index(sh, `if [[ "${mode}" == "steady" ]]; then`):]
	steady = steady[:strings.Index(steady, "\nelse\n")]
	steps := []string{
		`require_upcoming_apply_image_only "${extra[@]}"` + "\n",
		`tf_apply "${extra[@]}" -target=google_cloud_run_v2_job.migrate` + "\n",
		"if ! gcloud run jobs execute migrate",
		"--wait; then",
		"exit 1",
		`tf_apply "${extra[@]}"` + "\n",
		"activate_worker_release",
	}
	at := 0
	for _, s := range steps {
		i := strings.Index(steady[at:], s)
		if i < 0 {
			t.Fatalf("steady deploy missing %q after offset %d (order: full-plan image-only preflight, migrate job apply, execute --wait, fail, full apply, activate)", s, at)
		}
		at += i + len(s)
	}
	if strings.Count(steady, "gcloud run jobs execute migrate") != 1 {
		t.Error("steady deploy must execute migrate exactly once, before the full apply")
	}
	if strings.Count(steady, `tf_apply "${extra[@]}"`+"\n") != 1 {
		t.Error("steady deploy must have exactly one full (untargeted) apply")
	}
}

// SA-RPT-62: the preflight helper plans without -target, runs image-only, and
// does not apply. A non-image remaining plan must fail before the migrate
// target is applied.
func TestDeployPreflightsFullPlanImageOnlyBeforeMigrate(t *testing.T) {
	sh := read(t, "scripts/deploy.sh")
	fn := block(t, sh, "require_upcoming_apply_image_only()")
	mustContain(t, "preflight", fn,
		`checked_plan "${plan}"`,
		`require_image_only "${plan}"`,
		`remove_plan "${plan}"`,
		`-var="container_image=${IMAGE}"`,
	)
	mustNotContain(t, "preflight", fn, "-target=", "terraform -chdir=infra/terraform apply")
	steady := sh[strings.Index(sh, `if [[ "${mode}" == "steady" ]]; then`):]
	steady = steady[:strings.Index(steady, "\nelse\n")]
	pre := strings.Index(steady, `require_upcoming_apply_image_only "${extra[@]}"`)
	mig := strings.Index(steady, `tf_apply "${extra[@]}" -target=google_cloud_run_v2_job.migrate`)
	if pre < 0 || mig < 0 || pre > mig {
		t.Fatalf("steady deploy must run require_upcoming_apply_image_only before the migrate target (pre=%d mig=%d)", pre, mig)
	}
}
