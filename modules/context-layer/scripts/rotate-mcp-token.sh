#!/usr/bin/env bash
# Add, list, or revoke named MCP bearer tokens.
#
# Tokens are stored as sha256 hashes in the Secret Manager secret
# mcp-auth-tokens. On add the plaintext goes only to the file named by
# --token-file (required, must not exist, mode 0600, created exclusively;
# BUI28-M1): it is never printed. A running MCP
# instance reloads the latest version about once a minute. Adding a token
# does not revoke the others, so a client can be rotated with no downtime:
# add the new name, point that client at it, then revoke the old name.
#
# The legacy secret mcp-auth-token stays valid until you remove MCP_AUTH_TOKEN
# from the Cloud Run service. Prefer named tokens for anything new.
#
# Every client carries an explicit tool list (VL-00, Security Reviewer SA-001). The
# server denies any tool not listed, so a token with no list is useless:
# `add` requires --template or --tools.
#
# Usage:
#   GCP_PROJECT_ID=... scripts/rotate-mcp-token.sh list
#   GCP_PROJECT_ID=... scripts/rotate-mcp-token.sh add <name> [expires_rfc3339] \
#       --token-file PATH \
#       --template <grokbot-box|claude-code|box-reconcile|grokbot-drafter|primary-bot-drafter|owner-audit>
#   GCP_PROJECT_ID=... scripts/rotate-mcp-token.sh add <name> [expires_rfc3339] \
#       --token-file PATH --tools a,b,c [--sync-sources x,y]
#   GCP_PROJECT_ID=... scripts/rotate-mcp-token.sh revoke <name> [--force]
#   GCP_PROJECT_ID=... scripts/rotate-mcp-token.sh migrate-existing
#
# Notes- and reconcile-class tokens expire: the default is 90 days from now
# and anything longer is refused (the server enforces the same rule). MS-02
# send-side tokens expire too: drafting and audit tokens in 90 days. An audit
# token holds audit tools only (the server loads a violating entry as
# default-deny; this script refuses it).
# Token approval is DISABLED (BUI-28 M3, SA-RPT-118): `add` refuses the
# owner-approver template and any tool list holding approve_draft, reject_draft
# or get_draft_for_approval, before anything is generated. The server loads such
# an entry as default-deny and migration 058 revoked the SQL path. ctx-approve
# and the owner-approver token are retired; drafts are approved on the R card.
#
# migrate-existing is a ONE-OFF that MUST run before the release that adds
# scopes is deployed. It gives every entry with no `tools` key today's eleven
# tools and the three iCloud sync sources (the `existing` template) and leaves
# other entries alone. Without it every named client is locked out. That is
# fail-closed, not insecure. It prints only the names it changed.
#
# The template lists below must equal internal/mcp/scopes.go;
# TestFFVL20_RotateScriptTemplatesMatchGo checks it.
#
# Revoking the registry name "primary" does not revoke the legacy
# mcp-auth-token. That token stays valid until a deploy with
# MCP_LEGACY_TOKEN_ENABLED=false.
set -euo pipefail

# Template lists (comma separated). Keep equal to internal/mcp/scopes.go.
T_NOTES_TOOLS="search_notes"
# No reconcile for notes clients: reconcile runs on the weekly schedule only.
T_NOTES_SYNC="notes"
T_RECONCILE_TOOLS="list_reconcile_proposals,record_reconcile_decision,request_reconcile"
T_EXISTING_TOOLS="changes_since,create_task,get_document,get_thread,list_recent,list_tasks,resolve_person,search,sent_check,source_health,sync_now,update_task"
T_EXISTING_SYNC="icloud_mail,icloud_calendar,icloud_contacts"
# MS-02. The grokbot-drafter template is email drafting only. Only
# primary-bot-drafter grants draft_whatsapp_message (never draft_whatsapp_reaction;
# SA-RPT-124) alongside approve_with_owner_words. T_APPROVER_TOOLS is kept only
# so `add` can refuse it (and the template-match test still pins it to
# internal/mcp/scopes.go).
T_DRAFTER_TOOLS="draft_email,list_drafts,get_draft,cancel_draft"
T_ASH_OWNER_DRAFTER_TOOLS="draft_email,list_drafts,get_draft,cancel_draft,draft_whatsapp_message,approve_with_owner_words"
T_APPROVER_TOOLS="approve_draft,reject_draft,get_draft_for_approval"
T_AUDIT_TOOLS="list_send_audit"
# Draft-class tools (a token holding one must expire in 90 days), owner-words
# (BUI-28 r6: primary-bot-drafter only, draft + owner-words only, 30 days) and media (not enabled).
DRAFT_TOOLS="draft_whatsapp_message,draft_whatsapp_reaction,draft_email,list_drafts,get_draft,cancel_draft"
OWNER_WORDS_TOOLS="approve_with_owner_words"
MEDIA_TOOLS="get_media,list_media"
# Notes- and reconcile-class tools: a token holding one must expire in 90 days.
RESTRICTED_TOOLS="search_notes,get_note_meta,list_reconcile_proposals,record_reconcile_decision,request_reconcile"

