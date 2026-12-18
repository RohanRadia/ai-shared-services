# VL-04 Vertex cost-cap infra.
#
# Always in this change (no billing-account permission required):
#   - enable aiplatform.googleapis.com
#   - contextVertexPredict (iam.tf)
#   - github-context-read-token and notes-embedding-disabled (secrets.tf, no values)
#   - egress to api.github.com and Google APIs including europe-west2-aiplatform
#   - notes_enabled=false (VM metadata context-notes-enabled)
#
# STEP 10 (var.manage_notes_vertex_budget, default false):
#   Vertex-filtered Cloud Billing budgets at £3 (alert only) and £10 (Pub/Sub
#   to the notes-embed kill path). Creating google_billing_budget needs
#   billing.budgets.* on the billing account, which the deployer may lack
#   today. The handler source is infra/notesembedcap. This does not change
#   the billing account, payment method, or trial, and does not stop the VM.
#   No apply and no remote plan in VL-04; the saved remote plan is step 10.

resource "google_project_service" "aiplatform" {
  service            = "aiplatform.googleapis.com"
  disable_on_destroy = false
}

# ---- STEP 10 resources below; count is 0 until manage_notes_vertex_budget ----

resource "google_pubsub_topic" "notes_vertex_budget" {
  count = var.manage_notes_vertex_budget ? 1 : 0
  name  = "notes-vertex-budget"
}

resource "google_service_account" "notes_embed_cap" {
  count        = var.manage_notes_vertex_budget ? 1 : 0
  account_id   = "notes-embed-cap"
  display_name = "Notes embedding kill switch"
  description  = "STEP 10: writes notes-embedding-disabled=true at the Vertex £10 cap. Does not stop the VM or unlink billing."
}

resource "google_secret_manager_secret_iam_member" "notes_embed_cap_add" {
  count     = var.manage_notes_vertex_budget ? 1 : 0
  secret_id = google_secret_manager_secret.notes_embedding_disabled.id
  role      = "roles/secretmanager.secretVersionAdder"
  member    = "serviceAccount:${google_service_account.notes_embed_cap[0].email}"
}

resource "google_billing_budget" "notes_vertex_alert" {
  count    = var.manage_notes_vertex_budget ? 1 : 0
  provider = google.billing

  billing_account = var.billing_account_id
  display_name    = "notes-vertex-alert-3gbp"

  budget_filter {
    projects               = ["projects/${data.google_project.current.number}"]
    credit_types_treatment = "INCLUDE_ALL_CREDITS"
    calendar_period        = "MONTH"
    services               = [var.notes_vertex_billing_service]
  }

  amount {
    specified_amount {
      currency_code = "GBP"
      units         = "3"
    }
  }

  threshold_rules {
    threshold_percent = 1.0
    spend_basis       = "CURRENT_SPEND"
  }

  dynamic "all_updates_rule" {
    for_each = var.manage_alerts ? [1] : []
    content {
      monitoring_notification_channels = [google_monitoring_notification_channel.critical[0].id]
      disable_default_iam_recipients   = true
      schema_version                   = "1.0"
    }
  }
}

resource "google_billing_budget" "notes_vertex_kill" {
  count    = var.manage_notes_vertex_budget ? 1 : 0
  provider = google.billing

  billing_account = var.billing_account_id
  display_name    = "notes-vertex-kill-10gbp"

  budget_filter {
    projects               = ["projects/${data.google_project.current.number}"]
    credit_types_treatment = "INCLUDE_ALL_CREDITS"
    calendar_period        = "MONTH"
    services               = [var.notes_vertex_billing_service]
  }

  amount {
    specified_amount {
      currency_code = "GBP"
      units         = "10"
    }
  }

  threshold_rules {
    threshold_percent = 1.0
    spend_basis       = "CURRENT_SPEND"
  }

  # The Budget API rejects disable_default_iam_recipients = true unless at
  # least one monitoring channel is set (400 "invalid argument", seen on the
  # 24 Nov 20:36 apply). Pub/Sub alone does not count. Same as the live
  # billing-cap budget: keep the default billing-admin email at the £10 kill.
  all_updates_rule {
    pubsub_topic                   = google_pubsub_topic.notes_vertex_budget[0].id
    schema_version                 = "1.0"
    disable_default_iam_recipients = false
  }
}

# ---- notes-embed-cap function (same flag; writes notes-embedding-disabled) ----

resource "google_project_iam_member" "notes_embed_cap_eventarc" {
  count   = var.manage_notes_vertex_budget ? 1 : 0
  project = var.project_id
  role    = "roles/eventarc.eventReceiver"
  member  = "serviceAccount:${google_service_account.notes_embed_cap[0].email}"
}

