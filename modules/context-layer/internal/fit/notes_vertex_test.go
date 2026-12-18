package fit

import (
	"net/netip"
	"strings"
	"testing"
)

// Snapshot of GitHub meta `api` IPv4, 2026-11-23, minus 185.199.108.0/22.
var githubAPISnapshot = []string{
	"192.30.252.0/22",
	"140.82.112.0/20",
	"143.55.64.0/20",
	"20.205.243.168/32",
	"20.87.245.6/32",
	"4.237.22.34/32",
	"4.228.31.149/32",
	"20.207.73.85/32",
	"20.27.177.116/32",
	"20.200.245.245/32",
	"20.175.192.149/32",
	"20.233.83.146/32",
	"20.29.134.17/32",
	"20.199.39.228/32",
	"20.217.135.0/32",
	"4.225.11.201/32",
	"20.250.119.72/32",
	"4.208.26.200/32",
	"20.26.156.210/32",
	"172.182.252.137/32",
	"4.249.131.166/32",
	"48.202.248.39/32",
	"48.204.201.2/32",
}

func TestFFVL07_GitHubEgressIsAPIPrefixMinusPages(t *testing.T) {
	vars := tfFiles(t)["variables.tf"]
	body := block(t, vars, `variable "egress_github_cidrs"`)
	// Description may mention the excluded Pages range; only parsed CIDRs are checked.
	pages, err := netip.ParsePrefix("185.199.108.0/22")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, `"`) {
			continue
		}
		line = strings.Trim(line, `",`)
		if line == "" || strings.Contains(line, "description") {
			continue
		}
		p, err := netip.ParsePrefix(line)
		if err != nil {
			continue
		}
		if p.Addr().Is6() {
			t.Errorf("IPv6 CIDR %s is not allowed", line)
		}
		if pages.Overlaps(p) {
			t.Errorf("%s overlaps 185.199.108.0/22", line)
		}
		got = append(got, p.String())
	}
	if len(got) != len(githubAPISnapshot) {
		t.Fatalf("egress_github_cidrs has %d IPv4 prefixes, snapshot has %d: %v", len(got), len(githubAPISnapshot), got)
	}
	want := map[string]bool{}
	for _, c := range githubAPISnapshot {
		want[c] = true
	}
	for _, c := range got {
		if !want[c] {
			t.Errorf("unexpected CIDR %s (not a prefix from the 2026-11-23 meta api snapshot)", c)
		}
	}
	net := tfFiles(t)["network.tf"]
	fw := block(t, net, `resource "google_compute_firewall" "egress_github"`)
	mustContain(t, "egress_github", fw, `name               = "context-bridge-egress-github"`, `ports    = ["443"]`, "var.egress_github_cidrs", `protocol = "tcp"`)
	mustNotContain(t, "egress_github", fw, "0.0.0.0/0")
}

func TestFFVL07_ReadTokenSecretHasNoValueAndVMOnly(t *testing.T) {
	sec := tfFiles(t)["secrets.tf"]
	body := block(t, sec, `resource "google_secret_manager_secret" "github_context_read_token"`)
	mustContain(t, "github-context-read-token", body, `secret_id = "github-context-read-token"`)
	if strings.Contains(sec, `google_secret_manager_secret_version" "github_context_read_token"`) ||
		strings.Contains(sec, "github_context_read_token.secret_data") {
		t.Fatal("github-context-read-token must have no secret version / value in TF")
	}
	// Only the VM SA is an accessor (the want-map in TestBridgeServiceAccountIsLeastPrivilege).
	if strings.Count(sec, "google_secret_manager_secret.github_context_read_token.id") != 1 {
		t.Fatal("github-context-read-token should be referenced once (the VM accessor)")
	}
}

func TestFFVL07_VertexPredictAndNotesEnabledFalse(t *testing.T) {
	iam := tfFiles(t)["iam.tf"]
	role := block(t, iam, `resource "google_project_iam_custom_role" "vertex_predict"`)
	mustContain(t, "contextVertexPredict", role, `role_id     = "contextVertexPredict"`, `permissions = ["aiplatform.endpoints.predict"]`)
	mustNotContain(t, "contextVertexPredict", role, "aiplatform.user")
	member := block(t, iam, `resource "google_project_iam_member" "vertex_predict"`)
	mustContain(t, "vertex_predict members", member, "local.vertex_predict_members")
	mustContain(t, "notes_vertex_enabled default", tfFiles(t)["variables.tf"], `variable "notes_vertex_enabled"`, `default     = false`)
	mustContain(t, "gated bridge predict", iam, "var.notes_vertex_enabled ? { bridge = google_service_account.bridge.email } : {}", "google_service_account.mcp.email")
	unit := read(t, "infra/vm/context-worker.service")
	mustNotContain(t, "worker unit", unit, "NOTES_ENABLED")
	mustContain(t, "notes_enabled default", norm(block(t, tfFiles(t)["variables.tf"], `variable "notes_enabled"`)), "type = bool", "default = false")
	budget := tfFiles(t)["notes_vertex_budget.tf"]
	mustContain(t, "step 10 budget", budget, "STEP 10", "manage_notes_vertex_budget", "aiplatform.googleapis.com", "notes-vertex-kill-10gbp", "notes-vertex-alert-3gbp")
	mustContain(t, "google apis", tfFiles(t)["network.tf"], "europe-west2-aiplatform.googleapis.com")
	mustContain(t, "hard stop upper bound", tfFiles(t)["variables.tf"], `var.billing_cap_hard_stop_gbp <= 35`)
}

func TestNotesVertexBudgetRequiresBillingServiceAndWiresKillSwitch(t *testing.T) {
	vars := tfFiles(t)["variables.tf"]
	mustContain(t, "billing service required", vars,
		"notes_vertex_billing_service",
		"manage_notes_vertex_budget",
		"length(trimspace(var.notes_vertex_billing_service)) > 0")
	budget := tfFiles(t)["notes_vertex_budget.tf"]
	mustContain(t, "kill switch function", budget,
		`entry_point = "HandleBudget"`,
		"notes-embed-cap",
		"google_pubsub_topic.notes_vertex_budget[0].id",
		"notes-embedding-disabled")
	mustContain(t, "budgets use the billed service", budget, "var.notes_vertex_billing_service")
	mustNotContain(t, "no project-wide budget fallback", budget, "length(var.notes_vertex_billing_service) > 0 ?")
	mustContain(t, "gated on manage_notes_vertex_budget", budget, "var.manage_notes_vertex_budget ? 1 : 0")
}
