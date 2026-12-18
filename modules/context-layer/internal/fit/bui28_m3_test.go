package fit

import (
	"strings"
	"testing"
)

// BUI-28 review 114-r2 (Security Reviewer SA-RPT-118 s5.2 M3 and s5.3 R3).

// The detective control: a log metric on AddSecretVersion for the mcp-auth-tokens registry and a
// record-only WARNING policy on it (no channel), gated like every policy on manage_alerts.
func TestBUI28M3_TokenRegistryChangeIsRecorded(t *testing.T) {
	audit := tfFiles(t)["audit.tf"]
	m := norm(block(t, audit, `resource "google_logging_metric" "mcp_token_registry_version_added"`))
	mustContain(t, "registry metric", m,
		`protoPayload.serviceName="secretmanager.googleapis.com"`,
		`protoPayload.methodName="google.cloud.secretmanager.v1.SecretManagerService.AddSecretVersion"`,
		`protoPayload.resourceName=~"/secrets/mcp-auth-tokens(/|$)"`)
	if strings.Contains(m, `\`) {
		t.Error("the filter must not contain a backslash (SA-440)")
	}
	p := norm(block(t, audit, `resource "google_monitoring_alert_policy" "mcp_token_registry_version_added"`))
	mustContain(t, "registry policy", p,
		"count = var.manage_alerts ? 1 : 0",
		`severity = "WARNING"`,
		"notification_channels = []",
		"logging.googleapis.com/user/mcp_token_registry_version_added")
}

// The docs say the token path is retired and R3 binds only a re-grant of self-chat approval.
func TestBUI28M3_DocsRetireTokenApprovalAndScopeR3(t *testing.T) {
	rb := read(t, "docs/RUNBOOK.md")
	mustContain(t, "RUNBOOK", rb,
		"While P is off, the Option R card is the only approval path.",
		"hard precondition only for ever re-granting self-chat approval",
		"token approval is disabled; use the R card",
		"is seeded `required = false`")
	if strings.Contains(rb, "still OPEN, and live for every non-test send since migration 058") {
		t.Error("RUNBOOK step 5 still makes the device-id spike a precondition for R-card WhatsApp sends")
	}
	mustContain(t, "AGENTS.md", read(t, "AGENTS.md"), "Token approval retired (BUI-28 M3, migration 058)", "outbox.notice_policy")
	mustContain(t, "DECISIONS", read(t, "docs/DECISIONS.md"), "Review 114-r2 (Security Reviewer SA-RPT-118)")
	script := read(t, "scripts/rotate-mcp-token.sh")
	mustContain(t, "rotate-mcp-token.sh", script, `if [[ "${template}" == "owner-approver" ]]; then`, "token approval is disabled; use the R card")
	// The refusal comes before the token is generated.
	if strings.Index(script, "token approval is disabled; use the R card") > strings.Index(script, "secrets.token_urlsafe") {
		t.Error("the approve-tool refusal must run before a token is generated")
	}
}
