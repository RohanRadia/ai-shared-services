package fit

// BUI-24 alert routing (Security Reviewer SA-RPT-111, owner 3 Dec 2026 07:47
// Europe/London): no Cloud Monitoring mail to Gmail, no no-severity mail at
// all. One critical email channel (var.alert_email_critical, the owner
// address); every policy has a severity; the CRITICAL set and the AC-S
// security/data-loss ERROR set use that channel; everything else is
// record-only. Policy addresses never change (count on var.manage_alerts).
// This file names no email address: values are read from variables.tf.

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var bui24PolicyRe = regexp.MustCompile(`resource "google_monitoring_alert_policy" "(\w+)"`)

// Address-shaped literal. Service-account principals are filtered separately.
var bui24AddrRe = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[a-z]{2,}`)

var bui24Crit = map[string]string{
	"sql_down":                      "CRITICAL",
	"bridge_uptime_absent":          "CRITICAL",
	"billing_cap_function_failed":   "CRITICAL",
	"s1_project_iam_change":         "CRITICAL",
	"s2_sa_key_or_create":           "CRITICAL",
	"s6_logging_monitoring_tamper":  "CRITICAL",
	"secret_access":                 "CRITICAL",
	"send_audit_chain_broken":       "CRITICAL",
	"sec_deployer_sa_iam_change":    "CRITICAL",
	"sec_github_wif_changed":        "CRITICAL",
	"sec_deployer_privileged_grant": "CRITICAL",
	"approval_signcount_regressed":  "CRITICAL",
	"housekeeping_observe_absent":   "CRITICAL",
	"s3_oslogin_key_import":         "CRITICAL",
	"firewall_changes":              "ERROR",
	"bridge_control_plane_changes":  "ERROR",
	"s8_egress_denies_sustained":    "ERROR",
	"backup_sql_failed":             "ERROR",
	"backup_session_disk_failed":    "ERROR",
	"mcp_auth_failed":               "ERROR",
}

var bui24None = map[string]string{
	"job_failed":                "ERROR",
	"approval_orphan":           "ERROR",
	"sql_cpu_high":              "WARNING",
	"bridge_memory_high":        "WARNING",
	"network_changes":           "WARNING",
	"bridge_release_notice":     "WARNING",
	"sec_deployer_sa_token_use": "WARNING",
	// BUI-28 M3 (SA-RPT-118): record-only detective control on new mcp-auth-tokens versions.
	"mcp_token_registry_version_added": "WARNING",
}

const bui24CritChannels = "notification_channels = [google_monitoring_notification_channel.critical[0].id]"

// bui24Policies returns every alert policy block keyed by resource name.
func bui24Policies(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for name, src := range tfFiles(t) {
		for _, m := range bui24PolicyRe.FindAllStringSubmatch(src, -1) {
			if _, dup := out[m[1]]; dup {
				t.Fatalf("alert policy %s defined twice", m[1])
			}
			out[m[1]] = block(t, src, m[0])
		}
		_ = name
	}
	return out
}

func TestBUI24OldGmailChannelIsGone(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(root(t), "infra/terraform/*.tf"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no terraform files: %v", err)
	}
	channels := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b) // raw: comments count too
		if strings.Contains(s, "google_monitoring_notification_channel.email") ||
			strings.Contains(s, `resource "google_monitoring_notification_channel" "email"`) {
			t.Errorf("%s still references the old Gmail channel", filepath.Base(f))
		}
		channels += strings.Count(s, `resource "google_monitoring_notification_channel"`)
	}
	if channels != 1 {
		t.Errorf("want exactly one notification channel resource, got %d", channels)
	}
	mustNotContain(t, "moved.tf", read(t, "infra/terraform/moved.tf"), "google_monitoring_notification_channel", "google_monitoring_alert_policy")
}

func TestBUI24CriticalChannel(t *testing.T) {
	audit := tfFiles(t)["audit.tf"]
	ch := block(t, audit, `resource "google_monitoring_notification_channel" "critical"`)
	mustContain(t, "critical channel", norm(ch),
		"count = var.manage_alerts ? 1 : 0",
		`type = "email"`,
		"email_address = var.alert_email_critical",
		`display_name = "Context layer critical"`,
	)
	mustNotContain(t, "critical channel", ch, "lifecycle", "var.alert_email ")
	if bui24AddrRe.MatchString(ch) {
		t.Error("critical channel must take its address from var.alert_email_critical, not a literal")
	}

	vars := tfFiles(t)["variables.tf"]
	mv := norm(block(t, vars, `variable "manage_alerts"`))
	mustContain(t, "manage_alerts", mv, "type = bool", "default = true")

	ac := block(t, vars, `variable "alert_email_critical"`)
	mustContain(t, "alert_email_critical", norm(ac), "validation {",
		`contains([for e in split(",", var.owner_emails) : trimspace(e)], var.alert_email_critical)`)
	em := regexp.MustCompile(`error_message\s*=\s*"([^"]*)"`).FindStringSubmatch(ac)
	if em == nil || bui24AddrRe.MatchString(em[1]) {
		t.Error("alert_email_critical needs an error_message with no address in it")
	}
	def := regexp.MustCompile(`default\s*=\s*"([^"]*)"`)
	crit := def.FindStringSubmatch(ac)
	owner := def.FindStringSubmatch(block(t, vars, `variable "owner_emails"`))
	legacy := def.FindStringSubmatch(block(t, vars, `variable "alert_email"`))
	if crit == nil || owner == nil || legacy == nil {
		t.Fatal("alert_email_critical, owner_emails and alert_email need string defaults")
	}
	if crit[1] == "" || crit[1] != strings.TrimSpace(owner[1]) || strings.Contains(owner[1], ",") {
		t.Error("alert_email_critical default must be exactly the single owner_emails default")
	}
	if crit[1] == legacy[1] {
		t.Error("alert_email_critical must not be the legacy alert_email default")
	}
	if !bui24AddrRe.MatchString(crit[1]) {
		t.Error("alert_email_critical default must be a valid email address")
	}
	mustContain(t, "send_from_address", block(t, vars, `variable "send_from_address"`), "validation {", `var.send_from_address == "" || can(regex(`)
	// AC-A / AC-C 4: alert_email stays non-empty; it no longer drives a channel.
	if !bui24AddrRe.MatchString(legacy[1]) {
		t.Error("alert_email must keep a non-empty default (emptying it is forbidden)")
	}
	if !regexp.MustCompile(`default\s*=\s*false`).MatchString(block(t, vars, `variable "c18_oslogin_audit"`)) {
		t.Error("c18_oslogin_audit must stay default false (SA-RPT-111 AC-C 4)")
	}
}

