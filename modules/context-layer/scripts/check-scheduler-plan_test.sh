#!/usr/bin/env bash
# Fixture test for check-scheduler-plan.sh. Run: scripts/check-scheduler-plan_test.sh
# Prints "check-scheduler-plan_test.sh: PASS" and exits 0 when every case holds.
set -u
d="$(cd "$(dirname "$0")" && pwd)"
t="$d/testdata"
c="$d/check-scheduler-plan.sh"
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

expect "1 no-op, paused stays false passes"            0 "$t/plan-ok.json"
expect "1b empty resource_changes list is a valid plan" 0 "$t/plan-empty.json"
expect "2 paused false->true fails"                    1 "$t/plan-pause.json"
expect "3 paused true->false fails without flag"       1 "$t/plan-resume.json"
expect "4a true->false passes with flag"               0 --allow-pause-change "$t/plan-resume.json"
expect "4b false->true passes with flag"               0 --allow-pause-change "$t/plan-pause.json"
expect "5 delete fails"                                1 "$t/plan-delete.json"
expect "5b delete fails even with flag"                1 --allow-pause-change "$t/plan-delete.json"
expect "6 replace fails (paused unchanged)"            1 "$t/plan-replace.json"
expect "6b replace fails with flag"                    1 --allow-pause-change "$t/plan-replace.json"
expect "6c replace fails with flag, paused true"       1 --allow-pause-change "$t/plan-replace-paused.json"
expect "7 {} (no resource_changes) is exit 2"          2 "$t/plan-no-changes-key.json"
expect "8a unreadable file is exit 2"                  2 /nonexistent
expect "8b no arguments is exit 2"                     2
expect "8c flag only is exit 2"                        2 --allow-pause-change
expect "8d not json is exit 2"                         2 "$d/check-scheduler-plan.sh"

if [ "$rc" -eq 0 ]; then
  echo "check-scheduler-plan_test.sh: PASS"
fi
exit "$rc"
