// Package fit holds fitness tests: they read the Terraform, the VM startup
// script and the docs, and fail when a guard that AGENTS.md calls an invariant
// is weakened. They need no database and no cloud access.
package fit

import (
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func root(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

// read returns a repo file with full-line comments removed, so a guard cannot
// be satisfied (or tripped) by a comment.
func read(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root(t), rel))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		trim := strings.TrimSpace(line)
		if (strings.HasPrefix(trim, "#") && !strings.HasPrefix(line, "#!")) || strings.HasPrefix(trim, "//") {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func tfFiles(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(root(t), "infra/terraform/*.tf"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no terraform files: %v", err)
	}
	m := map[string]string{}
	for _, f := range files {
		rel, _ := filepath.Rel(root(t), f)
		m[filepath.Base(f)] = read(t, rel)
	}
	return m
}

// block returns the body of the first `<header> { ... }` in src.
func block(t *testing.T, src, header string) string {
	t.Helper()
	i := strings.Index(src, header)
	if i < 0 {
		t.Fatalf("block %q not found", header)
	}
	open := strings.Index(src[i:], "{")
	if open < 0 {
		t.Fatalf("block %q has no body", header)
	}
	depth, start := 0, i+open
	for j := start; j < len(src); j++ {
		switch src[j] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return src[start+1 : j]
			}
		}
	}
	t.Fatalf("block %q is unterminated", header)
	return ""
}

func norm(s string) string { return regexp.MustCompile(`\s+`).ReplaceAllString(s, " ") }

func mustContain(t *testing.T, where, body string, wants ...string) {
	t.Helper()
	n := norm(body)
	for _, w := range wants {
		if !strings.Contains(n, norm(w)) {
			t.Errorf("%s: missing %q", where, w)
		}
	}
}

func mustNotContain(t *testing.T, where, body string, bad ...string) {
	t.Helper()
	n := norm(body)
	for _, b := range bad {
		if strings.Contains(n, norm(b)) {
			t.Errorf("%s: must not contain %q", where, b)
		}
	}
}

func TestDefaultMachineTypeIsE2Micro(t *testing.T) {
	v := block(t, tfFiles(t)["variables.tf"], `variable "bridge_machine_type"`)
	mustContain(t, "variable bridge_machine_type", v, `default = "e2-micro"`)
}

func TestAlwaysOnNoScheduleAndKillSwitchSafe(t *testing.T) {
	all := tfFiles(t)
	vm := block(t, all["vm.tf"], `resource "google_compute_instance" "bridge"`)
	// desired_status is never set (so an apply cannot restart a VM that the
	// kill switch stopped) and is ignored (so a stopped VM is not drift).
	if regexp.MustCompile(`desired_status\s*=`).MatchString(vm) {
		t.Error("bridge instance must not set desired_status")
	}
	mustContain(t, "bridge lifecycle", block(t, vm, "lifecycle"), "ignore_changes = [desired_status")
	for name, src := range all {
		if regexp.MustCompile(`desired_status\s*=`).MatchString(src) {
			t.Errorf("%s: desired_status must not be set anywhere", name)
		}
		mustNotContain(t, name, src, "instance_schedule_policy", "bridge_enabled", "vm_start_schedule", "vm_stop_schedule")
	}
	// No committed-use purchase is modelled anywhere.
	for name, src := range all {
		if regexp.MustCompile(`google_compute_(region_)?commitment`).MatchString(src) {
			t.Errorf("%s: committed-use resources are out of scope", name)
		}
	}
	mustNotContain(t, "bridge instance", vm, "resource_policies")
}

func TestDisks(t *testing.T) {
	vm := tfFiles(t)["vm.tf"]
	disk := block(t, vm, `resource "google_compute_disk" "bridge_session"`)
	mustContain(t, "session disk", disk, `type = "pd-standard"`, "size = 10", "prevent_destroy = true")
	mustNotContain(t, "session disk", disk, "resource_policies", "pd-balanced")
	boot := block(t, block(t, vm, `resource "google_compute_instance" "bridge"`), "boot_disk")
	mustContain(t, "boot disk", boot, `type = "pd-standard"`, "size = 10")
}

func TestSnapshotsAttachedNotInlined(t *testing.T) {
	all := tfFiles(t)
	snap, ok := all["snapshots.tf"]
	if !ok {
		t.Fatal("snapshots.tf is missing")
	}
	mustContain(t, "snapshots.tf", snap,
		`resource "google_compute_disk_resource_policy_attachment"`,
		"google_compute_disk.bridge_session.name",
		`start_time = "03:00"`,
		"days_in_cycle = 1",
		"max_retention_days = 7",
		"storage_locations = [var.region]",
		`on_source_disk_delete = "APPLY_RETENTION_POLICY"`,
	)
	mustNotContain(t, "snapshots.tf", snap, "KEEP_AUTO_SNAPSHOTS")
	for name, src := range all {
		if strings.Contains(src, "resource_policies") {
			t.Errorf("%s: resource_policies must not be set; attach snapshots through the attachment resource", name)
		}
	}
	mustContain(t, "variable region", block(t, all["variables.tf"], `variable "region"`), `default = "europe-west2"`)
}

func TestCloudSQLStaysPrivateAndProtected(t *testing.T) {
	all := tfFiles(t)
	sql := all["sql.tf"]
	inst := block(t, sql, `resource "google_sql_database_instance" "main"`)
	mustContain(t, "sql instance", inst, "ipv4_enabled = false", "deletion_protection = true", "deletion_protection_enabled = true", "prevent_destroy = true")
	for name, src := range all {
		mustNotContain(t, name, src, "ipv4_enabled = true")
		if strings.Contains(src, "authorized_networks") {
			t.Errorf("%s: Cloud SQL must not have authorized networks", name)
		}
	}
	mustContain(t, "sql tier", all["variables.tf"], `default = "db-f1-micro"`)
}

