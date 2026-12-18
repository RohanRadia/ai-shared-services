# Admin Activity logs for IAM stay at the Google default (always on).
# These blocks add Data Access logs. Volume is one entry per API call:
# Secret Manager reads happen at instance start plus the MCP token refresh,
# and Cloud SQL admin reads are rare. SQL statement text is not in these logs.

resource "google_project_iam_audit_config" "secretmanager" {
  project = var.project_id
  service = "secretmanager.googleapis.com"
  audit_log_config {
    log_type = "ADMIN_READ"
  }
  audit_log_config {
    log_type = "DATA_READ"
  }
  audit_log_config {
    log_type = "DATA_WRITE"
  }
}

resource "google_project_iam_audit_config" "cloudsql" {
  project = var.project_id
  service = "cloudsql.googleapis.com"
  audit_log_config {
    log_type = "ADMIN_READ"
  }
  audit_log_config {
    log_type = "DATA_READ"
  }
  # DATA_WRITE is omitted. sql.users.create/update carry the database password,
  # and Admin Activity already records instance configuration changes.
}

# Data Access logs for token minting and exchange, so a use of the deployer
# service account (impersonation, or a Workload Identity Federation exchange)
# is visible and the deployer-use alert can fire.
#
# Service Account Credentials API (generateAccessToken, generateIdToken,
# signBlob, signJwt) has NO service-level audit config of its own: Google
# rejects iamcredentials.googleapis.com (400). Enabling Data Access logs for
# iam.googleapis.com also enables them for it, but the resulting entries still
# carry protoPayload.serviceName="iamcredentials.googleapis.com".
#   https://cloud.google.com/iam/docs/audit-logging
#   https://cloud.google.com/iam/docs/migrating-to-credentials-api#enabling-audit-logs
#   https://cloud.google.com/iam/docs/audit-logging/examples-service-accounts
# ADMIN_READ is included because the Credentials API permission type is not
# documented; DATA_READ is included for the same reason. Volume is one entry
# per IAM read or token call (a few hundred per terraform refresh at most);
# the workers and Cloud Run use the metadata server, not this API.
resource "google_project_iam_audit_config" "iam" {
  project = var.project_id
  service = "iam.googleapis.com"
  audit_log_config {
    log_type = "ADMIN_READ"
  }
  audit_log_config {
    log_type = "DATA_READ"
  }
}

# STS ExchangeToken (a Workload Identity Federation exchange) is a Data Access
# log of type ADMIN_READ (permission sts.identityProviders.checkLogging).
# DATA_READ alone yields nothing.
#   https://cloud.google.com/iam/docs/audit-logging/audit-logging-sts
resource "google_project_iam_audit_config" "sts" {
  project = var.project_id
  service = "sts.googleapis.com"
  audit_log_config {
    log_type = "ADMIN_READ"
  }
}

resource "google_logging_metric" "secret_access_unexpected" {
  name        = "secret_access_unexpected_principal"
  description = "AccessSecretVersion by a principal other than the context-layer runtime service accounts."
  filter      = <<-EOT
    protoPayload.serviceName="secretmanager.googleapis.com"
    protoPayload.methodName:"AccessSecretVersion"
    NOT protoPayload.authenticationInfo.principalEmail=~"^context-(mcp|migrator|bridge|housekeeping|approval|ops-notice-selftest)@"
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

# BUI-24 (SA-RPT-111): the only Monitoring channel. It takes CRITICAL and ERROR
# security and data-loss policies; every other policy is record-only. The
# former Gmail channel resource was removed.
resource "google_monitoring_notification_channel" "critical" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "Context layer critical"
  type         = "email"
  labels = {
    email_address = var.alert_email_critical
  }
}

resource "google_monitoring_alert_policy" "secret_access" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "Unexpected Secret Manager access"
  combiner     = "OR"
  severity     = "CRITICAL"

  conditions {
    display_name = "Non-runtime principal read a secret"
    condition_threshold {
      filter          = "resource.type=\"audited_resource\" AND metric.type=\"logging.googleapis.com/user/secret_access_unexpected_principal\""
      comparison      = "COMPARISON_GT"
      threshold_value = 0
      duration        = "0s"
      aggregations {
        alignment_period   = "60s"
        per_series_aligner = "ALIGN_SUM"
      }
    }
  }

  notification_channels = [google_monitoring_notification_channel.critical[0].id]

  alert_strategy {
    notification_prompts = ["OPENED"]
    auto_close           = "3600s"
  }

  documentation {
    content   = "Secret Manager Data Access logs show AccessSecretVersion by a principal that is not a context-layer runtime service account. Any single read raises this. If you just read a secret on purpose, it is expected; otherwise treat it as an incident."
    mime_type = "text/markdown"
  }

  depends_on = [google_logging_metric.secret_access_unexpected]
}

