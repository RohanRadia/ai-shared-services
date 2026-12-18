#!/usr/bin/env bash
# Build, push, and apply. GitHub Actions authenticates with Workload Identity
# before calling this. No JSON service-account keys are used.
#
# This script is not the path for phase 2 of the security upgrade.
# Phase 2 is the manual terraform plan -out in docs/SETUP.md, after migrate
# has succeeded. The steady-state branch below runs only once the live
# service already references database-url-mcp.
#
# Deploy gate (SA-RPT-36). Two modes, chosen by the workflow inputs:
#
#   NORMAL: an image-only deploy. Every saved plan (registry target, migrate
#   target, main) must pass scripts/check-scheduler-plan.sh,
#   scripts/check-plan-safety.sh AND scripts/check-plan-image-only.sh before it
#   is applied. In steady mode, a full (untargeted) plan is also checked for
#   image-only BEFORE the migrate-job target is applied, so a refused
#   non-image plan cannot leave a partial migrate/image apply (SA-RPT-62,
#   Round 49). A plan that changes anything but a Cloud Run container image
#   exits 1 before apply. The worker binary is uploaded but only activated when
#   ACTIVATE_WORKER_RELEASE_VERSION (input activate_worker_release_version)
#   exactly equals the version computed in this run.
#
#   APPROVED-PLAN (APPROVED_PLAN_NAME / APPROVED_PLAN_SHA256, either non-empty):
#   downloads gs://$TF_STATE_BUCKET/approved-plans/<name>, verifies its SHA-256,
#   runs check-scheduler-plan.sh and check-plan-safety.sh, applies that exact
#   file and exits. No replanning, no image build, no migrate execute, no worker
#   publish, no worker activation. It is the only way to apply a non-image plan.
#
# This script never passes --allow to a checker. Decision logic is in
# scripts/deploy_gate.sh (unit-tested). docs/RUNBOOK.md "Deploy gate (SA-RPT-36)".
set -euo pipefail

: "${GCP_PROJECT_ID:?set GCP_PROJECT_ID}"
: "${TF_STATE_BUCKET:?set TF_STATE_BUCKET}"

REGION="${GCP_REGION:-europe-west2}"
ZONE="${GCP_ZONE:-europe-west2-a}"
SHA="${GITHUB_SHA:-local}"
IMAGE="${REGION}-docker.pkg.dev/${GCP_PROJECT_ID}/context-layer/context:${SHA}"

cd "$(dirname "$0")/.."
# shellcheck source=scripts/run_service.sh
source scripts/run_service.sh
# shellcheck source=scripts/deploy_gate.sh
source scripts/deploy_gate.sh

APPROVED_PLAN_NAME="${APPROVED_PLAN_NAME:-}"
APPROVED_PLAN_SHA256="${APPROVED_PLAN_SHA256:-}"
ACTIVATE_WORKER_RELEASE_VERSION="${ACTIVATE_WORKER_RELEASE_VERSION:-}"
GATE_MODE="$(gate_mode "${APPROVED_PLAN_NAME}" "${APPROVED_PLAN_SHA256}")"

# A manual first cutover pins app_image to the image that is already serving,
# runs gcloud run jobs execute migrate --wait, then plans again with the new
# app_image. Use terraform plan -out and inspect the plan. Do not pass
# -auto-approve. container_image is always required.
# See docs/SETUP.md "Upgrading an existing deployment".
# MCP_LEGACY_TOKEN_ENABLED=true mounts the legacy mcp-auth-token secret as
# MCP_AUTH_TOKEN. Default false (RT-07). The legacy value is also the hash
# behind the registry name "primary"; see docs/runbooks/security-retest-fixes.md.
LEGACY="${MCP_LEGACY_TOKEN_ENABLED:-false}"
# The always-on worker VM runs a static binary that only this script, on main in
# GitHub Actions, can release. The binary is built with -trimpath, its SHA-256
# is written, and it is uploaded to the generic Artifact Registry repository
# context-releases. The version and SHA-256 are then written to the VM's
# context-release metadata; the VM's context-update timer downloads the file with
# its own identity, verifies the SHA-256 and only then switches
# /opt/context/current. Nothing is pushed to the VM over SSH. Rollback is
# rewriting that metadata to an earlier version (docs/RUNBOOK.md).
RELEASE_REPO="context-releases"
RELEASE_VERSION=""
RELEASE_SHA=""