func TestPublicIPDefaultAndCloudNATOptIn(t *testing.T) {
	all := tfFiles(t)
	v := block(t, all["variables.tf"], `variable "use_cloud_nat"`)
	mustContain(t, "variable use_cloud_nat", v, "type = bool", "default = false")
	vm := block(t, all["vm.tf"], `resource "google_compute_instance" "bridge"`)
	nic := block(t, vm, "network_interface")
	mustContain(t, "network_interface", nic, `dynamic "access_config"`, "var.use_cloud_nat ? [] : [1]")
	net := all["network.tf"]
	for _, r := range []string{`resource "google_compute_router" "nat"`, `resource "google_compute_router_nat" "nat"`} {
		mustContain(t, r, block(t, net, r), "count")
		mustContain(t, r, block(t, net, r), "var.use_cloud_nat ? 1 : 0")
	}
	// Round 72: the Direct VPC NAT for ALL_TRAFFIC Cloud Run egress exists exactly when the
	// use_cloud_nat NAT does not, on its own router, for the context-layer subnet only.
	router := block(t, net, `resource "google_compute_router" "direct_vpc"`)
	mustContain(t, "router direct_vpc", router, "count = var.use_cloud_nat ? 0 : 1", `name = "context-layer-direct-vpc"`,
		"region = var.region", "network = google_compute_network.main.id")
	nat := block(t, net, `resource "google_compute_router_nat" "direct_vpc"`)
	mustContain(t, "router_nat direct_vpc", nat, "count = var.use_cloud_nat ? 0 : 1", `name = "context-layer-direct-vpc"`,
		"router = google_compute_router.direct_vpc[0].name", "region = var.region",
		`nat_ip_allocate_option = "MANUAL_ONLY"`, "nat_ips",
		"google_compute_address.direct_vpc_nat[0].self_link",
		`source_subnetwork_ip_ranges_to_nat = "LIST_OF_SUBNETWORKS"`,
		"name = google_compute_subnetwork.main.id", `source_ip_ranges_to_nat = ["ALL_IP_RANGES"]`,
		"enable = true", `filter = "ERRORS_ONLY"`)
	mustNotContain(t, "router_nat direct_vpc", nat, "ALL_SUBNETWORKS", "AUTO_ONLY", `filter = "ALL"`)
	addr := block(t, net, `resource "google_compute_address" "direct_vpc_nat"`)
	mustContain(t, "address direct_vpc_nat", addr, "count        = var.use_cloud_nat ? 0 : 1",
		`name         = "context-layer-direct-vpc-nat"`, `address_type = "EXTERNAL"`)
	if n := strings.Count(nat, "subnetwork {"); n != 1 {
		t.Errorf("router_nat direct_vpc: %d subnetwork blocks, want 1 (context-layer only)", n)
	}
	if n := strings.Count(net, `resource "google_compute_router_nat"`); n != 2 {
		t.Errorf("network.tf: %d router_nat resources, want 2 (use_cloud_nat and direct_vpc)", n)
	}
	if n := strings.Count(net, `resource "google_compute_router"`); n != 2 {
		t.Errorf("network.tf: %d routers, want 2", n)
	}
	mustContain(t, "subnetwork main", block(t, net, `resource "google_compute_subnetwork" "main"`),
		`name = "context-layer"`, `ip_cidr_range = "10.8.0.0/20"`)
	if n := strings.Count(net, `resource "google_compute_subnetwork"`); n != 1 {
		t.Errorf("network.tf: %d subnetworks, want 1", n)
	}
	// The worker keeps its ephemeral public IP by default. The only regional address is the
	// reserved Direct VPC NAT IP (round 76: SMTP EHLO is its address literal); the VM never
	// references it.
	if n := strings.Count(net, `resource "google_compute_address"`); n != 1 {
		t.Errorf("network.tf: %d regional addresses, want 1 (direct_vpc_nat)", n)
	}
	mustNotContain(t, "vm.tf", tfFiles(t)["vm.tf"], "direct_vpc_nat", "google_compute_address", "SMTP_EHLO", "smtp_ehlo")
}

type firewall struct {
	file, name, body, direction string
}

func firewalls(t *testing.T) []firewall {
	t.Helper()
	var out []firewall
	for file, src := range tfFiles(t) {
		for _, m := range regexp.MustCompile(`resource "google_compute_firewall" "([^"]+)"`).FindAllStringSubmatch(src, -1) {
			body := block(t, src, m[0])
			dir := "INGRESS" // the provider default
			if d := regexp.MustCompile(`direction\s*=\s*"([A-Z]+)"`).FindStringSubmatch(body); d != nil {
				dir = d[1]
			}
			out = append(out, firewall{file, m[1], body, dir})
		}
	}
	return out
}

// Network invariants (security-owned): exactly two ingress rules, an explicit
// deny-all at 65000 and tcp:22 from the IAP range to the worker VM.
func TestIngressIsDenyAllPlusIAPSSH(t *testing.T) {
	var ingress []firewall
	for _, f := range firewalls(t) {
		if f.direction == "INGRESS" {
			ingress = append(ingress, f)
		}
	}
	if len(ingress) != 2 {
		names := []string{}
		for _, f := range ingress {
			names = append(names, f.name)
		}
		t.Fatalf("ingress firewall rules = %v, want exactly deny_ingress and iap_ssh", names)
	}
	for _, f := range ingress {
		switch f.name {
		case "deny_ingress":
			mustContain(t, f.name, f.body, `direction = "INGRESS"`, "priority = 65000", "deny {", `protocol = "all"`, `source_ranges = ["0.0.0.0/0"]`)
			mustNotContain(t, f.name, f.body, "allow {")
		case "iap_ssh":
			mustContain(t, f.name, f.body, `direction = "INGRESS"`, `protocol = "tcp"`, `ports = ["22"]`,
				`source_ranges = ["35.235.240.0/20"]`, `target_tags = ["context-bridge"]`)
			mustNotContain(t, f.name, f.body, "0.0.0.0/0", "deny {")
		default:
			t.Errorf("%s: only deny_ingress and iap_ssh may be ingress rules (a new ingress rule with another source, or any other allow, is refused)", f.name)
		}
	}
}

func TestSingleNICOnDedicatedVPC(t *testing.T) {
	all := tfFiles(t)
	vm := block(t, all["vm.tf"], `resource "google_compute_instance" "bridge"`)
	if n := strings.Count(vm, "network_interface {"); n != 1 {
		t.Fatalf("network_interface blocks = %d, want 1 (no second NIC, no default network)", n)
	}
	mustContain(t, "network_interface", block(t, vm, "network_interface"),
		"network = google_compute_network.main.id", "subnetwork = google_compute_subnetwork.main.id")
	mustContain(t, "network", block(t, all["network.tf"], `resource "google_compute_network" "main"`), `name = "context-layer"`)
	for name, src := range all {
		mustNotContain(t, name, src, `"default"`+" network", "networks/default")
		// An ephemeral address only: no reserved static address.
		if regexp.MustCompile(`resource "google_compute_(global_)?address" "`).FindAllString(src, -1) != nil &&
			name != "network.tf" {
			t.Errorf("%s: no static address resources (the VM uses an ephemeral IPv4)", name)
		}
	}
	// network.tf's only address is the internal Private Service Access range.
	net := all["network.tf"]
	for _, m := range regexp.MustCompile(`resource "google_compute_(global_)?address" "([^"]+)"`).FindAllStringSubmatch(net, -1) {
		// psa: the internal Private Service Access range. direct_vpc_nat: the reserved Cloud Run
		// NAT IP (round 76), used only by the Direct VPC NAT, never by the VM.
		if m[2] != "psa" && m[2] != "direct_vpc_nat" {
			t.Errorf("network.tf: address %q; only psa and direct_vpc_nat may exist", m[2])
		}
	}
	mustContain(t, "psa", block(t, net, `resource "google_compute_global_address" "psa"`), `address_type = "INTERNAL"`)
	// access_config only through the use_cloud_nat switch.
	mustContain(t, "network_interface", block(t, vm, "network_interface"), `dynamic "access_config"`)
	if strings.Contains(vm, "nat_ip") {
		t.Error("vm.tf: nat_ip would pin a static address")
	}
}

