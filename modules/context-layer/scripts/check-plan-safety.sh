#!/usr/bin/env bash
# Generic safety policy for a saved Terraform plan (SA-20261124-194, M3). It
# runs next to check-scheduler-plan.sh on every plan that may be applied.
#
#   terraform show -json plan.tfplan > plan.json
#   scripts/check-plan-safety.sh [--allow ADDRESS]... plan.json
#
# Needs only bash and python3 (stdlib); no terraform binary, no network.
# Exit 1 when the plan would:
#   (a) delete or replace (actions contain "delete") a security control:
#       google_secret_manager_secret, google_secret_manager_secret_iam_*,
#       google_monitoring_alert_policy, google_monitoring_notification_channel,
#       google_logging_metric, google_project_iam_audit_config,
#       google_storage_bucket, google_storage_bucket_iam_*,
#       google_iam_workload_identity_pool, google_iam_workload_identity_pool_provider.
#       Secret versions and bucket objects are not listed: a password rotation
#       replaces a version and a function-source change replaces an object.
#   (b) create or update any google_*_iam_member / _iam_binding / _iam_policy
#       that grants roles/owner, roles/editor or a role ending in "admin" (any
#       case), or that names a member other than
#         serviceAccount:*@PROJECT.iam.gserviceaccount.com,
#         a Google service agent serviceAccount:service-N@*.iam.gserviceaccount.com
#           (N must equal the project number when the plan carries it),
#         user:owner-alerts@example.com (or PLAN_SAFETY_OWNER),
#       with one named exception: allUsers as roles/run.invoker on
#       google_cloud_run_v2_service_iam_member.mcp_public (the public MCP
#       endpoint that the kill switch removes and an apply restores).
#       A role or member that is only known after apply passes only when its
#       expression refers solely to google_service_account.* (member) or
#       google_project_iam_custom_role.* (role) in this configuration; anything
#       else unknown fails closed.
#
#   (c) replace or delete any google_compute_instance (actions contain "delete",
#       including delete+create): the worker VM carries the session-disk
#       attachment and its startup script is ForceNew.
#   (d) re-enable a secret version: any google_secret_manager_secret_version
#       whose enabled goes from false to true (change.before / change.after).
#       Other version updates are not this case.
#   (e) change the Cloud SQL flag cloudsql.iam_authentication on an existing
#       google_sql_database_instance (update or replace): removed, added, or
#       changed in settings.database_flags (comparing change.before and
#       change.after, or left unknown after apply). Equal values (including
#       absent on both sides) pass; creating a new instance (actions == create)
#       is not this case.
#
# --allow ADDRESS waives findings for that exact resource address. It is for a
# deliberate, manual run by the owner only; scripts/deploy.sh never passes it
# (internal/fit checks that).
#
# PROJECT defaults to the live project; override with PLAN_SAFETY_PROJECT.
# Exit codes: 0 ok, 1 policy failure, 2 usage, unreadable file, bad JSON, or a
# plan with no resource_changes list.
#
# Cases: scripts/check-plan-safety_test.sh, fixtures in scripts/testdata/safety-*.json.
set -euo pipefail

allow=()
while [ "$#" -gt 0 ]; do
  case "$1" in
    --allow)
      if [ "$#" -lt 2 ] || [ -z "$2" ]; then
        echo "usage: $0 [--allow ADDRESS]... <terraform show -json plan file>" >&2
        exit 2
      fi
      allow+=("$2")
      shift 2
      ;;
    --*)
      echo "usage: $0 [--allow ADDRESS]... <terraform show -json plan file>" >&2
      exit 2
      ;;
    *) break ;;
  esac
done

if [ "$#" -ne 1 ] || [ ! -f "$1" ] || [ ! -r "$1" ]; then
  echo "usage: $0 [--allow ADDRESS]... <terraform show -json plan file>" >&2
  exit 2
fi

project="${PLAN_SAFETY_PROJECT:-example-gcp-project}"
owner="${PLAN_SAFETY_OWNER:-user:owner-alerts@example.com}"

exec python3 -I - "$project" "$owner" "$1" "${allow[@]+"${allow[@]}"}" <<'PY'
import json, re, sys

project, OWNER, path, allowed = sys.argv[1], sys.argv[2], sys.argv[3], set(sys.argv[4:])

try:
    with open(path) as f:
        plan = json.load(f)
except (OSError, ValueError) as e:
    print("check-plan-safety: cannot read plan json: %s" % e, file=sys.stderr)
    sys.exit(2)

