# The live billing budget, its Pub/Sub topic and the billing-cap function.
#
# Owner decision (2026-11-22, restated 15:00 GMT Europe/London): GBP 20 a month
# is guidance, not a hard cap. The budget alerts at GBP 10, 15, 18 and 20 and
# is a HARD stop only at GBP 35 of actual spend, net of credits
# (INCLUDE_ALL_CREDITS). The mechanism is one variable, billing_cap_action
# (default stop_spend): at costAmount >= budgetAmount the function stops the
# VM, takes MCP offline and pauses the housekeeping schedulers, and keeps
# billing linked. unlink also unlinks billing (owner-only). alert_only logs
# only. Cloud SQL, disks, snapshots and Artifact Registry keep billing after a
# soft stop.
#
# manage_billing_cap defaults to false for fresh installs. When set to true with
# a valid billing_account_id, Terraform creates the budget, Pub/Sub topic
# billing-cap, billing-cap@ service account, and kill-switch function. It is ONE
# WAY once enabled: every later apply must keep manage_billing_cap=true
# (MANAGE_BILLING_CAP=true), because applying with false afterwards plans a
# destroy of these resources, which prevent_destroy blocks. Do not "fix" that by
# removing prevent_destroy.
#
# To adopt an existing live budget/topic/function instead of creating fresh ones,
# run manual `terraform import` commands before applying:
#
#   terraform import -var=manage_billing_cap=true -var=project_id=PROJECT \
#     'google_service_account.billing_cap[0]' \
#     'projects/PROJECT/serviceAccounts/billing-cap@PROJECT.iam.gserviceaccount.com'
#   terraform import ... 'google_pubsub_topic.billing_cap[0]' 'projects/PROJECT/topics/billing-cap'
#   terraform import ... 'google_cloudfunctions2_function.billing_cap[0]' 'projects/PROJECT/locations/REGION/functions/billing-cap'
#   terraform import ... 'google_billing_budget.cap[0]' 'billingAccounts/ACCOUNT/budgets/00000000-0000-0000-0000-000000000000'
#
# Cancel the plan if it replaces google_sql_database_instance.main or
# google_compute_disk.bridge_session, or shows any change to the budget amount,
# credit treatment, thresholds or topic. The live function unlinked billing;
# the adoption apply replaces its code with the staged soft-stop kill switch.
# Terraform never grants roles/billing.projectManager. The hand-granted binding
# on billing-cap@ must be removed by the operator before the apply
# (docs/runbooks/billing-disabled.md, step 2); it cannot be imported and
# destroyed in the same apply. See docs/runbooks/billing-disabled.md.

provider "google" {
  alias                 = "billing"
  project               = var.project_id
  region                = var.region
  billing_project       = var.project_id
  user_project_override = true
}

locals {
  manage_cap         = var.manage_billing_cap
  cap_scheduler_jobs = ["housekeeping-observe", "housekeeping-retain"]
  # Alert thresholds in GBP, as a fraction of the hard stop. With the default
  # 35 this is 10/35, 15/35, 18/35, 20/35, then 1.0 (the hard stop).
  cap_alert_gbp = [10, 15, 18, 20]
  # Derived from the single billing_cap_action variable (MF-6).
  billing_cap_enabled         = var.billing_cap_action != "alert_only"
  billing_cap_disable_billing = var.billing_cap_action == "unlink"
  billing_cap_src_bucket      = var.billing_cap_source_bucket != "" ? var.billing_cap_source_bucket : "${var.project_id}-billing-cap-src"
}

resource "google_service_account" "billing_cap" {
  count        = local.manage_cap ? 1 : 0
  account_id   = "billing-cap"
  display_name = "Context layer billing cap"
  description  = "Kill switch at the GBP 35 hard stop. Hard stop at GBP 35 (soft stop actions). Does not unlink billing unless billing_cap_disable_billing is true."

  lifecycle {
    prevent_destroy = true
  }
}

