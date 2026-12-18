package fit

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// SA-440: three log-match filters never matched because a Terraform heredoc
// does not unescape, so "\\." reached Logging as a literal backslash plus any
// character. These tests state the intent (the filters must match real Compute
// audit-log method names) and do not mirror the implementation text.

// realComputeMethods are Compute audit-log methodNames confirmed in
// https://cloud.google.com/compute/docs/audit-logging ("v1." prefix; the beta
// and alpha APIs log "beta." / "alpha."), and for the main ones also seen in
// this project's Admin Activity logs on 21-22 Nov 2026.
var realComputeMethods = map[string]bool{}

func init() {
	for _, m := range strings.Fields(`
		instances.insert instances.delete instances.start instances.stop instances.reset
		instances.addAccessConfig instances.deleteAccessConfig instances.updateNetworkInterface
		instances.setMetadata instances.setTags instances.setServiceAccount instances.attachDisk
		instances.detachDisk instances.setIamPolicy instances.updateShieldedInstanceConfig
		instances.setMachineType instances.setScheduling instances.setLabels
		firewalls.insert firewalls.patch firewalls.update firewalls.delete
		networks.insert networks.patch networks.delete networks.addPeering networks.removePeering
		networks.updatePeering networks.switchToCustomMode
		subnetworks.insert subnetworks.patch subnetworks.delete subnetworks.expandIpCidrRange`) {
		realComputeMethods[m] = true
	}
}

type logFilter struct{ name, text string }

// alertFilters returns every `<name> = <<-EOT ... EOT` heredoc in locals of alerts.tf.
func alertFilters(t *testing.T) []logFilter {
	t.Helper()
	src := tfFiles(t)["alerts.tf"]
	re := regexp.MustCompile(`(?s)(\w+_filter)\s*=\s*<<-EOT\n(.*?)\n\s*EOT`)
	ms := re.FindAllStringSubmatch(src, -1)
	var out []logFilter
	for _, m := range ms {
		out = append(out, logFilter{m[1], m[2]})
	}
	if len(out) < 3 {
		t.Fatalf("alerts.tf: found %d filter heredocs, want at least 3", len(out))
	}
	return out
}

func methodRegexes(f logFilter) []string {
	var res []string
	for _, m := range regexp.MustCompile(`methodName=~"([^"]*)"`).FindAllStringSubmatch(f.text, -1) {
		res = append(res, m[1])
	}
	return res
}

