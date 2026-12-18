package fit

import (
	"regexp"
	"strings"
	"testing"
)

// Step 10 deployer gap (M2 accepted, the owner 17:38), updated Round 64 (the owner
// t220u): logging.admin was narrowed to logging.configWriter (metrics, sinks
// and buckets; no log read). Adding or removing a role must change this test
// and the accepted-risk record together. Never owner or editor.
func TestDeployerRolesAreExactlyTheAcceptedSet(t *testing.T) {
	want := []string{
		"roles/artifactregistry.admin",
		"roles/cloudscheduler.admin",
		"roles/cloudfunctions.developer",
		"roles/cloudsql.admin",
		"roles/compute.admin",
		"roles/iam.roleAdmin",
		"roles/iam.serviceAccountAdmin",
		"roles/iam.serviceAccountUser",
		"roles/iap.admin",
		"roles/iap.tunnelResourceAccessor",
		"roles/logging.configWriter",
		"roles/monitoring.admin",
		"roles/pubsub.admin",
		"roles/resourcemanager.projectIamAdmin",
		"roles/run.admin",
		"roles/secretmanager.admin",
		"roles/servicenetworking.networksAdmin",
		"roles/serviceusage.serviceUsageAdmin",
		// roles/storage.admin is conditional (R57-F1); see
		// TestDeployerCannotWriteApprovedPlans.
	}
	src := read(t, "infra/bootstrap/main.tf")
	m := regexp.MustCompile(`(?s)deployer_roles\s*=\s*\[(.*?)\]`).FindStringSubmatch(src)
	if m == nil {
		t.Fatal("infra/bootstrap/main.tf: no local.deployer_roles list")
	}
	got := regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(m[1], -1)
	if len(got) != len(want) {
		t.Fatalf("deployer_roles has %d roles, want %d", len(got), len(want))
	}
	for i, g := range got {
		if g[1] != want[i] {
			t.Errorf("deployer_roles[%d] = %s, want %s", i, g[1], want[i])
		}
	}
	for _, bad := range []string{`"roles/owner"`, `"roles/editor"`} {
		if strings.Contains(src, bad) {
			t.Errorf("infra/bootstrap/main.tf grants %s", bad)
		}
	}
	// Billing: budgets only, on the one billing account, to the deployer.
	b := norm(block(t, src, `resource "google_billing_account_iam_member" "deployer_costs_manager"`))
	mustContain(t, "deployer_costs_manager", b,
		"billing_account_id = var.billing_account_id",
		`role = "roles/billing.costsManager"`,
		"google_service_account.deployer.email")
	mustContain(t, "billing_account_id", norm(block(t, src, `variable "billing_account_id"`)), `default = "000000-000000-000000"`)
	if n := strings.Count(src, `resource "google_billing_account_iam_`); n != 1 {
		t.Errorf("bootstrap has %d billing-account IAM resources, want exactly 1", n)
	}
	mustNotContain(t, "bootstrap billing", src, "roles/billing.admin", "roles/billing.user", "roles/billing.projectManager")
}
