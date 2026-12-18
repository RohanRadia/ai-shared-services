package fit

import (
	"regexp"
	"strings"
	"testing"
)

// R57-F1 (Security Reviewer SA-RPT-37): the Deploy service account must not be able to
// create or overwrite the approved-plans/ objects that scripts/deploy.sh reads.
// Its storage.admin is conditional (everything but that prefix) and it holds
// only objectViewer on the prefix. Only the owner writes approved plans.
func TestDeployerCannotWriteApprovedPlans(t *testing.T) {
	src := read(t, "infra/bootstrap/main.tf")

	// 1. Not in the unconditional project role list.
	m := regexp.MustCompile(`(?s)deployer_roles\s*=\s*\[(.*?)\n  \]`).FindStringSubmatch(src)
	if m == nil {
		t.Fatal("no local.deployer_roles list")
	}
	list := regexp.MustCompile(`(?m)^\s*#.*$`).ReplaceAllString(m[1], "")
	if strings.Contains(list, "roles/storage.") {
		t.Error("deployer_roles holds an unconditional storage role (R57-F1)")
	}

	// 2. Conditional storage.admin excluding only the approved-plans prefix.
	admin := norm(block(t, src, `resource "google_project_iam_member" "deployer_storage_admin_except_approved_plans"`))
	mustContain(t, "conditional storage.admin", admin,
		`role = "roles/storage.admin"`,
		"google_service_account.deployer.email",
		"condition {",
		`!resource.name.startsWith(`,
		`/objects/approved-plans/`,
		"google_storage_bucket.tfstate.name",
		"R57-F1")

	// 3. Bucket-level objectViewer on the prefix only.
	view := norm(block(t, src, `resource "google_storage_bucket_iam_member" "deployer_approved_plans_viewer"`))
	mustContain(t, "objectViewer", view,
		"bucket = google_storage_bucket.tfstate.name",
		`role = "roles/storage.objectViewer"`,
		"google_service_account.deployer.email",
		"condition {",
		`expression = "resource.name.startsWith(`,
		`/objects/approved-plans/`)
	mustNotContain(t, "objectViewer", view, `!resource.name`)

	// 4. Every storage role binding in bootstrap is one of those two conditional
	// blocks; nothing else grants one unconditionally.
	for _, kind := range []string{"google_project_iam_member", "google_project_iam_binding", "google_storage_bucket_iam_member", "google_storage_bucket_iam_binding", "google_project_iam_policy"} {
		re := regexp.MustCompile(`resource "` + kind + `" "([^"]+)"`)
		for _, r := range re.FindAllStringSubmatch(src, -1) {
			b := block(t, src, `resource "`+kind+`" "`+r[1]+`"`)
			if strings.Contains(b, "roles/storage.") && !strings.Contains(b, "condition {") {
				t.Errorf("%s.%s grants a storage role without a condition", kind, r[1])
			}
		}
	}
	if n := strings.Count(src, `"roles/storage.`); n != 2 {
		t.Errorf("bootstrap names %d storage roles, want exactly 2 (conditional admin, prefix viewer)", n)
	}
}
