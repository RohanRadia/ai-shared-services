# Set to a new value (for example <date>-<short digest>-r<N>) to force a fresh
# MCP revision with an unchanged template, e.g. after a revision failed its
# startup probe and Terraform state already records the image. Pass the same
# value on every later apply, or the next plan removes the annotation and rolls
# one more (harmless) revision. See docs/RUNBOOK.md.
variable "mcp_deploy_id" {
  type        = string
  default     = ""
  description = "Revision-level deploy-id annotation on context-mcp; changing it rolls a new revision."
}

resource "google_cloud_run_v2_service" "mcp" {
  count    = local.deploy_apps ? 1 : 0
  name     = "context-mcp"
  location = var.region
  ingress  = "INGRESS_TRAFFIC_ALL"

  template {
    service_account = google_service_account.mcp.email
    timeout         = "300s"
    # A revision-level annotation, so changing mcp_deploy_id rolls a new
    # revision without changing anything else (Cloud Run only creates a
    # revision when the template changes). Empty means no annotation.
    annotations = var.mcp_deploy_id == "" ? {} : { "context-layer/deploy-id" = var.mcp_deploy_id }
    scaling {
      min_instance_count = 0
      max_instance_count = 2
    }
    vpc_access {
      egress = "PRIVATE_RANGES_ONLY"
      network_interfaces {
        network    = google_compute_network.main.id
        subnetwork = google_compute_subnetwork.main.id
      }
    }
    containers {
      image = local.app_image
      args  = ["mcp"]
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
        name  = "EMBEDDER"
        value = var.embedder
      }
      env {
        name  = "NOTES_EMBEDDER"
        value = var.notes_embedder
      }
      env {
        name  = "NOTES_VERTEX_PROJECT"
        value = var.project_id
      }
      env {
        name  = "NOTES_VERTEX_LOCATION"
        value = var.region
      }
      env {
        name  = "VERTEX_PROJECT"
        value = var.project_id
      }
      env {
        name  = "VERTEX_LOCATION"
        value = var.region
      }
      env {
        name  = "OWNER_EMAILS"
        value = var.owner_emails
      }
      # MS-02: the fixed From shown on email drafts. Not a secret. Empty (the
      # default) makes draft_email refuse; nothing can send either way.
      env {
        name  = "SEND_FROM_ADDRESS"
        value = var.send_from_address
      }
      # Round 106 / MS-08c: attachments feature flag (default true per the owner
      # override t312u; setting false is an emergency off-switch). MCP never
      # reads GCS.
      env {
        name  = "ATTACHMENTS_ENABLED"
        value = tostring(var.attachments_enabled)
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
      dynamic "env" {
        for_each = var.mcp_legacy_token_enabled ? [1] : []
        content {
          name = "MCP_AUTH_TOKEN"
          value_source {
            secret_key_ref {
              secret  = google_secret_manager_secret.mcp_token[0].secret_id
              version = "latest"
            }
          }
        }
      }
      env {
        name = "MCP_AUTH_TOKENS"
        value_source {
          secret_key_ref {
            secret  = google_secret_manager_secret.mcp_tokens.secret_id
            version = "latest"
          }
        }
      }
      env {
        name  = "MCP_TOKENS_SECRET"
        value = google_secret_manager_secret.mcp_tokens.name
      }
      env {
        name  = "MCP_TOKENS_REFRESH"
        value = "60s"
      }
      env {
        name  = "MCP_RATE_PER_MIN"
        value = "60"
      }
      env {
        name  = "MCP_IP_RATE_PER_MIN"
        value = "120"
      }
      env {
        name  = "MCP_MAX_BODY_BYTES"
        value = "1048576"
      }
      startup_probe {
        http_get {
          path = "/readyz"
          port = 8080
        }
        # failure_threshold * period_seconds must stay at or under 240.
        period_seconds    = 10
        failure_threshold = 18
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
  }

  depends_on = [
    google_secret_manager_secret_version.database_url,
    google_secret_manager_secret_version.database_url_mcp,
    google_secret_manager_secret_version.mcp_token,
    google_secret_manager_secret_version.mcp_tokens,
    google_secret_manager_secret_iam_member.accessor,
    google_sql_database_instance.main,
    google_compute_subnetwork_iam_member.serverless_network,
  ]
}

resource "google_cloud_run_v2_service_iam_member" "mcp_public" {
  count    = local.deploy_apps ? 1 : 0
  name     = google_cloud_run_v2_service.mcp[0].name
  location = var.region
  role     = "roles/run.invoker"
  member   = "allUsers"
}

resource "google_cloud_run_v2_job" "migrate" {
  count    = local.deploy_apps ? 1 : 0
  name     = "migrate"
  location = var.region

  # Explicit, not the provider default. Removing this job is a two-step change
  # (docs/runbooks/security-retest-fixes.md, "Destroying a Cloud Run job").
  deletion_protection = true

  template {
    template {
      service_account = google_service_account.migrator.email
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
        image = var.container_image
        args  = ["migrate"]
        resources {
          limits = {
            cpu    = "1"
            memory = "512Mi"
          }
        }
        env {
          name = "DATABASE_URL"
          value_source {
            secret_key_ref {
              secret  = google_secret_manager_secret.database_url_migrator.secret_id
              version = "latest"
            }
          }
        }
        dynamic "env" {
          for_each = var.migrate_bootstrap_enabled ? [1] : []
          content {
            name = "DATABASE_URL_BOOTSTRAP"
            value_source {
              secret_key_ref {
                secret  = google_secret_manager_secret.database_url.secret_id
                version = "latest"
              }
            }
          }
        }
        # Round 84 / t422u (migration 046): the class A open for allowlisted recipients. Absent
        # unless var.class_a_allowlist_open is true (default false); the migrate hook acts only on
        # the exact value "true" with a valid verified_by (cmd/context/classa_allowlist.go).
        dynamic "env" {
          for_each = var.class_a_allowlist_open ? [1] : []
          content {
            name  = "CLASS_A_ALLOWLIST_OPEN"
            value = "true"
          }
        }
        dynamic "env" {
          for_each = var.class_a_allowlist_open ? [1] : []
          content {
            name  = "CLASS_A_ALLOWLIST_OPEN_VERIFIED_BY"
            value = var.class_a_allowlist_open_verified_by
          }
        }
        # Round 86 / t422u (migration 047): the email and whatsapp channel enable for the test
        # window. Absent unless var.channel_enable_allowlist is true (default false); the migrate
        # hook acts only on the exact value "true" with a valid verified_by
        # (cmd/context/channel_allowlist.go).
        dynamic "env" {
          for_each = var.channel_enable_allowlist ? [1] : []
          content {
            name  = "CHANNEL_ENABLE_ALLOWLIST"
            value = "true"
          }
        }
        dynamic "env" {
          for_each = var.channel_enable_allowlist ? [1] : []
          content {
            name  = "CHANNEL_ENABLE_ALLOWLIST_VERIFIED_BY"
            value = var.channel_enable_allowlist_verified_by
          }
        }
        # Round 88 / t422u (migration 048): pre-approve the three hash-bound test-window
        # slots. Absent unless var.t422u_slot_preapprove is true (default false); the migrate
        # hook acts only on the exact value "true" with a valid verified_by
        # (cmd/context/t422u_preapprove.go).
        dynamic "env" {
          for_each = var.t422u_slot_preapprove ? [1] : []
          content {
            name  = "T422U_SLOT_PREAPPROVE"
            value = "true"
          }
        }
        dynamic "env" {
          for_each = var.t422u_slot_preapprove ? [1] : []
          content {
            name  = "T422U_SLOT_PREAPPROVE_VERIFIED_BY"
            value = var.t422u_slot_preapprove_verified_by
          }
        }
        # Round 91 / t422u (migration 049): re-arm the three unclaimed slots and
        # re-enable email and whatsapp. Absent unless var.t422u_slot_rearm is true
        # (default false); the migrate hook acts only on the exact value "true"
        # with a valid verified_by (cmd/context/t422u_rearm.go).
        dynamic "env" {
          for_each = var.t422u_slot_rearm ? [1] : []
          content {
            name  = "T422U_SLOT_REARM"
            value = "true"
          }
        }
        dynamic "env" {
          for_each = var.t422u_slot_rearm ? [1] : []
          content {
            name  = "T422U_SLOT_REARM_VERIFIED_BY"
            value = var.t422u_slot_rearm_verified_by
          }
        }
        # Round 101 / t422u (migration 052): retry the two failed test emails once
        # and enable email only. Absent unless var.t422u_email_retry is true
        # (default false); the migrate hook acts only on the exact value "true"
        # with a valid verified_by (cmd/context/t422u_email_retry.go).
        dynamic "env" {
          for_each = var.t422u_email_retry ? [1] : []
          content {
            name  = "T422U_EMAIL_RETRY"
            value = "true"
          }
        }
        dynamic "env" {
          for_each = var.t422u_email_retry ? [1] : []
          content {
            name  = "T422U_EMAIL_RETRY_VERIFIED_BY"
            value = var.t422u_email_retry_verified_by
          }
        }
        # Round 102 / t422u (migration 053): the second, single-use retry of the two
        # test emails, email only. Absent unless var.t422u_email_retry2 is true
        # (default false); the migrate hook acts only on the exact value "true"
        # with a valid verified_by (cmd/context/t422u_email_retry2.go).
        dynamic "env" {
          for_each = var.t422u_email_retry2 ? [1] : []
          content {
            name  = "T422U_EMAIL_RETRY2"
            value = "true"
          }
        }
        dynamic "env" {
          for_each = var.t422u_email_retry2 ? [1] : []
          content {
            name  = "T422U_EMAIL_RETRY2_VERIFIED_BY"
            value = var.t422u_email_retry2_verified_by
          }
        }
        # Round 105 / t422u (migration 054): arm ONE more test email (slot 3 replaced,
        # email only, single use). Absent unless var.t422u_email_test3 is true
        # (default false); the migrate hook acts only on the exact value "true"
        # with a valid verified_by (cmd/context/t422u_email_test3.go).
        dynamic "env" {
          for_each = var.t422u_email_test3 ? [1] : []
          content {
            name  = "T422U_EMAIL_TEST3"
            value = "true"
          }
        }
        dynamic "env" {
          for_each = var.t422u_email_test3 ? [1] : []
          content {
            name  = "T422U_EMAIL_TEST3_VERIFIED_BY"
            value = var.t422u_email_test3_verified_by
          }
        }
        # Round 106 / MS-08c (migration 055): the single-use live test email
        # carrying one inline JPEG and one PDF attachment, email only. Absent
        # unless var.ms08c_test is true (default false); the migrate hook acts
        # only on the exact value "true" with valid verified_by and parts
        # (cmd/context/ms08c_test_hook.go).
        dynamic "env" {
          for_each = var.ms08c_test ? [1] : []
          content {
            name  = "MS08C_TEST"
            value = "true"
          }
        }
        dynamic "env" {
          for_each = var.ms08c_test ? [1] : []
          content {
            name  = "MS08C_TEST_VERIFIED_BY"
            value = var.ms08c_test_verified_by
          }
        }
        dynamic "env" {
          for_each = var.ms08c_test ? [1] : []
          content {
            name  = "MS08C_TEST_PARTS"
            value = var.ms08c_test_parts
          }
        }
        # Round 106 follow-up (migration 056): one cloud live test email
        # after the 055 hook failed. Absent unless var.ms08c_cloud_test is
        # true (default false). See cmd/context/ms08c_cloud_test_hook.go.
        dynamic "env" {
          for_each = var.ms08c_cloud_test ? [1] : []
          content {
            name  = "MS08C_CLOUD_TEST"
            value = "true"
          }
        }
        dynamic "env" {
          for_each = var.ms08c_cloud_test ? [1] : []
          content {
            name  = "MS08C_CLOUD_TEST_VERIFIED_BY"
            value = var.ms08c_cloud_test_verified_by
          }
        }
        dynamic "env" {
          for_each = var.ms08c_cloud_test ? [1] : []
          content {
            name  = "MS08C_CLOUD_TEST_PARTS"
            value = var.ms08c_cloud_test_parts
          }
        }
      }
    }
  }

  depends_on = [
    google_secret_manager_secret_version.database_url,
    google_secret_manager_secret_version.database_url_migrator,
    google_sql_user.migrator,
    google_sql_user.notes,
    google_sql_database_instance.main,
    google_secret_manager_secret_iam_member.migrate_accessor,
    google_compute_subnetwork_iam_member.serverless_network,
  ]
}
