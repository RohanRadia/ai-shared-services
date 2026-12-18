#!/usr/bin/env bash
# Image-only gate for a saved Terraform plan (SA-RPT-36). A plan that passes
# this may be applied automatically by scripts/deploy.sh. Anything else needs a
# named, hashed, human-reviewed plan (deploy.sh APPROVED-PLAN MODE).
#
#   terraform show -json plan.tfplan > plan.json
#   scripts/check-plan-image-only.sh plan.json
#
# Needs only bash and python3 (stdlib). Exit 0 ok, 1 policy failure, 2 usage,
# unreadable file, bad JSON, or no resource_changes list.
#
# Passes ONLY if every resource_change is
#   - actions ["no-op"] or ["read"] with no previous_address (a move is not
#     image-only), or
#   - ["update"] on google_cloud_run_v2_service (template[].containers[].image)
#     or google_cloud_run_v2_job (template[].template[].containers[].image)
#     where the only differences between change.before and change.after are
#     those image strings.
# Everything else fails closed: create, delete, replace, any other type, any
# env / secret / volume / scaling / IAM difference.
#
# after_unknown: a path that becomes known-after-apply is a change, except the
# Cloud Run output-only attributes in OUTPUT_ONLY below (computed by the API).
#
# Two named exceptions for known provider artefacts on
# google_cloud_run_v2_service only:
#   1) template[].scaling[].manual_instance_count and min_instance_count going
#      from 0 to null are ignored.
#   2) SA-RPT-57: on google_cloud_run_v2_service.mcp[0] only, a top-level
#      scaling list going from exactly
#      [{manual_instance_count: 0, min_instance_count: 0, scaling_mode: ""}]
#      to [] is ignored. No other address, and no other before/after.
# Nothing else in scaling is.
set -euo pipefail

if [ "$#" -ne 1 ] || [ ! -f "$1" ] || [ ! -r "$1" ]; then
  echo "usage: $0 <terraform show -json plan file>" >&2
  exit 2
fi

exec python3 -I - "$1" <<'PY'
import json, sys

path = sys.argv[1]
try:
    with open(path) as f:
        plan = json.load(f)
except (OSError, ValueError) as e:
    print("check-plan-image-only: cannot read plan json: %s" % e, file=sys.stderr)
    sys.exit(2)

changes = plan.get("resource_changes") if isinstance(plan, dict) else None
if not isinstance(changes, list):
    print("check-plan-image-only: plan json has no resource_changes list", file=sys.stderr)
    sys.exit(2)

# Cloud Run attributes computed by the API; top-level keys only.
OUTPUT_ONLY = {
    "etag", "generation", "observed_generation", "update_time", "uid",
    "reconciling", "conditions", "terminal_condition", "latest_ready_revision",
    "latest_created_revision", "latest_created_execution", "uri", "urls",
    "execution_count",
}
SCALING_ARTEFACT_KEYS = ("manual_instance_count", "min_instance_count")


def walk(before, after, path, out):
    """Collect paths (tuples) where before and after differ."""
    if isinstance(before, dict) and isinstance(after, dict):
        for k in sorted(set(before) | set(after)):
            if k not in before or k not in after:
                out.append((path + (k,), before.get(k), after.get(k)))
            else:
                walk(before[k], after[k], path + (k,), out)
    elif isinstance(before, list) and isinstance(after, list) and len(before) == len(after):
        for i, (b, a) in enumerate(zip(before, after)):
            walk(b, a, path + (i,), out)
    elif before != after or type(before) != type(after):
        out.append((path, before, after))


def is_image_path(rtype, path):
    # service: template[i].containers[j].image ; job: template[i].template[j].containers[k].image
    if rtype == "google_cloud_run_v2_service":
        shape = ("template", int, "containers", int, "image")
    else:
        shape = ("template", int, "template", int, "containers", int, "image")
    if len(path) != len(shape):
        return False
    for p, s in zip(path, shape):
        if s is int:
            if not isinstance(p, int):
                return False
        elif p != s:
            return False
    return True


