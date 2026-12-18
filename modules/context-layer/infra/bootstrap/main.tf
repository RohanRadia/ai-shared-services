terraform {
  required_version = ">= 1.5.0"
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 6.0"
    }
  }
}

provider "google" {
  project = var.project_id
  region  = var.region
}

variable "project_id" {
  type = string
}

variable "region" {
  type    = string
  default = "europe-west2"
}

variable "github_repo" {
  type        = string
  description = "GitHub repository allowed to deploy, as owner/name."
  default     = "example-org/ai-context-layer"
}

# SA-20261124-191 (H1): the provider trusts the immutable numeric IDs, not the
# renameable owner/name. GET /repos/example-org/ai-context-layer returns these.
variable "github_repository_id" {
  type        = string
  description = "Numeric GitHub repository ID allowed to deploy (immutable)."
  default     = "0000000000"
}

variable "github_repository_owner_id" {
  type        = string
  description = "Numeric GitHub owner ID of the repository (immutable)."
  default     = "00000000"
}

# The provider is disabled live (the owner, 2026-11-22). Keep it that way in code so
# applying this file never re-enables it as a side effect. Step 10 applies with
# -var=wif_provider_disabled=false, after H1 and M1 are in place.
variable "wif_provider_disabled" {
  type        = bool
  description = "Keep the GitHub WIF provider disabled. Re-enabling is the owner's step-10 action."
  default     = true
}

variable "billing_account_id" {
  type        = string
  description = "Billing account that holds the live budget (same default as infra/terraform var.billing_account_id). The deployer gets roles/billing.costsManager on it so Deploy can manage google_billing_budget. Applied by the billing-account admin (the owner)."
  default     = "000000-000000-000000"
}

locals {
  apis = [
    "compute.googleapis.com",
    "sqladmin.googleapis.com",
    "run.googleapis.com",
    "artifactregistry.googleapis.com",
    "secretmanager.googleapis.com",
    "cloudscheduler.googleapis.com",
    "iamcredentials.googleapis.com",
    "sts.googleapis.com",
    "iap.googleapis.com",
    "logging.googleapis.com",
    "monitoring.googleapis.com",
    "servicenetworking.googleapis.com",
  ]
  deployer_roles = [
    "roles/artifactregistry.admin",
    "roles/cloudscheduler.admin",
    "roles/cloudfunctions.developer",
    "roles/cloudsql.admin",
    "roles/compute.admin",
    "roles/iam.roleAdmin",
    "roles/iam.serviceAccountAdmin",
    "roles/iam.serviceAccountUser",
    "roles/iap.admin",
    "roles/iap.tunnelResourceAccessor",
    # Narrowed from logging.admin (the owner t220u): Deploy creates/updates
    # log-based metrics, sinks and the send-audit tip bucket. configWriter
    # covers those and not log read (no logging.logEntries.list /
    # privateLogEntries.list). monitoring.admin is unchanged.
    "roles/logging.configWriter",
    "roles/monitoring.admin",
    "roles/pubsub.admin",
    "roles/resourcemanager.projectIamAdmin",
    "roles/run.admin",
    "roles/secretmanager.admin",
    "roles/servicenetworking.networksAdmin",
    "roles/serviceusage.serviceUsageAdmin",
    # roles/storage.admin is NOT here (R57-F1): it is granted below with a
    # condition that excludes the approved-plans/ prefix of the state bucket.
  ]
}

resource "google_project_service" "apis" {
  for_each           = toset(local.apis)
  service            = each.value
  disable_on_destroy = false
}

resource "google_storage_bucket" "tfstate" {
  name                        = "${var.project_id}-context-tfstate"
  location                    = var.region
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  force_destroy               = false

  versioning {
    enabled = true
  }

  # RT-02c: drop named copies under backups/ after 30 days, and cap
  # noncurrent versions of every object (the live state file included).
  # Applied to the existing bucket with:
  #   gcloud storage buckets update gs://$PROJECT-context-tfstate \
  #     --lifecycle-file=infra/bootstrap/tfstate-lifecycle.json
  # Do not run bootstrap.sh to roll this out on a project that already exists.
  lifecycle_rule {
    action {
      type = "Delete"
    }
    condition {
      age            = 30
      matches_prefix = ["backups/"]
    }
  }
  lifecycle_rule {
    action {
      type = "Delete"
    }
    condition {
      with_state         = "ARCHIVED"
      num_newer_versions = 5
    }
  }

  depends_on = [google_project_service.apis]
}

resource "google_service_account" "deployer" {
  account_id   = "context-deployer"
  display_name = "Context layer GitHub Actions deployer"
  depends_on   = [google_project_service.apis]
}

resource "google_project_iam_member" "deployer" {
  for_each = toset(local.deployer_roles)
  project  = var.project_id
  role     = each.value
  member   = "serviceAccount:${google_service_account.deployer.email}"
}