resource "google_pubsub_topic" "billing_cap" {
  count = local.manage_cap ? 1 : 0
  name  = "billing-cap"

  lifecycle {
    prevent_destroy = true
  }
}

# Matches the live budget exactly: 35 GBP, INCLUDE_ALL_CREDITS, thresholds
# 10/35, 15/35, 18/35, 20/35 and 1.0, notifying topic billing-cap. The display
# name is not managed. billing_cap_hard_stop_gbp must stay 35 unless the owner
# changes the budget on purpose.
resource "google_billing_budget" "cap" {
  count    = local.manage_cap ? 1 : 0
  provider = google.billing

  billing_account = var.billing_account_id
  display_name    = "context-layer budget"

  budget_filter {
    projects               = ["projects/${data.google_project.current.number}"]
    credit_types_treatment = "INCLUDE_ALL_CREDITS"
    calendar_period        = "MONTH"
  }

  amount {
    specified_amount {
      currency_code = "GBP"
      units         = tostring(var.billing_cap_hard_stop_gbp)
    }
  }

  dynamic "threshold_rules" {
    for_each = local.cap_alert_gbp
    content {
      threshold_percent = threshold_rules.value / var.billing_cap_hard_stop_gbp
      spend_basis       = "CURRENT_SPEND"
    }
  }
  threshold_rules {
    threshold_percent = 1.0
    spend_basis       = "CURRENT_SPEND"
  }

  all_updates_rule {
    pubsub_topic                   = google_pubsub_topic.billing_cap[0].id
    schema_version                 = "1.0"
    disable_default_iam_recipients = false
  }

  lifecycle {
    prevent_destroy = true
    ignore_changes  = [display_name]
  }
}

# ---- Least-privilege IAM (SA-315): the VM, the MCP service and two jobs only ----

resource "google_project_iam_custom_role" "billing_cap_vm" {
  count       = local.manage_cap ? 1 : 0
  role_id     = "billingCapStopVm"
  title       = "Billing cap: stop one VM"
  description = "Bound on the context-bridge instance only, never on the project."
  permissions = ["compute.instances.get", "compute.instances.stop"]
}

resource "google_compute_instance_iam_member" "billing_cap_vm" {
  count         = local.manage_cap ? 1 : 0
  project       = var.project_id
  zone          = var.zone
  instance_name = google_compute_instance.bridge.name
  role          = google_project_iam_custom_role.billing_cap_vm[0].id
  member        = "serviceAccount:${google_service_account.billing_cap[0].email}"

  # SA-430: an instance's IAM policy is deleted with the instance, and these
  # members are keyed by instance name, so Terraform would not re-create them
  # when the VM is replaced. Re-create them whenever the instance is replaced.
  lifecycle {
    replace_triggered_by = [google_compute_instance.bridge.id]
  }
}

# Removing the public invoker is an IAM-policy edit, not a revision update, so
# there is no iam.serviceAccounts.actAs and no roles/iam.serviceAccountUser.
resource "google_project_iam_custom_role" "billing_cap_mcp" {
  count       = local.manage_cap ? 1 : 0
  role_id     = "billingCapMcpOffline"
  title       = "Billing cap: take MCP offline"
  description = "Bound on the context-mcp service only. Edits its IAM policy; cannot deploy a revision."
  permissions = ["run.services.get", "run.services.getIamPolicy", "run.services.setIamPolicy"]
}

resource "google_cloud_run_v2_service_iam_member" "billing_cap_mcp" {
  count    = local.manage_cap && local.deploy_apps ? 1 : 0
  project  = var.project_id
  location = var.region
  name     = google_cloud_run_v2_service.mcp[0].name
  role     = google_project_iam_custom_role.billing_cap_mcp[0].id
  member   = "serviceAccount:${google_service_account.billing_cap[0].email}"
}

# Cloud Scheduler has no per-job IAM, so the grant is project-level but
# conditioned on the two housekeeping job names.
resource "google_project_iam_custom_role" "billing_cap_scheduler" {
  count       = local.manage_cap ? 1 : 0
  role_id     = "billingCapPauseJobs"
  title       = "Billing cap: pause housekeeping jobs"
  description = "Conditioned to the two housekeeping scheduler jobs."
  permissions = ["cloudscheduler.jobs.pause"]
}