func TestBUI24EveryPolicySeverityAndRouting(t *testing.T) {
	pol := bui24Policies(t)
	if len(pol) != 28 {
		t.Errorf("want 28 alert policies (27 live in this root plus the gated S3), got %d", len(pol))
	}
	var names []string
	for n := range pol {
		names = append(names, n)
	}
	sort.Strings(names)
	sevRe := regexp.MustCompile(`(?m)^\s*severity\s*=\s*"(CRITICAL|ERROR|WARNING)"\s*$`)
	countRe := regexp.MustCompile(`(?m)^\s*count\s*=\s*(.+)$`)
	for _, n := range names {
		b := pol[n]
		want, crit := bui24Crit[n]
		if !crit {
			var ok bool
			if want, ok = bui24None[n]; !ok {
				t.Errorf("%s: not classified in the BUI-24 routing table", n)
				continue
			}
		}
		m := sevRe.FindStringSubmatch(b)
		if m == nil {
			t.Errorf("%s: no severity", n)
		} else if m[1] != want {
			t.Errorf("%s: severity %s, want %s", n, m[1], want)
		}
		c := countRe.FindStringSubmatch(b)
		if c == nil || !strings.Contains(c[1], "var.manage_alerts") || strings.Contains(c[1], "alert_email") {
			t.Errorf("%s: count must use var.manage_alerts and not var.alert_email", n)
		}
		if strings.Count(b, "notification_channels") != 1 {
			t.Errorf("%s: want exactly one notification_channels", n)
		}
		isLog := strings.Contains(b, "condition_matched_log")
		hasPrompt := strings.Contains(b, `notification_prompts = ["OPENED"]`)
		if crit {
			if !strings.Contains(b, bui24CritChannels) {
				t.Errorf("%s: must route to the critical channel", n)
			}
			if !isLog && !hasPrompt {
				t.Errorf("%s: emailing threshold/absent policy needs notification_prompts = [\"OPENED\"]", n)
			}
		} else {
			if !regexp.MustCompile(`(?m)^\s*notification_channels\s*=\s*\[\]\s*$`).MatchString(b) {
				t.Errorf("%s: must be record-only (notification_channels = [])", n)
			}
			if strings.Contains(b, "notification_channel.") {
				t.Errorf("%s: record-only policy references a channel", n)
			}
		}
		if isLog && strings.Contains(b, "notification_prompts") {
			t.Errorf("%s: log-match policy must not set notification_prompts", n)
		}
		if bui24NonSAAddr(b) {
			t.Errorf("%s: policy contains an email address literal", n)
		}
	}
	for n := range bui24Crit {
		if _, ok := pol[n]; !ok {
			t.Errorf("%s: critical-set policy missing", n)
		}
	}
	for n := range bui24None {
		if _, ok := pol[n]; !ok {
			t.Errorf("%s: record-only policy missing", n)
		}
	}

	// AC-H: job_failed is ERROR, record-only, prompts OPENED as a guard only.
	jf := pol["job_failed"]
	mustContain(t, "job_failed", jf, `severity     = "ERROR"`, "notification_channels = []", `notification_prompts = ["OPENED"]`)
	mustContain(t, "housekeeping_observe_absent", pol["housekeeping_observe_absent"], `severity     = "CRITICAL"`, bui24CritChannels, `notification_prompts = ["OPENED"]`)
	// S3 stays off unless c18_oslogin_audit (not enabled here).
	mustContain(t, "s3_oslogin_key_import", pol["s3_oslogin_key_import"], "count        = !var.manage_alerts || !var.c18_oslogin_audit ? 0 : 1")
	mustContain(t, "bridge_control_plane_changes", pol["bridge_control_plane_changes"], "create_before_destroy = true")
}