// 01-G: the worker VM's egress is an allow-list ending in a deny-all at 65000.
// The approval service (Direct VPC, ALL_TRAFFIC) has the same pattern on the
// context-approval tag only; the worker 587 rule stays disabled.
func TestEgressPolicyIsAllowListWithDenyAll(t *testing.T) {
	var deny []firewall
	allowedPorts := map[string]bool{"993": true, "443": true, "5432": true, "80": true, "53": true}
	// MS-03: 587 is allowed on the disabled, logged context-bridge SMTP rule
	// and on the approval-notice rule (context-approval tag, enabled).
	smtpRules := map[string]bool{"egress_apple_smtp": true, "egress_approval_apple_587": true}
	for _, f := range firewalls(t) {
		if f.direction != "EGRESS" {
			continue
		}
		switch {
		case strings.Contains(f.body, `target_tags = ["context-bridge"]`) || strings.Contains(norm(f.body), `target_tags = ["context-bridge"]`):
		case strings.Contains(norm(f.body), `target_tags = ["context-approval"]`):
		default:
			t.Errorf("%s: target_tags must be context-bridge or context-approval", f.name)
		}
		if strings.Contains(f.body, "deny {") {
			deny = append(deny, f)
			continue
		}
		mustNotContain(t, f.name, f.body, "0.0.0.0/0", "ports = []")
		mustContain(t, f.name, f.body, "destination_ranges")
		for _, m := range regexp.MustCompile(`ports\s*=\s*\[([^\]]*)\]`).FindAllStringSubmatch(f.body, -1) {
			for _, p := range strings.Split(m[1], ",") {
				if p = strings.Trim(strings.TrimSpace(p), `"`); !allowedPorts[p] && !(p == "587" && smtpRules[f.name]) {
					t.Errorf("%s: egress port %q is not in the policy", f.name, p)
				}
			}
		}
		if m := regexp.MustCompile(`priority\s*=\s*(\d+)`).FindStringSubmatch(f.body); m == nil || m[1] == "65000" {
			t.Errorf("%s: an allow rule must have an explicit priority below 65000", f.name)
		}
		mustNotContain(t, f.name, f.body, `protocol = "all"`)
	}
	if len(deny) != 2 {
		t.Fatalf("egress deny rules = %d, want exactly 2 (worker + approval; no implicit allow-all)", len(deny))
	}
	tags := map[string]int{}
	for _, d := range deny {
		mustContain(t, d.name, d.body, "priority = 65000", `destination_ranges = ["0.0.0.0/0"]`, `protocol = "all"`)
		mustNotContain(t, d.name, d.body, "disabled")
		switch {
		case strings.Contains(norm(d.body), `target_tags = ["context-bridge"]`):
			tags["context-bridge"]++
		case strings.Contains(norm(d.body), `target_tags = ["context-approval"]`):
			tags["context-approval"]++
		default:
			t.Errorf("%s: deny-all has unexpected target_tags", d.name)
		}
	}
	if tags["context-bridge"] != 1 || tags["context-approval"] != 1 {
		t.Errorf("deny-all tags = %v, want one of each", tags)
	}

	all := strings.Join(func() (v []string) {
		for _, f := range firewalls(t) {
			if f.direction == "EGRESS" {
				v = append(v, norm(f.body))
			}
		}
		return
	}(), "\n")
	for _, want := range []string{`"17.0.0.0/8"`, `ports = ["993", "443"]`, `ports = ["5432"]`, "google_compute_global_address.psa.address",
		"var.egress_google_api_cidrs", "var.egress_whatsapp_cidrs", "var.egress_github_cidrs", `udp`} {
		if !strings.Contains(all, want) {
			t.Errorf("egress policy is missing %q", want)
		}
	}
}

func TestShieldedVMAndOSLogin(t *testing.T) {
	vm := block(t, tfFiles(t)["vm.tf"], `resource "google_compute_instance" "bridge"`)
	sh := block(t, vm, "shielded_instance_config")
	mustContain(t, "shielded_instance_config", sh, "enable_secure_boot = true", "enable_vtpm = true", "enable_integrity_monitoring = true")
	mustContain(t, "metadata", vm, `enable-oslogin = "TRUE"`, `block-project-ssh-keys = "TRUE"`)
}

func TestAlertsExist(t *testing.T) {
	a := tfFiles(t)["alerts.tf"]
	mustContain(t, "alerts.tf", a,
		"compute[.]firewalls[.](insert|patch|update|delete)",
		"bridge_vm_change_filter",
		`resource "google_monitoring_alert_policy" "firewall_changes"`,
		`resource "google_monitoring_alert_policy" "bridge_control_plane_changes"`,
		`resource "google_logging_metric" "firewall_changes"`,
		`resource "google_logging_metric" "bridge_access_config_changes"`,
		`resource "google_monitoring_alert_policy" "network_changes"`,
		`resource "google_logging_metric" "network_changes"`,
		"compute[.](networks|subnetworks)[.]",
		`count        = var.manage_alerts ? 1 : 0`,
	)
}