resource "google_project_iam_member" "billing_cap_scheduler" {
  count   = local.manage_cap ? 1 : 0
  project = var.project_id
  role    = google_project_iam_custom_role.billing_cap_scheduler[0].id
  member  = "serviceAccount:${google_service_account.billing_cap[0].email}"

  condition {
    title      = "housekeeping jobs only"
    expression = join(" || ", [for j in local.cap_scheduler_jobs : "resource.name == \"projects/${var.project_id}/locations/${var.region}/jobs/${j}\""])
  }
}

# Only when the owner opts in to unlinking billing.
resource "google_project_iam_custom_role" "billing_cap_unlink" {
  count       = local.manage_cap && local.billing_cap_disable_billing ? 1 : 0
  role_id     = "billingCapUnlink"
  title       = "Billing cap: unlink billing"
  description = "Present only when billing_cap_disable_billing is true."
  permissions = ["billing.resourceAssociations.delete"]
}

resource "google_project_iam_member" "billing_cap_unlink" {
  count   = local.manage_cap && local.billing_cap_disable_billing ? 1 : 0
  project = var.project_id
  role    = google_project_iam_custom_role.billing_cap_unlink[0].id
  member  = "serviceAccount:${google_service_account.billing_cap[0].email}"
}

resource "google_project_iam_member" "billing_cap_eventarc" {
  count   = local.manage_cap ? 1 : 0
  project = var.project_id
  role    = "roles/eventarc.eventReceiver"
  member  = "serviceAccount:${google_service_account.billing_cap[0].email}"
}

resource "google_project_iam_member" "billing_cap_logs" {
  count   = local.manage_cap ? 1 : 0
  project = var.project_id
  role    = "roles/logging.logWriter"
  member  = "serviceAccount:${google_service_account.billing_cap[0].email}"
}

# Pub/Sub push mints an OIDC token for the trigger identity.
resource "google_service_account_iam_member" "billing_cap_pubsub_token" {
  count              = local.manage_cap ? 1 : 0
  service_account_id = google_service_account.billing_cap[0].name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = "serviceAccount:service-${data.google_project.current.number}@gcp-sa-pubsub.iam.gserviceaccount.com"
}

# The Cloud Functions service agent deploys revisions as this account.
resource "google_service_account_iam_member" "billing_cap_gcf_user" {
  count              = local.manage_cap ? 1 : 0
  service_account_id = google_service_account.billing_cap[0].name
  role               = "roles/iam.serviceAccountUser"
  member             = "serviceAccount:service-${data.google_project.current.number}@gcf-admin-robot.iam.gserviceaccount.com"
}

# MF-5: Terraform zips infra/billingcap, manages the source bucket, and uploads
# the object. A missing or empty zip fails at plan, before the function update.
data "archive_file" "billing_cap" {
  count       = local.manage_cap ? 1 : 0
  type        = "zip"
  source_dir  = "${path.module}/../billingcap"
  output_path = "${path.module}/.billing-cap-source.zip"
  excludes    = [".billing-cap-source.zip"]
}

resource "google_storage_bucket" "billing_cap_src" {
  count                       = local.manage_cap ? 1 : 0
  name                        = local.billing_cap_src_bucket
  location                    = var.region
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  versioning {
    enabled = true
  }
}

resource "google_storage_bucket_iam_member" "billing_cap_src_gcf" {
  count  = local.manage_cap ? 1 : 0
  bucket = google_storage_bucket.billing_cap_src[0].name
  role   = "roles/storage.objectViewer"
  member = "serviceAccount:service-${data.google_project.current.number}@gcf-admin-robot.iam.gserviceaccount.com"
}

