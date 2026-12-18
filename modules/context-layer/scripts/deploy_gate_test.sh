#!/usr/bin/env bash
# Unit test for deploy_gate.sh (SA-RPT-36).
# Prints "deploy_gate_test.sh: PASS" and exits 0 when every case holds.
set -u
d="$(cd "$(dirname "$0")" && pwd)"
# shellcheck source=scripts/deploy_gate.sh
source "$d/deploy_gate.sh"
rc=0

# expect <name> <want-exit> <command...>
expect() {
  local name="$1" want="$2" got
  shift 2
  "$@" >/dev/null 2>&1
  got=$?
  if [ "$got" -ne "$want" ]; then
    echo "FAIL: $name: exit $got, want $want"
    rc=1
  fi
}

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
printf 'plan bytes' > "$tmp/a.tfplan"
good="$(sha256sum "$tmp/a.tfplan" | awk '{print $1}')"
other="$(printf 'x' | sha256sum | awk '{print $1}')"

[ "$(gate_mode "" "")" = normal ]    || { echo "FAIL: gate_mode empty"; rc=1; }
[ "$(gate_mode "a.tfplan" "")" = approved ] || { echo "FAIL: gate_mode name only"; rc=1; }
[ "$(gate_mode "" "$good")" = approved ]    || { echo "FAIL: gate_mode sha only"; rc=1; }
[ "$(gate_mode "a.tfplan" "$good")" = approved ] || { echo "FAIL: gate_mode both"; rc=1; }

# verify_plan_sha256
expect "sha match"               0 verify_plan_sha256 "$tmp/a.tfplan" "$good"
expect "sha mismatch"            1 verify_plan_sha256 "$tmp/a.tfplan" "$other"
expect "uppercase sha"           1 verify_plan_sha256 "$tmp/a.tfplan" "${good^^}"
expect "short sha"               1 verify_plan_sha256 "$tmp/a.tfplan" "${good:0:63}"
expect "empty sha"               1 verify_plan_sha256 "$tmp/a.tfplan" ""
expect "missing file"            1 verify_plan_sha256 "$tmp/none.tfplan" "$good"

# validate_approved_inputs
expect "valid inputs"            0 validate_approved_inputs "a-1.2_b.tfplan" "$good"
expect "missing sha"             1 validate_approved_inputs "a.tfplan" ""
expect "missing name"            1 validate_approved_inputs "" "$good"
expect "bad name: no suffix"     1 validate_approved_inputs "a.plan" "$good"
expect "bad name: slash"         1 validate_approved_inputs "../a.tfplan" "$good"
expect "bad name: subdir"        1 validate_approved_inputs "x/a.tfplan" "$good"
expect "bad name: space"         1 validate_approved_inputs "a b.tfplan" "$good"
expect "bad name: leading dot"   1 validate_approved_inputs ".tfplan" "$good"
expect "bad name: newline"       1 validate_approved_inputs $'a\n.tfplan' "$good"
expect "uppercase sha input"     1 validate_approved_inputs "a.tfplan" "${good^^}"
expect "short sha input"         1 validate_approved_inputs "a.tfplan" "${good:0:63}"
expect "long sha input"          1 validate_approved_inputs "a.tfplan" "${good}0"

# should_activate_worker
expect "activate: empty input"   1 should_activate_worker "" "20261130-abc1234"
expect "activate: mismatch"      1 should_activate_worker "20261129-abc1234" "20261130-abc1234"
expect "activate: exact match"   0 should_activate_worker "20261130-abc1234" "20261130-abc1234"
expect "activate: no version"    1 should_activate_worker "20261130-abc1234" ""
expect "activate: both empty"    1 should_activate_worker "" ""

if [ "$rc" -eq 0 ]; then
  echo "deploy_gate_test.sh: PASS"
fi
exit "$rc"