# BUI-28 M3 detective control (Security Reviewer SA-RPT-118 s5.2, should-fix): any new version of the
# MCP token registry (rotate-mcp-token.sh add/revoke, or a hand-written version) is recorded.
# Token approval is off in code (058 revoke, default-deny for approve tools), so this is a
# record of who changed the registry, not the guard. AddSecretVersion is an Admin Activity
# (ADMIN_WRITE) entry, always written; the secretmanager audit config above adds Data Access
# logs and does not change that. No logName restriction, so either log matches. The metric
# exists even with manage_alerts = false; the policy is record-only (no channel), WARNING.
resource "google_logging_metric" "mcp_token_registry_version_added" {
  name        = "mcp_token_registry_version_added"
  description = "AddSecretVersion on the mcp-auth-tokens registry secret (any principal)."
  filter      = <<-EOT
    protoPayload.serviceName="secretmanager.googleapis.com"
    protoPayload.methodName="google.cloud.secretmanager.v1.SecretManagerService.AddSecretVersion"
    protoPayload.resourceName=~"/secrets/mcp-auth-tokens(/|$)"
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_monitoring_alert_policy" "mcp_token_registry_version_added" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "MCP token registry changed (record-only)"
  combiner     = "OR"
  severity     = "WARNING"

  conditions {
    display_name = "A new mcp-auth-tokens secret version was added"
    condition_threshold {
      filter          = "resource.type=\"audited_resource\" AND metric.type=\"logging.googleapis.com/user/mcp_token_registry_version_added\""
      comparison      = "COMPARISON_GT"
      threshold_value = 0
      duration        = "0s"
      aggregations {
        alignment_period   = "60s"
        per_series_aligner = "ALIGN_SUM"
      }
    }
  }

  # record-only: incident stays in the console and gcloud; BUI-24
  notification_channels = []

  alert_strategy {
    # Guard only if it is ever re-attached to a channel (BUI-24).
    notification_prompts = ["OPENED"]
    auto_close           = "86400s"
  }

  documentation {
    content   = "Record-only (BUI-28 M3, SA-RPT-118). A new version of the mcp-auth-tokens secret (the MCP bearer token registry) was added. Expected only for a reviewed rotate-mcp-token.sh add/revoke with its same-day retro. Check the principal in the audit entry. Token approval is disabled: any entry holding approve_draft, reject_draft or get_draft_for_approval loads as default-deny (log line \"mcp token loaded as default-deny\", reason token_approval_disabled)."
    mime_type = "text/markdown"
  }

  depends_on = [google_logging_metric.mcp_token_registry_version_added]
}

resource "google_logging_metric" "mcp_auth_failed" {
  name        = "mcp_auth_failed"
  description = "Rejected bearer tokens on the public MCP endpoint."
  filter      = <<-EOT
    resource.type="cloud_run_revision"
    resource.labels.service_name="context-mcp"
    "mcp.auth_failed"
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_monitoring_alert_policy" "mcp_auth_failed" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "MCP bearer token failures"
  combiner     = "OR"
  severity     = "ERROR"

  conditions {
    display_name = "More than 20 rejected tokens in 10 minutes"
    condition_threshold {
      filter          = "resource.type=\"cloud_run_revision\" AND metric.type=\"logging.googleapis.com/user/mcp_auth_failed\""
      comparison      = "COMPARISON_GT"
      threshold_value = 20
      duration        = "300s"
      aggregations {
        alignment_period   = "600s"
        per_series_aligner = "ALIGN_SUM"
      }
    }
  }

  notification_channels = [google_monitoring_notification_channel.critical[0].id]

  alert_strategy {
    notification_prompts = ["OPENED"]
    auto_close           = "3600s"
  }

  documentation {
    content   = "The public MCP endpoint rejected more than 20 bearer tokens in 10 minutes. Someone is guessing tokens or a client holds a revoked one. Check the mcp.auth_failed log lines for the remote IP."
    mime_type = "text/markdown"
  }

  depends_on = [google_logging_metric.mcp_auth_failed]
}

