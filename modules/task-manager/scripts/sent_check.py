#!/usr/bin/env python3
"""sent_check.py - check the owner's sent email and outgoing WhatsApp via the context-layer MCP sent_check tool.

DATA ACCESS ONLY: no judgement, no sheet writes, no token printing. Stdlib only.
Calls the read-only `sent_check` MCP tool through tm_mcp.py (call_tool) using tm_mcp.READ_TOKEN_FILE
(configured via config.json or TM_READ_TOKEN_FILE) and respects tm_mcp's client-side rate limit and TM_MCP_ENDPOINT override.

Fail-closed contract:
  If `sent_check` is unavailable or not granted to the read token, calls fail (unknown tool / 403).
  Any failure (tool missing, 403, schema error, network failure, invalid input for one item, cap exceeded)
  yields verdict "unknown" with a short error code — never "none" ("no reply").

Interface:
  Batch (file or stdin):
    python3 sent_check.py --input FILE|-
    Input JSON: [{"task_id": "TSK-001", "since": "<RFC3339>", "counterpart_email": "..."}, ...]
    Each item requires `since` (RFC3339) and exactly ONE of:
      counterpart_email | counterpart_phone (E.164) | thread_id (email thread id or "wa:<token>")
    Optional per item: inbound_message_id, until (RFC3339), limit (1..10), source_id, since_confirmed.

  Since = the time the REQUEST ARRIVED:
    - Prefer "since": "auto" with the row's "source_id" (WA:<chat>/<documentId>) or an
      "inbound_message_id": the script reads that message with get_document and uses its occurred_at.
      A WA source id also supplies thread_id "wa:<chat>" when no selector is given.
    - An explicit RFC3339 "since" is used as given, EXCEPT an exact local midnight (00:00:00 in
      configured timezone): it is replaced by the source message time when one can be resolved,
      otherwise the item is "unknown" with error "since_midnight_unverified" (set
      "since_confirmed": true if a request really arrived at midnight).
    - If the request time cannot be found, the verdict is "unknown" with error "since_unknown".
      The script never falls back to midnight or to the row's creation date.
    - Older than 45 days is clamped to 45 days ago (server limit); the basis then ends "+clamped_45d".
    Each result carries since_used and since_basis (explicit | source_document | inbound_message).

  Single check via flags:
    python3 sent_check.py --task-id TSK-001 --since <RFC3339> \
        (--counterpart-email ADDR | --counterpart-phone E164 | --thread-id ID) \
        [--inbound-message-id ID] [--until RFC3339] [--limit N]

  Options:
    --max-checks N   cap checks per run (default 25, max 25; overflow items get verdict "unknown")
    --config PATH    optional path to config.json
    --self-test      offline self-test with monkeypatched tm_mcp.call_tool

Output JSON:
  {"checked_at": "<RFC3339>",
   "results": [{"task_id": "...", "verdict": "clear"|"unclear"|"none"|"unknown",
                "coverage": {...}, "matches": [...], "error": "<code or null>"}],
   "summary": {"clear": n, "unclear": n, "none": n, "unknown": n}}

Exit codes: 0 when output JSON was produced (even if items have verdict "unknown"), 2 on usage error.
If a call fails with a schema/argument error, refresh TOOLS.md: python3 probe_tools.py
"""
import argparse
import json
import os
import re
import sys
from datetime import datetime, timedelta, timezone

HERE = os.path.dirname(os.path.abspath(__file__))
if HERE not in sys.path:
    sys.path.insert(0, HERE)
import tm_mcp

MAX_CHECKS = 25
MAX_LIMIT = 10
VALID_VERDICTS = ("clear", "unclear", "none", "unknown")
SELECTORS = ("counterpart_email", "counterpart_phone", "thread_id")
MATCH_KEYS = ("channel", "document_id", "occurred_at", "thread_id", "subject", "match", "confidence", "reasons")
COVERAGE_KEYS = ("status", "last_sent_sync_at", "sent_coverage_start", "reason")

_RFC3339_RE = re.compile(
    r"^\d{4}-\d{2}-\d{2}[Tt ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:[Zz]|[+-]\d{2}:\d{2})$"
)
_E164_RE = re.compile(r"^\+[1-9]\d{6,14}$")
_EMAIL_RE = re.compile(r"^[^\s@]+@[^\s@]+\.[^\s@]+$")


