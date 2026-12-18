#!/usr/bin/env bash
# Round 102 / t422u (Security Reviewer F1): read-only, METADATA-ONLY pre-flight before the email
# re-retry window (RUNBOOK "t422u email re-retry (053)", step 0). Run on the operator box with
# the operator's own gcloud login. It changes nothing and never reads secret data:
#   (a) icloud-smtp-app-password and approval-notice-smtp-password each have at least one
#       ENABLED version (version names only);
#   (b) firewall rule context-bridge-egress-apple-smtp exists and is not disabled;
#   (c) VM metadata context-mail-dispatch-enabled is exactly "true" and
#       context-send-from-address is non-empty (no other key and no value is printed).
# Round 105 (RUNBOOK "t422u email test 3 (054)", step 0) also prints, as one INFO line that is
# not a check, the version part of the live context-release metadata (the release name, not a
# secret; the SHA-256 is never printed), so the operator can confirm the worker release.
# Prints one PASS or FAIL line per check; exits 1 if any check fails.
# Environment: PROJECT (default example-gcp-project), ZONE (default
# europe-west2-a), INSTANCE (default context-bridge). gcloud is the only external tool.
set -euo pipefail

project="${PROJECT:-example-gcp-project}"
zone="${ZONE:-europe-west2-a}"
instance="${INSTANCE:-context-bridge}"
secret="icloud-smtp-app-password"
notice_secret="approval-notice-smtp-password"
rule="context-bridge-egress-apple-smtp"
fails=0

pass() { echo "PASS: $1"; }
fail() {
  echo "FAIL: $1"
  fails=$((fails + 1))
}

# (a) Secret version metadata only: list the names of ENABLED versions. The dispatcher's mail
# credential, and the approval service's own notice credential (its mailer must drain the stale
# slot-2 notice, and slot 3's claim waits on that).
check_secret() {
  local name="$1" versions n v
  if versions="$(gcloud secrets versions list "$name" --project "$project" \
    --filter='state=ENABLED' --format='value(name)' 2>/dev/null)"; then
    n=0
    while IFS= read -r v; do
      if [ -n "$v" ]; then
        n=$((n + 1))
      fi
    done <<<"$versions"
    if [ "$n" -ge 1 ]; then
      pass "$name has $n enabled version(s)"
    else
      fail "$name has no enabled version"
    fi
  else
    fail "$name versions could not be listed"
  fi
}
check_secret "$secret"
check_secret "$notice_secret"

# (b) The worker 587 egress rule exists and is enabled.
if disabled="$(gcloud compute firewall-rules describe "$rule" --project "$project" \
  --format='value(disabled)' 2>/dev/null)"; then
  case "$disabled" in
    False | false) pass "$rule exists and is enabled" ;;
    True | true) fail "$rule is disabled" ;;
    *) fail "$rule disabled flag unreadable" ;;
  esac
else
  fail "$rule not found"
fi

# (c) The two dispatch metadata keys. Every key/value pair stays in this process; only the
# verdict for the two keys is printed.
if meta="$(gcloud compute instances describe "$instance" --project "$project" --zone "$zone" \
  --flatten='metadata.items[]' \
  --format='csv[no-heading](metadata.items.key,metadata.items.value)' 2>/dev/null)"; then
  dispatch=""
  from=""
  release=""
  while IFS= read -r line; do
    key="${line%%,*}"
    val="${line#*,}"
    case "$key" in
      context-mail-dispatch-enabled) dispatch="$val" ;;
      context-send-from-address) from="$val" ;;
      context-release) release="$val" ;;
    esac
  done <<<"$meta"
  if [ "$dispatch" = "true" ]; then
    pass "context-mail-dispatch-enabled is true"
  else
    fail "context-mail-dispatch-enabled is not true"
  fi
  if [ -n "$from" ]; then
    pass "context-send-from-address is set"
  else
    fail "context-send-from-address is empty or missing"
  fi
  # context-release is "version=<V> sha256=<hex>"; only <V> is printed.
  version=""
  case "$release" in
    version=*)
      version="${release#version=}"
      version="${version%% *}"
      ;;
  esac
  if [[ "$version" =~ ^[A-Za-z0-9._-]{1,64}$ ]]; then
    echo "INFO: context-release version $version"
  else
    echo "INFO: context-release version unreadable"
  fi
else
  fail "$instance metadata could not be read"
fi

if [ "$fails" -ne 0 ]; then
  echo "preflight-email-window: $fails check(s) failed"
  exit 1
fi
echo "preflight-email-window: all checks passed"