func TestBridgeServiceAccountIsLeastPrivilege(t *testing.T) {
	all := tfFiles(t)
	iam := all["iam.tf"]
	for _, set := range []string{"sql_clients", "registry_readers", "vertex_users"} {
		mustNotContain(t, set, block(t, iam, set+" = "), "google_service_account.bridge")
	}
	// Every grant that names the bridge account, anywhere: only these roles.
	okRoles := map[string]bool{
		"roles/logging.logWriter":                true,
		"roles/monitoring.metricWriter":          true,
		"roles/artifactregistry.reader":          true, // on the release repository only
		"roles/secretmanager.secretAccessor":     true,
		"roles/storage.objectViewer":             true,  // ONLY prefix-scoped on attach_staging bucket (MS-08c, Security Reviewer 106-r1 S-IAM); project-level still rejected below
		"roles/iam.serviceAccountUser":           false, // granted ON the account to operators, not TO it
		"roles/cloudsql.client":                  false,
		"roles/aiplatform.user":                  false,
		"roles/storage.objectAdmin":              false,
		"roles/run.invoker":                      false,
		"roles/compute.admin":                    false,
		"roles/compute.instanceAdmin.v1":         false,
		"roles/compute.storageAdmin":             false,
		"roles/artifactregistry.writer":          false,
		"roles/artifactregistry.repoAdmin":       false,
		"roles/secretmanager.admin":              false,
		"roles/secretmanager.secretVersionAdder": false,
	}
	grants := 0
	for name, src := range all {
		for _, m := range regexp.MustCompile(`resource "(google_[a-z_]*iam_(?:member|binding))" "([^"]+)"`).FindAllStringSubmatch(src, -1) {
			body := block(t, src, m[0])
			if !strings.Contains(body, "google_service_account.bridge.email") && !strings.Contains(body, "local.secret_accessors") {
				continue
			}
			if strings.Contains(norm(body), "for_each = local.secret_accessors") {
				continue // checked below, per entry
			}
			if strings.Contains(body, "google_project_iam_custom_role.vertex_predict.id") {
				grants++
				continue
			}
			role := regexp.MustCompile(`role\s*=\s*"([^"]+)"`).FindStringSubmatch(body)
			if role == nil {
				t.Errorf("%s: %s names the bridge account without a literal role", name, m[2])
				continue
			}
			grants++
			if !okRoles[role[1]] {
				t.Errorf("%s: %s grants %s to the bridge account", name, m[2], role[1])
			}
			if role[1] == "roles/storage.objectViewer" {
				if m[1] != "google_storage_bucket_iam_member" || !strings.Contains(body, "google_storage_bucket.attach_staging") || !strings.Contains(body, "/objects/staging/") {
					t.Errorf("%s: %s grants storage.objectViewer outside prefix-scoped attach_staging", name, m[2])
				}
			}
			if strings.Contains(m[1], "project_iam") && role[1] != "roles/logging.logWriter" && role[1] != "roles/monitoring.metricWriter" {
				t.Errorf("%s: project-level role %s for the bridge account", name, role[1])
			}
		}
	}
	// Round 84: plus the dedicated database-url-dispatcher accessor (secrets.tf, its own resource).
	// Round 106 (MS-08c): plus the prefix-scoped attach_staging reader (attachments.tf).
	if grants != 5 {
		t.Errorf("direct grants to the bridge account = %d, want 5 (logWriter, metricWriter, release repository reader, database-url-dispatcher accessor, prefix-scoped attach_staging objectViewer; contextVertexPredict is gated off by default)", grants)
	}
	// Secret accessors: exactly the eight named secrets. Any other secret on the
	// bridge account (the postgres, migrator or database-url-tcp URL, the MCP
	// token) fails this test.
	sec := all["secrets.tf"]
	listed := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?s)(\w+)\s*=\s*\{\s*secret\s*=\s*google_secret_manager_secret\.(\w+)\.id\s*member\s*=\s*"serviceAccount:\$\{google_service_account\.bridge\.email\}"`).FindAllStringSubmatch(sec, -1) {
		listed[m[2]] = true
	}
	// MS-03 adds the dedicated SMTP password (AC5): the bridge account is its only
	// accessor (one process, one account; there is no dispatcher account).
	want := map[string]bool{"database_url_writer": true, "database_url_processor": true, "database_url_notes": true, "icloud_username": true, "icloud_app_password": true, "icloud_smtp_app_password": true, "github_context_read_token": true, "notes_embedding_disabled": true}
	if len(listed) != len(want) {
		t.Errorf("bridge secret accessors = %v, want %v", listed, want)
	}
	for k := range want {
		if !listed[k] {
			t.Errorf("bridge is missing accessor on %s", k)
		}
	}
	for k := range listed {
		if !want[k] {
			t.Errorf("bridge has an accessor on %s", k)
		}
	}
	// Every entry naming the bridge account must have matched the pattern
	// above, so a differently shaped entry cannot hide an extra secret.
	// The one extra naming is the dedicated dispatcher accessor (Round 84), pinned here.
	mustContain(t, "dispatcher accessor", block(t, sec, `resource "google_secret_manager_secret_iam_member" "dispatcher_db_url"`),
		"secret_id = google_secret_manager_secret.database_url_dispatcher.id", `role      = "roles/secretmanager.secretAccessor"`,
		`member    = "serviceAccount:${google_service_account.bridge.email}"`)
	if n := strings.Count(sec, `"serviceAccount:${google_service_account.bridge.email}"`); n != len(want)+1 {
		t.Errorf("secrets.tf names the bridge account %d times, want %d", n, len(want)+1)
	}
	// The release repository grant is repository-scoped, not project-wide.
	vm := tfFiles(t)["vm.tf"]
	mustContain(t, "release reader", block(t, vm, `resource "google_artifact_registry_repository_iam_member" "bridge_release_reader"`),
		"google_artifact_registry_repository.releases.name", `role = "roles/artifactregistry.reader"`)
	mustNotContain(t, "vm.tf", vm, "google_storage_bucket_iam_member")
}

// Operators SSH with roles/compute.osLogin, never an admin role, and nothing in
// the module hands out snapshot permissions (snapshots hold the device keys).
func TestOperatorAndSnapshotRoles(t *testing.T) {
	for name, src := range tfFiles(t) {
		mustNotContain(t, name, src, "osAdminLogin")
		for _, m := range regexp.MustCompile(`role\s*=\s*"(roles/compute\.[^"]+)"`).FindAllStringSubmatch(src, -1) {
			switch m[1] {
			case "roles/compute.osLogin", "roles/compute.networkUser":
			default:
				t.Errorf("%s: %s may carry compute.snapshots.* or more; only osLogin and networkUser are granted here", name, m[1])
			}
		}
	}
	mustContain(t, "vm.tf", tfFiles(t)["vm.tf"], `role          = "roles/compute.osLogin"`)
}

func TestStartupScript(t *testing.T) {
	s := read(t, "infra/vm/startup.sh.tftpl")

	// mkfs only after blkid reports nothing, and only on its "no signature" exit.
	blk := strings.Index(s, "blkid -p")
	mkfs := strings.Index(s, "mkfs")
	if blk < 0 || mkfs < 0 || blk > mkfs {
		t.Fatal("mkfs must come after a blkid check")
	}
	if strings.Count(s, "mkfs") != 1 {
		t.Errorf("mkfs appears %d times, want 1", strings.Count(s, "mkfs"))
	}
	mustContain(t, "startup", s, `0) echo "session disk already has a filesystem; not formatting"`, "2) echo")
	if strings.Contains(s, "mkfs.ext4 -m 0 -F") {
		t.Error("mkfs must not use -F")
	}
	// One fixed user; uid 65532 is the one the session files already have.
	mustContain(t, "startup", s, "WORKER_UID=65532", "WORKER_USER=context-worker",
		`chown -R "$WORKER_UID:$WORKER_UID" "$SESSION"`, `chown "$WORKER_UID:$WORKER_UID" "$MNT"`, `chmod 0700 "$MNT"`)

	// No Docker, no Auth Proxy.
	low := strings.ToLower(s)
	for _, bad := range []string{"docker", "cloud-sql-proxy", "cloud_sql_proxy", "gcr.io/cloud-sql-connectors"} {
		if strings.Contains(low, bad) {
			t.Errorf("startup must not reference %q", bad)
		}
	}

	// The startup script fetches no secrets and writes no credential or
	// environment file; the binary comes only through context-update.
	for _, bad := range []string{"secretmanager", "gcloud secrets", "secrets versions", "access_token", "worker.env", "EnvironmentFile",
		"postgres://", "DATABASE_URL", "ICLOUD", "PASSWORD", "storage.googleapis.com", "gsutil", "gcloud storage", "scp "} {
		if strings.Contains(s, bad) {
			t.Errorf("startup must not contain %q", bad)
		}
	}
	// Terraform renders this file with templatefile(): only the file
	// variables may be interpolated.
	for _, m := range regexp.MustCompile(`\$\{([^}]*)\}`).FindAllStringSubmatch(s, -1) {
		switch m[1] {
		case "update_script", "unit_worker", "ops_agent_config", "unit_update_service", "unit_update_timer":
		default:
			t.Errorf("startup: ${%s} would be interpreted by templatefile", m[1])
		}
	}
	if strings.Contains(s, "%{") {
		t.Error("startup: percent-brace would be interpreted by templatefile")
	}
	mustContain(t, "startup", s, "/usr/local/sbin/context-update", "context-worker.service", "context-update.timer")

	// 01-H: unattended security upgrades.
	mustContain(t, "startup", s, "unattended-upgrades", "Debian-Security", `Unattended-Upgrade "1"`, "unattended-upgrade --dry-run")

	// The session must not fall back to the boot disk.
	mustContain(t, "startup", s, `if [[ ! -b "$DISK" ]]`, "exit 1")
}