resource "google_monitoring_alert_policy" "job_failed" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "Cloud Run job failed"
  combiner     = "OR"
  severity     = "ERROR"

  conditions {
    display_name = "A job execution failed"
    condition_threshold {
      filter          = "resource.type=\"cloud_run_job\" AND metric.type=\"run.googleapis.com/job/completed_execution_count\" AND metric.labels.result=\"failed\""
      comparison      = "COMPARISON_GT"
      threshold_value = 0
      duration        = "0s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_SUM"
      }
    }
  }

  # record-only: incident stays in the console and gcloud; BUI-24
  notification_channels = []

  alert_strategy {
    # Guard only if it is ever re-attached to a channel (BUI-24).
    notification_prompts = ["OPENED"]
    auto_close           = "86400s"
  }

  documentation {
    content   = "A Cloud Run job (migrate, housekeeping, or any remaining job) finished with result=failed. Read the execution log before re-running. Do not hand-grant database privileges to clear an error."
    mime_type = "text/markdown"
  }
}

# SA-404: a scheduler 403 or a missing job produces no failed execution, so
# job_failed stays silent. The observer logs "housekeeping observe ran" once it
# has completed its checks (healthy or not) and "housekeeping observe ok" only
# when every source is healthy. The absence alert watches "ran" only, so a
# designed processor: error (exit 1, job_failed) is not mistaken for a dead job.
# Apply this policy change only after the step-10 image is emitting "ran" hourly
# and the _ran metric has data points (PR 22b).
resource "google_logging_metric" "housekeeping_observe_ok" {
  name        = "housekeeping_observe_ok"
  description = "Healthy runs of the hourly housekeeping observer."
  filter      = <<-EOT
    resource.type="cloud_run_job"
    resource.labels.job_name="housekeeping-observe"
    "housekeeping observe ok"
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_logging_metric" "housekeeping_observe_ran" {
  name        = "housekeeping_observe_ran"
  description = "Runs of the hourly housekeeping observer that completed their checks."
  filter      = <<-EOT
    resource.type="cloud_run_job"
    resource.labels.job_name="housekeeping-observe"
    jsonPayload.msg="housekeeping observe ran"
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_monitoring_alert_policy" "housekeeping_observe_absent" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "Housekeeping observer silent for 3 hours"
  combiner     = "OR"
  severity     = "CRITICAL"

  conditions {
    display_name = "No 'housekeeping observe ran' heartbeat for 3 hours"
    condition_absent {
      filter   = "resource.type=\"cloud_run_job\" AND metric.type=\"logging.googleapis.com/user/housekeeping_observe_ran\""
      duration = "10800s"
      aggregations {
        alignment_period   = "3600s"
        per_series_aligner = "ALIGN_SUM"
      }
    }
  }

  notification_channels = [google_monitoring_notification_channel.critical[0].id]

  alert_strategy {
    auto_close           = "86400s"
    notification_prompts = ["OPENED"]
  }

  documentation {
    content   = "The hourly housekeeping-observe job has not logged the `housekeeping observe ran` heartbeat for 3 hours, so it did not complete its checks: the scheduler is getting 403 or paused (a kill-switch trip pauses it), the job is missing, or it crashed before reading source_health. Unhealthy sources (including processor error) still exit 1 and fire job_failed, and still log the heartbeat. Check Cloud Scheduler job housekeeping-observe and its last Cloud Run execution. Nothing else watches source freshness, so treat this as the page for a dead worker too."
    mime_type = "text/markdown"
  }

  depends_on = [google_logging_metric.housekeeping_observe_ok]
}

resource "google_monitoring_alert_policy" "sql_down" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "Cloud SQL instance down"
  combiner     = "OR"
  severity     = "CRITICAL"

  conditions {
    display_name = "Instance not up for 5 minutes"
    condition_threshold {
      filter          = "resource.type=\"cloudsql_database\" AND resource.label.database_id=\"${var.project_id}:${google_sql_database_instance.main.name}\" AND metric.type=\"cloudsql.googleapis.com/database/up\""
      comparison      = "COMPARISON_LT"
      threshold_value = 1
      duration        = "300s"
      aggregations {
        alignment_period   = "60s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  notification_channels = [google_monitoring_notification_channel.critical[0].id]

  alert_strategy {
    notification_prompts = ["OPENED"]
    auto_close           = "86400s"
  }

  documentation {
    content   = "cloudsql.googleapis.com/database/up has been below 1 for five minutes. Check the instance state and recent operations. Never replace the instance to clear this."
    mime_type = "text/markdown"
  }
}
