# L3 (SA-RPT-20261124-19): the deployer granting a privileged role, or granting
# anything to a principal outside the project, emails. s1_project_iam_change
# excludes the deployer and sec_deployer_sa_iam_change only fires when the
# deployer is the member or the resource, so neither covers this.
# FILTER RULE (SA-440): no backslashes; a literal dot is [.].
# Best effort: Cloud Logging matches a repeated field when any element matches,
# so a single SetIamPolicy that adds an in-project service account and an
# outside one in the same delta can slip the last (NOT ...) clause; the
# principal-type and role clauses are positive matches and do not have that gap.
# No VM metadata key is added, so the bridge alert deny-list is unchanged.

resource "google_monitoring_alert_policy" "sec_deployer_privileged_grant" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "SEC: deployer granted a privileged or outside role"
  combiner     = "OR"
  severity     = "CRITICAL"
  enabled      = true

  conditions {
    display_name = "Project SetIamPolicy by context-deployer adding owner, editor, an admin role or an outside member"
    condition_matched_log {
      filter = <<-EOT
    logName:"cloudaudit.googleapis.com%2Factivity"
    protoPayload.serviceName="cloudresourcemanager.googleapis.com"
    protoPayload.methodName=~"SetIamPolicy$"
    resource.type="project"
    protoPayload.authenticationInfo.principalEmail="context-deployer@${var.project_id}.iam.gserviceaccount.com"
    protoPayload.serviceData.policyDelta.bindingDeltas.action="ADD"
    (protoPayload.serviceData.policyDelta.bindingDeltas.role=~"^roles/(owner|editor)$" OR protoPayload.serviceData.policyDelta.bindingDeltas.role=~"[Aa]dmin$" OR protoPayload.serviceData.policyDelta.bindingDeltas.member=~"^(user|group|domain|principal|principalSet|deleted):" OR protoPayload.serviceData.policyDelta.bindingDeltas.member="allUsers" OR protoPayload.serviceData.policyDelta.bindingDeltas.member="allAuthenticatedUsers" OR NOT protoPayload.serviceData.policyDelta.bindingDeltas.member=~"@(${var.project_id}[.]iam|gcp-sa-[a-z0-9-]+[.]iam|[a-z0-9-]+-robot[a-z0-9-]*[.]iam|cloudservices|system)[.]gserviceaccount[.]com$")
      EOT
    }
  }

  alert_strategy {
    notification_rate_limit {
      period = "3600s"
    }
    auto_close = "3600s"
  }

  notification_channels = [google_monitoring_notification_channel.critical[0].id]

  user_labels = {
    control = "sa-rpt-20261124-19-l3"
  }

  documentation {
    content   = "L3 (SA-RPT-20261124-19). context-deployer changed the project IAM policy to add roles/owner, roles/editor, an *Admin role, or a member that is not a service account of this project or a Google service agent. Terraform never does this: scripts/check-plan-safety.sh blocks it in a plan. The deployer keeps unconditional projectIamAdmin (M2 accepted risk, the owner, 24 Nov 2026), so this alert is the backstop. Treat it as a compromised deploy credential: disable the GitHub WIF provider, then check the change in Logs Explorer (Admin Activity)."
    mime_type = "text/markdown"
  }
}