project="${GCP_PROJECT_ID:?set GCP_PROJECT_ID}"
secret="mcp-auth-tokens"
cmd="${1:?list, add, revoke, or migrate-existing}"
shift || true

fetch() {
  gcloud secrets versions access latest --secret "${secret}" --project "${project}"
}

case "${cmd}" in
  list)
    fetch | python3 -c '
import json, sys
doc = json.load(sys.stdin)
for t in doc.get("tokens", []):
    exp = t.get("expires_at") or "-"
    created = t.get("created_at") or "-"
    tools = ",".join(t.get("tools") or []) or "-"
    sync = ",".join(t.get("sync_sources") or []) or "-"
    print("%s\tcreated=%s\texpires=%s\ttools=%s\tsync_sources=%s" % (t.get("name", ""), created, exp, tools, sync))
'
    ;;
  add)
    name="${1:?token name, lowercase letters, digits, _ or -}"
    shift
    expires=""
    template=""
    tools=""
    sync_sources=""
    token_file=""
    while [[ $# -gt 0 ]]; do
      case "$1" in
        --token-file) token_file="${2:?--token-file needs a path}"; shift 2 ;;
        --template) template="${2:?--template needs a name}"; shift 2 ;;
        --tools) tools="${2:?--tools needs a comma separated list}"; shift 2 ;;
        --sync-sources) sync_sources="${2:?--sync-sources needs a comma separated list}"; shift 2 ;;
        --*) echo "unknown option $1" >&2; exit 1 ;;
        *)
          if [[ -n "${expires}" ]]; then echo "unexpected argument" >&2; exit 1; fi
          expires="$1"; shift ;;
      esac
    done
    if [[ ! "${name}" =~ ^[a-z][a-z0-9_-]{0,31}$ ]]; then
      echo "name must match ^[a-z][a-z0-9_-]{0,31}$" >&2
      exit 1
    fi
    if [[ -n "${expires}" && ! "${expires}" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T ]]; then
      echo "expires must be RFC3339, for example 2027-01-01T00:00:00Z" >&2
      exit 1
    fi
    if [[ -n "${template}" && ( -n "${tools}" || -n "${sync_sources}" ) ]]; then
      echo "use --template or --tools, not both" >&2
      exit 1
    fi
    case "${template}" in
      "") ;;
      grokbot-box|claude-code) tools="${T_NOTES_TOOLS}"; sync_sources="${T_NOTES_SYNC}" ;;
      box-reconcile) tools="${T_RECONCILE_TOOLS}"; sync_sources="" ;;
      grokbot-drafter) tools="${T_DRAFTER_TOOLS}"; sync_sources="" ;;
      primary-bot-drafter) tools="${T_ASH_OWNER_DRAFTER_TOOLS}"; sync_sources="" ;;
      owner-approver) tools="${T_APPROVER_TOOLS}"; sync_sources="" ;;
      owner-audit) tools="${T_AUDIT_TOOLS}"; sync_sources="" ;;
      *) echo "unknown template ${template}; use grokbot-box, claude-code, box-reconcile, grokbot-drafter, primary-bot-drafter or owner-audit" >&2; exit 1 ;;
    esac
    # BUI-28 M3 (SA-RPT-118 s5.2): token approval is switched off. No token may hold an
    # approve tool (the server loads such an entry as default-deny and migration 058 revoked
    # the SQL path); refuse before anything is generated or written.
    if [[ "${template}" == "owner-approver" ]]; then
      echo "token approval is disabled; use the R card (BUI-28 M3): owner-approver is retired" >&2
      exit 1
    fi
    IFS=',' read -r -a _want_tools <<< "${tools}"
    IFS=',' read -r -a _approve_tools <<< "${T_APPROVER_TOOLS}"
    IFS=',' read -r -a _owner_words_tools <<< "${OWNER_WORDS_TOOLS}"
    _has_owner_words=0
    for _t in "${_want_tools[@]}"; do
      _t="${_t//[[:space:]]/}"
      for _a in "${_approve_tools[@]}"; do
        if [[ "${_t}" == "${_a}" ]]; then
          echo "token approval is disabled; use the R card (BUI-28 M3): no token may hold ${_a}" >&2
          exit 1
        fi
      done
      for _ow in "${_owner_words_tools[@]}"; do
        if [[ "${_t}" == "${_ow}" ]]; then
          _has_owner_words=1
        fi
      done
    done
    # BUI-28 r6 (SA-RPT-122): approve_with_owner_words is restricted strictly to
    # the primary-bot-drafter token (draft + owner-words tools only, no sync_sources).
    # Refuse before anything is generated or written.
    if [[ "${template}" == "primary-bot-drafter" || "${_has_owner_words}" == 1 ]]; then
      if [[ "${name}" != "primary-bot-drafter" ]]; then
        echo "approve_with_owner_words is restricted to the token named primary-bot-drafter (BUI-28 r6)" >&2
        exit 1
      fi
      if [[ -n "${sync_sources}" ]]; then
        echo "primary-bot-drafter may not hold sync_sources (BUI-28 r6)" >&2
        exit 1
      fi
    fi
    if [[ -z "${token_file}" ]]; then
      echo "add needs --token-file PATH: the token is written there and never printed" >&2
      exit 1
    fi
    if [[ -e "${token_file}" || -L "${token_file}" ]]; then
      echo "token file already exists; refusing to overwrite" >&2
      exit 1
    fi
    if [[ -z "${tools}" ]]; then
      echo "add needs --template or --tools: a token with no tool list can call nothing" >&2
      exit 1
    fi
    # The token plaintext never reaches stdout, stderr, argv or the environment.
    tmp="$(mktemp)"
    chmod 600 "${tmp}"
    wrote_token=0
    added=0
    trap 'rm -f "${tmp}"; if [[ "${wrote_token}" == 1 && "${added}" != 1 ]]; then shred -u "${token_file}" 2>/dev/null || rm -f "${token_file}"; fi' EXIT
    hash="$(TOKEN_FILE="${token_file}" python3 -c '
