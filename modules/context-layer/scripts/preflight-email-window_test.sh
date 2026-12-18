#!/usr/bin/env bash
# Fixture test for preflight-email-window.sh (Round 102 / t422u, Security Reviewer F1). A stub gcloud on
# PATH answers the three read-only calls from STUB_* variables and records every call, so the
# test can also prove the script never asks for secret data.
# Prints "preflight-email-window_test.sh: PASS" and exits 0 when every case holds.
set -u
d="$(cd "$(dirname "$0")" && pwd)"
c="$d/preflight-email-window.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
rc=0

cat >"$tmp/gcloud" <<'STUB'
#!/usr/bin/env bash
echo "$*" >>"$STUB_LOG"
case "$1 $2 $3" in
  "secrets versions list")
    [ "${STUB_SECRET_FAIL:-}" = 1 ] && exit 1
    # STUB_VERSIONS is "name:STATE ..."; honour the ENABLED filter the script passes.
    want_enabled=0
    for a in "$@"; do [ "$a" = "--filter=state=ENABLED" ] && want_enabled=1; done
    for v in ${STUB_VERSIONS:-}; do
      name="${v%%:*}" state="${v#*:}"
      if [ "$want_enabled" = 0 ] || [ "$state" = ENABLED ]; then echo "$name"; fi
    done
    ;;
  "compute firewall-rules describe")
    [ "${STUB_RULE_MISSING:-}" = 1 ] && exit 1
    echo "${STUB_RULE_DISABLED:-False}"
    ;;
  "compute instances describe")
    [ "${STUB_META_FAIL:-}" = 1 ] && exit 1
    printf '%s\n' "context-release,${STUB_RELEASE-version=20261202-62ebe15 sha256=0123abcd}" "context-other-key,do-not-print-me"
    [ -n "${STUB_DISPATCH+x}" ] && echo "context-mail-dispatch-enabled,${STUB_DISPATCH}"
    [ -n "${STUB_FROM+x}" ] && echo "context-send-from-address,${STUB_FROM}"
    exit 0
    ;;
  *)
    echo "unexpected gcloud call: $*" >&2
    exit 3
    ;;
esac
STUB
chmod +x "$tmp/gcloud"

# expect NAME WANT_EXIT GREP_PATTERN [VAR=VALUE ...]
expect() {
  local name="$1" want="$2" pat="$3" got out
  shift 3
  : >"$tmp/log"
  out="$(env PATH="$tmp:$PATH" STUB_LOG="$tmp/log" "$@" bash "$c" 2>&1)"
  got=$?
  if [ "$got" -ne "$want" ]; then
    echo "FAIL: $name: exit $got, want $want"
    echo "$out"
    rc=1
  fi
  if [ -n "$pat" ] && ! grep -q -- "$pat" <<<"$out"; then
    echo "FAIL: $name: output lacks $pat"
    echo "$out"
    rc=1
  fi
  if grep -q -- "do-not-print-me\|owner@example.invalid\|sha256\|0123abcd" <<<"$out"; then
    echo "FAIL: $name: printed a metadata value"
    rc=1
  fi
  if grep -q -- "versions access\|--data-file\|versions add" "$tmp/log"; then
    echo "FAIL: $name: asked gcloud for secret data"
    rc=1
  fi
}

ok=(STUB_VERSIONS="1:DISABLED 2:ENABLED" STUB_RULE_DISABLED=False STUB_DISPATCH=true STUB_FROM=owner@example.invalid)

expect "pass" 0 "all checks passed" "${ok[@]}"
expect "release version printed" 0 "INFO: context-release version 20261202-62ebe15" "${ok[@]}"
expect "release unparsable" 0 "INFO: context-release version unreadable" "${ok[@]}" STUB_RELEASE="garbage"
expect "release empty" 0 "INFO: context-release version unreadable" "${ok[@]}" STUB_RELEASE=""
expect "no version at all" 1 "FAIL: icloud-smtp-app-password has no enabled version" \
  STUB_VERSIONS="" STUB_RULE_DISABLED=False STUB_DISPATCH=true STUB_FROM=owner@example.invalid
expect "only disabled versions" 1 "FAIL: icloud-smtp-app-password has no enabled version" \
  STUB_VERSIONS="1:DISABLED 2:DESTROYED" STUB_RULE_DISABLED=False STUB_DISPATCH=true STUB_FROM=owner@example.invalid
expect "secret list error" 1 "FAIL: icloud-smtp-app-password versions could not be listed" \
  STUB_SECRET_FAIL=1 STUB_RULE_DISABLED=False STUB_DISPATCH=true STUB_FROM=owner@example.invalid
expect "rule disabled" 1 "FAIL: context-bridge-egress-apple-smtp is disabled" \
  STUB_VERSIONS="1:ENABLED" STUB_RULE_DISABLED=True STUB_DISPATCH=true STUB_FROM=owner@example.invalid
expect "rule missing" 1 "FAIL: context-bridge-egress-apple-smtp not found" \
  STUB_VERSIONS="1:ENABLED" STUB_RULE_MISSING=1 STUB_DISPATCH=true STUB_FROM=owner@example.invalid
expect "dispatch metadata missing" 1 "FAIL: context-mail-dispatch-enabled is not true" \
  STUB_VERSIONS="1:ENABLED" STUB_RULE_DISABLED=False STUB_FROM=owner@example.invalid
expect "dispatch metadata false" 1 "FAIL: context-mail-dispatch-enabled is not true" \
  STUB_VERSIONS="1:ENABLED" STUB_RULE_DISABLED=False STUB_DISPATCH=false STUB_FROM=owner@example.invalid
expect "from metadata missing" 1 "FAIL: context-send-from-address is empty or missing" \
  STUB_VERSIONS="1:ENABLED" STUB_RULE_DISABLED=False STUB_DISPATCH=true
expect "from metadata empty" 1 "FAIL: context-send-from-address is empty or missing" \
  STUB_VERSIONS="1:ENABLED" STUB_RULE_DISABLED=False STUB_DISPATCH=true STUB_FROM=
expect "instance unreadable" 1 "FAIL: context-bridge metadata could not be read" \
  STUB_VERSIONS="1:ENABLED" STUB_RULE_DISABLED=False STUB_META_FAIL=1

# Every check runs even after an earlier failure (one line per check).
out="$(env PATH="$tmp:$PATH" STUB_LOG="$tmp/log" STUB_VERSIONS="" STUB_RULE_DISABLED=True bash "$c" 2>&1)"
if [ "$(grep -c '^FAIL: ' <<<"$out")" -ne 5 ]; then
  echo "FAIL: all five checks must report when everything fails"
  echo "$out"
  rc=1
fi

if [ "$rc" -eq 0 ]; then
  echo "preflight-email-window_test.sh: PASS"
fi
exit "$rc"
