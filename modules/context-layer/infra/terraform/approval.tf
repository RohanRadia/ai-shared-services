# MS-10: the Option P approval service (messaging-send v2.4, ADR-0015, SA-RPT-45 / SA-RPT-46).
#
# EVERYTHING in this file is count-gated on var.approval_service_enabled (default false), so a
# plan on main is a no-op: no service, no service account, no secret, no alert, no metric.
# Turning it on is a later, reviewed enablement (a C3 saved plan), never part of the PR that
# adds this file. Nothing here opens a public endpoint:
#
#   - there is NO roles/run.invoker binding for allUsers, allAuthenticatedUsers or anyone else,
#     and no other public IAM. With no invoker the service answers 403 to everyone.
#   - ingress defaults to internal-only. How the phone reaches the page (public ingress, or IAP
#     in front of it) is a later C3 plan. IAP or a Google login would be an optional
#     confidentiality layer and is NOT approval evidence: only a passkey assertion is (M8).
#   - minimum instances 0, maximum 1 (one pool connection: store.ApprovalPoolMaxConns),
#     request-based billing (cpu_idle = true), the existing Direct VPC egress to Cloud SQL
#     (PRIVATE_RANGES_ONLY), no Serverless VPC Access connector, not on the bridge VM.
#   - its own service account. It can read TWO secrets: its own database URL
#     (database-url-approval, context_approval role) and the notice mailer's dedicated SMTP
#     password (a container with no version here, MS-10c), and nothing else: no shared SMTP,
#     IMAP, dispatcher, iCloud, WhatsApp or other database secret, no project-level role. It holds no
#     send credential and the image path it runs imports no send code.
#   - the RP ID and the exact origin allow-list are plain server-side configuration here
#     (APPROVAL_RP_ID, APPROVAL_ORIGIN, APPROVAL_EXTRA_ORIGINS); the service never reads them
#     from a request. A *.run.app origin is acceptable only for the inert build and the AC9
#     spike, which uses a throwaway origin and a throwaway database, never this service's
#     credential table (AC20). A later hostname change needs re-enrolment.
#   - Option R variables exist here with safe defaults (false / empty). A Terraform-built
#     service has R selectable only when a reviewed plan (or Deploy literals after that
#     plan) sets approval_r_enabled=true and a non-empty verified_by. Fit tests enforce
#     the defaults stay off and no env is hardcoded true.
#   - the secret has NO version in Terraform and no random_password: the operator creates the
#     context_approval database user and writes the version by hand (docs/RUNBOOK.md, "Option P").

variable "approval_service_enabled" {
  type        = bool
  default     = false
  description = "MS-10: create the Option P approval service, its service account and secret. Default false; enabling is a reviewed C3 plan."
}

variable "approval_p_enabled" {
  type        = bool
  default     = false
  description = "APPROVAL_P_ENABLED on the approval service. Off, the service answers /healthz only (503 elsewhere) and opens no database connection."
}

variable "approval_r_enabled" {
  type        = bool
  default     = false
  description = "APPROVAL_R_ENABLED on the approval service only. Default false; turning it on is a reviewed C3 plan with a non-empty verified_by."
}

variable "approval_r_risk_acceptance_verified_by" {
  type        = string
  default     = ""
  description = "APPROVAL_R_RISK_ACCEPTANCE_VERIFIED_BY. Must be 3-200 characters with no newlines when approval_r_enabled is true. Default empty."

  validation {
    condition     = !can(regex("[\r\n]", var.approval_r_risk_acceptance_verified_by)) && length(var.approval_r_risk_acceptance_verified_by) <= 200
    error_message = "approval_r_risk_acceptance_verified_by must be at most 200 characters and contain no newlines."
  }
}

variable "approval_notice_to" {
  type        = string
  default     = ""
  description = "APPROVAL_NOTICE_TO: the address the notice mailer and the notice self-test send to. Default empty (both fail closed). When set it must be a single bare lower-case email address matching NOTICE_TO_EMAIL (internal/noticeto). Set only by a reviewed plan."

  validation {
    condition     = var.approval_notice_to == "" || can(regex("^[a-z0-9._%+-]+@[a-z0-9.-]+\\.[a-z]{2,}$", var.approval_notice_to))
    error_message = "approval_notice_to must be empty or a single bare lower-case email address (internal/noticeto)."
  }
}

variable "approval_notice_from" {
  type        = string
  default     = ""
  description = "APPROVAL_NOTICE_FROM. Default empty. Set only by a reviewed plan."
}

variable "approval_notice_smtp_username" {
  type        = string
  default     = ""
  description = "APPROVAL_NOTICE_SMTP_USERNAME. Default empty. Set only by a reviewed plan."
}