func TestAlertFiltersHaveNoBackslash(t *testing.T) {
	for _, f := range alertFilters(t) {
		if strings.Contains(f.text, `\`) {
			t.Errorf("%s: contains a backslash. A heredoc does not unescape it, so Logging sees a literal backslash and the filter never matches. Use [.] for a dot.", f.name)
		}
	}
}

func TestAlertFiltersAreUsedFromLocalsOnly(t *testing.T) {
	files := tfFiles(t)
	a := files["alerts.tf"]
	c18 := files["alerts_c18.tf"]
	// Policies and metrics must reference the checked locals, not carry their own inline filter.
	rest := regexp.MustCompile(`(?s)locals \{.*?\n\}\n`).ReplaceAllString(a, "")
	if strings.Contains(rest, "methodName") {
		t.Error("alerts.tf: a methodName filter is written outside locals; every log filter must come from a local so it is tested")
	}
	for _, name := range []string{"firewall_change_filter", "network_change_filter"} {
		if n := strings.Count(rest, "local."+name); n != 2 {
			t.Errorf("local.%s used %d times, want 2 (the log metric and the alert policy)", name, n)
		}
	}
	// c-18 split (Security Reviewer 14.22 / 14.23): the metric still counts every
	// control-plane change; the email policy uses the split email filter.
	if n := strings.Count(rest, "local.bridge_vm_change_filter"); n != 1 {
		t.Errorf("local.bridge_vm_change_filter used %d times outside locals, want 1 (the log metric)", n)
	}
	if n := strings.Count(rest, "local.bridge_vm_email_filter"); n != 1 {
		t.Errorf("local.bridge_vm_email_filter used %d times, want 1 (the email policy)", n)
	}
	mustContain(t, "bridge_vm_email_filter", a, `${local.bridge_vm_change_filter}\nNOT ${local.bridge_vm_notice_clause}\nNOT ${local.bridge_vm_pin_add_clause}`)
	// Shared notice clause: both the email policy (via NOT) and the record-only
	// notice policy in alerts_c18.tf must use the same local, not a copy.
	if n := strings.Count(a+c18, "local.bridge_vm_notice_clause"); n != 2 {
		t.Errorf("local.bridge_vm_notice_clause used %d times, want 2 (email filter composition and the notice policy)", n)
	}
	mustContain(t, "alerts_c18.tf notice policy", c18, `${local.bridge_vm_notice_clause}`)
}

func TestAlertFilterMethodsAreRealComputeMethods(t *testing.T) {
	for _, f := range alertFilters(t) {
		for _, rx := range methodRegexes(f) {
			// Every alternative must be a real Compute method.
			m := regexp.MustCompile(`compute\[\.\](\(?[A-Za-z|]+\)?)\[\.\]\(([A-Za-z|]+)\)\$$`).FindStringSubmatch(rx)
			if m == nil {
				t.Errorf("%s: methodName regex %q is not of the form compute[.]<resource or (r1|r2)>[.](a|b|c)$", f.name, rx)
				continue
			}
			resources := strings.Split(strings.Trim(m[1], "()"), "|")
			// Each alternative must be a real method of at least one listed resource.
			for _, alt := range strings.Split(m[2], "|") {
				ok := false
				for _, res := range resources {
					ok = ok || realComputeMethods[res+"."+alt]
				}
				if !ok {
					t.Errorf("%s: %v.%s is not a real Compute audit-log method", f.name, resources, alt)
				}
			}
		}
	}
}

func filterNamed(t *testing.T, name string) logFilter {
	t.Helper()
	for _, f := range alertFilters(t) {
		if f.name == name {
			return f
		}
	}
	t.Fatalf("no filter %s", name)
	return logFilter{}
}

// matches runs the filter's methodName regex (RE2, as Logging uses) on a name.
func matches(t *testing.T, f logFilter, method string) bool {
	t.Helper()
	rxs := methodRegexes(f)
	if len(rxs) != 1 {
		t.Fatalf("%s: want one methodName regex, got %d", f.name, len(rxs))
	}
	return regexp.MustCompile(rxs[0]).MatchString(method)
}

func TestAlertFiltersMatchRealLoggedMethods(t *testing.T) {
	fw := filterNamed(t, "firewall_change_filter")
	for _, m := range []string{"v1.compute.firewalls.patch", "v1.compute.firewalls.insert", "v1.compute.firewalls.delete", "beta.compute.firewalls.update"} {
		if !matches(t, fw, m) {
			t.Errorf("firewall filter does not match %s", m)
		}
	}
	for _, m := range []string{"v1.compute.firewalls.get", "v1.compute.networks.patch", "v1.compute.firewalls.patchX"} {
		if matches(t, fw, m) {
			t.Errorf("firewall filter must not match %s", m)
		}
	}
	nw := filterNamed(t, "network_change_filter")
	for _, m := range []string{"v1.compute.networks.patch", "v1.compute.networks.addPeering", "v1.compute.subnetworks.insert", "v1.compute.networks.switchToCustomMode"} {
		if !matches(t, nw, m) {
			t.Errorf("network filter does not match %s", m)
		}
	}
	vm := filterNamed(t, "bridge_vm_change_filter")
	for _, m := range strings.Fields(`insert delete start stop reset addAccessConfig deleteAccessConfig updateNetworkInterface setMetadata setTags
		setServiceAccount attachDisk detachDisk setIamPolicy updateShieldedInstanceConfig setMachineType setScheduling`) {
		for _, v := range []string{"v1", "beta", "alpha"} {
			if !matches(t, vm, v+".compute.instances."+m) {
				t.Errorf("VM control-plane filter does not match %s.compute.instances.%s", v, m)
			}
		}
	}
	for _, m := range []string{"v1.compute.instances.get", "v1.compute.instances.list", "v1.compute.disks.insert", "v1.compute.instances.insertX", "compute.instances.insert"} {
		if matches(t, vm, m) {
			t.Errorf("VM control-plane filter must not match %s", m)
		}
	}
	// Scoped to the one instance, on the instance resource type.
	mustContain(t, "bridge_vm_change_filter", vm.text, `resource.type="gce_instance"`, "protoPayload.resourceName=~", "/instances/${google_compute_instance.bridge.name}$")
	rn := regexp.MustCompile(`resourceName=~"([^"]*)"`).FindStringSubmatch(strings.ReplaceAll(vm.text, "${google_compute_instance.bridge.name}", "context-bridge"))
	if rn == nil {
		t.Fatal("no resourceName regex")
	}
	rr := regexp.MustCompile(rn[1])
	if !rr.MatchString("projects/p/zones/europe-west2-a/instances/context-bridge") || rr.MatchString("projects/p/zones/europe-west2-a/instances/other-vm") {
		t.Error("resourceName regex must match context-bridge and nothing else")
	}
}