import hashlib, os, secrets, sys
os.umask(0o077)
tok = secrets.token_urlsafe(32).encode()
try:
    fd = os.open(os.environ["TOKEN_FILE"], os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
except OSError as e:
    sys.stderr.write("cannot create token file: %s\n" % e.strerror)
    sys.exit(1)
with os.fdopen(fd, "wb") as f:
    f.write(tok)
print(hashlib.sha256(tok).hexdigest(), end="")
')" || exit 1
    wrote_token=1
    fetch | EXPIRES="${expires}" NAME="${name}" HASH="${hash}" TOOLS="${tools}" SYNC="${sync_sources}" RESTRICTED="${RESTRICTED_TOOLS}" APPROVE="${T_APPROVER_TOOLS}" OWNER_WORDS="${OWNER_WORDS_TOOLS}" AUDIT="${T_AUDIT_TOOLS}" DRAFT="${DRAFT_TOOLS}" MEDIA="${MEDIA_TOOLS}" python3 -c '
import datetime, json, os, sys
doc = json.load(sys.stdin)
name = os.environ["NAME"]
tools = [x.strip() for x in os.environ["TOOLS"].split(",") if x.strip()]
sync = [x.strip() for x in os.environ["SYNC"].split(",") if x.strip()]
tset = set(tools)
approve = set(os.environ["APPROVE"].split(","))
owner_words = set(os.environ["OWNER_WORDS"].split(","))
audit = set(os.environ["AUDIT"].split(","))
draft = set(os.environ["DRAFT"].split(","))
if tset & set(os.environ["MEDIA"].split(",")):
    sys.stderr.write("media tools are not enabled\n")
    sys.exit(1)
if tset & approve and tset - approve:
    sys.stderr.write("an approver token may hold approve tools only\n")
    sys.exit(1)
if tset & owner_words:
    if name != "primary-bot-drafter":
        sys.stderr.write("approve_with_owner_words is restricted to primary-bot-drafter\n")
        sys.exit(1)
    if tset - (draft | owner_words):
        sys.stderr.write("primary-bot-drafter may hold only draft and owner-words tools\n")
        sys.exit(1)
    if sync:
        sys.stderr.write("primary-bot-drafter may not hold sync_sources\n")
        sys.exit(1)
if tset & audit and tset - audit:
    sys.stderr.write("an audit token may hold audit tools only\n")
    sys.exit(1)
restricted = bool(tset & set(os.environ["RESTRICTED"].split(","))) or bool(tset & (approve | owner_words | audit | draft))
days = 30 if (tset & (approve | owner_words)) else 90
now = datetime.datetime.now(datetime.timezone.utc).replace(microsecond=0)
expires = os.environ.get("EXPIRES", "")
if restricted:
    limit = now + datetime.timedelta(days=days)
    if not expires:
        expires = limit.strftime("%Y-%m-%dT%H:%M:%SZ")
    else:
        try:
            when = datetime.datetime.fromisoformat(expires.replace("Z", "+00:00"))
        except ValueError:
            sys.stderr.write("expires is not a valid RFC3339 time\n")
            sys.exit(1)
        if when.tzinfo is None:
            when = when.replace(tzinfo=datetime.timezone.utc)
        if when > limit:
            sys.stderr.write("this token class may not live more than %d days\n" % days)
            sys.exit(1)
tokens = [t for t in doc.get("tokens", []) if t.get("name") != name]
row = {"name": name, "hash": os.environ["HASH"], "created_at": now.strftime("%Y-%m-%dT%H:%M:%SZ"), "tools": tools}
if sync:
    row["sync_sources"] = sync
if expires:
    row["expires_at"] = expires
tokens.append(row)
json.dump({"tokens": tokens}, sys.stdout)
' > "${tmp}"
    gcloud secrets versions add "${secret}" --project "${project}" --data-file "${tmp}" >/dev/null
    added=1
    exp_out="$(python3 -c 'import json,sys; t=[x for x in json.load(open(sys.argv[1]))["tokens"] if x["name"]==sys.argv[2]][0]; print(t.get("expires_at") or "never", end="")' "${tmp}" "${name}")"
    echo "Added ${name}, expires ${exp_out}. Token written to ${token_file} (sha256 prefix ${hash:0:8})."
    echo "Running servers pick it up within about a minute. Revoking primary does not revoke the legacy mcp-auth-token."
    ;;
  migrate-existing)
    tmp="$(mktemp)"
    chmod 600 "${tmp}"
    changed="$(mktemp)"
    trap 'rm -f "${tmp}" "${changed}"' EXIT
    fetch | TOOLS="${T_EXISTING_TOOLS}" SYNC="${T_EXISTING_SYNC}" CHANGED="${changed}" python3 -c '