variable "approval_notice_enabled" {
  type        = bool
  default     = true
  description = "When false, the approval service does not send Option R post-send notice emails. The Option R approval card stays the gate. Cloud Run environment variable only, not a VM instance attribute."
}


variable "approval_rp_id" {
  type        = string
  default     = ""
  description = "WebAuthn RP ID: the service hostname. Server-side config only."
}

variable "approval_origin" {
  type        = string
  default     = ""
  description = "Exact page origin (https://<hostname>, no path). Must equal approval_rp_id's host."
}

variable "approval_extra_origins" {
  type        = string
  default     = ""
  description = "Comma-separated extra exact origins for the allow-list. Normally empty."
}

variable "approval_ingress" {
  type        = string
  default     = "INGRESS_TRAFFIC_INTERNAL_ONLY"
  description = "Cloud Run ingress. Internal-only until a reviewed C3 plan decides how the phone reaches the page."
}

variable "approval_min_instances" {
  type        = number
  default     = 0
  description = "Minimum warm instances of the approval service. 0 (scale to zero) is the default and the normal state. A reviewed plan may set 1 for one deliberate window so the post-send notice mailer, which only runs while an instance is up, can drain a queued notice; the rollout itself starts the instance. Set it back to 0 in a cleanup plan."
  validation {
    condition     = var.approval_min_instances == 0 || var.approval_min_instances == 1
    error_message = "approval_min_instances must be 0 or 1."
  }
}

locals {
  approval_on = var.approval_service_enabled && local.deploy_apps
}

resource "google_service_account" "approval" {
  count        = local.approval_on ? 1 : 0
  account_id   = "context-approval"
  display_name = "Context layer approval service (Option P)"
}

