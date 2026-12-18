# Round 106 / MS-08c Route A: private outbound attachment staging bucket and
# prefix-scoped read-only IAM for the worker (bridge) service account only.
#
# Security Reviewer 106-r1 (S-IAM, S-AC6, S-AC8):
#   - Separate private bucket in europe-west2 (not the MS-06 media bucket).
#   - Uniform bucket-level access, public access prevention enforced, versioning
#     off, 7-day lifecycle delete, force_destroy = false, default Google-managed
#     encryption (no CMEK resource).
#   - ONLY google_service_account.bridge gets a bucket role:
#     roles/storage.objectViewer conditioned on the objects/staging/ prefix.
#   - No bucket role on context-mcp, context-approval, context-migrator,
#     context-housekeeping, context-ops, or any other runtime SA. No new SA.
#   - No signBlob, serviceAccountTokenCreator, iam.serviceAccounts.*, signed URLs,
#     or HMAC keys.
#   - Owner writes via the owner's own user (project owner) with `context attach-stage`
#     (Application Default Credentials); no Terraform IAM binding is needed.
#
# the owner override t312u: var.attachments_enabled defaults to true (emergency
# off-switch when set to false; also gates this bucket via count).

resource "google_storage_bucket" "attach_staging" {
  count                       = var.attachments_enabled ? 1 : 0
  name                        = "${var.project_id}-context-attach-staging"
  location                    = var.region
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  force_destroy               = false

  versioning {
    enabled = false
  }

  lifecycle_rule {
    condition {
      age = 7
    }
    action {
      type = "Delete"
    }
  }

  labels = {
    component = "context-layer"
    purpose   = "attach-staging"
  }
}

# Prefix-scoped read-only access for the mail-dispatching worker SA only.
# Never grant write, delete, or project-level storage access, and never grant
# bucket access to context-mcp or context-approval.
resource "google_storage_bucket_iam_member" "bridge_attach_staging_reader" {
  count  = var.attachments_enabled ? 1 : 0
  bucket = google_storage_bucket.attach_staging[0].name
  role   = "roles/storage.objectViewer"
  member = "serviceAccount:${google_service_account.bridge.email}"

  condition {
    title       = "attach_staging_prefix_only"
    description = "Read-only access scoped to staging/ objects only (MS-08c Route A, Security Reviewer 106-r1 S-IAM)."
    expression  = "resource.name.startsWith(\"projects/_/buckets/${google_storage_bucket.attach_staging[0].name}/objects/staging/\")"
  }
}
