data "google_project" "current" {}

# Cloud Scheduler mints the OAuth token for the service account named in the
# job. The housekeeping account invokes the two housekeeping jobs (run.invoker on
# each of them and nothing else). Without this binding every run fails before it
# reaches Cloud Run.
resource "google_service_account_iam_member" "scheduler_token_creator" {
  service_account_id = google_service_account.housekeeping.name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = "serviceAccount:service-${data.google_project.current.number}@gcp-sa-cloudscheduler.iam.gserviceaccount.com"
}

resource "google_cloud_run_v2_job_iam_member" "housekeeping_observe_invoker" {
  count    = local.deploy_apps ? 1 : 0
  project  = var.project_id
  location = var.region
  name     = google_cloud_run_v2_job.housekeeping_observe[0].name
  role     = "roles/run.invoker"
  member   = "serviceAccount:${google_service_account.housekeeping.email}"
}

resource "google_cloud_run_v2_job_iam_member" "housekeeping_retain_invoker" {
  count    = local.deploy_apps ? 1 : 0
  project  = var.project_id
  location = var.region
  name     = google_cloud_run_v2_job.housekeeping_retain[0].name
  role     = "roles/run.invoker"
  member   = "serviceAccount:${google_service_account.housekeeping.email}"
}

# Exactly two Cloud Scheduler jobs exist in this project (the billing account
# gets three free). Each runs its own Cloud Run job with an empty request body:
# overrides would need roles/run.jobsExecutorWithOverrides, which is not granted
# (SA-403). Check that no other project on the billing account already uses the
# third before adding any other.
# The scheduler names (housekeeping-observe, housekeeping-retain) are the ones the
# brief 07 billing-cap list (local.cap_scheduler_jobs) must use; billing.tf is
# not on this branch, so 07 picks them up.

# Hourly observer. Alerts only; the worker VM is not involved.
resource "google_cloud_scheduler_job" "housekeeping_observe" {
  count            = local.deploy_apps ? 1 : 0
  name             = "housekeeping-observe"
  region           = var.region
  schedule         = "0 * * * *"
  time_zone        = "Europe/London"
  attempt_deadline = "180s"
  paused           = var.schedulers_paused

  http_target {
    http_method = "POST"
    uri         = "https://run.googleapis.com/v2/projects/${var.project_id}/locations/${var.region}/jobs/housekeeping-observe:run"
    oauth_token {
      service_account_email = google_service_account.housekeeping.email
      scope                 = "https://www.googleapis.com/auth/cloud-platform"
    }
  }

  depends_on = [google_cloud_run_v2_job_iam_member.housekeeping_observe_invoker, google_service_account_iam_member.scheduler_token_creator]
}

# Daily at 04:00 Europe/London. Retention and purge as context_retention, and
# the 30-day sync_requests prune. With no RETENTION_DAYS_* set it keeps every
# corpus row; see docs/PRIVACY.md before setting them.
resource "google_cloud_scheduler_job" "housekeeping_retain" {
  count            = local.deploy_apps ? 1 : 0
  name             = "housekeeping-retain"
  region           = var.region
  schedule         = "0 4 * * *"
  time_zone        = "Europe/London"
  attempt_deadline = "300s"
  paused           = var.schedulers_paused

  http_target {
    http_method = "POST"
    uri         = "https://run.googleapis.com/v2/projects/${var.project_id}/locations/${var.region}/jobs/housekeeping-retain:run"
    oauth_token {
      service_account_email = google_service_account.housekeeping.email
      scope                 = "https://www.googleapis.com/auth/cloud-platform"
    }
  }

  depends_on = [google_cloud_run_v2_job_iam_member.housekeeping_retain_invoker, google_service_account_iam_member.scheduler_token_creator]
}