release_allowed() {
  [[ "${GITHUB_ACTIONS:-}" == "true" && "${GITHUB_REF:-}" == "refs/heads/main" ]]
}

publish_worker_binary() {
  if ! release_allowed; then
    echo "NOTE: not on main in GitHub Actions; the worker binary is NOT released from here." >&2
    return 0
  fi
  local dir file
  dir="$(mktemp -d)"
  RELEASE_VERSION="$(date -u +%Y%m%d)-${SHA:0:7}"
  file="context-${RELEASE_VERSION}-linux-amd64"
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
    -ldflags="-s -w -X main.version=${RELEASE_VERSION}" -o "${dir}/${file}" ./cmd/context
  RELEASE_SHA="$(sha256sum "${dir}/${file}" | awk '{print $1}')"
  printf '%s  %s\n' "${RELEASE_SHA}" "${file}" > "${dir}/${file}.sha256"
  gcloud artifacts generic upload \
    --project "${GCP_PROJECT_ID}" --location "${REGION}" --repository "${RELEASE_REPO}" \
    --package context --version "${RELEASE_VERSION}" --source-directory "${dir}" --quiet
  rm -rf "${dir}"
}

# Point the VM at the release. The metadata value is "version=<V> sha256=<hex>";
# Terraform ignores it (lifecycle in vm.tf). If the VM does not exist yet, the
# command is printed for after the first apply.
activate_worker_release() {
  [[ -n "${RELEASE_VERSION}" ]] || return 0
  local meta
  meta="$(mktemp)"
  printf 'version=%s sha256=%s' "${RELEASE_VERSION}" "${RELEASE_SHA}" > "${meta}"
  if gcloud compute instances describe context-bridge --zone "${ZONE}" --project "${GCP_PROJECT_ID}" >/dev/null 2>&1; then
    gcloud compute instances add-metadata context-bridge --zone "${ZONE}" --project "${GCP_PROJECT_ID}" \
      --metadata-from-file="context-release=${meta}"
    echo "Released ${RELEASE_VERSION}; the VM installs it within about two minutes."
  else
    echo "context-bridge does not exist yet. After the first apply, set its metadata:" >&2
    echo "  gcloud compute instances add-metadata context-bridge --zone ${ZONE} --project ${GCP_PROJECT_ID} --metadata context-release='version=${RELEASE_VERSION} sha256=${RELEASE_SHA}'" >&2
  fi
  rm -f "${meta}"
}

# Budget and kill switch (brief 07). Owner decision 2026-11-22: GBP 35 is a real
# hard cap, so the defaults adopt the live budget and enable the stop. Billing is
# never unlinked unless BILLING_CAP_ACTION=unlink. After adoption the flag
# is one way, so a later apply with MANAGE_BILLING_CAP=false would plan to
# destroy the adopted resources (prevent_destroy blocks that); the guard below
# refuses it. Pass the same values on every apply (repository variables).
MANAGE_BILLING_CAP="${MANAGE_BILLING_CAP:-false}"
BILLING_CAP_ACTION="${BILLING_CAP_ACTION:-stop_spend}"
BILLING_CAP_DRY_RUN="${BILLING_CAP_DRY_RUN:-false}"
PLAN_SAFETY_OWNER="${PLAN_SAFETY_OWNER:-}"

