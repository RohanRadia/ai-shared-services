# Security alert policies for GitHub WIF and the deployer service account.
#
# Email routing:
#   WIF pool/provider changed       -> email (IAM trust change, S1/S5 class)
#   IAM change touching deployer SA -> email (S1)
#   deployer SA token exchange/use  -> RECORD ONLY: it matches every deployer
#                                      use (each deploy), so it is a per-event
#                                      log match, not an incident.

resource "google_monitoring_alert_policy" "sec_github_wif_changed" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "SEC: GitHub WIF pool/provider changed"
  combiner     = "OR"
  severity     = "CRITICAL"
  enabled      = true

  conditions {
    display_name = "SEC: GitHub WIF pool/provider changed"
    condition_matched_log {
      filter = "logName:\"cloudaudit.googleapis.com%2Factivity\" AND protoPayload.serviceName=\"iam.googleapis.com\" AND protoPayload.methodName=~\"WorkloadIdentityPool\""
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
    control = "security reviewer-13-10-c"
  }

  documentation {
    content   = "Compensating control for GitHub WIF pool/provider modifications. Investigate immediately: the GitHub WIF provider should stay disabled until owner verification steps are completed."
    mime_type = "text/markdown"
  }
}

resource "google_monitoring_alert_policy" "sec_deployer_sa_iam_change" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "SEC: IAM change granting or touching deployer SA"
  combiner     = "OR"
  severity     = "CRITICAL"
  enabled      = true

  conditions {
    display_name = "SEC: IAM change granting or touching deployer SA"
    condition_matched_log {
      filter = "logName:\"cloudaudit.googleapis.com%2Factivity\" AND protoPayload.methodName=~\"SetIamPolicy\" AND ((protoPayload.serviceData.policyDelta.bindingDeltas.action=\"ADD\" AND protoPayload.serviceData.policyDelta.bindingDeltas.member:\"context-deployer@${var.project_id}.iam.gserviceaccount.com\") OR protoPayload.resourceName:\"serviceAccounts/context-deployer@${var.project_id}.iam.gserviceaccount.com\")"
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
    control = "security reviewer-13-10-c"
  }

  documentation {
    content   = "Compensating control for IAM changes touching the deployer service account. Investigate immediately."
    mime_type = "text/markdown"
  }
}

resource "google_monitoring_alert_policy" "sec_deployer_sa_token_use" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "SEC: deployer SA token exchange or use"
  combiner     = "OR"
  severity     = "WARNING"
  enabled      = true

  conditions {
    display_name = "SEC: deployer SA token exchange or use"
    condition_matched_log {
      filter = "protoPayload.authenticationInfo.principalEmail=\"context-deployer@${var.project_id}.iam.gserviceaccount.com\" OR protoPayload.authenticationInfo.serviceAccountDelegationInfo.firstPartyPrincipal.principalEmail=\"context-deployer@${var.project_id}.iam.gserviceaccount.com\" OR (protoPayload.serviceName=\"iamcredentials.googleapis.com\" AND protoPayload.resourceName:\"context-deployer@${var.project_id}.iam.gserviceaccount.com\") OR (protoPayload.serviceName=\"sts.googleapis.com\") OR (protoPayload.serviceName=\"iam.googleapis.com\" AND protoPayload.methodName:\"ServiceAccountKey\" AND protoPayload.resourceName:\"context-deployer@${var.project_id}.iam.gserviceaccount.com\")"
    }
  }

  alert_strategy {
    notification_rate_limit {
      period = "300s"
    }
    auto_close = "1800s"
  }

  # Record-only (Security Reviewer 14.20): recorded as an incident, no email.
  # record-only: incident stays in the console and gcloud; BUI-24
  notification_channels = []

  user_labels = {
    control = "security reviewer-13-10-c"
  }

  documentation {
    content   = "Audit record of deployer SA token exchange or key operations."
    mime_type = "text/markdown"
  }
}

