#!/usr/bin/env bash
# Redeploy the gen2 Python billing-cap function from infra/billingcap-python.
# Does not change the trigger identity or the invoker binding (those stay
# in Terraform: billing_cap_invoker.tf). BILLING_CAP_DRY_RUN defaults to
# true: the owner decided on 2026-11-22 at 15:30 GMT that, until the Option C
# Go stop-spend switch is adopted, this function is alerts-only and must
# not unlink billing. A redeploy keeps that default. Set the env to
# false only after that switch is live and this function is retired or
# deliberately re-armed.
#
#   GCP_PROJECT_ID=... bash scripts/deploy-billing-cap.sh
#
# PR #5 / Option C SA-408 will adopt a Go replacement. Do not add a second
# google_cloud_run_v2_service_iam_member for the same invoker when that
# lands: destroy this branch's billing_cap_invoker.tf in the same change.
set -euo pipefail

project="${GCP_PROJECT_ID:?set GCP_PROJECT_ID}"
region="${REGION:-europe-west2}"
root="$(cd "$(dirname "$0")/.." && pwd)"
source_dir="${root}/infra/billingcap-python"
sa="billing-cap@${project}.iam.gserviceaccount.com"

gcloud functions deploy billing-cap \
  --gen2 \
  --project="${project}" \
  --region="${region}" \
  --runtime=python312 \
  --source="${source_dir}" \
  --entry-point=stop_billing \
  --trigger-topic=billing-cap \
  --trigger-service-account="${sa}" \
  --service-account="${sa}" \
  --memory=256Mi \
  --cpu=0.1666 \
  --timeout=60s \
  --max-instances=1 \
  --concurrency=1 \
  --ingress-settings=all \
  --set-env-vars="GCP_PROJECT_ID=${project},GOOGLE_CLOUD_PROJECT=${project},BILLING_CAP_DRY_RUN=true" \
  --quiet

echo "deployed billing-cap from ${source_dir} (BILLING_CAP_DRY_RUN=true, alerts-only, billing stays connected)"