# Every apply goes through a saved, checked plan: plan -out, show -json,
# scripts/check-scheduler-plan.sh and scripts/check-plan-safety.sh, then apply
# that same file. An unchecked plan
# is never applied and there is no -auto-approve. The plan file name is unique
# and sits under infra/terraform; it is removed after a successful apply (and
# left in place on failure so the operator can inspect it; it is not for git).
checked_plan() {
  local plan="$1"
  shift
  terraform -chdir=infra/terraform plan -input=false -out="${plan}" "$@"
  terraform -chdir=infra/terraform show -json "${plan}" > "${plan}.json"
  scripts/check-scheduler-plan.sh "${plan}.json"
  # M3: no delete/replace of a security control, no owner/editor/*Admin grant,
  # no member outside the project. Never pass --allow here; that is manual only.
  PLAN_SAFETY_PROJECT="${GCP_PROJECT_ID}" PLAN_SAFETY_OWNER="${PLAN_SAFETY_OWNER}" \
    scripts/check-plan-safety.sh "${plan}.json"
}

# SA-RPT-36: only an image-only plan may be applied without a human-approved,
# hashed plan. Every checked_apply (registry, migrate target, main) runs this.
require_image_only() {
  local plan="$1"
  if ! scripts/check-plan-image-only.sh "${plan}.json"; then
    echo "::error::this plan changes more than Cloud Run container images, so Deploy will not apply it automatically." >&2
    echo "Plan left at ${plan} (not for git). Save your own plan with 'terraform plan -out=<name>.tfplan', review it," >&2
    echo "upload it to gs://${TF_STATE_BUCKET}/approved-plans/, and dispatch Deploy with approved_plan_name and approved_plan_sha256 (docs/RUNBOOK.md, Deploy gate)." >&2
    return 1
  fi
}

remove_plan() {
  local plan="$1"
  if command -v shred >/dev/null 2>&1; then
    shred -u "${plan}" "${plan}.json" 2>/dev/null || true
  fi
  rm -f "${plan}" "${plan}.json"
}

# SA-RPT-62: plan the untargeted apply with the same vars as tf_apply, run
# scheduler, safety and image-only, then discard the plan. Does not apply.
# Call this in steady mode before the migrate-job target so a non-image
# remaining plan cannot leave a half-applied migrate image.
require_upcoming_apply_image_only() {
  local plan
  plan="$(mktemp --suffix=.tfplan "${PWD}/infra/terraform/deploy-XXXXXX")"
  checked_plan "${plan}"     -var="project_id=${GCP_PROJECT_ID}"     -var="region=${REGION}"     -var="container_image=${IMAGE}"     -var="mcp_legacy_token_enabled=${LEGACY}"     -var="manage_billing_cap=${MANAGE_BILLING_CAP}"     -var="billing_cap_action=${BILLING_CAP_ACTION}"     -var="billing_cap_dry_run=${BILLING_CAP_DRY_RUN}"     "$@"
  require_image_only "${plan}"
  remove_plan "${plan}"
}

checked_apply() {
  local plan
  plan="$(mktemp --suffix=.tfplan "${PWD}/infra/terraform/deploy-XXXXXX")"
  checked_plan "${plan}" "$@"
  require_image_only "${plan}"
  terraform -chdir=infra/terraform apply -input=false "${plan}"
  remove_plan "${plan}"
}

tf_apply() {
  checked_apply \
    -var="project_id=${GCP_PROJECT_ID}" \
    -var="region=${REGION}" \
    -var="container_image=${IMAGE}" \
    -var="mcp_legacy_token_enabled=${LEGACY}" \
    -var="manage_billing_cap=${MANAGE_BILLING_CAP}" \
    -var="billing_cap_action=${BILLING_CAP_ACTION}" \
    -var="billing_cap_dry_run=${BILLING_CAP_DRY_RUN}" \
    "$@"
}

terraform -chdir=infra/terraform init -input=false -backend-config="bucket=${TF_STATE_BUCKET}"

