# ADR-0016 (ATL-4, option D): two one-shot Cloud Run jobs from the same app image, each with
# its own service account, its own Cloud SQL IAM database user and its own egress.
#
#   context-ops-r-gate            /ops r-gate-set (or r-gate-close via var.ops_r_gate_action).
#                                 Direct VPC PRIVATE_RANGES_ONLY, no network tag, no secret at
#                                 all. Logs in as the IAM user context-ops-r-gate@<project>.iam,
#                                 a member of context_r_gate (migration 041): EXECUTE on
#                                 outbox_r_gate_set / _get only. verified_by and actor are the
#                                 literals below (the owner's t220u), not flags.
#   context-ops-notice-selftest   /ops notice-selftest. Direct VPC ALL_TRAFFIC with tag
#                                 context-approval, so it reuses the approval service's tcp/587
#                                 allow (17.0.0.0/8), SQL, Google APIs and DNS allows and the
#                                 deny-all at 65000 (network.tf); no new firewall rule. Reads only
#                                 approval-notice-smtp-password. Logs in as the IAM user
#                                 context-ops-notice-selftest@<project>.iam, a member of
#                                 context_ops: EXECUTE on the self-test ledger functions only.
#
# Deliberately:
#   - no password anywhere: both database users are CLOUD_IAM_SERVICE_ACCOUNT users (the job
#     presents its own short-lived OAuth token), so state holds no credential. No database URL
#     secret exists for either job.
#   - the owner secret (owner.tf) is untouched: no version, no accessor, no Cloud SQL user.
#   - no roles/run.invoker binding and no Cloud Scheduler entry: nobody but a project owner
#     (or the Deploy SA re-making the job) can run either job. Each is executed once, by hand,
#     from a named C3 plan, after the B plan is live.
#   - MCP, the worker, migrate and housekeeping egress are unchanged (PRIVATE_RANGES_ONLY).
#   - everything is count-gated on var.ops_jobs_enabled (default false): a plan on main is a
#     no-op, including the Cloud SQL flag below (sql.tf).

variable "ops_jobs_enabled" {
  type        = bool
  default     = false
  description = "ADR-0016: create the two one-shot ops jobs (r-gate, notice self-test), their service accounts and IAM database users, and turn on cloudsql.iam_authentication. Default false."
}

variable "ops_r_gate_action" {
  type        = string
  default     = "r-gate-set"
  description = "The r-gate job's subcommand: r-gate-set (open, ADR-0016) or r-gate-close (rollback)."

  validation {
    condition     = contains(["r-gate-set", "r-gate-close"], var.ops_r_gate_action)
    error_message = "ops_r_gate_action must be r-gate-set or r-gate-close."
  }
}

locals {
  ops_on = var.ops_jobs_enabled && local.deploy_apps
  # the owner's t220u (Engineering Lead chat, 30 Nov 2026 20:36 Europe/London), recorded as verified_by by
  # the r-gate job. The actor is a stable code, never a person's address.
  ops_r_gate_verified_by = "Engineering Lead chat t220u, 30 Nov 2026 20:36 Europe/London"
  ops_r_gate_actor       = "builder_r64_t220u"
}

resource "google_service_account" "ops_r_gate" {
  count        = local.ops_on ? 1 : 0
  account_id   = "context-ops-r-gate"
  display_name = "Context layer one-shot R gate job (ADR-0016)"
}

resource "google_service_account" "ops_notice_selftest" {
  count        = local.ops_on ? 1 : 0
  account_id   = "context-ops-notice-selftest"
  display_name = "Context layer one-shot notice self-test job (ADR-0016)"
}

# Cloud SQL IAM users. The name is the account email without ".gserviceaccount.com". No
# password argument exists for this type. Role membership is granted by the migrate job
# (migrations.GrantOpsIAMMembers), never here.
resource "google_sql_user" "ops_r_gate" {
  count    = local.ops_on ? 1 : 0
  name     = trimsuffix(google_service_account.ops_r_gate[0].email, ".gserviceaccount.com")
  instance = google_sql_database_instance.main.name
  type     = "CLOUD_IAM_SERVICE_ACCOUNT"
}

resource "google_sql_user" "ops_notice_selftest" {
  count    = local.ops_on ? 1 : 0
  name     = trimsuffix(google_service_account.ops_notice_selftest[0].email, ".gserviceaccount.com")
  instance = google_sql_database_instance.main.name
  type     = "CLOUD_IAM_SERVICE_ACCOUNT"
}

