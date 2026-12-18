# The scheduled Cloud Run jobs (Option C brief 06, Security Reviewer SA-403): one image,
# two jobs, no overrides. Cloud Scheduler runs each job's `:run` endpoint with an
# empty body, so the housekeeping account needs only roles/run.invoker.
#   housekeeping-observe   hourly, args `housekeeping --mode=observe`, mounts only
#                          DATABASE_URL (database-url-mcp, read only)
#   housekeeping-retain    daily, args `housekeeping --mode=retention`, mounts only
#                          DATABASE_URL_RETENTION (database-url-retention)
# Each job mounts exactly one database secret. No iCloud, Plaud, writer or
# processor secret. Direct VPC egress to the private SQL address, no ingress,
# no Auth Proxy.
#
# context-housekeeping is the only account that reads database-url-retention.
# context_writer and context_processor never gain DELETE. Both jobs run as that
# one service account, so the separation is in each job's own env, enforced by
# internal/fit; it is not an IAM boundary between the two jobs.
#
# There is no ignore_changes on env: a secret added to either job by hand shows
# up in the next plan. RETENTION_DAYS_* come from var.retention_days.

resource "google_cloud_run_v2_job" "housekeeping_observe" {
  count    = local.deploy_apps ? 1 : 0
  name     = "housekeeping-observe"
  location = var.region

  # Explicit, not the provider default. Removing this job is a two-step change
  # (docs/runbooks/security-retest-fixes.md, "Destroying a Cloud Run job").
  deletion_protection = true

  template {
    template {
      service_account = google_service_account.housekeeping.email
      timeout         = "300s"
      max_retries     = 0
      vpc_access {
        egress = "PRIVATE_RANGES_ONLY"
        network_interfaces {
          network    = google_compute_network.main.id
          subnetwork = google_compute_subnetwork.main.id
        }
      }
      containers {
        image = local.app_image
        args  = ["housekeeping", "--mode=observe"]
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
          name = "DATABASE_URL"
          value_source {
            secret_key_ref {
              secret  = google_secret_manager_secret.database_url_mcp.secret_id
              version = "latest"
            }
          }
        }
      }
    }
  }

  depends_on = [
    google_secret_manager_secret_version.database_url_mcp,
    google_secret_manager_secret_iam_member.accessor,
    google_sql_database_instance.main,
    google_compute_subnetwork_iam_member.serverless_network,
  ]
}

resource "google_cloud_run_v2_job" "housekeeping_retain" {
  count    = local.deploy_apps ? 1 : 0
  name     = "housekeeping-retain"
  location = var.region

  # Explicit, not the provider default. Removing this job is a two-step change
  # (docs/runbooks/security-retest-fixes.md, "Destroying a Cloud Run job").
  deletion_protection = true

  template {
    template {
      service_account = google_service_account.housekeeping.email
      timeout         = "300s"
      max_retries     = 0
      vpc_access {
        egress = "PRIVATE_RANGES_ONLY"
        network_interfaces {
          network    = google_compute_network.main.id
          subnetwork = google_compute_subnetwork.main.id
        }
      }
      containers {
        image = local.app_image
        args  = ["housekeeping", "--mode=retention"]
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
          name = "DATABASE_URL_RETENTION"
          value_source {
            secret_key_ref {
              secret  = google_secret_manager_secret.database_url_retention.secret_id
              version = "latest"
            }
          }
        }
        # RETENTION_DAYS_<SOURCE>; empty keeps everything. See docs/PRIVACY.md.
        dynamic "env" {
          for_each = var.retention_days
          content {
            name  = "RETENTION_DAYS_${upper(env.key)}"
            value = tostring(env.value)
          }
        }
      }
    }
  }

  depends_on = [
    google_secret_manager_secret_version.database_url_retention,
    google_secret_manager_secret_iam_member.accessor,
    google_sql_database_instance.main,
    google_compute_subnetwork_iam_member.serverless_network,
  ]
}
