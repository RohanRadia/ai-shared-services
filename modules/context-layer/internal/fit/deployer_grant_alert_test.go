package fit

import (
	"strings"
	"testing"
)

// L3 (SA-RPT-20261124-19): a privileged or outside grant by the deployer
// emails. M2 (scoping the deployer's own roles) was accepted as a risk by
// the owner on 24 Nov 2026, so only the detection control lands.

// L3: the deployer adding a privileged role or an outside member emails.
func TestDeployerPrivilegedGrantAlert(t *testing.T) {
	src := tfFiles(t)["alerts_deployer_grants.tf"]
	if src == "" {
		t.Fatal("infra/terraform/alerts_deployer_grants.tf is missing")
	}
	b := block(t, src, `resource "google_monitoring_alert_policy" "sec_deployer_privileged_grant"`)
	mustContain(t, "sec_deployer_privileged_grant", b,
		`protoPayload.authenticationInfo.principalEmail="context-deployer@${var.project_id}.iam.gserviceaccount.com"`,
		`protoPayload.serviceData.policyDelta.bindingDeltas.action="ADD"`,
		`bindingDeltas.role=~"^roles/(owner|editor)$"`,
		`bindingDeltas.role=~"[Aa]dmin$"`,
		`bindingDeltas.member="allUsers"`,
		`bindingDeltas.member="allAuthenticatedUsers"`,
		`bindingDeltas.member=~"^(user|group|domain|principal|principalSet|deleted):"`,
		"notification_channels = [google_monitoring_notification_channel.critical[0].id]",
	)
	if strings.Contains(b, `\`) {
		t.Error("sec_deployer_privileged_grant filter must not contain a backslash (SA-440)")
	}
}