# cloudsql.instances.login (IAM database authentication) on this instance only.
resource "google_project_iam_member" "ops_sql_login" {
  for_each = local.ops_on ? {
    r_gate          = google_service_account.ops_r_gate[0].email
    notice_selftest = google_service_account.ops_notice_selftest[0].email
  } : {}
  project = var.project_id
  role    = "roles/cloudsql.instanceUser"
  member  = "serviceAccount:${each.value}"
  condition {
    title      = "context-layer-instance-only"
    expression = "resource.type == \"sqladmin.googleapis.com/Instance\" && resource.name == \"projects/${var.project_id}/instances/${google_sql_database_instance.main.name}\""
  }
}

resource "google_cloud_run_v2_job" "ops_r_gate" {
  count    = local.ops_on ? 1 : 0
  name     = "context-ops-r-gate"
  location = var.region

  deletion_protection = true

  template {
    task_count = 1
    template {
      service_account = google_service_account.ops_r_gate[0].email
      timeout         = "180s"
      max_retries     = 0
      vpc_access {
        egress = "PRIVATE_RANGES_ONLY"
        network_interfaces {
          network    = google_compute_network.main.id
          subnetwork = google_compute_subnetwork.main.id
        }
      }
      containers {
        image   = local.app_image
        command = ["/ops"]
        args    = [var.ops_r_gate_action]
        resources {
          limits = {
            cpu    = "1"
            memory = "512Mi"
          }
        }
        env {
          name  = "LOG_FORMAT"
          value = "json"
        }
        env {
          name  = "OPS_DB_HOST"
          value = google_sql_database_instance.main.private_ip_address
        }
        env {
          name  = "OPS_DB_NAME"
          value = google_sql_database.context.name
        }
        env {
          name  = "OPS_DB_IAM_USER"
          value = google_sql_user.ops_r_gate[0].name
        }
        env {
          name  = "OPS_R_GATE_VERIFIED_BY"
          value = local.ops_r_gate_verified_by
        }
        env {
          name  = "OPS_R_GATE_ACTOR"
          value = local.ops_r_gate_actor
        }
      }
    }
  }

  depends_on = [
    google_project_iam_member.ops_sql_login,
    google_sql_user.ops_r_gate,
    google_compute_subnetwork_iam_member.serverless_network,
  ]
}

resource "google_cloud_run_v2_job" "ops_notice_selftest" {
  count    = local.ops_on ? 1 : 0
  name     = "context-ops-notice-selftest"
  location = var.region

  deletion_protection = true

  template {
    task_count = 1
    template {
      service_account = google_service_account.ops_notice_selftest[0].email
      timeout         = "180s"
      max_retries     = 0
      # ALL_TRAFFIC is required for smtp.mail.me.com:587 (17.0.0.0/8 is public). The tag reuses
      # the approval service's tag-scoped allow-list and deny-all (network.tf).
      vpc_access {
        egress = "ALL_TRAFFIC"
        network_interfaces {
          network    = google_compute_network.main.id
          subnetwork = google_compute_subnetwork.main.id
          tags       = ["context-approval"]
        }
      }
      containers {
        image   = local.app_image
        command = ["/ops"]
        args    = ["notice-selftest"]
        resources {
          limits = {
            cpu    = "1"
            memory = "512Mi"
          }
        }
        env {
          name  = "LOG_FORMAT"
          value = "json"
        }
        env {
          name  = "OPS_DB_HOST"
          value = google_sql_database_instance.main.private_ip_address
        }
        env {
          name  = "OPS_DB_NAME"
          value = google_sql_database.context.name
        }
        env {
          name  = "OPS_DB_IAM_USER"
          value = google_sql_user.ops_notice_selftest[0].name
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
          name  = "SMTP_EHLO"
          value = local.smtp_ehlo
        }
        env {
          name = "APPROVAL_NOTICE_SMTP_PASSWORD"
          value_source {
            secret_key_ref {
              secret  = google_secret_manager_secret.approval_notice.secret_id
              version = "latest"
            }
          }
        }
      }
    }
  }

  lifecycle {
    # The tag-scoped 587 / SQL / DNS / deny-all rules exist only with the approval service.
    precondition {
      condition     = local.approval_on
      error_message = "context-ops-notice-selftest reuses the context-approval egress rules: approval_service_enabled must be true."
    }
  }

  depends_on = [
    google_project_iam_member.ops_sql_login,
    google_sql_user.ops_notice_selftest,
    google_secret_manager_secret_iam_member.ops_notice_selftest,
    google_compute_firewall.egress_approval_apple_587,
    google_compute_firewall.egress_approval_deny_all,
    google_compute_subnetwork_iam_member.serverless_network,
  ]
}