def now_iso():
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def _parse_rfc3339(value):
    if not isinstance(value, str):
        return None
    s = value.strip()
    if not _RFC3339_RE.match(s):
        return None
    iso = s[:-1] + "+00:00" if s[-1] in ("Z", "z") else s
    if " " in iso:
        iso = iso.replace(" ", "T", 1)
    try:
        dt = datetime.fromisoformat(iso)
    except ValueError:
        return None
    if dt.tzinfo is None:
        return None
    return dt


def validate_item(item):
    """Validate one check dict. Returns (task_id, mcp_args, error_code_or_None)."""
    if not isinstance(item, dict):
        return "", None, "invalid_input"
    raw_tid = item.get("task_id")
    task_id = str(raw_tid).strip() if raw_tid is not None else ""

    since_raw = item.get("since")
    since_dt = _parse_rfc3339(since_raw)
    if since_dt is None:
        return task_id, None, "invalid_since"

    present = []
    for key in SELECTORS:
        val = item.get(key)
        if val is not None and str(val).strip() != "":
            if not isinstance(val, str):
                return task_id, None, "invalid_selector"
            present.append((key, val.strip()))
    if len(present) != 1:
        return task_id, None, "invalid_selector_count"

    sel_key, sel_val = present[0]
    if sel_key == "counterpart_phone" and not _E164_RE.match(sel_val):
        return task_id, None, "invalid_phone"
    if sel_key == "counterpart_email" and not _EMAIL_RE.match(sel_val):
        return task_id, None, "invalid_email"
    if sel_key == "thread_id" and any(ord(ch) < 32 for ch in sel_val):
        return task_id, None, "invalid_thread_id"

    mcp_args = {"since": since_raw.strip(), sel_key: sel_val}

    if item.get("inbound_message_id") not in (None, ""):
        imid = item["inbound_message_id"]
        if not isinstance(imid, str) or not imid.strip():
            return task_id, None, "invalid_inbound_message_id"
        mcp_args["inbound_message_id"] = imid.strip()

    if item.get("until") not in (None, ""):
        until_raw = item["until"]
        until_dt = _parse_rfc3339(until_raw)
        if until_dt is None or until_dt < since_dt:
            return task_id, None, "invalid_until"
        mcp_args["until"] = until_raw.strip()

    if item.get("limit") is not None:
        lim = item["limit"]
        if isinstance(lim, bool) or not isinstance(lim, int) or lim < 1 or lim > MAX_LIMIT:
            return task_id, None, "invalid_limit"
        mcp_args["limit"] = lim

    return task_id, mcp_args, None


def _classify_mcp_error(err):
    msg = str(err).lower()
    kind = getattr(err, "kind", "")
    if (
        "unknown tool" in msg
        or "no such tool" in msg
        or "tool not found" in msg
        or ("sent_check" in msg and "not found" in msg)
        or getattr(err, "not_found", False)
    ):
        return "tool_missing"
    if kind == "auth" or "403" in msg or "forbidden" in msg or "401" in msg or "unauthorized" in msg:
        if "403" in msg or "forbidden" in msg:
            return "auth_403"
        if "401" in msg or "unauthorized" in msg:
            return "auth_401"
        if "token file missing" in msg:
            return "token_missing"
        return "auth_error"
    if kind == "schema":
        return "schema_error"
    if kind == "http":
        return "http_error"
    if kind == "network":
        return "network_error"
    if kind == "parse":
        return "parse_error"
    if kind == "tool":
        return "tool_error"
    return "mcp_error"


def _sanitise_coverage(cov):
    if not isinstance(cov, dict):
        return {}
    return {k: cov[k] for k in COVERAGE_KEYS if k in cov}


def _sanitise_matches(matches):
    if not isinstance(matches, list):
        return []
    out = []
    for m in matches:
        if not isinstance(m, dict):
            continue
        clean = {}
        for k in MATCH_KEYS:
            if k in m:
                v = m[k]
                if k == "subject" and isinstance(v, str):
                    v = v[:120]
                clean[k] = v
        out.append(clean)
    return out


