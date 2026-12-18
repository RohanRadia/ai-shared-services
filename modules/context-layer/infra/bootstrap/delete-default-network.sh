#!/usr/bin/env bash
# RT-04: delete the project's auto-mode "default" VPC and its firewall rules.
#
# Terraform does not own that network (Google creates it with the project), so
# this is the repeatable step for a new project. It refuses to run while
# anything still uses the network. Run it after infra/terraform has created
# the context-layer VPC.
#
#   GCP_PROJECT_ID=... bash infra/bootstrap/delete-default-network.sh
set -euo pipefail

project="${GCP_PROJECT_ID:?set GCP_PROJECT_ID}"
net="default"

if ! gcloud compute networks describe "${net}" --project "${project}" >/dev/null 2>&1; then
  echo "network ${net} does not exist; nothing to do"
  exit 0
fi

used=0
check() {
  local what="$1" out="$2"
  if [[ -n "${out}" ]]; then
    echo "REFUSING: ${what} still use the ${net} network:" >&2
    printf '%s\n' "${out}" >&2
    used=1
  fi
}

check "instances" "$(gcloud compute instances list --project "${project}" \
  --filter="networkInterfaces.network~/networks/${net}\$" --format='value(name)')"
check "routers" "$(gcloud compute routers list --project "${project}" \
  --filter="network~/networks/${net}\$" --format='value(name)')"
check "forwarding rules" "$(gcloud compute forwarding-rules list --project "${project}" \
  --filter="network~/networks/${net}\$" --format='value(name)')"
check "peerings" "$(gcloud compute networks peerings list --network "${net}" --project "${project}" \
  --format='value(peerings[].name)')"
check "VPN tunnels" "$(gcloud compute vpn-tunnels list --project "${project}" \
  --format='value(name)')"
check "reserved addresses" "$(gcloud compute addresses list --project "${project}" \
  --filter="network~/networks/${net}\$ OR subnetwork~/networks/${net}\$" --format='value(name)')"

if [[ "${used}" -ne 0 ]]; then
  exit 1
fi

for rule in $(gcloud compute firewall-rules list --project "${project}" \
  --filter="network~/networks/${net}\$" --format='value(name)'); do
  gcloud compute firewall-rules delete "${rule}" --project "${project}" --quiet
done
gcloud compute networks delete "${net}" --project "${project}" --quiet
echo "deleted network ${net}"