func TestBreakGlassScriptsNeverDeleteOrFormatSession(t *testing.T) {
	for _, name := range []string{"bridge-start.sh", "bridge-stop.sh"} {
		b, err := os.ReadFile(filepath.Join(root(t), "scripts", name))
		if err != nil {
			continue // optional break-glass scripts; none ship in this PR
		}
		s := string(b)
		for _, bad := range []string{"disks delete", "mkfs", "wipefs", "instances delete"} {
			if strings.Contains(s, bad) {
				t.Errorf("%s must not contain %q", name, bad)
			}
		}
	}
}

func TestWorkerDoesNotBindPublicListeners(t *testing.T) {
	for _, rel := range []string{"internal/worker/health.go", "cmd/context/worker.go", "internal/bridge/run.go", "internal/bridge/pair.go"} {
		s := read(t, rel)
		if strings.Contains(s, "ListenAndServe(") {
			t.Errorf("%s: use a validated loopback listener, not ListenAndServe", rel)
		}
		if regexp.MustCompile(`":\d+"|"0\.0\.0\.0`).MatchString(s) {
			t.Errorf("%s: hard-coded wildcard listen address", rel)
		}
	}
	mustContain(t, "health.go", read(t, "internal/worker/health.go"), "ValidateLoopbackAddr(addr)")
}

func TestWorkerNeverHoldsPrivilegedDatabaseURL(t *testing.T) {
	for _, rel := range []string{"cmd/context/worker.go", "internal/worker/dsn.go"} {
		s := read(t, rel)
		if strings.Contains(s, "cfg.DatabaseURL") || strings.Contains(s, "DatabaseURLBootstrap") {
			t.Errorf("%s: the worker must use role-specific URLs only", rel)
		}
	}
}