// SA-444: the bridge VM alert is a new, enabled policy, created before the
// old disabled one is destroyed.
func TestBridgeControlPlanePolicy(t *testing.T) {
	src := read(t, "infra/terraform/alerts.tf")
	if strings.Contains(src, `resource "google_monitoring_alert_policy" "bridge_access_config_changes"`) {
		t.Error(`alerts.tf: the old policy bridge_access_config_changes must be gone (it is disabled live and ignores updates)`)
	}
	i := strings.Index(src, `resource "google_monitoring_alert_policy" "bridge_control_plane_changes" {`)
	if i < 0 {
		t.Fatal("alerts.tf: missing alert policy bridge_control_plane_changes")
	}
	block := src[i:]
	if j := strings.Index(block, "\n}\n"); j > 0 {
		block = block[:j]
	}
	for _, want := range []string{
		`display_name = "Bridge VM control-plane change"`,
		"enabled      = true",
		"filter = local.bridge_vm_email_filter",
		"create_before_destroy = true",
		"notification_channels = [google_monitoring_notification_channel.critical[0].id]",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("bridge_control_plane_changes: missing %q", want)
		}
	}

	// c-18 split: the email policy is every control-plane change minus the
	// shared notice clause. Added or removed metadata keys are excluded from
	// the notice, so they always fall through to email.
	notice := bridgeNoticeClause(t)
	mustContain(t, "bridge_vm_notice_clause", notice,
		`AND NOT protoPayload.metadata.instanceMetadataDelta.addedMetadataKeys:*`,
		`AND NOT protoPayload.metadata.instanceMetadataDelta.removedMetadataKeys:*`,
	)
	deny := modifiedKeyDenyList(t, notice)
	for _, k := range []string{"context-dav-enabled", "context-worker-enabled", "context-notes-enabled", "context-reconcile-enabled", "context-notes-embedder", "context-imap-mailboxes", "context-mail-dispatch-enabled", "context-whatsapp-dispatch-enabled", "context-send-from-address", "user-data", "container-image"} {
		if !deny[k] {
			t.Errorf("bridge_vm_notice_clause deny-list missing %q", k)
		}
	}
}

func bridgeNoticeClause(t *testing.T) string {
	t.Helper()
	m := regexp.MustCompile(`(?s)bridge_vm_notice_clause\s*=\s*<<-EOT\n(.*?)\n\s*EOT`).FindStringSubmatch(tfFiles(t)["alerts.tf"])
	if m == nil {
		t.Fatal("alerts.tf: missing local.bridge_vm_notice_clause heredoc")
	}
	return m[1]
}

func modifiedKeyDenyList(t *testing.T, notice string) map[string]bool {
	t.Helper()
	m := regexp.MustCompile(`modifiedMetadataKeys=\(([^)]*)\)`).FindStringSubmatch(notice)
	if m == nil {
		t.Fatal("bridge_vm_notice_clause: no modifiedMetadataKeys deny-list")
	}
	out := map[string]bool{}
	for _, k := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(m[1], -1) {
		out[k[1]] = true
	}
	if len(out) == 0 {
		t.Fatal("bridge_vm_notice_clause: empty modifiedMetadataKeys deny-list")
	}
	return out
}

// pinAddEvent is a synthetic Compute Admin Activity setMetadata, used to
// check the pin-add exception against Cloud Logging repeated-field semantics.
type pinAddEvent struct {
	method, resource, principal string
	added, removed, modified    []string
}