import json, os, sys
doc = json.load(sys.stdin)
tools = [x for x in os.environ["TOOLS"].split(",") if x]
sync = [x for x in os.environ["SYNC"].split(",") if x]
names = []
for t in doc.get("tokens", []):
    if "tools" not in t:
        t["tools"] = list(tools)
        t["sync_sources"] = list(sync)
        names.append(t.get("name", ""))
open(os.environ["CHANGED"], "w").write("\n".join(names))
json.dump(doc, sys.stdout)
' > "${tmp}"
    if [[ -s "${changed}" ]]; then
      gcloud secrets versions add "${secret}" --project "${project}" --data-file "${tmp}" >/dev/null
      echo "Gave the existing template to:"
      cat "${changed}"; echo
    else
      echo "No entries without a tools list. Nothing changed."
    fi
    ;;
  revoke)
    name="${1:?token name}"
    force=0
    if [[ "${2:-}" == "--force" ]]; then
      force=1
    fi
    legacy_disabled=0
    case "${MCP_LEGACY_TOKEN_ENABLED:-true}" in
      false|0|no|off) legacy_disabled=1 ;;
    esac
    tmp="$(mktemp)"
    chmod 600 "${tmp}"
    trap 'rm -f "${tmp}"' EXIT
    fetch | NAME="${name}" FORCE="${force}" LEGACY_DISABLED="${legacy_disabled}" python3 -c '
import json, os, sys
doc = json.load(sys.stdin)
name = os.environ["NAME"]
tokens = doc.get("tokens", [])
kept = [t for t in tokens if t.get("name") != name]
if len(kept) == len(tokens):
    sys.stderr.write("no token named %s\n" % name)
    sys.exit(1)
if len(kept) == 0 and os.environ.get("LEGACY_DISABLED") == "1" and os.environ.get("FORCE") != "1":
    sys.stderr.write("refusing to revoke the last named token while the legacy MCP token is disabled; pass --force\n")
    sys.exit(1)
json.dump({"tokens": kept}, sys.stdout)
' > "${tmp}"
    gcloud secrets versions add "${secret}" --project "${project}" --data-file "${tmp}" >/dev/null
    echo "Revoked ${name}. Running servers drop it within about a minute."
    ;;
  *)
    echo "usage: $0 list | add <name> [expires_rfc3339] --token-file PATH (--template T | --tools a,b [--sync-sources x,y]) | revoke <name> | migrate-existing" >&2
    exit 2
    ;;
esac