resource "google_secret_manager_secret" "database_url_approval" {
  count     = local.approval_on ? 1 : 0
  secret_id = "database-url-approval"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

resource "google_cloud_run_v2_service" "approval" {
  count    = local.approval_on ? 1 : 0
  name     = "context-approval"
  location = var.region
  ingress  = var.approval_ingress

  template {
    service_account = google_service_account.approval[0].email
    timeout         = "60s"
    scaling {
      min_instance_count = var.approval_min_instances
      max_instance_count = 1
    }
    # ALL_TRAFFIC is required for smtp.mail.me.com:587 (17.0.0.0/8 is public).
    # PRIVATE_RANGES_ONLY would never send that traffic out of the VPC. A
    # tag-scoped allow-list plus deny-all at 65000 (network.tf, this tag only)
    # replaces the implicit allow-all. MCP, the worker, and jobs stay
    # PRIVATE_RANGES_ONLY. The existing worker 587 rule stays disabled.
    vpc_access {
      egress = "ALL_TRAFFIC"
      network_interfaces {
        network    = google_compute_network.main.id
        subnetwork = google_compute_subnetwork.main.id
        tags       = ["context-approval"]
      }
    }
    containers {
      image = local.app_image
      args  = ["approval-serve"]
      ports {
        container_port = 8080
      }
      resources {
        limits = {
          cpu    = "1"
          memory = "512Mi"
        }
        cpu_idle = true
      }
      env {
        name  = "LOG_FORMAT"
        value = "json"
      }
      env {
        name  = "APPROVAL_P_ENABLED"
        value = var.approval_p_enabled ? "true" : "false"
      }
      env {
        name  = "APPROVAL_R_ENABLED"
        value = var.approval_r_enabled ? "true" : "false"
      }
      env {
        name  = "APPROVAL_R_RISK_ACCEPTANCE_VERIFIED_BY"
        value = var.approval_r_risk_acceptance_verified_by
      }
      env {
        name  = "APPROVAL_NOTICE_TO"
        value = var.approval_notice_to
      }
      env {
        name  = "NOTICE_TO_EMAIL"
        value = var.approval_notice_to
      }
      env {
        name  = "APPROVAL_NOTICE_FROM"
        value = var.approval_notice_from
      }
      env {
        name  = "APPROVAL_NOTICE_SMTP_USERNAME"
        value = var.approval_notice_smtp_username
      }
      env {
        name  = "APPROVAL_NOTICE_ENABLED"
        value = var.approval_notice_enabled ? "true" : "false"
      }
      env {
        name  = "SMTP_EHLO"
        value = local.smtp_ehlo
      }
      env {
        name  = "APPROVAL_RP_ID"
        value = var.approval_rp_id
      }
      env {
        name  = "APPROVAL_ORIGIN"
        value = var.approval_origin
      }
      env {
        name  = "APPROVAL_EXTRA_ORIGINS"
        value = var.approval_extra_origins
      }
      env {
        name = "DATABASE_URL"
        value_source {
          secret_key_ref {
            secret  = google_secret_manager_secret.database_url_approval[0].secret_id
            version = "latest"
          }
        }
      }
      # R-70-2: the notice mailer's dedicated password (a container with no version here; the
      # operator adds one by hand). The only other secret this service reads.
      env {
        name = "APPROVAL_NOTICE_SMTP_PASSWORD"
        value_source {
          secret_key_ref {
            secret  = google_secret_manager_secret.approval_notice.secret_id
            version = "latest"
          }
        }
      }
      startup_probe {
        http_get {
          path = "/healthz"
          port = 8080
        }
        period_seconds    = 10
        failure_threshold = 6
        timeout_seconds   = 5
      }
      liveness_probe {
        http_get {
          path = "/healthz"
          port = 8080
        }
        period_seconds = 30
      }
    }
  }

  lifecycle {
    ignore_changes = [client, client_version]
    precondition {
      condition     = !var.approval_r_enabled || (length(trimspace(var.approval_r_risk_acceptance_verified_by)) >= 3 && length(var.approval_r_risk_acceptance_verified_by) <= 200)
      error_message = "approval_r_enabled requires approval_r_risk_acceptance_verified_by of 3-200 characters."
    }
  }

  depends_on = [
    google_secret_manager_secret_iam_member.approval_db_url,
    google_secret_manager_secret_iam_member.approval_notice,
    google_compute_subnetwork_iam_member.serverless_network,
  ]
}

# M3 / AC16: a non-zero sign count that did not strictly increase (a possible cloned
# authenticator). The service logs exactly this message and refuses the approval.
resource "google_logging_metric" "approval_signcount_regressed" {
  count       = local.approval_on ? 1 : 0
  name        = "approval_signcount_regressed"
  description = "approval.signcount.regressed from the approval service: a passkey sign count that did not increase."
  filter      = <<-EOT
    resource.type="cloud_run_revision"
    resource.labels.service_name="context-approval"
    jsonPayload.msg="approval.signcount.regressed"
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

# AC7: an approval row with no matching request, a passkey- or card-approved row with no
# approval, an approval with no audit event, or a stuck post-send notice. The daily
# retention job logs these (and fails, so job_failed fires too); these name the cause.
resource "google_logging_metric" "approval_orphan" {
  count       = local.approval_on ? 1 : 0
  name        = "approval_orphan"
  description = "approval.orphan or approval.notice.stale from housekeeping-retain."
  filter      = <<-EOT
    resource.type="cloud_run_job"
    resource.labels.job_name="housekeeping-retain"
    (jsonPayload.msg="approval.orphan" OR jsonPayload.msg="approval.notice.stale")
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_monitoring_alert_policy" "approval_signcount_regressed" {
  count        = local.approval_on && var.manage_alerts ? 1 : 0
  display_name = "Passkey sign count did not increase (possible clone)"
  combiner     = "OR"
  severity     = "CRITICAL"

  conditions {
    display_name = "approval.signcount.regressed logged"
    condition_threshold {
      filter          = "resource.type=\"cloud_run_revision\" AND metric.type=\"logging.googleapis.com/user/approval_signcount_regressed\""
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
    content   = "An approval or enrolment assertion presented a non-zero sign count that did not strictly increase. The approval was refused (fail closed). It may be a cloned authenticator: revoke the credential with the owner CLI (context approve-passkey revoke) from your own machine and re-enrol (docs/RUNBOOK.md, Option P)."
    mime_type = "text/markdown"
  }

  depends_on = [google_logging_metric.approval_signcount_regressed]
}

resource "google_monitoring_alert_policy" "approval_orphan" {
  count        = local.approval_on && var.manage_alerts ? 1 : 0
  display_name = "Approval rows disagree with requests or the audit"
  combiner     = "OR"
  severity     = "ERROR"

  conditions {
    display_name = "approval.orphan or approval.notice.stale logged"
    condition_threshold {
      filter          = "resource.type=\"cloud_run_job\" AND metric.type=\"logging.googleapis.com/user/approval_orphan\""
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
    auto_close = "86400s"
  }

  documentation {
    content   = "The daily retention job found an approval row with no matching request, an approved row with no approval, an approval or consumption with no audit event, an Option R send with no notice, or a post-send notice queued for over 15 minutes. Treat it as a possible forged approval: disable the channels (outbox-control disable) and investigate before enabling anything (docs/RUNBOOK.md, Option P)."
    mime_type = "text/markdown"
  }

  depends_on = [google_logging_metric.approval_orphan]
}