def _unknown_result(task_id, err_code, reason=None):
    cov = {"status": "unknown"}
    if reason:
        cov["reason"] = reason
    return {
        "task_id": task_id,
        "verdict": "unknown",
        "coverage": cov,
        "matches": [],
        "error": err_code,
    }


MAX_SINCE_AGE_DAYS = 45
try:
    from zoneinfo import ZoneInfo
    _LOCAL_TZ = ZoneInfo(tm_mcp.TIMEZONE)
except Exception:  # pragma: no cover
    _LOCAL_TZ = None
_WA_SOURCE_RE = re.compile(r"^WA:([^/\s]+)/([^/\s]+)$")


def _fmt(dt):
    return dt.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def _is_local_midnight(dt):
    loc = dt.astimezone(_LOCAL_TZ) if _LOCAL_TZ is not None else dt.astimezone(timezone.utc)
    return loc.hour == 0 and loc.minute == 0 and loc.second == 0 and loc.microsecond == 0


def _source_doc(item):
    """(document_id, basis, wa_thread) for the request message, or (None, None, wa_thread)."""
    wa_thread = None
    sid = item.get("source_id")
    m = _WA_SOURCE_RE.match(sid.strip()) if isinstance(sid, str) else None
    if m:
        wa_thread = "wa:" + m.group(1)
    imid = item.get("inbound_message_id")
    if isinstance(imid, str) and imid.strip():
        return imid.strip(), "inbound_message", wa_thread
    if m:
        return m.group(2), "source_document", wa_thread
    return None, None, wa_thread


def resolve_since(item, now=None):
    """Return (item_copy_with_since, since_basis, error_code_or_None). Never guesses midnight."""
    if not isinstance(item, dict):
        return item, None, None
    it = dict(item)
    raw = it.get("since")
    explicit = _parse_rfc3339(raw) if isinstance(raw, str) and raw.strip().lower() not in ("auto", "unknown", "") else None
    garbage = isinstance(raw, str) and raw.strip() != "" and raw.strip().lower() not in ("auto", "unknown") and explicit is None
    date_only = isinstance(raw, str) and re.match(r"^\d{4}-\d{2}-\d{2}$", raw.strip() or "") is not None
    if explicit is not None and (it.get("since_confirmed") is True or not _is_local_midnight(explicit)):
        basis, since_dt = "explicit", explicit
    elif garbage and not date_only:
        return it, None, "invalid_since"
    else:
        doc_id, doc_basis, wa_thread = _source_doc(it)
        since_dt = None
        if doc_id:
            try:
                res = tm_mcp.call_tool("get_document", {"id": doc_id}, token_file=tm_mcp.READ_TOKEN_FILE)
                doc = res.get("document", res) if isinstance(res, dict) else {}
                since_dt = _parse_rfc3339(doc.get("occurred_at")) if isinstance(doc, dict) else None
                if since_dt is not None and not any(it.get(k) for k in SELECTORS):
                    th = doc.get("thread_id") or wa_thread
                    if th: it["thread_id"] = th
            except Exception:
                since_dt = None
        if since_dt is None:
            return it, None, ("since_midnight_unverified" if (explicit is not None or date_only) else "since_unknown")
        basis = doc_basis
    if wa_thread_needed(it):
        it["thread_id"] = "wa:" + _WA_SOURCE_RE.match(it["source_id"].strip()).group(1)
    now = now or datetime.now(timezone.utc)
    floor = now - timedelta(days=MAX_SINCE_AGE_DAYS) + timedelta(minutes=1)
    if since_dt < floor:
        since_dt, basis = floor, basis + "+clamped_45d"
    it["since"] = _fmt(since_dt) if basis != "explicit" else raw.strip()
    return it, basis, None


def wa_thread_needed(it):
    sid = it.get("source_id")
    return (not any(it.get(k) for k in SELECTORS)) and isinstance(sid, str) and _WA_SOURCE_RE.match(sid.strip()) is not None


def check_one(item):
    """Run one sent_check item. Never raises; fails closed to verdict 'unknown'."""
    try:
        item, since_basis, since_err = resolve_since(item)
    except Exception:
        item, since_basis, since_err = item, None, "since_unknown"
    if since_err is not None:
        tid = str(item.get("task_id", "")).strip() if isinstance(item, dict) else ""
        r = _unknown_result(tid, since_err, reason=since_err)
        r["since_used"], r["since_basis"] = None, None
        return r
    r = _check_one_resolved(item)
    r["since_used"] = item.get("since") if isinstance(item, dict) else None
    r["since_basis"] = since_basis
    return r