resource "google_project_iam_member" "notes_embed_cap_logs" {
  count   = var.manage_notes_vertex_budget ? 1 : 0
  project = var.project_id
  role    = "roles/logging.logWriter"
  member  = "serviceAccount:${google_service_account.notes_embed_cap[0].email}"
}

resource "google_service_account_iam_member" "notes_embed_cap_pubsub_token" {
  count              = var.manage_notes_vertex_budget ? 1 : 0
  service_account_id = google_service_account.notes_embed_cap[0].name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = "serviceAccount:service-${data.google_project.current.number}@gcp-sa-pubsub.iam.gserviceaccount.com"
}

resource "google_service_account_iam_member" "notes_embed_cap_gcf_user" {
  count              = var.manage_notes_vertex_budget ? 1 : 0
  service_account_id = google_service_account.notes_embed_cap[0].name
  role               = "roles/iam.serviceAccountUser"
  member             = "serviceAccount:service-${data.google_project.current.number}@gcf-admin-robot.iam.gserviceaccount.com"
}

data "archive_file" "notes_embed_cap" {
  count       = var.manage_notes_vertex_budget ? 1 : 0
  type        = "zip"
  source_dir  = "${path.module}/../notesembedcap"
  output_path = "${path.module}/.notes-embed-cap-source.zip"
  excludes    = [".notes-embed-cap-source.zip"]
}

resource "google_storage_bucket" "notes_embed_cap_src" {
  count                       = var.manage_notes_vertex_budget ? 1 : 0
  name                        = "${var.project_id}-notes-embed-cap-src"
  location                    = var.region
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  versioning {
    enabled = true
  }
}

resource "google_storage_bucket_iam_member" "notes_embed_cap_src_gcf" {
  count  = var.manage_notes_vertex_budget ? 1 : 0
  bucket = google_storage_bucket.notes_embed_cap_src[0].name
  role   = "roles/storage.objectViewer"
  member = "serviceAccount:service-${data.google_project.current.number}@gcf-admin-robot.iam.gserviceaccount.com"
}

resource "google_storage_bucket_object" "notes_embed_cap_src" {
  count  = var.manage_notes_vertex_budget ? 1 : 0
  name   = "notes-embed-cap-source.zip"
  bucket = google_storage_bucket.notes_embed_cap_src[0].name
  source = data.archive_file.notes_embed_cap[0].output_path

  lifecycle {
    precondition {
      condition     = data.archive_file.notes_embed_cap[0].output_size > 0
      error_message = "The notes-embed-cap source zip is missing or empty."
    }
  }
}

resource "google_cloudfunctions2_function" "notes_embed_cap" {
  count    = var.manage_notes_vertex_budget ? 1 : 0
  name     = "notes-embed-cap"
  location = var.region

  build_config {
    runtime     = "go127"
    entry_point = "HandleBudget"
    source {
      storage_source {
        bucket = google_storage_bucket.notes_embed_cap_src[0].name
        object = google_storage_bucket_object.notes_embed_cap_src[0].name
        # Pin the generation: a new upload changes it, so the function rebuilds
        # with the new source. By name only, the function never redeploys.
        generation = google_storage_bucket_object.notes_embed_cap_src[0].generation
      }
    }
  }

  service_config {
    max_instance_count    = 1
    min_instance_count    = 0
    available_memory      = "256M"
    timeout_seconds       = 120
    service_account_email = google_service_account.notes_embed_cap[0].email
    ingress_settings      = "ALLOW_INTERNAL_ONLY"
    environment_variables = {
      GOOGLE_CLOUD_PROJECT = var.project_id
    }
  }

  event_trigger {
    trigger_region        = var.region
    event_type            = "google.cloud.pubsub.topic.v1.messagePublished"
    pubsub_topic          = google_pubsub_topic.notes_vertex_budget[0].id
    retry_policy          = "RETRY_POLICY_RETRY"
    service_account_email = google_service_account.notes_embed_cap[0].email
  }

  depends_on = [
    google_service_account_iam_member.notes_embed_cap_gcf_user,
    google_storage_bucket_object.notes_embed_cap_src,
    google_storage_bucket_iam_member.notes_embed_cap_src_gcf,
  ]
}

resource "google_cloud_run_v2_service_iam_member" "notes_embed_cap_invoker" {
  count    = var.manage_notes_vertex_budget ? 1 : 0
  project  = var.project_id
  location = var.region
  name     = "notes-embed-cap"
  role     = "roles/run.invoker"
  member   = "serviceAccount:${google_service_account.notes_embed_cap[0].email}"

  depends_on = [google_cloudfunctions2_function.notes_embed_cap]
}
