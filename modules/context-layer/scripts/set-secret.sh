#!/usr/bin/env bash
# Add a new version of a Secret Manager secret from a prompt or stdin.
# Usage: scripts/set-secret.sh icloud-app-password
set -euo pipefail

secret="${1:?secret id, for example icloud-app-password}"
project="${GCP_PROJECT_ID:?set GCP_PROJECT_ID}"

if [[ -t 0 ]]; then
  read -r -s -p "Value for ${secret}: " value
  echo
  printf '%s' "$value" | gcloud secrets versions add "$secret" --project "$project" --data-file=-
else
  gcloud secrets versions add "$secret" --project "$project" --data-file=-
fi
echo "Added a new version of ${secret}. Cloud Run jobs read 'latest' on their next run."