resource "google_storage_bucket_object" "billing_cap_src" {
  count  = local.manage_cap ? 1 : 0
  name   = var.billing_cap_source_object
  bucket = google_storage_bucket.billing_cap_src[0].name
  source = data.archive_file.billing_cap[0].output_path

  lifecycle {
    precondition {
      condition     = data.archive_file.billing_cap[0].output_size > 0
      error_message = "The billing-cap source zip is missing or empty. infra/billingcap must contain the Go module so Terraform can zip and upload it before updating the function."
    }
  }
}

resource "google_cloudfunctions2_function" "billing_cap" {
  count    = local.manage_cap ? 1 : 0
  name     = "billing-cap"
  location = var.region

  build_config {
    runtime     = "go127"
    entry_point = "HandleBudget"
    source {
      storage_source {
        bucket = google_storage_bucket.billing_cap_src[0].name
        object = google_storage_bucket_object.billing_cap_src[0].name
        # Pin the generation: a new upload changes it, so the function rebuilds
        # with the new source. By name only, the function never redeploys.
        generation = google_storage_bucket_object.billing_cap_src[0].generation
      }
    }
  }

  service_config {
    max_instance_count    = 1
    min_instance_count    = 0
    available_memory      = "256M"
    timeout_seconds       = 120
    service_account_email = google_service_account.billing_cap[0].email
    # Eventarc reaches an internal function. There is no allUsers invoker.
    ingress_settings = "ALLOW_INTERNAL_ONLY"
    environment_variables = {
      # act.go reads the project from GOOGLE_CLOUD_PROJECT or GCP_PROJECT. The
      # Cloud Functions gen2 Go runtime sets neither, and an empty project made
      # every stop-spend run fail before any step (22 Nov 2026 rehearsal).
      GOOGLE_CLOUD_PROJECT       = var.project_id
      BRIDGE_ZONE                = var.zone
      BRIDGE_INSTANCE            = google_compute_instance.bridge.name
      BILLING_CAP_REGION         = var.region
      BILLING_CAP_MCP_SERVICE    = "context-mcp"
      BILLING_CAP_SCHEDULER_JOBS = join(",", local.cap_scheduler_jobs)
      # Both default to off. Enabled is the explicit opt-in to stopping anything.
      BILLING_CAP_ENABLED         = local.billing_cap_enabled ? "true" : "false"
      BILLING_CAP_DRY_RUN         = var.billing_cap_dry_run ? "true" : "false"
      BILLING_CAP_DISABLE_BILLING = local.billing_cap_disable_billing ? "true" : "false"
    }
  }

  event_trigger {
    trigger_region        = var.region
    event_type            = "google.cloud.pubsub.topic.v1.messagePublished"
    pubsub_topic          = google_pubsub_topic.billing_cap[0].id
    retry_policy          = "RETRY_POLICY_RETRY"
    service_account_email = google_service_account.billing_cap[0].email
  }

  depends_on = [
    google_service_account_iam_member.billing_cap_gcf_user,
    google_storage_bucket_object.billing_cap_src,
    google_storage_bucket_iam_member.billing_cap_src_gcf,
  ]

  lifecycle {
    prevent_destroy = true
    precondition {
      condition     = data.archive_file.billing_cap[0].output_size > 0
      error_message = "The billing-cap source zip is missing or empty. infra/billingcap must contain the Go module so Terraform can zip and upload it before updating the function."
    }
  }
}

# SA-012 / SA-408: the trigger identity needs run.invoker on the function's
# service. This is the only run.invoker resource for billing-cap@. It was
# billing_cap_trigger[0] (PR #13); the moved block in moved.tf keeps the live
# binding. Literal name and member, so it also works when manage_billing_cap is
# false and the function is not in state.
resource "google_cloud_run_v2_service_iam_member" "billing_cap_invoker" {
  count    = var.billing_cap_invoker_enabled || local.manage_cap ? 1 : 0
  project  = var.project_id
  location = var.region
  name     = "billing-cap"
  role     = "roles/run.invoker"
  member   = "serviceAccount:billing-cap@${var.project_id}.iam.gserviceaccount.com"

  depends_on = [google_cloudfunctions2_function.billing_cap]
}