def _check_one_resolved(item):
    task_id, mcp_args, val_err = validate_item(item)
    if val_err is not None:
        return _unknown_result(task_id, val_err, reason=val_err)
    try:
        res = tm_mcp.call_tool("sent_check", mcp_args, token_file=tm_mcp.READ_TOKEN_FILE)
    except tm_mcp.McpError as e:
        code = _classify_mcp_error(e)
        return _unknown_result(task_id, code, reason=code)
    except Exception:
        return _unknown_result(task_id, "unexpected_error", reason="unexpected_error")

    if not isinstance(res, dict):
        return _unknown_result(task_id, "invalid_response", reason="non-object response")
    verdict = res.get("verdict")
    if verdict not in VALID_VERDICTS:
        return _unknown_result(task_id, "invalid_response", reason="invalid verdict")

    coverage = _sanitise_coverage(res.get("coverage"))
    matches = _sanitise_matches(res.get("matches"))
    err_code = None

    # Fail closed if coverage explicitly reports degraded/unknown/disabled yet verdict claims "none".
    cov_status = coverage.get("status")
    if cov_status in ("degraded", "unknown", "disabled") and verdict != "unknown":
        verdict = "unknown"
        err_code = "coverage_" + cov_status

    out = {
        "task_id": task_id,
        "verdict": verdict,
        "coverage": coverage,
        "matches": matches,
        "error": err_code,
    }
    if "truncated" in res:
        out["truncated"] = bool(res["truncated"])
    return out


def run_checks(items, max_checks=MAX_CHECKS):
    """Execute up to max_checks items; items past the cap fail closed as 'unknown'."""
    cap = min(MAX_CHECKS, max(1, int(max_checks)))
    results = []
    for idx, item in enumerate(items):
        if idx >= cap:
            tid = str(item.get("task_id", "")).strip() if isinstance(item, dict) else ""
            results.append(_unknown_result(tid, "cap_exceeded", reason="exceeded per-run cap of %d" % cap))
            continue
        results.append(check_one(item))
    summary = {v: 0 for v in VALID_VERDICTS}
    for r in results:
        summary[r["verdict"]] = summary.get(r["verdict"], 0) + 1
    return {
        "checked_at": now_iso(),
        "results": results,
        "summary": summary,
    }


def _sync_endpoint_from_env():
    env_ep = os.environ.get("TM_MCP_ENDPOINT")
    if env_ep:
        tm_mcp.ENDPOINT = env_ep