func TestOptionCInvariantsDocumented(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(root(t), "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	agents := string(b)
	mustContain(t, "AGENTS.md", agents, "## Option C invariants", "e2-micro", "europe-west2", "ADR-0005", "use_cloud_nat",
		"no non-loopback listener", "No credential in an env file, unit file, instance metadata or log", "sandboxed", "SHA-256",
		"context-worker", "context pair", "ignore_changes", "Ops Agent")
	fi, err := os.Lstat(filepath.Join(root(t), "GEMINI.md"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Error("GEMINI.md must remain a symlink to AGENTS.md")
	}
}

// The worker's IMAP path is the IDLE listener on the writer role. It must not
// depend on the scheduled ingest-email job, which stays only until brief 06.
func TestWorkerIMAPDoesNotDependOnScheduledJob(t *testing.T) {
	w := read(t, "cmd/context/worker.go")
	mustContain(t, "cmd/context/worker.go", w, `Name: "imap-idle"`, "imap.NewIdler", "worker.RoleWriter")
	for _, rel := range []string{"cmd/context/worker.go", "internal/sources/imap/idle.go"} {
		s := read(t, rel)
		for _, banned := range []string{"ingest-email", "run.googleapis.com", "cloudscheduler", "Scheduler", "gcloud"} {
			if strings.Contains(s, banned) {
				t.Errorf("%s: the IMAP worker path must not reference %q", rel, banned)
			}
		}
	}
	// IDLE must refresh within 8 minutes (Google Cloud drops idle TCP at 10)
	// and --reset-checkpoint must stay out of the worker.
	if strings.Contains(w, "Rescan") || strings.Contains(w, "reset-checkpoint") {
		t.Error("cmd/context/worker.go must not reset the email checkpoint")
	}
	idle := read(t, "internal/sources/imap/idle.go")
	mustContain(t, "idle.go", idle, "DefaultIdleRefresh = 8 * time.Minute", "MaxIdleRefresh = 8 * time.Minute")
}

func TestRetentionIsSeparateFromHealthAndWorker(t *testing.T) {
	files := tfFiles(t)
	ret := files["retention.tf"]
	mustContain(t, "retention.tf", ret, `name     = "context_retention"`, `secret_id = "database-url-retention"`)
	// Only the housekeeping service account reads the retention secret.
	sec := files["secrets.tf"]
	mustContain(t, "retention accessor", block(t, sec, "housekeeping_retention_db = "),
		"google_secret_manager_secret.database_url_retention.id", "google_service_account.housekeeping.email")
	if n := strings.Count(sec, "database_url_retention"); n != 1 {
		t.Errorf("secrets.tf names the retention secret %d times, want 1 (the housekeeping accessor)", n)
	}
	mustNotContain(t, "bridge_db", block(t, sec, "bridge_db = "), "retention")
	// The worker VM carries no retention credential.
	mustNotContain(t, "vm.tf", files["vm.tf"], "retention")
	// Two jobs, one DB secret each (SA-403). The observe job never names the
	// retention secret; the retain job never names the MCP one.
	hkf := files["housekeeping.tf"]
	obs := block(t, hkf, `resource "google_cloud_run_v2_job" "housekeeping_observe"`)
	ret2 := block(t, hkf, `resource "google_cloud_run_v2_job" "housekeeping_retain"`)
	mustContain(t, "observe job", obs, `name     = "housekeeping-observe"`, `args  = ["housekeeping", "--mode=observe"]`, `name = "DATABASE_URL"`, "google_secret_manager_secret.database_url_mcp.secret_id", `egress = "PRIVATE_RANGES_ONLY"`)
	mustContain(t, "retain job", ret2, `name     = "housekeeping-retain"`, `args  = ["housekeeping", "--mode=retention"]`, `name = "DATABASE_URL_RETENTION"`, "database_url_retention.secret_id", `egress = "PRIVATE_RANGES_ONLY"`)
	mustNotContain(t, "observe job", obs, "retention", "RETENTION")
	mustNotContain(t, "retain job", ret2, "mcp_database_secret", "database_url_mcp", `name = "DATABASE_URL"`)
	for name, b := range map[string]string{"observe": obs, "retain": ret2} {
		mustNotContain(t, name+" job", b, "ICLOUD", "PLAUD", "writer", "processor", "cloudsql", "WHATSAPP")
		if n := strings.Count(b, "secret_key_ref"); n != 1 {
			t.Errorf("%s job mounts %d secrets, want exactly 1", name, n)
		}
		if strings.Contains(b, "ignore_changes") {
			t.Errorf("%s job has ignore_changes, which would hide a second secret", name)
		}
	}
	mustNotContain(t, "housekeeping.tf", hkf, "ignore_changes")
}

func TestHealthCommandNeverDeletes(t *testing.T) {
	src := read(t, "cmd/context/commands.go")
	i := strings.Index(src, "func cmdHealth(")
	if i < 0 {
		t.Fatal("cmdHealth not found")
	}
	body := src[i:]
	mustNotContain(t, "cmdHealth", body, "applyRetention", "Purge(", "RetentionDays", "DELETE")
}

func TestPrivacyDoesNotClaimHealthJobUsesOwner(t *testing.T) {
	mustNotContain(t, "PRIVACY.md", strings.ToLower(read(t, "docs/PRIVACY.md")), "database owner")
}

// No default may send an IMAP password in the clear, and the connect path must
// go through requireSecure.
func TestIMAPPlaintextIsNeverADefault(t *testing.T) {
	cfg := read(t, "internal/config/config.go")
	mustContain(t, "config.go", cfg, `getenvBool("IMAP_TLS", true)`, `getenvBool("IMAP_ALLOW_PLAINTEXT", false)`)
	for _, rel := range []string{".env.example", "infra/terraform/main.tf", "infra/terraform/variables.tf", "infra/vm/startup.sh.tftpl"} {
		b, err := os.ReadFile(filepath.Join(root(t), rel))
		if err != nil {
			continue
		}
		s := string(b)
		for _, banned := range []string{"IMAP_TLS=false", `IMAP_TLS: "false"`, "IMAP_ALLOW_PLAINTEXT"} {
			if strings.Contains(s, banned) {
				t.Errorf("%s must not set %s", rel, banned)
			}
		}
	}
	// The flag exists for the compose fixture only; nothing that deploys may set it.
	for _, dir := range []string{"infra", ".github", "scripts", "Dockerfile", "docs/SETUP.md", "docs/RUNBOOK.md"} {
		_ = filepath.WalkDir(filepath.Join(root(t), dir), func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if b, rerr := os.ReadFile(path); rerr == nil && strings.Contains(string(b), "IMAP_ALLOW_PLAINTEXT") {
				t.Errorf("%s must not mention IMAP_ALLOW_PLAINTEXT (compose fixture only)", path)
			}
			return nil
		})
	}
	compose := read(t, "docker-compose.yml")
	if strings.Contains(compose, "IMAP_ALLOW_PLAINTEXT") {
		mustContain(t, "docker-compose.yml", compose, "IMAP_HOST: 127.0.0.1")
	}
	mustContain(t, "imap.go", read(t, "internal/sources/imap/imap.go"), "s.AllowPlaintext && config.IsLoopbackIP(s.Host)")
	im := read(t, "internal/sources/imap/imap.go")
	mustContain(t, "imap.go", im, "Timeout: dialTimeout", "KeepAlive: dialKeepAlive", "10 * time.Second", "30 * time.Second",
		"func (s *Source) connect(", "s.requireSecure(c, s.TLS)", "authAdvertised(caps)")
	if strings.Contains(im, "client.Dial(") || strings.Contains(im, "client.DialTLS(") {
		t.Error("imap.go must dial through the bounded, context-bound dialer")
	}
}

func TestWorkerProcessesOnNotifyWithBoundedFallbackPoll(t *testing.T) {
	w := read(t, "cmd/context/worker.go")
	mustContain(t, "cmd/context/worker.go", w,
		`Name: "processor"`, "worker.RoleProcessor", "st.ListenLanded", "proc.Run(ctx, wake, processFallback())", "embed.Hash{}")
	mustNotContain(t, "cmd/context/worker.go", w, "RoleRetention", "RoleMigrator", "retention", "Retention")
	l := read(t, "internal/store/listen.go")
	mustContain(t, "listen.go", l, `LandedChannel = "context_landed"`, `"LISTEN "+LandedChannel`)
	loop := read(t, "internal/ingest/loop.go")
	mustContain(t, "loop.go", loop,
		"DefaultFallbackInterval = 30 * time.Second", "MaxFallbackInterval = time.Minute", "time.NewTicker(ClampFallback(fallback))")
	m := read(t, "migrations/006_landed_notify.sql")
	mustContain(t, "006", m, "pg_notify('context_landed'", "ON raw_items", "context_writer", "context_processor")
	mustNotContain(t, "006", m, "context_retention")
	// SA-319: no DELETE for the writer or the processor, and the check is in CI.
	mustContain(t, "006", m, "REVOKE DELETE, TRUNCATE ON ALL TABLES", "'context_writer', 'context_processor'")
	mustContain(t, "roles_test.go", read(t, "internal/store/roles_test.go"), "has_table_privilege", "TestWriterAndProcessorHaveNoDelete")
	mustContain(t, "documents.go", read(t, "internal/store/documents.go"), "tx.Begin(ctx)")
	mustNotContain(t, "documents.go", read(t, "internal/store/documents.go"), "DELETE FROM")
	mustContain(t, "worker.go", w, "proc.RatePerMinute = cfg.ProcessorRate", "cfg.ProcessorRate = worker.RateGate{}.PerMinute(ctx)")
	mustNotContain(t, "worker.go", w, "RatePerMinute = 20", "RatePerMinute = 120")
	if i := strings.Index(w, "func runProcessor("); i < 0 {
		t.Error("worker.go: runProcessor missing")
	} else {
		body := w[i:]
		if j := strings.Index(body, "\n}\n"); j > 0 {
			body = body[:j]
		}
		mustNotContain(t, "runProcessor", body, "RoleWriter")
	}
	// The processor task is registered with the sync tasks, next to IMAP IDLE.
	mustContain(t, "worker.go", w, "func registerSyncTasks", "return runProcessor(ctx, cfg, maxConns, vitals, names)")
}

func TestNoTwoMinuteSchedule(t *testing.T) {
	// The Cloud Run `process` job's */2 schedule went away in brief 06; the
	// worker processor needs no schedule.
	for name, src := range tfFiles(t) {
		if strings.Contains(src, "*/2") {
			t.Errorf("%s: a */2 schedule must not be introduced", name)
		}
	}
	for _, rel := range []string{"cmd/context/worker.go", "infra/vm/startup.sh.tftpl"} {
		mustNotContain(t, rel, read(t, rel), "*/2")
	}
}

// Brief 05: calendar and contacts are polled by the worker every 5 minutes, on
// the same per-source lock as sync_now. No Cloud Run ingest job or Cloud
// Scheduler entry may pull them (a second puller breaks one delta at a time).
func TestCalendarContactsPolledOnWorkerNotScheduled(t *testing.T) {
	for name, src := range tfFiles(t) {
		for _, banned := range []string{"ingest-calendar", "ingest-contacts", `"icloud_calendar"`, `"icloud_contacts"`} {
			if strings.Contains(src, banned) {
				t.Errorf("%s references %s", name, banned)
			}
		}
	}
	w := read(t, "cmd/context/worker.go")
	mustContain(t, "cmd/context/worker.go", w, `Name: "dav-poll"`, "worker.RoleWriter", "serial.SharedDelta(calendarSource)", "serial.SharedDelta(contactsSource)")
	mustNotContain(t, "cmd/context/worker.go", w, "RoleBootstrap", "RoleMigrator")
	p := read(t, "internal/worker/poll.go")
	mustContain(t, "poll.go", p, "PollEvery = 5 * time.Minute", "Serial.Share(")
	// The read-only wrapper is the only way the DAV packages reach the network.
	for _, rel := range []string{"internal/sources/dav/engine.go", "internal/sources/dav/sync.go", "internal/sources/caldav/caldav.go", "internal/sources/carddav/carddav.go"} {
		s := read(t, rel)
		mustNotContain(t, rel, s, "http.Get(", "http.Post(", "http.DefaultClient", `"MKCOL"`, `"PUT"`, `"DELETE"`, `"PROPPATCH"`)
	}
	c := read(t, "internal/sources/dav/client.go")
	mustContain(t, "client.go", c, `"OPTIONS": true, "PROPFIND": true, "REPORT": true, "GET": true`)
}

// Brief 06 (Security Reviewer M9, M10): the ingest, process and health Cloud Run jobs,
// every scheduler entry for them, and their service accounts are gone and must
// not come back. The only scheduled work is one housekeeping job with two
// scheduler entries (observer and retention), within the three free Cloud
// Scheduler jobs per billing account.
func TestRetiredJobsSchedulersAndAccountsStayDeleted(t *testing.T) {
	jobRe := regexp.MustCompile(`resource "google_cloud_run_v2_job" "([^"]+)"`)
	schedRe := regexp.MustCompile(`resource "google_cloud_scheduler_job" "([^"]+)"`)
	saRe := regexp.MustCompile(`resource "google_service_account" "([^"]+)"`)
	var jobs, scheds []string
	for name, src := range tfFiles(t) {
		for _, m := range jobRe.FindAllStringSubmatch(src, -1) {
			jobs = append(jobs, m[1])
		}
		for _, m := range schedRe.FindAllStringSubmatch(src, -1) {
			scheds = append(scheds, m[1])
		}
		for _, m := range saRe.FindAllStringSubmatch(src, -1) {
			switch m[1] {
			case "ingest", "processor", "health", "scheduler", "retention":
				t.Errorf("%s: retired service account resource %q was re-added", name, m[1])
			}
		}
		for _, banned := range []string{`"context-ingest"`, `"context-processor"`, `"context-health"`, `"context-scheduler"`, `"context-retention"`,
			"google_service_account.ingest", "google_service_account.processor", "google_service_account.health", "google_service_account.scheduler",
			"google_service_account.retention", "jobs/ingest-", "jobs/process:run", "jobs/health:run", "jobs/retention:run", "local.ingests"} {
			if strings.Contains(src, banned) {
				t.Errorf("%s: references retired %s", name, banned)
			}
		}
	}
	sort.Strings(jobs)
	// ADR-0016 adds two one-shot, unscheduled, invoker-less ops jobs (ops.tf, TestOpsJobsShape).
	if got, want := strings.Join(jobs, ","), "housekeeping_observe,housekeeping_retain,migrate,ops_notice_selftest,ops_r_gate"; got != want {
		t.Errorf("Cloud Run jobs = %s, want %s (no ingest, process or health job)", got, want)
	}
	sort.Strings(scheds)
	if got, want := strings.Join(scheds, ","), "housekeeping_observe,housekeeping_retain"; got != want {
		t.Errorf("Cloud Scheduler jobs = %s, want %s", got, want)
	}
	sch := tfFiles(t)["scheduler.tf"]
	obsS := block(t, sch, `resource "google_cloud_scheduler_job" "housekeeping_observe"`)
	retS := block(t, sch, `resource "google_cloud_scheduler_job" "housekeeping_retain"`)
	mustContain(t, "observe", obsS, `name             = "housekeeping-observe"`, `schedule         = "0 * * * *"`, "/jobs/housekeeping-observe:run")
	mustContain(t, "retain", retS, `name             = "housekeeping-retain"`, `schedule         = "0 4 * * *"`, "/jobs/housekeeping-retain:run")
	// No overrides body anywhere: run.invoker does not include
	// run.jobs.runWithOverrides (SA-403).
	for name, src := range tfFiles(t) {
		for _, line := range strings.Split(src, "\n") {
			code := strings.TrimSpace(line)
			if strings.HasPrefix(code, "#") {
				continue
			}
			if strings.Contains(code, "verrides") {
				t.Errorf("%s uses overrides: %s", name, code)
			}
		}
	}
	for name, b := range map[string]string{"observe": obsS, "retain": retS} {
		mustNotContain(t, name+" scheduler", b, "body", "headers", "jobsExecutorWithOverrides")
	}
	// run.invoker on each job, never the overrides role.
	mustContain(t, "scheduler.tf", sch, "google_cloud_run_v2_job.housekeeping_observe[0].name", "google_cloud_run_v2_job.housekeeping_retain[0].name")
	mustNotContain(t, "scheduler.tf", sch, `"roles/run.jobsExecutorWithOverrides"`, `"roles/run.developer"`)
	// The housekeeping account is new, holds no iCloud secret, and is the
	// only identity on the retention secret.
	sec := tfFiles(t)["secrets.tf"]
	for k, v := range map[string]string{"housekeeping_observe_db": "google_service_account.housekeeping.email", "housekeeping_retention_db": "google_service_account.housekeeping.email"} {
		mustContain(t, k, block(t, sec, k+" = "), v)
	}
	for _, m := range regexp.MustCompile(`(?s)(\w+) = \{\s*secret = ([^\n]+)\n\s*member = "serviceAccount:\$\{google_service_account\.housekeeping\.email\}"`).FindAllStringSubmatch(sec, -1) {
		if strings.Contains(m[2], "icloud") || strings.Contains(m[2], "plaud") || strings.Contains(m[2], "writer") || strings.Contains(m[2], "processor") {
			t.Errorf("housekeeping account can read %s", m[2])
		}
	}
	// Retention is the housekeeping job's only DELETE path, and the corpus
	// DELETE privilege is checked per role in CI.
	mustContain(t, "roles_test.go", read(t, "internal/store/roles_test.go"), "has_table_privilege", "TestWriterAndProcessorHaveNoDelete")
}

// SA-409: the allow-list defaults cover what the worker actually reaches, and
// a miss is visible. Checked 2026-11-22 (evidence/unpause-batch/2b-verdict.txt).
func TestEgressDefaultsCoverWhatsAppGoogleAndDebianAndDenyIsLogged(t *testing.T) {
	vars := read(t, "infra/terraform/variables.tf")
	for variable, wants := range map[string][]string{
		"egress_whatsapp_cidrs": {
			`"57.144.0.0/14"`, `"163.70.128.0/17"`, `"31.13.24.0/21"`,
			`"185.89.216.0/22"`, `"103.4.96.0/22"`, `"74.119.76.0/22"`,
		},
		"egress_google_api_cidrs": {`"192.178.0.0/15"`, `"142.250.0.0/15"`, `"34.128.0.0/10"`, `"104.154.0.0/15"`, `"34.3.0.0/23"`},
		"egress_github_cidrs":     {`"140.82.112.0/20"`, `"192.30.252.0/22"`},
		"egress_os_update_cidrs":  {`"146.75.0.0/16"`, `"151.101.0.0/16"`, `"199.232.0.0/16"`},
	} {
		b := block(t, vars, `variable "`+variable+`"`)
		mustContain(t, variable, b, wants...)
		mustNotContain(t, variable, b, `"0.0.0.0/0"`)
	}
	// Deny-all rules are logged so an allow-list miss is visible. Allow rules
	// stay unlogged except the disabled worker 587 rule and the approval
	// notice 587 rule.
	net := tfFiles(t)["network.tf"]
	mustContain(t, "egress_deny_all", block(t, net, `resource "google_compute_firewall" "egress_deny_all"`), "log_config", "EXCLUDE_ALL_METADATA")
	mustContain(t, "egress_approval_deny_all", block(t, net, `resource "google_compute_firewall" "egress_approval_deny_all"`), "log_config", "EXCLUDE_ALL_METADATA")
	if n := strings.Count(net, "log_config {"); n != 6 { // worker deny-all, approval deny-all, two Cloud NATs, disabled worker 587, approval 587
		t.Errorf("network.tf: log_config blocks = %d, want 6 (two deny-all rules, two Cloud NATs, and the two 587 rules)", n)
	}
	for _, f := range firewalls(t) {
		if f.name == "egress_apple_smtp" || f.name == "egress_approval_apple_587" {
			continue // logged 587 allows: worker rule is disabled; approval notice is tag-scoped
		}
		if f.direction == "EGRESS" && !strings.Contains(f.body, "deny {") && strings.Contains(f.body, "log_config") {
			t.Errorf("%s: allow rules must not be logged", f.name)
		}
	}
}

// Observed 2026-12-02 13:35:10-13:35:50 GMT (Europe/London): the worker's
// storage.googleapis.com GETs were DENIED by context-bridge-egress-deny-all
// because those front ends were not in egress_google_api_cidrs. This test is
// the local proof (t330u) that the official goog.json prefixes now cover
// those IPs without adding 34.0.0.0/8.
func TestEgressGoogleAPIDefaultsCoverObservedGCSFrontends(t *testing.T) {
	cidrs := defaultIPv4CIDRs(t, "egress_google_api_cidrs")
	observed := []string{
		"34.144.171.27", "34.153.2.27", "104.154.124.27", "34.3.0.27",
		"34.3.1.27", "34.144.170.27", "104.154.125.27", "34.153.3.27",
	}
	for _, ip := range observed {
		if !ipv4InCIDRs(cidrs, ip) {
			t.Errorf("%s not covered by egress_google_api_cidrs", ip)
		}
	}
	for _, ip := range []string{"1.1.1.1", "17.57.156.36", "10.0.0.1", "8.8.8.8"} {
		if ipv4InCIDRs(cidrs, ip) {
			t.Errorf("%s unexpectedly covered by egress_google_api_cidrs (allow-list too broad)", ip)
		}
	}
	for _, c := range cidrs {
		if c == "34.0.0.0/8" {
			t.Error("egress_google_api_cidrs must not include 34.0.0.0/8")
		}
	}
}

func defaultIPv4CIDRs(t *testing.T, variable string) []string {
	t.Helper()
	b := block(t, read(t, "infra/terraform/variables.tf"), `variable "`+variable+`"`)
	re := regexp.MustCompile(`"(\d+\.\d+\.\d+\.\d+/\d+)"`)
	out := re.FindAllStringSubmatch(b, -1)
	if len(out) == 0 {
		t.Fatalf("%s: no IPv4 CIDRs in default list", variable)
	}
	cidrs := make([]string, 0, len(out))
	for _, m := range out {
		cidrs = append(cidrs, m[1])
	}
	return cidrs
}

func ipv4InCIDRs(cidrs []string, ip string) bool {
	addr := net.ParseIP(ip)
	if addr == nil {
		return false
	}
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			continue
		}
		if n.Contains(addr) {
			return true
		}
	}
	return false
}

