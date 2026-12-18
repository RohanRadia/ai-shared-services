#!/usr/bin/env bash
# Fixture test for check-plan-image-only.sh (SA-RPT-36).
# Prints "check-plan-image-only_test.sh: PASS" and exits 0 when every case holds.
set -u
d="$(cd "$(dirname "$0")" && pwd)"
t="$d/testdata"
c="$d/check-plan-image-only.sh"
s="$d/check-plan-safety.sh"
rc=0

expect() {
  local name="$1" want="$2" got
  shift 2
  "$c" "$@" >/dev/null 2>&1
  got=$?
  if [ "$got" -ne "$want" ]; then
    echo "FAIL: $name: exit $got, want $want"
    rc=1
  fi
}

# AC1: image-only plans pass.
expect "1a mcp + migrate + housekeeping image bumps and the scaling artefact" 0 "$t/image-only.json"
expect "1b empty plan"                                                         0 "$t/imgonly-empty.json"
expect "1c mcp[0] image + exact top-level scaling list to [] (SA-RPT-57)"      0 "$t/imgonly-mcp0-top-level-scaling.json"

# AC2: the incident plans fail.
expect "2a incident migrate-target plan" 1 "$t/incident-migrate.json"
expect "2b incident main plan"           1 "$t/incident-main.json"
expect "2c create project iam member"    1 "$t/imgonly-create-project-iam-member.json"
expect "2d create run iam member"        1 "$t/imgonly-create-run-iam-member.json"
expect "2e create secret iam member"     1 "$t/imgonly-create-secret-iam-member.json"
expect "2f create secret"                1 "$t/imgonly-create-secret.json"
expect "2g create secret version"        1 "$t/imgonly-create-secret-version.json"
expect "2h create firewall"              1 "$t/imgonly-create-firewall.json"
expect "2i create billing budget"        1 "$t/imgonly-create-billing-budget.json"
expect "2j create alert policy"          1 "$t/imgonly-create-alert-policy.json"
expect "2k env-only change on a service" 1 "$t/imgonly-env-change.json"

# Fail closed on everything else.
expect "3a delete"                              1 "$t/imgonly-delete.json"
expect "3b replace"                             1 "$t/imgonly-replace.json"
expect "3c update of another type"              1 "$t/imgonly-other-update.json"
expect "3d moved resource (previous_address)"   1 "$t/imgonly-moved.json"
expect "3e unknown non-allowlisted path"        1 "$t/imgonly-unknown-path.json"
expect "3f other scaling change"                1 "$t/imgonly-scaling-other.json"
expect "3g scaling artefact on a job"           1 "$t/imgonly-job-scaling-artefact.json"
expect "3h scaling 1 to null on a service"      1 "$t/imgonly-scaling-1-to-null.json"
expect "3i update with no image change"         1 "$t/imgonly-no-image-change.json"
expect "3j top-level scaling artefact on another service" 1 "$t/imgonly-other-service-top-level-scaling.json"
expect "3k mcp[0] top-level scaling with a different before" 1 "$t/imgonly-mcp0-top-level-scaling-wrong-before.json"

# Bad input.
expect "4a no resource_changes key" 2 "$t/plan-no-changes-key.json"
expect "4b unreadable file"         2 /nonexistent
expect "4c no arguments"            2
expect "4d not json"                2 "$c"

# AC5: the existing safety check is not what stops these (it passes the image-only
# plan), so the image-only check is the layer that refuses a bare create of a
# billing budget, firewall or secret.
"$s" "$t/image-only.json" >/dev/null 2>&1 || { echo "FAIL: safety rejects image-only.json"; rc=1; }
for f in billing-budget firewall secret; do
  "$s" "$t/imgonly-create-$f.json" >/dev/null 2>&1 || true
  "$c" "$t/imgonly-create-$f.json" >/dev/null 2>&1 && { echo "FAIL: image-only passes create $f"; rc=1; }
done

if [ "$rc" -eq 0 ]; then
  echo "check-plan-image-only_test.sh: PASS"
fi
exit "$rc"