def self_test():
    ok = True

    def check(cond, msg):
        nonlocal ok
        print(("PASS " if cond else "FAIL ") + msg)
        ok = ok and bool(cond)

    orig_call_tool = tm_mcp.call_tool
    orig_endpoint = tm_mcp.ENDPOINT
    calls = []

    def fake_call_tool(name, args, token_file=tm_mcp.READ_TOKEN_FILE, **kw):
        calls.append((name, dict(args), token_file))
        sel = args.get("thread_id") or args.get("counterpart_email") or args.get("counterpart_phone")
        if sel == "th-clear":
            return {
                "verdict": "clear",
                "coverage": {"status": "ok", "last_sent_sync_at": "2026-12-15T08:00:00Z", "sent_coverage_start": "2026-11-01T00:00:00Z", "reason": None},
                "matches": [{
                    "channel": "email",
                    "document_id": "doc-1",
                    "occurred_at": "2026-12-15T07:45:00Z",
                    "thread_id": "th-clear",
                    "subject": "Re: Confirm 4:30pm call " + ("x" * 150),
                    "match": "thread_link",
                    "confidence": "clear",
                    "reasons": ["in_reply_to_matched"],
                    "body": "SHOULD_BE_STRIPPED",
                }],
                "truncated": False,
            }
        if sel == "contact@example.com":
            return {
                "verdict": "unclear",
                "coverage": {"status": "ok", "last_sent_sync_at": "2026-12-15T08:00:00Z", "sent_coverage_start": "2026-11-01T00:00:00Z", "reason": None},
                "matches": [{
                    "channel": "email",
                    "document_id": "doc-2",
                    "occurred_at": "2026-12-15T07:50:00Z",
                    "thread_id": "th-other",
                    "subject": "Quick hello",
                    "match": "counterpart_only",
                    "confidence": "unclear",
                    "reasons": ["address_only_no_thread_link"],
                }],
                "truncated": False,
            }
        if sel == "+15550100123":
            return {
                "verdict": "none",
                "coverage": {"status": "ok", "last_sent_sync_at": "2026-12-15T08:00:00Z", "sent_coverage_start": "2026-11-01T00:00:00Z", "reason": None},
                "matches": [],
                "truncated": False,
            }
        if sel == "wa:chat-stale":
            return {
                "verdict": "unknown",
                "coverage": {"status": "degraded", "last_sent_sync_at": "2026-12-15T06:00:00Z", "sent_coverage_start": "2026-11-01T00:00:00Z", "reason": "last sent sync older than 30 min"},
                "matches": [],
                "truncated": False,
            }
        if sel == "th-missing":
            raise tm_mcp.McpError("schema", "rpc error: unknown tool 'sent_check'")
        if sel == "th-403":
            raise tm_mcp.McpError("auth", "HTTP 403 (auth failed; check token file)")
        if sel == "th-net":
            raise tm_mcp.McpError("network", "URLError: connection refused", retryable=True)
        if sel == "th-schema":
            raise tm_mcp.McpError("schema", "unexpected additional property 'foo'")
        raise AssertionError("unexpected selector in self-test: %r" % (sel,))

    try:
        tm_mcp.call_tool = fake_call_tool
        batch = [
            {"task_id": "TSK-206", "since": "2026-12-14T10:00:00Z", "thread_id": "th-clear", "inbound_message_id": "msg-1"},
            {"task_id": "TSK-207", "since": "2026-12-14T10:00:00Z", "counterpart_email": "contact@example.com"},
            {"task_id": "TSK-208", "since": "2026-12-14T10:00:00Z", "counterpart_phone": "+15550100123", "limit": 5},
            {"task_id": "TSK-209", "since": "2026-12-14T10:00:00Z", "thread_id": "wa:chat-stale"},
            {"task_id": "TSK-210", "since": "2026-12-14T10:00:00Z", "thread_id": "th-missing"},
            {"task_id": "TSK-211", "since": "2026-12-14T10:00:00Z", "thread_id": "th-403"},
            {"task_id": "TSK-212", "since": "2026-12-14T10:00:00Z", "thread_id": "th-net"},
            {"task_id": "TSK-213", "since": "2026-12-14T10:00:00Z", "thread_id": "th-schema"},
            # Bad input cases (must not call transport, must yield unknown)
            {"task_id": "TSK-BAD1", "since": "not-a-date", "thread_id": "th-clear"},
            {"task_id": "TSK-BAD2", "since": "2026-12-14T10:00:00Z"},
            {"task_id": "TSK-BAD3", "since": "2026-12-14T10:00:00Z", "counterpart_email": "a@b.com", "thread_id": "th-clear"},
            {"task_id": "TSK-BAD4", "since": "2026-12-14T10:00:00Z", "counterpart_phone": "5550100123"},
            {"task_id": "TSK-BAD5", "since": "2026-12-14T10:00:00Z", "thread_id": "th-clear", "limit": 99},
        ]
        out = run_checks(batch)
        by_id = {r["task_id"]: r for r in out["results"]}

        check(by_id["TSK-206"]["verdict"] == "clear" and by_id["TSK-206"]["error"] is None, "clear verdict passed through")
        m0 = by_id["TSK-206"]["matches"][0]
        check(len(m0["subject"]) == 120 and "body" not in m0, "match subject capped at 120 chars and body stripped")
        check(by_id["TSK-207"]["verdict"] == "unclear" and by_id["TSK-207"]["error"] is None, "unclear verdict passed through")
        check(by_id["TSK-208"]["verdict"] == "none" and by_id["TSK-208"]["error"] is None, "none verdict passed through")
        check(by_id["TSK-209"]["verdict"] == "unknown" and by_id["TSK-209"]["coverage"]["status"] == "degraded", "server unknown/degraded preserved")
        check(by_id["TSK-210"]["verdict"] == "unknown" and by_id["TSK-210"]["error"] == "tool_missing", "tool-missing => unknown + tool_missing")
        check(by_id["TSK-211"]["verdict"] == "unknown" and by_id["TSK-211"]["error"] == "auth_403", "HTTP 403 => unknown + auth_403")
        check(by_id["TSK-212"]["verdict"] == "unknown" and by_id["TSK-212"]["error"] == "network_error", "network error => unknown + network_error")
        check(by_id["TSK-213"]["verdict"] == "unknown" and by_id["TSK-213"]["error"] == "schema_error", "schema error => unknown + schema_error")
        check(by_id["TSK-BAD1"]["verdict"] == "unknown" and by_id["TSK-BAD1"]["error"] == "invalid_since", "bad since => unknown + invalid_since")
        check(by_id["TSK-BAD2"]["verdict"] == "unknown" and by_id["TSK-BAD2"]["error"] == "invalid_selector_count", "0 selectors => unknown + invalid_selector_count")
        check(by_id["TSK-BAD3"]["verdict"] == "unknown" and by_id["TSK-BAD3"]["error"] == "invalid_selector_count", "2 selectors => unknown + invalid_selector_count")
        check(by_id["TSK-BAD4"]["verdict"] == "unknown" and by_id["TSK-BAD4"]["error"] == "invalid_phone", "non-E.164 phone => unknown + invalid_phone")
        check(by_id["TSK-BAD5"]["verdict"] == "unknown" and by_id["TSK-BAD5"]["error"] == "invalid_limit", "limit > 10 => unknown + invalid_limit")
        check(out["summary"] == {"clear": 1, "unclear": 1, "none": 1, "unknown": 10}, "summary counts exact (got %s)" % out["summary"])
        check(len(calls) == 8, "transport called only for the 8 valid items (got %d)" % len(calls))
        check(all(c[0] == "sent_check" and c[2] == tm_mcp.READ_TOKEN_FILE and "task_id" not in c[1] for c in calls), "uses sent_check tool, READ_TOKEN_FILE, and strips task_id from MCP args")

        # Per-run cap test
        capped = run_checks([{"task_id": "TSK-%03d" % i, "since": "2026-12-14T10:00:00Z", "thread_id": "th-clear"} for i in range(4)], max_checks=2)
        check(
            [r["verdict"] for r in capped["results"]] == ["clear", "clear", "unknown", "unknown"]
            and capped["results"][2]["error"] == "cap_exceeded",
            "per-run cap fails closed with cap_exceeded for overflow items",
        )

        # CLI single-check and usage-error checks
        import io
        from contextlib import redirect_stdout

        buf = io.StringIO()
        with redirect_stdout(buf):
            rc = main(["--task-id", "TSK-206", "--since", "2026-12-14T10:00:00Z", "--thread-id", "th-clear"])
        single = json.loads(buf.getvalue())
        check(rc == 0 and single["summary"]["clear"] == 1 and single["results"][0]["task_id"] == "TSK-206", "single-check flags CLI works and exits 0")

        buf2 = io.StringIO()
        with redirect_stdout(buf2):
            rc2 = main([])
        check(rc2 == 2, "no arguments => exit 2 (usage error)")

        # TM_MCP_ENDPOINT override check
        os.environ["TM_MCP_ENDPOINT"] = "https://example.invalid/mcp"
        _sync_endpoint_from_env()
        check(tm_mcp.ENDPOINT == "https://example.invalid/mcp", "TM_MCP_ENDPOINT env override honoured")
        os.environ.pop("TM_MCP_ENDPOINT", None)

        # No token strings in output
        dumped = json.dumps(out)
        check("mcp-token" not in dumped and "Bearer" not in dumped, "no token material in output")
    finally:
        tm_mcp.call_tool = orig_call_tool
        tm_mcp.ENDPOINT = orig_endpoint
        os.environ.pop("TM_MCP_ENDPOINT", None)

    ok = self_test_since() and ok
    print("sent_check self-test: " + ("OK" if ok else "FAILED"))
    return 0 if ok else 1