changes = plan.get("resource_changes") if isinstance(plan, dict) else None
if not isinstance(changes, list):
    print("check-plan-safety: plan json has no resource_changes list", file=sys.stderr)
    sys.exit(2)

PROTECTED_EXACT = {
    "google_secret_manager_secret",
    "google_monitoring_alert_policy",
    "google_monitoring_notification_channel",
    "google_logging_metric",
    "google_project_iam_audit_config",
    "google_storage_bucket",
    "google_iam_workload_identity_pool",
    "google_iam_workload_identity_pool_provider",
    "google_compute_firewall",
    "google_billing_budget",
    "google_cloudfunctions2_function",
    "google_pubsub_topic",
}
PROTECTED_PREFIX = ("google_secret_manager_secret_iam_", "google_storage_bucket_iam_")
IAM_TYPE = re.compile(r"^google_[a-z0-9_]*_iam_(member|binding|policy)$")
BAD_ROLE = re.compile(
    r"(^roles/(owner|editor)$)|admin(\.v\d+)?$|"
    r"roles/iam\.serviceAccountTokenCreator$|"
    r"roles/iam\.serviceAccountUser$|"
    r"roles/iam\.workloadIdentityUser$|"
    r"roles/iam\.serviceAccountKeyAdmin$",
    re.IGNORECASE,
)
PROJECT_SA = re.compile(r"^serviceAccount:[a-z0-9-]+@" + re.escape(project) + r"\.iam\.gserviceaccount\.com$")
SERVICE_AGENT = re.compile(r"^serviceAccount:service-(\d+)@[a-z0-9-]+\.iam\.gserviceaccount\.com$")
PUBLIC_EXCEPTION = ("google_cloud_run_v2_service_iam_member.mcp_public", "roles/run.invoker", "allUsers")


def project_number():
    """The project number, when the plan carries data.google_project.current."""
    def walk(mod):
        for r in (mod or {}).get("resources") or []:
            if r.get("type") == "google_project" and r.get("mode") == "data":
                n = (r.get("values") or {}).get("number")
                if n:
                    return str(n)
        for c in (mod or {}).get("child_modules") or []:
            n = walk(c)
            if n:
                return n
        return None
    for key in ("prior_state", "planned_values"):
        n = walk(((plan.get(key) or {}).get("values") or {}).get("root_module") if key == "prior_state" else (plan.get(key) or {}).get("root_module"))
        if n:
            return n
    return None


NUMBER = project_number()


def config_refs(address, attr):
    """References in the configuration expression of attr for this resource."""
    base = re.sub(r"\[[^\]]*\]$", "", address)
    stack = [((plan.get("configuration") or {}).get("root_module") or {}, "")]
    while stack:
        mod, prefix = stack.pop()
        for r in mod.get("resources") or []:
            if prefix + r.get("address", "") == base:
                expr = (r.get("expressions") or {}).get(attr) or {}
                return expr.get("references") or []
        for name, call in (mod.get("module_calls") or {}).items():
            stack.append(((call.get("module") or {}), prefix + "module.%s." % name))
    return []


def unknown_ok(address, attr, kind):
    refs = config_refs(address, attr)
    if not refs:
        return False
    return all(r.startswith(kind + ".") for r in refs)


def member_ok(address, role, member):
    if (address, role, member) == PUBLIC_EXCEPTION:
        return True
    if member == OWNER or PROJECT_SA.match(member):
        return True
    m = SERVICE_AGENT.match(member)
    if m:
        return NUMBER is None or m.group(1) == NUMBER
    return False


def grants(after, unknown):
    """Yield (role, member) pairs; None marks a value only known after apply."""
    if "policy_data" in after or unknown.get("policy_data"):
        if unknown.get("policy_data") or not isinstance(after.get("policy_data"), str):
            yield (None, None)
            return
        try:
            pol = json.loads(after["policy_data"])
        except ValueError:
            yield (None, None)
            return
        for b in pol.get("bindings") or []:
            for m in b.get("members") or []:
                yield (b.get("role"), m)
        return
    role = None if unknown.get("role") else after.get("role")
    if "members" in after or unknown.get("members"):
        mu = unknown.get("members")
        if mu is True or not isinstance(after.get("members"), list):
            yield (role, None)
            return
        for i, m in enumerate(after["members"]):
            if isinstance(mu, list) and i < len(mu) and mu[i]:
                yield (role, None)
            else:
                yield (role, m)
        return
    yield (role, None if unknown.get("member") else after.get("member"))