// SA-407 follow-up / SA-437: the deployer token-use alert needs Data Access
// logs for token minting and exchange, which Google leaves off by default.
// The test states what Google documents, not what the code happens to say:
//   - The Service Account Credentials API (generateAccessToken, signBlob, ...)
//     has no service-level audit config. Google rejects
//     iamcredentials.googleapis.com with a 400 on apply, so it must never be
//     configured; its Data Access logs are enabled through
//     iam.googleapis.com (ADMIN_READ and/or DATA_READ).
//     https://cloud.google.com/iam/docs/migrating-to-credentials-api#enabling-audit-logs
//   - STS ExchangeToken is a Data Access log whose permission type is
//     ADMIN_READ, so sts.googleapis.com needs ADMIN_READ.
//     https://cloud.google.com/iam/docs/audit-logging/audit-logging-sts
func TestDataAccessAuditLogsForTokenAPIs(t *testing.T) {
	logTypes := map[string][]string{} // service -> log types, across every audit config
	re := regexp.MustCompile(`resource "google_project_iam_audit_config" "[^"]+"`)
	for name, src := range tfFiles(t) {
		for _, h := range re.FindAllString(src, -1) {
			b := block(t, src, h)
			m := regexp.MustCompile(`service\s*=\s*"([^"]+)"`).FindStringSubmatch(b)
			if m == nil {
				t.Errorf("%s: %s has no service", name, h)
				continue
			}
			for _, lt := range regexp.MustCompile(`log_type\s*=\s*"([A-Z_]+)"`).FindAllStringSubmatch(b, -1) {
				logTypes[m[1]] = append(logTypes[m[1]], lt[1])
			}
		}
	}
	has := func(svc string, types ...string) bool {
		for _, got := range logTypes[svc] {
			for _, want := range types {
				if got == want {
					return true
				}
			}
		}
		return false
	}
	if _, bad := logTypes["iamcredentials.googleapis.com"]; bad {
		t.Error("iamcredentials.googleapis.com has no service-level audit config (apply fails with 400); use iam.googleapis.com")
	}
	if !has("iam.googleapis.com", "ADMIN_READ", "DATA_READ") {
		t.Errorf("iam.googleapis.com needs ADMIN_READ or DATA_READ Data Access logs for token minting; have %v", logTypes["iam.googleapis.com"])
	}
	if !has("sts.googleapis.com", "ADMIN_READ") {
		t.Errorf("sts.googleapis.com needs ADMIN_READ (ExchangeToken is ADMIN_READ); have %v", logTypes["sts.googleapis.com"])
	}
}