# R57-F1 (Security Reviewer SA-RPT-37): the named approved plans that scripts/deploy.sh
# reads from gs://<project>-context-tfstate/approved-plans/ must be written by
# the owner only. The deployer keeps storage.admin everywhere else (state
# object writes, Terraform-managed buckets), but not on that prefix. The
# owner uploads approved plans himself (docs/RUNBOOK.md, "Deploy gate").
resource "google_project_iam_member" "deployer_storage_admin_except_approved_plans" {
  project = var.project_id
  role    = "roles/storage.admin"
  member  = "serviceAccount:${google_service_account.deployer.email}"

  condition {
    title       = "not-approved-plans"
    description = "R57-F1: storage.admin everywhere except objects under approved-plans/ in the tfstate bucket"
    expression  = "!resource.name.startsWith(\"projects/_/buckets/${google_storage_bucket.tfstate.name}/objects/approved-plans/\")"
  }
}

# R57-F1: read-only on the approved-plans/ prefix so `gcloud storage cat` works.
# Listing is a bucket-level permission and stays covered by the grant above.
resource "google_storage_bucket_iam_member" "deployer_approved_plans_viewer" {
  bucket = google_storage_bucket.tfstate.name
  role   = "roles/storage.objectViewer"
  member = "serviceAccount:${google_service_account.deployer.email}"

  condition {
    title       = "approved-plans-read-only"
    description = "R57-F1: the deployer may only read approved-plans/ (owner writes)"
    expression  = "resource.name.startsWith(\"projects/_/buckets/${google_storage_bucket.tfstate.name}/objects/approved-plans/\")"
  }
}

resource "google_iam_workload_identity_pool" "github" {
  workload_identity_pool_id = "github-actions"
  display_name              = "GitHub Actions"
  depends_on                = [google_project_service.apis]
}

resource "google_iam_workload_identity_pool_provider" "github" {
  workload_identity_pool_id          = google_iam_workload_identity_pool.github.workload_identity_pool_id
  workload_identity_pool_provider_id = "github"
  display_name                       = "GitHub"
  disabled                           = var.wif_provider_disabled
  # H1: only deploy.yml, on main, started by a human workflow_dispatch, in this
  # exact repository (immutable IDs). workflow_ref is the top-level workflow
  # file and ref for every job in the run; deploy.yml has no workflow_call and
  # calls no reusable workflow (internal/fit TestDeployWorkflowIsDispatchOnly).
  # Never condition on assertion.environment: on GitHub Free with a private repo
  # nothing enforces it, so any workflow can claim "production".
  attribute_condition = join(" && ", [
    "assertion.repository_id == \"${var.github_repository_id}\"",
    "assertion.repository_owner_id == \"${var.github_repository_owner_id}\"",
    "assertion.ref == \"refs/heads/main\"",
    "assertion.event_name == \"workflow_dispatch\"",
    "assertion.workflow_ref == \"${var.github_repo}/.github/workflows/deploy.yml@refs/heads/main\"",
  ])
  attribute_mapping = {
    "google.subject"          = "assertion.sub"
    "attribute.repository"    = "assertion.repository"
    "attribute.repository_id" = "assertion.repository_id"
    "attribute.ref"           = "assertion.ref"
    "attribute.workflow_ref"  = "assertion.workflow_ref"
  }
  oidc {
    issuer_uri = "https://token.actions.githubusercontent.com"
  }
}

resource "google_service_account_iam_member" "deployer_wif" {
  service_account_id = google_service_account.deployer.name
  role               = "roles/iam.workloadIdentityUser"
  # Bound on the immutable repository ID, not the renameable owner/name (H1).
  member = "principalSet://iam.googleapis.com/${google_iam_workload_identity_pool.github.name}/attribute.repository_id/${var.github_repository_id}"
}

output "github_actions_variables" {
  value = {
    GCP_PROJECT_ID                 = var.project_id
    GCP_REGION                     = var.region
    GCP_WORKLOAD_IDENTITY_PROVIDER = google_iam_workload_identity_pool_provider.github.name
    GCP_DEPLOYER_SA                = google_service_account.deployer.email
    TF_STATE_BUCKET                = google_storage_bucket.tfstate.name
  }
}

# Step 10 (deployer gap, step 10 deployer-gap note): Deploy manages
# google_billing_budget on the billing account, so the deployer needs budget
# read/write there. costsManager covers budgets only; it cannot change billing
# settings, payment, or project links. Accepted under M2 (the owner 17:38).
resource "google_billing_account_iam_member" "deployer_costs_manager" {
  billing_account_id = var.billing_account_id
  role               = "roles/billing.costsManager"
  member             = "serviceAccount:${google_service_account.deployer.email}"
}