def self_test_since():
    """Verify since = request arrival time; unknown, never midnight."""
    ok = True

    def check(cond, msg):
        nonlocal ok
        print(("PASS " if cond else "FAIL ") + msg)
        ok = ok and bool(cond)

    orig = tm_mcp.call_tool
    calls = []
    docs = {"req-1557": {"occurred_at": "2026-12-15T15:57:33Z", "thread_id": "wa:chat211"},
            "old-doc": {"occurred_at": "2026-09-01T10:00:00Z", "thread_id": "wa:old"}}

    def fake(name, args, token_file=None, **kw):
        calls.append((name, dict(args)))
        if name == "get_document":
            if args["id"] in docs:
                return {"document": dict(docs[args["id"]], id=args["id"])}
            raise tm_mcp.McpError("tool", "document not found")
        return {"verdict": "none", "coverage": {"status": "ok"}, "matches": [], "truncated": False}
    try:
        tm_mcp.call_tool = fake
        now = datetime(2026, 12, 16, 8, 0, tzinfo=timezone.utc)
        it, b, e = resolve_since({"task_id": "TSK-211", "since": "auto", "source_id": "WA:chat211/req-1557"}, now)
        check(e is None and it["since"] == "2026-12-15T15:57:33Z" and b == "source_document" and it["thread_id"] == "wa:chat211",
              "auto since from WA source document (uses message occurred_at, not midnight)")
        it, b, e = resolve_since({"task_id": "TSK-211", "since": "2026-12-15T00:00:00Z", "source_id": "WA:chat211/req-1557", "thread_id": "wa:chat211"}, now)
        check(e is None and it["since"] == "2026-12-15T15:57:33Z" and b == "source_document", "explicit midnight replaced by the request time")
        it, b, e = resolve_since({"task_id": "TSK-X", "since": "2026-12-15T00:00:00Z", "thread_id": "wa:x"}, now)
        check(e == "since_midnight_unverified", "midnight with no source message -> unknown (since_midnight_unverified)")
        it, b, e = resolve_since({"task_id": "TSK-X", "since": "2026-12-15", "thread_id": "wa:x"}, now)
        check(e == "since_midnight_unverified", "date-only since with no source -> unknown")
        it, b, e = resolve_since({"task_id": "TSK-X", "since": "2026-12-15T00:00:00Z", "since_confirmed": True, "thread_id": "wa:x"}, now)
        check(e is None and b == "explicit", "since_confirmed keeps a real midnight")
        it, b, e = resolve_since({"task_id": "TSK-X", "thread_id": "th-1"}, now)
        check(e == "since_unknown", "no since and no source -> since_unknown")
        it, b, e = resolve_since({"task_id": "TSK-X", "since": "auto", "source_id": "Gmail:th-1", "thread_id": "th-1"}, now)
        check(e == "since_unknown", "Gmail thread source with no inbound_message_id -> since_unknown")
        it, b, e = resolve_since({"task_id": "TSK-X", "since": "auto", "source_id": "WA:c/missing-doc"}, now)
        check(e == "since_unknown", "source document not found -> since_unknown")
        it, b, e = resolve_since({"task_id": "TSK-195", "since": "2026-12-13T10:00:00Z", "thread_id": "th-1"}, now)
        check(e is None and b == "explicit" and it["since"] == "2026-12-13T10:00:00Z", "explicit non-midnight since kept")
        it, b, e = resolve_since({"task_id": "TSK-X", "since": "auto", "source_id": "WA:old/old-doc"}, now)
        check(e is None and b == "source_document+clamped_45d", "older than 45 days clamped")
        calls.clear()
        r = check_one({"task_id": "TSK-X", "since": "2026-12-15T00:00:00Z", "thread_id": "wa:x"})
        check(r["verdict"] == "unknown" and r["error"] == "since_midnight_unverified" and not any(c[0] == "sent_check" for c in calls),
              "check_one fails closed without calling sent_check")
        r = check_one({"task_id": "TSK-211", "since": "auto", "source_id": "WA:chat211/req-1557"})
        sc = [c for c in calls if c[0] == "sent_check"]
        check(r["since_used"] == "2026-12-15T15:57:33Z" and sc and sc[-1][1]["since"] == "2026-12-15T15:57:33Z" and "source_id" not in sc[-1][1],
              "check_one sends the resolved since; source_id not sent to the server")
        r = check_one({"task_id": "TSK-BAD1", "since": "not-a-date", "thread_id": "th"})
        check(r["error"] == "invalid_since", "garbage since still invalid_since")
    finally:
        tm_mcp.call_tool = orig
    return ok