func repeatedHas(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

func repeatedHasOtherThan(values []string, want string) bool {
	if len(values) == 0 {
		return true // missing or empty field is not equal to want
	}
	for _, v := range values {
		if v != want {
			return true
		}
	}
	return false
}

// pinAddClauseMatches evaluates the required pin-add exception shape
// (SA-RPT-67): setMetadata on context-bridge by the exact deployer
// principal, addedMetadataKeys is exactly context-imap-mailboxes
// ("=" and NOT "!="), and no removed or modified keys.
func pinAddClauseMatches(e pinAddEvent) bool {
	switch e.method {
	case "v1.compute.instances.setMetadata", "beta.compute.instances.setMetadata", "alpha.compute.instances.setMetadata":
	default:
		return false
	}
	if !regexp.MustCompile(`/instances/context-bridge$`).MatchString(e.resource) {
		return false
	}
	if e.principal != "context-deployer@example-gcp-project.iam.gserviceaccount.com" {
		return false
	}
	if !repeatedHas(e.added, "context-imap-mailboxes") {
		return false
	}
	if repeatedHasOtherThan(e.added, "context-imap-mailboxes") {
		return false // AND NOT addedMetadataKeys!="context-imap-mailboxes"
	}
	if len(e.removed) > 0 || len(e.modified) > 0 {
		return false
	}
	return true
}

func pinAddClause(t *testing.T) string {
	t.Helper()
	m := regexp.MustCompile(`(?s)bridge_vm_pin_add_clause\s*=\s*<<-EOT\n(.*?)\n\s*EOT`).FindStringSubmatch(tfFiles(t)["alerts.tf"])
	if m == nil {
		t.Fatal("alerts.tf: missing local.bridge_vm_pin_add_clause heredoc")
	}
	return m[1]
}

// SA-RPT-66: a named, separate exception quiets the control-plane email only
// for a first add of context-imap-mailboxes on context-bridge by
// context-deployer@. It is not folded into the release/rate notice. The
// notice clause keeps AND NOT addedMetadataKeys:*.
func TestBridgeControlPlanePinAddException(t *testing.T) {
	src := tfFiles(t)["alerts.tf"]
	c18 := tfFiles(t)["alerts_c18.tf"]
	clause := pinAddClause(t)

	if strings.Contains(clause, `\`) {
		t.Error("bridge_vm_pin_add_clause: contains a backslash. A heredoc does not unescape it, so Logging sees a literal backslash and the filter never matches. Use [.] for a dot.")
	}
	if strings.Contains(c18, "bridge_vm_pin_add_clause") {
		t.Error("alerts_c18.tf: pin-add exception must not be folded into the release/rate notice policy")
	}
	if n := strings.Count(src, "local.bridge_vm_pin_add_clause"); n != 1 {
		t.Errorf("local.bridge_vm_pin_add_clause used %d times, want 1 (email filter composition only)", n)
	}

	mustContain(t, "bridge_vm_pin_add_clause", clause,
		`protoPayload.methodName=~"^(v1|beta|alpha)[.]compute[.]instances[.]setMetadata$"`,
		`protoPayload.resourceName=~"/instances/${google_compute_instance.bridge.name}$"`,
		`protoPayload.authenticationInfo.principalEmail="context-deployer@${var.project_id}.iam.gserviceaccount.com"`,
		`protoPayload.metadata.instanceMetadataDelta.addedMetadataKeys="context-imap-mailboxes"`,
		`AND NOT protoPayload.metadata.instanceMetadataDelta.addedMetadataKeys!="context-imap-mailboxes"`,
		`AND NOT protoPayload.metadata.instanceMetadataDelta.removedMetadataKeys:*`,
		`AND NOT protoPayload.metadata.instanceMetadataDelta.modifiedMetadataKeys:*`,
	)
	if strings.Contains(clause, "principalEmail=~") {
		t.Error("bridge_vm_pin_add_clause: principal must be an exact match, not a regex")
	}
	if strings.Contains(clause, "addedMetadataKeys:*") {
		t.Error("bridge_vm_pin_add_clause: must not use a broad addedMetadataKeys:* exclusion; that stays on the notice clause only")
	}

	// Exclusive add: every other known / deny-listed key is rejected, and
	// the pin key itself is not in that negative list (or the exception
	// would never match).
	m := regexp.MustCompile(`addedMetadataKeys=\(([^)]*)\)`).FindStringSubmatch(clause)
	if m == nil {
		t.Fatal("bridge_vm_pin_add_clause: no exclusive addedMetadataKeys negative list")
	}
	keys := map[string]bool{}
	for _, k := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(m[1], -1) {
		keys[k[1]] = true
	}
	if keys["context-imap-mailboxes"] {
		t.Error("bridge_vm_pin_add_clause: exclusive add list must not include context-imap-mailboxes")
	}
	for _, k := range []string{"startup-script", "startup-script-url", "shutdown-script", "enable-oslogin", "enable-oslogin-2fa", "block-project-ssh-keys", "ssh-keys", "sshKeys", "release-repo", "context-dav-enabled", "context-worker-enabled", "context-notes-enabled", "context-reconcile-enabled", "context-notes-embedder", "user-data", "container-image", "context-release", "context-processor-rate"} {
		if !keys[k] {
			t.Errorf("bridge_vm_pin_add_clause exclusive add list missing %q", k)
		}
	}

	// The notice clause is unchanged: added keys stay out of the release notice.
	notice := bridgeNoticeClause(t)
	mustContain(t, "bridge_vm_notice_clause", notice,
		`AND NOT protoPayload.metadata.instanceMetadataDelta.addedMetadataKeys:*`,
		`AND NOT protoPayload.metadata.instanceMetadataDelta.removedMetadataKeys:*`,
	)
	deny := modifiedKeyDenyList(t, notice)
	if !deny["context-imap-mailboxes"] {
		t.Error("bridge_vm_notice_clause deny-list must still include context-imap-mailboxes so a later modify of the pin emails")
	}

	// Logging repeated-field semantics for the exclusive-add pair:
	// field="X" is true if any value equals X; field!="X" is true if any
	// value is not X (or the field is empty). So "pin plus ANY other key"
	// (known or unknown) fails the clause and still emails.
	deployer := "context-deployer@example-gcp-project.iam.gserviceaccount.com"
	inst := "projects/example-gcp-project/zones/europe-west2-a/instances/context-bridge"
	base := pinAddEvent{
		method:    "v1.compute.instances.setMetadata",
		resource:  inst,
		principal: deployer,
	}
	cases := []struct {
		name string
		ev   pinAddEvent
		want bool
	}{
		{"pin only", pinAddEvent{method: base.method, resource: inst, principal: deployer, added: []string{"context-imap-mailboxes"}}, true},
		{"pin + unknown key", pinAddEvent{method: base.method, resource: inst, principal: deployer, added: []string{"context-imap-mailboxes", "unlisted-key"}}, false},
		{"pin + known key", pinAddEvent{method: base.method, resource: inst, principal: deployer, added: []string{"context-imap-mailboxes", "startup-script"}}, false},
		{"another principal", pinAddEvent{method: base.method, resource: inst, principal: "owner-alerts@example.com", added: []string{"context-imap-mailboxes"}}, false},
		{"a modify of the pin", pinAddEvent{method: base.method, resource: inst, principal: deployer, modified: []string{"context-imap-mailboxes"}}, false},
		{"another instance", pinAddEvent{method: base.method, resource: "projects/example-gcp-project/zones/europe-west2-a/instances/other-vm", principal: deployer, added: []string{"context-imap-mailboxes"}}, false},
		{"a removal of the pin", pinAddEvent{method: base.method, resource: inst, principal: deployer, removed: []string{"context-imap-mailboxes"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pinAddClauseMatches(tc.ev); got != tc.want {
				t.Errorf("pinAddClauseMatches(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

// SA-444: Monitoring rejects (or, on update, may silently ignore) a policy
// or condition display_name longer than 100 characters.
func TestAlertDisplayNamesFitMonitoringLimit(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(root(t), "infra", "terraform", "*.tf"))
	if err != nil {
		t.Fatal(err)
	}
	rx := regexp.MustCompile(`(?m)^\s*display_name\s*=\s*"([^"]*)"`)
	checked := 0
	for _, f := range files {
		rel, _ := filepath.Rel(root(t), f)
		src := read(t, rel)
		if !strings.Contains(src, `resource "google_monitoring_alert_policy"`) {
			continue
		}
		for _, m := range rx.FindAllStringSubmatch(src, -1) {
			checked++
			if n := len([]rune(m[1])); n > 100 {
				t.Errorf("%s: display_name %q is %d characters; the Monitoring limit is 100", rel, m[1], n)
			}
		}
	}
	if checked < 10 {
		t.Fatalf("found only %d display_name values in alert policy files", checked)
	}
}
