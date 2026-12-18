resource "google_artifact_registry_repository" "repo" {
  location      = var.region
  repository_id = "context-layer"
  format        = "DOCKER"
  description   = "Context layer images"
}

resource "google_service_account" "mcp" {
  account_id   = "context-mcp"
  display_name = "Context layer MCP server"
}

resource "google_service_account" "migrator" {
  account_id   = "context-migrator"
  display_name = "Context layer database migrations"
}

# The single housekeeping Cloud Run job (hourly observer, daily retention) and
# the Cloud Scheduler entries that run it. Never reuse the retired
# context-ingest, context-processor, context-health or context-scheduler names.
resource "google_service_account" "housekeeping" {
  account_id   = "context-housekeeping"
  display_name = "Context layer housekeeping job"
}

resource "google_service_account" "bridge" {
  account_id   = "context-bridge"
  display_name = "Context layer WhatsApp bridge VM"
}

locals {
  # The bridge VM is not listed: it dials the private IP directly, so it needs
  # neither cloudsql.client (no Auth Proxy) nor artifactregistry.reader (no Docker).
  sql_clients = {
    mcp      = google_service_account.mcp.email
    migrator = google_service_account.migrator.email
  }
  registry_readers = {
    mcp          = google_service_account.mcp.email
    migrator     = google_service_account.migrator.email
    housekeeping = google_service_account.housekeeping.email
  }
  # VL-04: MCP and the VM use contextVertexPredict, not roles/aiplatform.user.
  vertex_users = {}
}

resource "google_project_iam_member" "sql_client" {
  for_each = local.sql_clients
  project  = var.project_id
  role     = "roles/cloudsql.client"
  member   = "serviceAccount:${each.value}"
}

resource "google_project_iam_member" "registry_reader" {
  for_each = local.registry_readers
  project  = var.project_id
  role     = "roles/artifactregistry.reader"
  member   = "serviceAccount:${each.value}"
}

resource "google_project_iam_member" "vertex" {
  for_each = local.vertex_users
  project  = var.project_id
  role     = "roles/aiplatform.user"
  member   = "serviceAccount:${each.value}"
}

# contextVertexPredict: only aiplatform.endpoints.predict.
# Google IAM permission reference (https://cloud.google.com/vertex-ai/docs/general/access-control)
# lists aiplatform.endpoints.predict as the permission for the predict (and
# rawPredict) RPC. Gemini generateContent on Vertex AI is authorised by the
# same permission (the generateContent REST method is an endpoints.predict
# family RPC; there is no separate aiplatform.endpoints.generateContent
# permission in the public IAM reference as of 2026-11-24).
resource "google_project_iam_custom_role" "vertex_predict" {
  role_id     = "contextVertexPredict"
  title       = "Context Vertex Predict"
  description = "aiplatform.endpoints.predict only, for gemini-embedding-001 :predict / generateContent in europe-west2."
  permissions = ["aiplatform.endpoints.predict"]
}

locals {
  vertex_predict_members = merge(
    { mcp = google_service_account.mcp.email },
    var.notes_vertex_enabled ? { bridge = google_service_account.bridge.email } : {}
  )
}

resource "google_project_iam_member" "vertex_predict" {
  for_each = local.vertex_predict_members
  project  = var.project_id
  role     = google_project_iam_custom_role.vertex_predict.id
  member   = "serviceAccount:${each.value}"
}

# The worker VM's identity has exactly: logging.logWriter, monitoring.metricWriter,
# artifactregistry.reader on the release repository (vm.tf), secretAccessor
# on named secrets (secrets.tf), and contextVertexPredict (aiplatform.endpoints.predict
# only) when var.notes_vertex_enabled is true (default false). No cloudsql.client (it dials the private IP with a password), no
# roles/aiplatform.user, no compute.*, no project-level storage or run role.
# internal/fit enforces this list.
resource "google_project_iam_member" "bridge_logs" {
  project = var.project_id
  role    = "roles/logging.logWriter"
  member  = "serviceAccount:${google_service_account.bridge.email}"
}

resource "google_project_iam_member" "bridge_metrics" {
  project = var.project_id
  role    = "roles/monitoring.metricWriter"
  member  = "serviceAccount:${google_service_account.bridge.email}"
}

# Direct VPC egress. The Cloud Run service agent attaches the revision to the subnet.
resource "google_compute_subnetwork_iam_member" "serverless_network" {
  project    = var.project_id
  region     = var.region
  subnetwork = google_compute_subnetwork.main.name
  role       = "roles/compute.networkUser"
  member     = "serviceAccount:service-${data.google_project.current.number}@serverless-robot-prod.iam.gserviceaccount.com"
}
