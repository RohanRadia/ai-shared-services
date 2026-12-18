# c-18 alerts (Security Reviewer 14.20 / 14.22). Plan only until Security Reviewer clears it.
# Email = a real incident. Record-only = no channel, the incident is still kept.
# FILTER RULE (SA-440): no backslashes; a literal dot is [.]. No filter here
# contains a "$" followed by "{" other than the Terraform interpolations.
# Every filter below was run against the live logs before it was written here
# (match counts are in evidence/golive/p17-c18-filter-checks.txt).

resource "google_monitoring_alert_policy" "s1_project_iam_change" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "S1: project IAM policy changed outside the deploy path"
  combiner     = "OR"
  severity     = "CRITICAL"

  conditions {
    display_name = "SetIamPolicy on the project by a principal other than the deployer SA or a Google service agent"
    condition_matched_log {
      filter = <<-EOT
    logName:"cloudaudit.googleapis.com%2Factivity"
    protoPayload.serviceName="cloudresourcemanager.googleapis.com"
    protoPayload.methodName=~"SetIamPolicy$"
    resource.type="project"
    NOT protoPayload.authenticationInfo.principalEmail="context-deployer@${var.project_id}.iam.gserviceaccount.com"
    NOT protoPayload.authenticationInfo.principalEmail=~"(@system[.]gserviceaccount[.]com|@cloudservices[.]gserviceaccount[.]com|@gcp-sa-[a-z0-9-]+[.]iam[.]gserviceaccount[.]com)$"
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

  documentation {
    content   = "S1. Project IAM policy was changed by a principal other than context-deployer or a Google-managed service agent. The owner user is NOT excluded: a Terraform apply that changes project IAM will email. Check who and why in Logs Explorer (Admin Activity)."
    mime_type = "text/markdown"
  }
}

resource "google_monitoring_alert_policy" "s2_sa_key_or_create" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "S2: service account key or service account created"
  combiner     = "OR"
  severity     = "CRITICAL"

  conditions {
    display_name = "A service account or a service account key was created or uploaded"
    condition_matched_log {
      filter = <<-EOT
    logName:"cloudaudit.googleapis.com%2Factivity"
    protoPayload.serviceName="iam.googleapis.com"
    protoPayload.methodName=~"(CreateServiceAccountKey|UploadServiceAccountKey|CreateServiceAccount)$"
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

  documentation {
    content   = "S2. A service account or an SA key was created or uploaded. Expected only while Terraform adds a service account. A user-managed key is never expected here."
    mime_type = "text/markdown"
  }
}

resource "google_monitoring_alert_policy" "backup_sql_failed" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "Backup: Cloud SQL automated backup failed"
  combiner     = "OR"
  severity     = "ERROR"

  conditions {
    display_name = "Automated Cloud SQL backup finished with an error"
    condition_matched_log {
      filter = <<-EOT
    resource.type="cloudsql_database"
    logName:"cloudaudit.googleapis.com%2Fsystem_event"
    protoPayload.methodName="cloudsql.instances.automatedBackup"
    (severity>=ERROR OR protoPayload.status.code>0)
      EOT
    }
  }

  alert_strategy {
    notification_rate_limit {
      period = "3600s"
    }
    auto_close = "86400s"
  }

  notification_channels = [google_monitoring_notification_channel.critical[0].id]

  documentation {
    content   = "The Cloud SQL automated backup logged an error (severity ERROR or a non-zero status). Check gcloud sql backups list and the operation log. A backup that never runs at all is not detected by this policy."
    mime_type = "text/markdown"
  }
}

resource "google_monitoring_alert_policy" "backup_session_disk_failed" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "Backup: WhatsApp session disk snapshot failed"
  combiner     = "OR"
  severity     = "ERROR"

  conditions {
    display_name = "Scheduled snapshot of the WhatsApp session disk finished with an error"
    condition_matched_log {
      filter = <<-EOT
    resource.type="gce_disk"
    (protoPayload.methodName="ScheduledSnapshots" OR protoPayload.methodName=~"[.]createSnapshot$")
    (severity>=ERROR OR protoPayload.status.code>0)
      EOT
    }
  }

  alert_strategy {
    notification_rate_limit {
      period = "3600s"
    }
    auto_close = "86400s"
  }

  notification_channels = [google_monitoring_notification_channel.critical[0].id]

  documentation {
    content   = "The daily snapshot of the WhatsApp session disk logged an error. Check the snapshot schedule policy and recent snapshots. A snapshot that never runs at all is not detected by this policy."
    mime_type = "text/markdown"
  }
}

