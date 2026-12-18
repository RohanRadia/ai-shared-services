#!/usr/bin/env bash
# One-time bootstrap: APIs, Terraform state bucket, deployer service account,
# and GitHub Actions Workload Identity Federation. No JSON keys are created.
#
# Required environment variables:
#   PROJECT_ID            Your GCP project ID
#   BILLING_ACCOUNT_ID    Your GCP billing account ID (e.g. 012345-6789AB-CDEF01)
#   GITHUB_REPO           GitHub repository as owner/name (e.g. your-org/context-layer)
#   GITHUB_REPOSITORY_ID  Immutable numeric GitHub repository ID (from `gh api repos/<owner>/<repo> --jq .id`)
#   GITHUB_OWNER_ID       Immutable numeric GitHub owner ID (from `gh api repos/<owner>/<repo> --jq .owner.id`)
#
# Optional environment variables:
#   REGION                GCP region (default: europe-west2)
#   WIF_PROVIDER_DISABLED Keep GitHub WIF provider disabled (default: true; set false to allow GitHub Actions deploys)
set -euo pipefail

: "${PROJECT_ID:?Set PROJECT_ID to the GCP project you just created.}"
: "${BILLING_ACCOUNT_ID:?Set BILLING_ACCOUNT_ID to your GCP billing account ID (e.g. 012345-6789AB-CDEF01).}"
: "${GITHUB_REPO:?Set GITHUB_REPO to owner/name of your deployment repository.}"
: "${GITHUB_REPOSITORY_ID:?Set GITHUB_REPOSITORY_ID to the numeric GitHub repo ID (gh api repos/<owner>/<repo> --jq .id).}"
: "${GITHUB_OWNER_ID:?Set GITHUB_OWNER_ID to the numeric GitHub owner ID (gh api repos/<owner>/<repo> --jq .owner.id).}"

REGION="${REGION:-europe-west2}"
WIF_PROVIDER_DISABLED="${WIF_PROVIDER_DISABLED:-true}"

gcloud config set project "${PROJECT_ID}"

echo "Enabling the APIs Terraform needs in order to enable the rest..."
gcloud services enable \
  serviceusage.googleapis.com \
  cloudresourcemanager.googleapis.com \
  iam.googleapis.com

cd "$(dirname "$0")"
terraform init -input=false
terraform apply -input=false -auto-approve \
  -var="project_id=${PROJECT_ID}" \
  -var="region=${REGION}" \
  -var="billing_account_id=${BILLING_ACCOUNT_ID}" \
  -var="github_repo=${GITHUB_REPO}" \
  -var="github_repository_id=${GITHUB_REPOSITORY_ID}" \
  -var="github_repository_owner_id=${GITHUB_OWNER_ID}" \
  -var="wif_provider_disabled=${WIF_PROVIDER_DISABLED}"

echo
echo "Bootstrap finished. Set these GitHub Actions variables on ${GITHUB_REPO}:"
terraform output -json github_actions_variables
