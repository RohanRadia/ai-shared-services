#!/usr/bin/env bash
# Pure decision logic for the deploy gate (SA-RPT-36). Sourced by deploy.sh and
# by deploy_gate_test.sh; it runs nothing when sourced and touches no cloud.
# Every function returns 0 (yes/valid) or 1 (no/invalid) and prints to stderr
# only on invalid input. It sets no shell options of its own.

# gate_mode <approved_plan_name> <approved_plan_sha256>
# Prints "approved" when either input is non-empty (so a half-filled dispatch
# can never fall through to a normal deploy), else "normal".
gate_mode() {
  if [[ -n "${1:-}" || -n "${2:-}" ]]; then
    echo approved
  else
    echo normal
  fi
}

# validate_approved_inputs <name> <sha256>: both set, name is a bare
# <chars>.tfplan file name, sha256 is lowercase 64-hex.
validate_approved_inputs() {
  local name="${1:-}" sha="${2:-}"
  if [[ -z "${name}" || -z "${sha}" ]]; then
    echo "approved-plan mode needs both approved_plan_name and approved_plan_sha256" >&2
    return 1
  fi
  if [[ ! "${name}" =~ ^[A-Za-z0-9._-]+\.tfplan$ || "${name}" == .* ]]; then
    echo "approved_plan_name must match ^[A-Za-z0-9._-]+\\.tfplan\$ and not start with a dot" >&2
    return 1
  fi
  if [[ ! "${sha}" =~ ^[0-9a-f]{64}$ ]]; then
    echo "approved_plan_sha256 must be 64 lowercase hex characters" >&2
    return 1
  fi
  return 0
}

# verify_plan_sha256 <file> <sha256>: the SHA-256 of that exact file equals the
# input. Fails closed on a bad input, a missing file, or any mismatch.
verify_plan_sha256() {
  local file="${1:-}" want="${2:-}" got
  if [[ ! "${want}" =~ ^[0-9a-f]{64}$ ]]; then
    echo "approved_plan_sha256 must be 64 lowercase hex characters" >&2
    return 1
  fi
  if [[ ! -f "${file}" ]]; then
    echo "approved plan file is missing" >&2
    return 1
  fi
  got="$(sha256sum "${file}" | awk '{print $1}')"
  if [[ "${got}" != "${want}" ]]; then
    echo "approved plan sha256 mismatch: file is ${got}, input is ${want}" >&2
    return 1
  fi
  return 0
}

# should_activate_worker <activate_worker_release_version> <release_version>
# Yes only when the input is non-empty and exactly equals the version this run
# computed. Never true in approved-plan mode because that mode never builds one.
should_activate_worker() {
  local want="${1:-}" have="${2:-}"
  [[ -n "${want}" && -n "${have}" && "${want}" == "${have}" ]]
}
