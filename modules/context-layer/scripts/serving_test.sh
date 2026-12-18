#!/usr/bin/env bash
# Fake a Cloud Run describe document and check the parser used by deploy.sh.
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=scripts/run_service.sh
source "${root}/scripts/run_service.sh"

live="$(cat <<'EOF'
{
  "spec": {
    "template": {
      "containers": [
        {"image": "wrong-path-should-be-ignored"}
      ],
      "spec": {
        "containers": [
          {
            "image": "europe-west2-docker.pkg.dev/p/context-layer/context:local-20261122012440",
            "env": [
              {
                "name": "DATABASE_URL",
                "valueSource": {
                  "secretKeyRef": {"secret": "database-url-mcp", "version": "latest"}
                }
              }
            ]
          }
        ]
      }
    }
  }
}
EOF
)"

parsed="$(printf '%s' "${live}" | parse_run_service)"
image="$(printf '%s\n' "${parsed}" | sed -n '1p')"
has_mcp="$(printf '%s\n' "${parsed}" | sed -n '2p')"
[[ "${image}" == "europe-west2-docker.pkg.dev/p/context-layer/context:local-20261122012440" ]]
[[ "${has_mcp}" == "yes" ]]
[[ "$(decide_cutover yes "${image}" "${has_mcp}")" == "steady" ]]

phase1="$(cat <<'EOF'
{
  "spec": {
    "template": {
      "spec": {
        "containers": [
          {
            "image": "europe-west2-docker.pkg.dev/p/context-layer/context:local-20261122012440",
            "env": [
              {
                "name": "DATABASE_URL",
                "valueSource": {
                  "secretKeyRef": {"secret": "database-url", "version": "latest"}
                }
              }
            ]
          }
        ]
      }
    }
  }
}
EOF
)"
parsed="$(printf '%s' "${phase1}" | parse_run_service)"
image="$(printf '%s\n' "${parsed}" | sed -n '1p')"
has_mcp="$(printf '%s\n' "${parsed}" | sed -n '2p')"
[[ "${image}" == *local-20261122012440 ]]
[[ "${has_mcp}" == "no" ]]
[[ "$(decide_cutover yes "${image}" "${has_mcp}")" == "phase1" ]]
[[ "$(decide_cutover yes "" no)" == "empty-image" ]]
[[ "$(decide_cutover no "" no)" == "phase1" ]]

echo "serving image parser ok"