// P7b: a failed MCP revision leaves the new image in Terraform state, and Cloud
// Run only creates a revision when the template changes, so a re-apply cannot
// roll it. The mcp template must carry a deploy-id annotation driven by a
// variable whose default adds nothing (so an apply that omits it does not
// force a revision on its own).
func TestMCPRevisionCanBeRolledByDeployID(t *testing.T) {
	run := tfFiles(t)["run.tf"]
	svc := block(t, run, `resource "google_cloud_run_v2_service" "mcp"`)
	tmpl := block(t, svc, "template")
	m := regexp.MustCompile(`(?m)^\s*annotations\s*=\s*(.+)$`).FindStringSubmatch(tmpl)
	if m == nil || !strings.Contains(m[1], "var.mcp_deploy_id") {
		t.Fatalf("mcp template must set annotations from var.mcp_deploy_id (revision-level), got %v", m)
	}
	// The annotation must be on the revision template, not the service.
	before := svc[:strings.Index(svc, "template {")]
	if strings.Contains(before, "mcp_deploy_id") {
		t.Error("mcp_deploy_id must annotate the revision template, not the service")
	}
	if !regexp.MustCompile(`var\.mcp_deploy_id\s*==\s*""\s*\?\s*\{\s*\}`).MatchString(m[1]) {
		t.Errorf("an empty mcp_deploy_id must add no annotation: %s", m[1])
	}
	var vars string
	for _, src := range tfFiles(t) {
		if strings.Contains(src, `variable "mcp_deploy_id"`) {
			vars = block(t, src, `variable "mcp_deploy_id"`)
		}
	}
	if vars == "" {
		t.Fatal("variable mcp_deploy_id is not declared")
	}
	mustContain(t, "variable mcp_deploy_id", vars, `default = ""`, "type = string")
}
