#!/usr/bin/env bash
# Fixture test for check-plan-safety.sh. Run: scripts/check-plan-safety_test.sh
# Prints "check-plan-safety_test.sh: PASS" and exits 0 when every case holds.
set -u
d="$(cd "$(dirname "$0")" && pwd)"
t="$d/testdata"
c="$d/check-plan-safety.sh"
rc=0

# expect <name> <want-exit> <args...>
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

# Passing plans.
expect "1 steady plan: no-ops, version/object replace, in-project grants" 0 "$t/safety-ok.json"
expect "1b empty resource_changes list is a valid plan"                  0 "$t/plan-empty.json"
expect "1c scheduler fixture plan passes"                                0 "$t/plan-ok.json"
expect "1d service agent passes when the plan has no project number"     0 "$t/safety-ok-no-project-number.json"
expect "2 kill-switch restore of allUsers on mcp_public passes"          0 "$t/safety-mcp-restore.json"

# (a) delete or replace of a security control.
expect "3a delete secret"                  1 "$t/safety-delete-secret.json"
expect "3b replace alert policy"           1 "$t/safety-replace-alert.json"
expect "3c delete notification channel"   1 "$t/safety-delete-channel.json"
expect "3d delete logging metric"          1 "$t/safety-delete-metric.json"
expect "3e delete audit config"            1 "$t/safety-delete-audit.json"
expect "3f delete bucket"                  1 "$t/safety-delete-bucket.json"
expect "3g delete WIF provider"            1 "$t/safety-delete-wif-provider.json"
expect "3h replace WIF pool"               1 "$t/safety-delete-wif-pool.json"
expect "3i delete secret IAM member"       1 "$t/safety-delete-secret-iam.json"

# (b) privileged or outside grants.
expect "4a roles/owner"                    1 "$t/safety-grant-owner.json"
expect "4b roles/editor"                   1 "$t/safety-grant-editor.json"
expect "4c roles/storage.admin"            1 "$t/safety-grant-admin-lower.json"
expect "4d projectIamAdmin via binding"    1 "$t/safety-grant-admin-binding.json"
expect "4e outside user"                   1 "$t/safety-grant-outside-user.json"
expect "4f SA from another project"        1 "$t/safety-grant-other-project-account.json"
expect "4g service agent of another project" 1 "$t/safety-grant-outside-agent.json"
expect "4h allUsers on anything but mcp_public" 1 "$t/safety-grant-allusers-elsewhere.json"
expect "4i allAuthenticatedUsers on mcp_public" 1 "$t/safety-grant-allauth-mcp.json"
expect "4j binding with an outside group"  1 "$t/safety-grant-binding-outside.json"
expect "4k iam_policy granting owner"      1 "$t/safety-grant-policy-owner.json"
expect "4l unknown member not from google_service_account" 1 "$t/safety-grant-unknown-member.json"
expect "4m unknown role not from a custom role" 1 "$t/safety-grant-unknown-role.json"

# --allow waives one exact address only.
expect "5a --allow the deleted secret"     0 --allow google_secret_manager_secret.database_url "$t/safety-delete-secret.json"
expect "5b --allow another address"        1 --allow google_secret_manager_secret.other "$t/safety-delete-secret.json"
expect "5c --allow without an address"     2 --allow

# Bad input.
expect "6a {} (no resource_changes) is exit 2" 2 "$t/plan-no-changes-key.json"
expect "6b unreadable file is exit 2"      2 /nonexistent
expect "6c no arguments is exit 2"         2
expect "6d not json is exit 2"             2 "$d/check-plan-safety.sh"
expect "6e unknown flag is exit 2"         2 --allow-all "$t/safety-ok.json"

# L-4 (SA-RPT-20261124-20): wider privileged roles, deletes, and custom-role permission adds.
expect "7a instanceAdmin.v1"                 1 "$t/safety-grant-instance-admin.json"
expect "7b serviceAccountTokenCreator"       1 "$t/safety-grant-token-creator.json"
expect "7c serviceAccountUser"               1 "$t/safety-grant-sa-user.json"
expect "7d workloadIdentityUser"             1 "$t/safety-grant-wif-user.json"
expect "7e serviceAccountKeyAdmin"           1 "$t/safety-grant-sa-key-admin.json"
expect "7f project-level secretAccessor"     1 "$t/safety-grant-project-secret-accessor.json"
expect "7g delete firewall"                  1 "$t/safety-delete-firewall.json"
expect "7h delete billing budget"            1 "$t/safety-delete-budget.json"
expect "7i delete cloud function"            1 "$t/safety-delete-function.json"
expect "7j delete pubsub topic"              1 "$t/safety-delete-pubsub-topic.json"
expect "7k custom role adds permissions"     1 "$t/safety-update-custom-role-add-perm.json"

# Compute instance replace and secret-version re-enable.
expect "8a replace compute instance"          1 "$t/safety-replace-instance.json"
expect "8a2 delete compute instance"           1 "$t/safety-delete-instance.json"
expect "8b in-place instance update passes"   0 "$t/safety-instance-update.json"
expect "8c secret version enabled false->true" 1 "$t/safety-reenable-secret-version.json"
expect "8d secret version enabled stays true" 0 "$t/safety-secret-version-still-enabled.json"

# (e) Cloud SQL cloudsql.iam_authentication flag changes (BUI-31).
expect "9a sql iam_authentication on->off"           1 "$t/safety-sql-iam-auth-changed.json"
expect "9b sql iam_authentication removed"           1 "$t/safety-sql-iam-auth-removed.json"
expect "9c sql iam_authentication added"             1 "$t/safety-sql-iam-auth-added.json"
expect "9d sql iam_authentication equal passes"      0 "$t/safety-sql-iam-auth-equal.json"
expect "9e sql iam_authentication absent both sides" 0 "$t/safety-sql-iam-auth-both-missing.json"
expect "9f sql iam_authentication on create passes"  0 "$t/safety-sql-iam-auth-create.json"
expect "9g sql iam_authentication unknown fails"     1 "$t/safety-sql-iam-auth-unknown.json"
expect "9h --allow waives sql iam_authentication"    0 --allow google_sql_database_instance.main "$t/safety-sql-iam-auth-removed.json"

if [ "$rc" -eq 0 ]; then
  echo "check-plan-safety_test.sh: PASS"
fi
exit "$rc"
