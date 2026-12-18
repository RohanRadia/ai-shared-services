#!/usr/bin/env bash
# Fail if a Terraform plan would pause, resume, delete or replace a Cloud
# Scheduler job.
#
#   terraform show -json plan.tfplan > plan.json
#   scripts/check-scheduler-plan.sh [--allow-pause-change] plan.json
#
# Needs only bash and python3 (stdlib); no terraform binary, no network.
# Live schedulers are ENABLED. For every google_cloud_scheduler_job:
#   - delete or replace (actions contain "delete")        exit 1, never overridable
#   - any change to paused, either direction, including
#     a value that is only known after apply              exit 1 unless
#                                                         --allow-pause-change
#   - no-op, read, or paused unchanged                    ok
# --allow-pause-change permits only a paused in-place update (a deliberate pause
# or resume); it never permits delete or replace. Other resources are ignored.
#
# Exit codes: 0 ok, 1 policy failure, 2 usage, unreadable file, bad JSON, or a
# plan with no resource_changes list. A present empty list is a valid no-op plan.
#
# Cases (scripts/check-scheduler-plan_test.sh, fixtures in scripts/testdata/).
set -euo pipefail

allow=0
if [ "${1:-}" = "--allow-pause-change" ]; then
  allow=1
  shift
fi

if [ "$#" -ne 1 ] || [ ! -f "$1" ] || [ ! -r "$1" ]; then
  echo "usage: $0 [--allow-pause-change] <terraform show -json plan file>" >&2
  exit 2
fi

exec python3 -I - "$allow" "$1" <<'PY'
import json, sys

allow = sys.argv[1] == "1"

try:
    with open(sys.argv[2]) as f:
        plan = json.load(f)
except (OSError, ValueError) as e:
    print("check-scheduler-plan: cannot read plan json: %s" % e, file=sys.stderr)
    sys.exit(2)

changes = plan.get("resource_changes") if isinstance(plan, dict) else None
if not isinstance(changes, list):
    print("check-scheduler-plan: plan json has no resource_changes list", file=sys.stderr)
    sys.exit(2)

bad = []
for rc in changes:
    if not isinstance(rc, dict) or rc.get("type") != "google_cloud_scheduler_job":
        continue
    addr = rc.get("address", "?")
    change = rc.get("change") or {}
    actions = set(change.get("actions") or [])
    if "delete" in actions:
        bad.append("plan would delete or replace %s" % addr)
        continue
    if actions <= {"no-op", "read"}:
        continue
    before = (change.get("before") or {}).get("paused") or False
    after = (change.get("after") or {}).get("paused") or False
    unknown = bool((change.get("after_unknown") or {}).get("paused"))
    if unknown or bool(before) != bool(after):
        if not allow:
            bad.append("plan would change paused on %s (%s -> %s%s)" % (
                addr, bool(before), "unknown" if unknown else bool(after),
                "" if not unknown else ", only known after apply"))

if bad:
    for msg in bad:
        print("check-scheduler-plan: %s" % msg, file=sys.stderr)
    sys.exit(1)
print("check-scheduler-plan: no scheduler is paused, resumed, deleted or replaced by this plan")
PY
