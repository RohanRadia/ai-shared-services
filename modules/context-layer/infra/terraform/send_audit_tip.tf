# MS-01 (messaging-send v2 section 8.2, D7 settled): the off-database anchor for
# the send audit chain.
#
# The daily housekeeping-retain run logs one `send.audit.tip` line (last id,
# row_hash, row count). This sink routes that line, and only that line, to a
# custom Cloud Logging bucket with 400-day retention that is deliberately NOT
# locked: locking is irreversible and a one-owner system does not need it (the
# locked bucket is skipped; N-04 later if the system grows). The anchor lets the
# verifier see a deleted tail row in the database. Honest limit, recorded in
# ADR-0013: the VM service account holds project-level logging.logWriter, so a
# compromised VM could also write lines here. The anchor detects database-side
# tampering and truncation, not forgery by a compromised VM.
#
# No IAM is granted here. The bucket is in the same project as the sink, and no
# secretAccessor or other grant is added to any account (v2.2 section 1: the
# only secret accessor for the send path is the bridge service account, and that
# is MS-03).
#
# Plan-only in the MS-01 PR: nothing is applied from this change.

resource "google_logging_project_bucket_config" "send_audit_tip" {
  project        = var.project_id
  location       = var.region
  bucket_id      = "send-audit-tip"
  retention_days = 400
  # Unlocked on purpose (D7). Never set to true: a locked bucket cannot be undone.
  locked      = false
  description = "Daily send.audit.tip anchor lines for the messaging-send audit chain. 400 days, unlocked."

  lifecycle {
    prevent_destroy = true
  }
}

resource "google_logging_project_sink" "send_audit_tip" {
  project     = var.project_id
  name        = "send-audit-tip"
  description = "Routes only the daily send.audit.tip line to the 400-day anchor bucket."
  destination = "logging.googleapis.com/${google_logging_project_bucket_config.send_audit_tip.id}"
  filter      = <<-EOT
    resource.type="cloud_run_job"
    resource.labels.job_name="housekeeping-retain"
    jsonPayload.msg="send.audit.tip"
  EOT

  unique_writer_identity = true
}

# Counts the daily tip lines so an absence alert can be added once a metric
# window longer than the 24-hour job period is available. No alert policy is
# created here: Cloud Monitoring's maximum absence duration is shorter than the
# daily cadence, so one would fire every day.
resource "google_logging_metric" "send_audit_tip" {
  name        = "send_audit_tip"
  description = "Daily send.audit.tip anchor lines logged by housekeeping-retain."
  filter      = <<-EOT
    resource.type="cloud_run_job"
    resource.labels.job_name="housekeeping-retain"
    jsonPayload.msg="send.audit.tip"
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

# SA-RPT-27 R51-F3: a broken chain or a missing anchor row must page. The daily
# job also exits non-zero (job_failed), but this names the cause and also matches
# any send.audit.tip line that ever claims anchored=false. Plan-only here.
resource "google_logging_metric" "send_audit_chain_broken" {
  name        = "send_audit_chain_broken"
  description = "send.audit.chain_broken, or a send.audit.tip line with anchored=false, from housekeeping-retain."
  filter      = <<-EOT
    resource.type="cloud_run_job"
    resource.labels.job_name="housekeeping-retain"
    (jsonPayload.msg="send.audit.chain_broken" OR (jsonPayload.msg="send.audit.tip" AND jsonPayload.anchored=false))
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_monitoring_alert_policy" "send_audit_chain_broken" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "Send audit chain broken or unanchored"
  combiner     = "OR"
  severity     = "CRITICAL"

  conditions {
    display_name = "send.audit.chain_broken logged"
    condition_threshold {
      filter          = "resource.type=\"cloud_run_job\" AND metric.type=\"logging.googleapis.com/user/send_audit_chain_broken\""
      comparison      = "COMPARISON_GT"
      threshold_value = 0
      duration        = "0s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_SUM"
      }
    }
  }

  notification_channels = [google_monitoring_notification_channel.critical[0].id]

  alert_strategy {
    notification_prompts = ["OPENED"]
    auto_close           = "86400s"
  }

  documentation {
    content   = "The daily send-audit check failed: a row was modified, deleted or the tail truncated, or the tip anchor row is missing. Every send channel was tripped off (chain_verify_failure). Do not re-enable until you know why: compare the database tip with the newest send-audit-tip bucket line (docs/RUNBOOK.md, send audit), then enable only with the owner CLI."
    mime_type = "text/markdown"
  }

  depends_on = [google_logging_metric.send_audit_chain_broken]
}