resource "google_monitoring_alert_policy" "s6_logging_monitoring_tamper" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "S6: log sink, exclusion, audit config or alert policy/channel removed"
  combiner     = "OR"
  severity     = "CRITICAL"

  conditions {
    display_name = "Log sink or exclusion changed, audit config changed, or an alert policy or channel deleted"
    condition_matched_log {
      filter = <<-EOT
    logName:"cloudaudit.googleapis.com%2Factivity"
    (
      (protoPayload.serviceName="logging.googleapis.com" AND protoPayload.methodName=~"(CreateSink|UpdateSink|DeleteSink|CreateExclusion|UpdateExclusion|DeleteExclusion)$")
      OR (protoPayload.serviceName="monitoring.googleapis.com" AND protoPayload.methodName=~"(DeleteAlertPolicy|DeleteNotificationChannel)$")
      OR (protoPayload.serviceName="cloudresourcemanager.googleapis.com" AND protoPayload.methodName=~"SetIamPolicy$" AND protoPayload.serviceData.policyDelta.auditConfigDeltas:*)
    )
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

  documentation {
    content   = "S6. A log sink or exclusion was created, changed or deleted, a project audit config changed, or an alert policy or notification channel was deleted. Terraform is the expected source of sink changes. Check Logs Explorer (Admin Activity)."
    mime_type = "text/markdown"
  }
}

resource "google_monitoring_alert_policy" "bridge_release_notice" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "Bridge VM release or rate notice (record-only)"
  combiner     = "OR"
  severity     = "WARNING"

  conditions {
    display_name = "setMetadata that only changes context-release or context-processor-rate"
    condition_matched_log {
      filter = <<-EOT
    resource.type="gce_instance"
    protoPayload.resourceName=~"/instances/${google_compute_instance.bridge.name}$"
    ${local.bridge_vm_notice_clause}
      EOT
    }
  }

  alert_strategy {
    notification_rate_limit {
      period = "300s"
    }
    auto_close = "1800s"
  }

  # record-only: incident stays in the console and gcloud; BUI-24
  notification_channels = []

  documentation {
    content   = "Record-only. A setMetadata that only changes context-release or context-processor-rate on context-bridge (no added or removed keys, and no other modified key: the other context-* gating keys, user-data, startup-script, OS Login or SSH keys, release-repo, or container-image). Any other metadata change emails via the Bridge VM control-plane change policy."
    mime_type = "text/markdown"
  }
}