def sql_iam_auth_flag(state):
    """Return the value of cloudsql.iam_authentication in settings.database_flags,
    or None when absent. Accepts settings as either a list (Terraform JSON) or dict."""
    if not isinstance(state, dict):
        return None
    settings = state.get("settings")
    if isinstance(settings, dict):
        blocks = [settings]
    elif isinstance(settings, list):
        blocks = settings
    else:
        return None
    for s in blocks:
        if not isinstance(s, dict):
            continue
        for flag in s.get("database_flags") or []:
            if isinstance(flag, dict) and flag.get("name") == "cloudsql.iam_authentication":
                return flag.get("value")
    return None


def sql_flags_unknown(unknown):
    """True when settings or settings.database_flags is unknown after apply."""
    if not isinstance(unknown, dict):
        return False
    settings = unknown.get("settings")
    if settings is True:
        return True
    blocks = [settings] if isinstance(settings, dict) else (settings if isinstance(settings, list) else [])
    for b in blocks:
        if b is True:
            return True
        if isinstance(b, dict):
            df = b.get("database_flags")
            if df is True:
                return True
            if isinstance(df, list) and any(
                x is True or (isinstance(x, dict) and (x.get("name") is True or x.get("value") is True))
                for x in df
            ):
                return True
    return False


bad = []
for rc in changes:
    if not isinstance(rc, dict):
        continue
    addr = rc.get("address", "?")
    rtype = rc.get("type", "")
    change = rc.get("change") or {}
    actions = set(change.get("actions") or [])
    if addr in allowed:
        if actions - {"no-op", "read"}:
            print("check-plan-safety: --allow waives %s (%s)" % (addr, ",".join(sorted(actions))), file=sys.stderr)
        continue
    if "delete" in actions and (rtype in PROTECTED_EXACT or rtype.startswith(PROTECTED_PREFIX)):
        bad.append("plan would delete or replace security control %s" % addr)
    if "delete" in actions and rtype == "google_compute_instance":
        bad.append("plan would replace or delete compute instance %s" % addr)
    if rtype == "google_secret_manager_secret_version" and "update" in actions:
        b, a = change.get("before") or {}, change.get("after") or {}
        if b.get("enabled") is False and a.get("enabled") is True:
            bad.append("plan would re-enable disabled secret version %s" % addr)
    if rtype == "google_sql_database_instance" and ("update" in actions or {"delete", "create"}.issubset(actions)):
        before_val = sql_iam_auth_flag(change.get("before"))
        after_val = sql_iam_auth_flag(change.get("after"))
        if before_val != after_val:
            bad.append(
                "plan would change cloudsql.iam_authentication on %s (%s -> %s)"
                % (addr, before_val if before_val is not None else "unset", after_val if after_val is not None else "unset")
            )
        elif sql_flags_unknown(change.get("after_unknown")):
            bad.append("plan would leave cloudsql.iam_authentication on %s unknown after apply" % addr)
    if rtype == "google_project_iam_custom_role" and (actions & {"update", "replace"}):
        before = set((change.get("before") or {}).get("permissions") or [])
        after = set((change.get("after") or {}).get("permissions") or [])
        added = after - before
        if added:
            bad.append("plan would add permissions %s to custom role %s" % (",".join(sorted(added)), addr))
    if not IAM_TYPE.match(rtype) or not (actions & {"create", "update"}):
        continue
    after = change.get("after") or {}
    unknown = change.get("after_unknown") or {}
    for role, member in grants(after, unknown):
        if role is None and not unknown_ok(addr, "role", "google_project_iam_custom_role"):
            bad.append("plan would grant a role on %s that is only known after apply" % addr)
            continue
        if role is not None and BAD_ROLE.search(role):
            bad.append("plan would grant %s on %s" % (role, addr))
        if role is not None and rtype == "google_project_iam_member" and role == "roles/secretmanager.secretAccessor":
            bad.append("plan would grant project-level %s on %s" % (role, addr))
        if member is None:
            if not unknown_ok(addr, "member", "google_service_account"):
                bad.append("plan would grant to a member on %s that is only known after apply" % addr)
            continue
        if not member_ok(addr, role, member):
            bad.append("plan would grant %s to %s, outside the project (%s)" % (role, member, addr))

if bad:
    for msg in bad:
        print("check-plan-safety: %s" % msg, file=sys.stderr)
    sys.exit(1)
print("check-plan-safety: no protected control or compute instance is deleted or replaced, no secret version is re-enabled, and no grant is privileged or outside the project")
PY