def is_scaling_artefact(rtype, path, b, a):
    return (rtype == "google_cloud_run_v2_service" and len(path) == 5
            and path[0] == "template" and isinstance(path[1], int)
            and path[2] == "scaling" and isinstance(path[3], int)
            and path[4] in SCALING_ARTEFACT_KEYS and b == 0 and a is None)


# SA-RPT-57: exact top-level list on mcp[0] only. Walk reports path ("scaling",)
# when the before/after lists differ in length.
MCP0_SCALING_BEFORE = [{"manual_instance_count": 0, "min_instance_count": 0, "scaling_mode": ""}]
MCP0_SCALING_AFTER = []


def is_mcp0_top_level_scaling_artefact(addr, rtype, path, b, a):
    return (addr == "google_cloud_run_v2_service.mcp[0]"
            and rtype == "google_cloud_run_v2_service"
            and path == ("scaling",)
            and b == MCP0_SCALING_BEFORE
            and a == MCP0_SCALING_AFTER)


def unknown_paths(node, path, out):
    """Paths whose after_unknown value is true."""
    if node is True:
        out.append(path)
    elif isinstance(node, dict):
        for k, v in node.items():
            unknown_paths(v, path + (k,), out)
    elif isinstance(node, list):
        for i, v in enumerate(node):
            unknown_paths(v, path + (i,), out)


def fmt(path):
    return "".join("[%d]" % p if isinstance(p, int) else ("." if i else "") + p for i, p in enumerate(path))


bad = []
for rc in changes:
    if not isinstance(rc, dict):
        bad.append("resource_changes entry is not an object")
        continue
    addr = rc.get("address", "?")
    rtype = rc.get("type", "")
    change = rc.get("change")
    if not isinstance(change, dict):
        bad.append("%s: no change object" % addr)
        continue
    actions = change.get("actions")
    if rc.get("previous_address"):
        bad.append("%s: moved from %s (a move is not image-only)" % (addr, rc.get("previous_address")))
        continue
    if actions in (["no-op"], ["read"]):
        continue
    if actions != ["update"]:
        bad.append("%s: actions %s are not image-only" % (addr, actions))
        continue
    if rtype not in ("google_cloud_run_v2_service", "google_cloud_run_v2_job"):
        bad.append("%s: update of %s is not image-only" % (addr, rtype))
        continue
    before, after = change.get("before"), change.get("after")
    if not isinstance(before, dict) or not isinstance(after, dict):
        bad.append("%s: before/after missing" % addr)
        continue
    diffs = []
    walk(before, after, (), diffs)
    image_changes = 0
    for p, b, a in diffs:
        if is_image_path(rtype, p) and isinstance(b, str) and isinstance(a, str):
            image_changes += 1
        elif is_scaling_artefact(rtype, p, b, a):
            continue
        elif is_mcp0_top_level_scaling_artefact(addr, rtype, p, b, a):
            continue
        else:
            bad.append("%s: %s changes (not an image field)" % (addr, fmt(p)))
    unk = []
    unknown_paths(change.get("after_unknown") or {}, (), unk)
    for p in unk:
        if len(p) == 1 and p[0] in OUTPUT_ONLY:
            continue
        if is_image_path(rtype, p):
            continue
        bad.append("%s: %s becomes known only after apply" % (addr, fmt(p)))
    if image_changes == 0 and not any(m.startswith(addr + ":") for m in bad):
        # An update with no image difference is a drift or provider artefact
        # that this gate does not understand; fail closed.
        bad.append("%s: update changes no container image" % addr)

if bad:
    for msg in bad:
        print("check-plan-image-only: %s" % msg, file=sys.stderr)
    print("check-plan-image-only: FAIL: plan is not image-only; it needs a named approved plan", file=sys.stderr)
    sys.exit(1)
print("check-plan-image-only: ok: every change is a no-op/read or a Cloud Run container image update")
PY