resource "google_monitoring_alert_policy" "s3_oslogin_key_import" {
  count        = !var.manage_alerts || !var.c18_oslogin_audit ? 0 : 1
  display_name = "S3: OS Login SSH key imported by another principal"
  combiner     = "OR"
  severity     = "CRITICAL"

  conditions {
    display_name = "OS Login ImportSshPublicKey by a principal other than the owner"
    condition_matched_log {
      filter = <<-EOT
    logName:"cloudaudit.googleapis.com%2Fdata_access"
    protoPayload.serviceName="oslogin.googleapis.com"
    protoPayload.methodName=~"ImportSshPublicKey$"
    NOT protoPayload.authenticationInfo.principalEmail="${var.alert_email}"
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

  documentation {
    content   = "S3. An OS Login SSH key was imported by a principal other than the owner account. Needs the oslogin audit config (var.c18_oslogin_audit). The box IAP path imports as the owner and is therefore not matched. Key present for more than 60 minutes cannot be measured from logs: the RUNBOOK 0-keys check stays manual."
    mime_type = "text/markdown"
  }
}

# S3 needs OS Login ImportSshPublicKey in the Data Access logs. They are off today.
# This audit config is an IAM-policy change, not an alert resource: it stays out
# of the c-18 target list until Security Reviewer decides (var.c18_oslogin_audit, default false).
resource "google_project_iam_audit_config" "oslogin" {
  count   = var.c18_oslogin_audit ? 1 : 0
  project = var.project_id
  service = "oslogin.googleapis.com"
  audit_log_config {
    log_type = "ADMIN_READ"
  }
  audit_log_config {
    log_type = "DATA_WRITE"
  }
}

# S8: sustained egress denies. Single denies stay record-only (no policy on one).
resource "google_logging_metric" "egress_denies" {
  name        = "context_layer_egress_denies"
  description = "Egress traffic denied by the bridge deny-all rule."
  filter      = <<-EOT
    logName:"compute.googleapis.com%2Ffirewall"
    jsonPayload.disposition="DENIED"
    jsonPayload.rule_details.reference:"context-bridge-egress-deny-all"
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_monitoring_alert_policy" "s8_egress_denies_sustained" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "S8: sustained egress denies (>20 in 10 minutes)"
  combiner     = "OR"
  severity     = "ERROR"

  conditions {
    display_name = "More than 20 egress denies in 10 minutes, sustained 5 minutes"
    condition_threshold {
      filter          = "resource.type=\"gce_subnetwork\" AND metric.type=\"logging.googleapis.com/user/context_layer_egress_denies\""
      comparison      = "COMPARISON_GT"
      threshold_value = 20
      duration        = "300s"
      aggregations {
        alignment_period   = "600s"
        per_series_aligner = "ALIGN_SUM"
      }
    }
  }

  alert_strategy {
    notification_prompts = ["OPENED"]
    auto_close           = "3600s"
  }

  notification_channels = [google_monitoring_notification_channel.critical[0].id]

  documentation {
    content   = "More than 20 egress packets were denied by context-bridge-egress-deny-all in 10 minutes, for 5 minutes. The worker is trying to reach something outside the allow-list, or something on the VM is. Check the firewall logs for the destination."
    mime_type = "text/markdown"
  }

  depends_on = [google_logging_metric.egress_denies]
}

resource "google_monitoring_alert_policy" "sql_cpu_high" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "Cloud SQL CPU above 80% for 15 minutes"
  combiner     = "OR"
  severity     = "WARNING"

  conditions {
    display_name = "Cloud SQL CPU utilisation above 80% for 15 minutes"
    condition_threshold {
      filter          = "resource.type=\"cloudsql_database\" AND resource.label.database_id=\"${var.project_id}:${google_sql_database_instance.main.name}\" AND metric.type=\"cloudsql.googleapis.com/database/cpu/utilization\""
      comparison      = "COMPARISON_GT"
      threshold_value = 0.8
      duration        = "900s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  alert_strategy {
    auto_close = "86400s"
  }

  # record-only: incident stays in the console and gcloud; BUI-24
  notification_channels = []

  documentation {
    content   = "Cloud SQL CPU has been above 80% for 15 minutes. Expect this during a heavy drain; check the processor rate and the slow queries before changing the tier."
    mime_type = "text/markdown"
  }
}

# S7 companion (Security Reviewer 14.23 (iv)): the billing-cap stop-spend function itself
# has no alert if it errors. A successful stop is visible indirectly (VM down,
# control-plane change). A function that fails to run, or returns 5xx so
# Pub/Sub retries, was silent. Log-based: HTTP 5xx on the Cloud Run service
# (the gen2 function), or a slog "billing-cap step" / "ignored notification"
# error. Successful budget-decision WARNING lines are not matched. Filter
# checked against 30d of live logs (19 historical 5xx on 22 Nov during
# adoption; 0 matches on later successful decision lines). Failure shape
# UNTESTED (no failure injected).
resource "google_monitoring_alert_policy" "billing_cap_function_failed" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "Billing-cap stop-spend function failed"
  combiner     = "OR"
  severity     = "CRITICAL"

  conditions {
    display_name = "billing-cap function returned 5xx or logged a step error"
    condition_matched_log {
      filter = <<-EOT
        resource.type="cloud_run_revision"
        resource.labels.service_name="billing-cap"
        (
          httpRequest.status>=500
          OR (jsonPayload.msg="billing-cap step" AND jsonPayload.result="error")
          OR jsonPayload.msg="billing-cap ignored notification"
        )
      EOT
    }
  }

  alert_strategy {
    notification_rate_limit {
      period = "3600s"
    }
    auto_close = "86400s"
  }

  notification_channels = [google_monitoring_notification_channel.critical[0].id]

  documentation {
    content   = "The billing-cap stop-spend Cloud Function (gen2, service billing-cap) returned HTTP 5xx or logged a step error. Pub/Sub will retry, but a persistent failure means the hard-cap kill switch may not have run. Check the function logs and the budget notification. Successful budget-decision lines (action=none, leave_enabled, dry_run) do not fire this. A successful stop is also signalled by the Worker VM down and Bridge VM control-plane change emails."
    mime_type = "text/markdown"
  }
}