func TestBUI24NotesBudgetUsesCriticalChannel(t *testing.T) {
	src := tfFiles(t)["notes_vertex_budget.tf"]
	r := norm(block(t, src, `dynamic "all_updates_rule"`))
	mustContain(t, "notes budget all_updates_rule", r,
		"for_each = var.manage_alerts ? [1] : []",
		"monitoring_notification_channels = [google_monitoring_notification_channel.critical[0].id]")
	if bui24NonSAAddr(src) {
		t.Error("notes_vertex_budget.tf contains an email address literal")
	}
}

// TestBUI24NoNewAddressLiterals: variables.tf may hold address literals only
// as the owner_emails / send_from_address / alert_email / alert_email_critical
// values (plus the pre-existing operator_members example); the BUI-24 doc
// sections hold none.
func TestBUI24NoNewAddressLiterals(t *testing.T) {
	vars := tfFiles(t)["variables.tf"]
	allowed := map[string]bool{}
	for _, v := range []string{"owner_emails", "send_from_address", "alert_email", "alert_email_critical", "operator_members"} {
		for _, a := range bui24AddrRe.FindAllString(block(t, vars, `variable "`+v+`"`), -1) {
			allowed[a] = true
		}
	}
	for _, a := range bui24AddrRe.FindAllString(vars, -1) {
		if !allowed[a] {
			t.Error("variables.tf: an address literal appears outside the allowed variables")
		}
	}
	for _, v := range []string{"manage_alerts"} {
		if bui24AddrRe.MatchString(block(t, vars, `variable "`+v+`"`)) {
			t.Errorf("variables.tf: %s holds an address literal", v)
		}
	}

	runbook := bui24Raw(t, "docs/RUNBOOK.md")
	i := strings.Index(runbook, "## Alert routing (BUI-24)")
	if i < 0 {
		t.Fatal("docs/RUNBOOK.md: missing the Alert routing (BUI-24) section")
	}
	sec := runbook[i+3:]
	if j := strings.Index(sec, "\n## "); j >= 0 {
		sec = sec[:j]
	}
	mustContain(t, "RUNBOOK BUI-24", sec, "alert_email_critical", "Record-only", "--allow", `state%3D%22OPEN%22`)
	if bui24AddrRe.MatchString(sec) {
		t.Error("RUNBOOK Alert routing (BUI-24) section contains an address")
	}

	dec := bui24Raw(t, "docs/DECISIONS.md")
	k := strings.Index(dec, "BUI-24 alert routing")
	if k < 0 {
		t.Fatal("docs/DECISIONS.md: missing the BUI-24 alert routing entry")
	}
	entry := dec[k:]
	if j := strings.Index(entry[1:], "\n## "); j >= 0 {
		entry = entry[:j+1]
	}
	mustContain(t, "DECISIONS BUI-24", entry, "SA-RPT-111", "07:47", "all_updates_rule")
	if bui24AddrRe.MatchString(entry) {
		t.Error("DECISIONS BUI-24 entry contains an address")
	}

	for _, f := range []string{"docs/RUNBOOK.md", "docs/SETUP.md", "docs/runbooks/security-retest-fixes.md"} {
		for _, line := range strings.Split(bui24Raw(t, f), "\n") {
			if strings.Contains(line, "alert_email_critical") && bui24AddrRe.MatchString(line) {
				t.Errorf("%s: a line about alert_email_critical carries an address", f)
			}
		}
	}
}

// bui24NonSAAddr reports an address literal that is not a service-account
// principal (those are resource ids, not inboxes).
func bui24NonSAAddr(s string) bool {
	for _, a := range bui24AddrRe.FindAllString(s, -1) {
		if !strings.HasSuffix(a, ".iam.gserviceaccount.com") && !strings.HasSuffix(a, ".gserviceaccount.com") {
			return true
		}
	}
	return false
}

// bui24Raw reads a file as is (read() drops Markdown headings as comments).
func bui24Raw(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root(t), rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