def main(argv=None):
    ap = argparse.ArgumentParser(description="Check sent email and outgoing WhatsApp via context-layer MCP sent_check (data only).")
    ap.add_argument("--input", dest="input_path", help="JSON file of check objects, or '-' for stdin")
    ap.add_argument("--task-id", help="single check: Task ID (e.g. TSK-206)")
    ap.add_argument("--since", help="single check: RFC3339 lower bound (not older than 45 days)")
    ap.add_argument("--counterpart-email", help="single check: counterpart email address")
    ap.add_argument("--counterpart-phone", help="single check: counterpart E.164 phone number")
    ap.add_argument("--thread-id", help="single check: email thread id or WhatsApp 'wa:<token>'")
    ap.add_argument("--inbound-message-id", help="single check: optional inbound message id")
    ap.add_argument("--until", help="single check: optional RFC3339 upper bound")
    ap.add_argument("--source-id", help="single check: row Source ID (WA:<chat>/<doc>) to resolve the request time when --since is auto")
    ap.add_argument("--limit", type=int, help="single check: optional match limit (1..10)")
    ap.add_argument("--max-checks", type=int, default=MAX_CHECKS, help="max checks per run (default %d, hard cap %d)" % (MAX_CHECKS, MAX_CHECKS))
    ap.add_argument("--config", help="optional path to config.json")
    ap.add_argument("--self-test", action="store_true", help="run offline self-test")
    a = ap.parse_args(argv)
    if a.config:
        global _LOCAL_TZ
        s = tm_mcp.resolve_settings(a.config)
        tm_mcp.ENDPOINT = s["endpoint"]
        tm_mcp.READ_TOKEN_FILE = s["read_token_file"]
        try:
            from zoneinfo import ZoneInfo
            _LOCAL_TZ = ZoneInfo(s["timezone"])
        except Exception:
            _LOCAL_TZ = None

    if a.self_test:
        return self_test()

    if a.max_checks < 1:
        print(json.dumps({"error": "--max-checks must be >= 1"}))
        return 2

    single_flags = any(
        x is not None
        for x in (a.task_id, a.since, a.counterpart_email, a.counterpart_phone, a.thread_id, a.inbound_message_id, a.until, a.limit, a.source_id)
    )
    if a.input_path and single_flags:
        print(json.dumps({"error": "pass either --input FILE|- or single-check flags, not both"}))
        return 2
    if not a.input_path and not single_flags:
        print(json.dumps({"error": "pass --input FILE|- or single-check flags (--since and one counterpart selector)"}))
        return 2

    if a.input_path:
        try:
            raw = sys.stdin.read() if a.input_path == "-" else open(a.input_path).read()
            items = json.loads(raw)
        except (OSError, ValueError) as e:
            print(json.dumps({"error": "cannot read --input: %s" % e}))
            return 2
        if not isinstance(items, list):
            print(json.dumps({"error": "--input JSON must be a list of check objects"}))
            return 2
    else:
        if not a.since and not (a.source_id or a.inbound_message_id):
            print(json.dumps({"error": "single check requires --since (or --since auto with --source-id / --inbound-message-id)"}))
            return 2
        item = {"task_id": a.task_id or "", "since": a.since or "auto"}
        if a.source_id is not None:
            item["source_id"] = a.source_id
        if a.counterpart_email is not None:
            item["counterpart_email"] = a.counterpart_email
        if a.counterpart_phone is not None:
            item["counterpart_phone"] = a.counterpart_phone
        if a.thread_id is not None:
            item["thread_id"] = a.thread_id
        if a.inbound_message_id is not None:
            item["inbound_message_id"] = a.inbound_message_id
        if a.until is not None:
            item["until"] = a.until
        if a.limit is not None:
            item["limit"] = a.limit
        items = [item]

    _sync_endpoint_from_env()
    out = run_checks(items, max_checks=a.max_checks)
    print(json.dumps(out, ensure_ascii=False))
    return 0


if __name__ == "__main__":
    sys.exit(main())