# Refuse to apply the opposite flag after adoption.
if terraform -chdir=infra/terraform state list 2>/dev/null | grep -qx 'google_billing_budget.cap\[0\]' \
  && [[ "${MANAGE_BILLING_CAP}" != "true" ]]; then
  echo "The billing budget is adopted in Terraform state but MANAGE_BILLING_CAP is not true." >&2
  echo "Applying would plan to destroy it. Set MANAGE_BILLING_CAP=true (docs/runbooks/billing-disabled.md)." >&2
  exit 1
fi

# APPROVED-PLAN MODE: apply one named, hash-verified plan and stop. Nothing
# here builds, pushes, migrates, publishes or activates a worker release.
run_approved_plan() {
  validate_approved_inputs "${APPROVED_PLAN_NAME}" "${APPROVED_PLAN_SHA256}" || exit 1
  local dir plan
  dir="$(mktemp -d)"
  plan="${dir}/${APPROVED_PLAN_NAME}"
  # cat, not cp: this is a read-only download of the plan file (vm_test forbids
  # "gcloud storage cp" in this script to keep binaries from being pushed around).
  if ! gcloud storage cat "gs://${TF_STATE_BUCKET}/approved-plans/${APPROVED_PLAN_NAME}" --project "${GCP_PROJECT_ID}" > "${plan}"; then
    rm -rf "${dir}"
    echo "::error::could not download the approved plan; nothing was applied." >&2
    exit 1
  fi
  if ! verify_plan_sha256 "${plan}" "${APPROVED_PLAN_SHA256}"; then
    rm -rf "${dir}"
    echo "::error::approved plan hash check failed; nothing was applied." >&2
    exit 1
  fi
  terraform -chdir=infra/terraform show -json "${plan}" > "${plan}.json"
  scripts/check-scheduler-plan.sh "${plan}.json"
  PLAN_SAFETY_PROJECT="${GCP_PROJECT_ID}" PLAN_SAFETY_OWNER="${PLAN_SAFETY_OWNER}" \
    scripts/check-plan-safety.sh "${plan}.json"
  terraform -chdir=infra/terraform apply -input=false "${plan}"
  rm -rf "${dir}"
  echo "Applied approved plan ${APPROVED_PLAN_NAME} (sha256 ${APPROVED_PLAN_SHA256}). No image, migrate or worker release step ran."
  exit 0
}

if [[ "${GATE_MODE}" == "approved" ]]; then
  run_approved_plan
fi

# The registry has to exist before the push. This does not create Cloud Run.
checked_apply \
  -target=google_artifact_registry_repository.repo \
  -target=google_artifact_registry_repository.releases \
  -var="project_id=${GCP_PROJECT_ID}" \
  -var="region=${REGION}" \
  -var="container_image=${IMAGE}"

gcloud auth configure-docker "${REGION}-docker.pkg.dev" --quiet
docker build -t "${IMAGE}" .
docker push "${IMAGE}"
# L2 (SA-RPT-20261124-19): tags in Artifact Registry are mutable, so Terraform
# gets the pushed image by digest. Everything after this line uses the digest.
digest="$(gcloud artifacts docker images describe "${IMAGE}" --format='value(image_summary.digest)')"
if [[ ! "${digest}" =~ ^sha256:[0-9a-f]{64}$ ]]; then
  echo "Could not resolve the digest of ${IMAGE} (got '${digest}'). Refusing to deploy by tag." >&2
  exit 1
fi
IMAGE="${IMAGE%:*}@${digest}"
echo "Deploying image by digest: ${IMAGE}"
publish_worker_binary

extra=()
if [[ -n "${ALERT_EMAIL:-}" ]]; then
  extra+=(-var "alert_email=${ALERT_EMAIL}")
fi

current_image=""
has_mcp="no"
service_exists="no"
if gcloud run services describe context-mcp --region "${REGION}" --project "${GCP_PROJECT_ID}" >/dev/null 2>&1; then
  service_exists="yes"
  service_json="$(gcloud run services describe context-mcp --region "${REGION}" --project "${GCP_PROJECT_ID}" --format=json)"
  parsed="$(printf '%s' "${service_json}" | parse_run_service)"
  current_image="$(printf '%s\n' "${parsed}" | sed -n '1p')"
  has_mcp="$(printf '%s\n' "${parsed}" | sed -n '2p')"
fi

mode="$(decide_cutover "${service_exists}" "${current_image}" "${has_mcp}")"
if [[ "${mode}" == "empty-image" ]]; then
  echo "context-mcp is serving but spec.template.spec.containers[0].image was empty." >&2
  echo "Refusing to pin app_image to the new image." >&2
  exit 1
fi

if [[ "${mode}" == "steady" ]]; then
  # SA-RPT-62: refuse a non-image remaining plan before any migrate-job apply,
  # so a check-plan-image-only failure cannot leave the migrate job (or other
  # images) half-rolled (Round 49).
  require_upcoming_apply_image_only "${extra[@]}"
  # Migrate before serving: the new image may refuse to start on an unmigrated
  # schema (Deploy run 45467801696: context-mcp-00013 failed its startup probe on
  # schema_migrations.checksum). So: point only the migrate job at the new image,
  # run it to completion, fail the deploy if it fails, and only then run the full
  # apply that rolls context-mcp. The serving revision keeps traffic until then.
  tf_apply "${extra[@]}" -target=google_cloud_run_v2_job.migrate
  if ! gcloud run jobs execute migrate \
    --project "${GCP_PROJECT_ID}" \
    --region "${REGION}" \
    --wait; then
    echo "::error::migrate job failed on ${IMAGE}; context-mcp was not updated." >&2
    exit 1
  fi
  tf_apply "${extra[@]}"
  # SA-RPT-36: the worker release is a separate, explicit step.
  if should_activate_worker "${ACTIVATE_WORKER_RELEASE_VERSION}" "${RELEASE_VERSION}"; then
    activate_worker_release
  elif [[ -n "${RELEASE_VERSION}" ]]; then
    echo "worker release ${RELEASE_VERSION} uploaded, NOT activated (activate_worker_release_version not set to it)"
  fi
else
  # First cutover. Pin app_image to the serving image and stop at a saved plan.
  # Do not apply. Phase 2 is the manual plan in docs/SETUP.md, not this script.
  if [[ "${service_exists}" == "yes" ]]; then
    pinned="${current_image}"
  else
    pinned="${IMAGE}"
  fi
  checked_plan "${PWD}/infra/terraform/phase1.tfplan" \
    -var="project_id=${GCP_PROJECT_ID}" \
    -var="region=${REGION}" \
    -var="container_image=${IMAGE}" \
    -var="app_image=${pinned}" \
    -var="mcp_legacy_token_enabled=${LEGACY}" \
    -var="migrate_bootstrap_enabled=true" \
    "${extra[@]}"
  echo "Wrote infra/terraform/phase1.tfplan and phase1.tfplan.json; scripts/check-scheduler-plan.sh passed on it."
  echo "Inspect the plan, then apply that file: terraform -chdir=infra/terraform apply -input=false phase1.tfplan (never -auto-approve, never plan again)."
  echo "After applying that plan: gcloud run jobs execute migrate --project ${GCP_PROJECT_ID} --region ${REGION} --wait"
  echo "Then plan phase 2 with -var=app_image=${IMAGE} -var=mcp_legacy_token_enabled=${LEGACY}"
  exit 2
fi

echo "Deployed ${IMAGE}"
echo "MCP URL: $(terraform -chdir=infra/terraform output -raw mcp_url)"
echo "SQL private IP: $(terraform -chdir=infra/terraform output -raw sql_private_ip)"
echo "Named tokens: scripts/rotate-mcp-token.sh list"
