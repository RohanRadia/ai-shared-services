#!/usr/bin/env python3
"""probe_tools.py - refresh TOOLS.md: tools/list with each configured token (read, drafter).

Never prints tokens. Writes TOOLS.md (tool names, args, required fields, date).
Run only when TOOLS.md is missing/stale or a call fails with a schema error:  python3 probe_tools.py
Flags: --self-test (offline fixture of the renderer), --out PATH, --config PATH
"""
import sys, os, json, argparse, time
from datetime import datetime, timezone
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import tm_mcp

HERE = os.path.dirname(os.path.abspath(__file__))


def list_tools(token_file):
    try:
        res = tm_mcp.rpc("tools/list", {}, token_file=token_file)
        return res.get("tools") or [], None
    except Exception as e:
        return [], "%s: %s" % (type(e).__name__, str(e)[:120])


def fmt_args(schema):
    props = (schema or {}).get("properties") or {}
    req = set((schema or {}).get("required") or [])
    rows = []
    for k, v in props.items():
        t = v.get("type", "any")
        if isinstance(t, list): t = "|".join(t)
        if "enum" in v: t += " enum(%s)" % ",".join(map(str, v["enum"]))
        rows.append("%s%s: %s" % (k, " (required)" if k in req else "", t))
    extra = " [additionalProperties:false]" if (schema or {}).get("additionalProperties") is False else ""
    return rows, extra


def render(sections, date, endpoint=None):
    ep = endpoint or tm_mcp.ENDPOINT
    out = ["# Context-layer tool schemas (MCP tools/list)", "",
           "Probed: %s (UTC). Endpoint: %s" % (date, ep), "",
           "This note replaces repeated tools/list probes. **If a call fails with a schema/argument error, or a tool is missing, refresh it:** run `python3 probe_tools.py` (tokens are never printed). Review monthly with the helper-scripts audit.", ""]
    for title, tools, err in sections:
        out.append("## %s" % title); out.append("")
        if err:
            out.append("PROBE FAILED: %s" % err); out.append(""); continue
        for t in sorted(tools, key=lambda x: x.get("name", "")):
            rows, extra = fmt_args(t.get("inputSchema"))
            desc = (t.get("description") or "").strip().replace("\n", " ")
            out.append("- **%s**%s" % (t.get("name"), extra))
            if desc: out.append("  - %s" % desc[:220])
            out.append("  - args: %s" % ("; ".join(rows) if rows else "(none)"))
        out.append("")
    return "\n".join(out)


def self_test():
    fx = [{"name": "get_thread", "description": "Fetch a thread", "inputSchema": {"type": "object", "properties": {"thread_id": {"type": "string"}, "limit": {"type": "integer"}}, "required": ["thread_id"], "additionalProperties": False}}]
    md = render([("Fixture (read)", fx, None), ("Fixture (failed)", [], "HTTPError: 403")], "2000-01-01T00:00:00Z", endpoint="https://context-mcp-example.run.app/mcp")
    assert "thread_id (required): string" in md and "limit: integer" in md and "additionalProperties:false" in md
    assert "PROBE FAILED: HTTPError: 403" in md
    assert "Bearer" not in md
    print("probe_tools self-test: OK"); return 0


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--self-test", action="store_true")
    ap.add_argument("--out", default=os.path.normpath(os.path.join(HERE, "..", "playbooks", "TOOLS.md")))
    ap.add_argument("--config", help="optional path to config.json")
    a = ap.parse_args()
    if a.self_test: return self_test()
    if a.config:
        s = tm_mcp.resolve_settings(a.config)
        tm_mcp.ENDPOINT = s["endpoint"]
        tm_mcp.READ_TOKEN_FILE = s["read_token_file"]
        tm_mcp.DRAFTER_TOKEN_FILE = s["drafter_token_file"]
    t0 = time.time()
    secs = []
    for title, path in (("Read token (search, get_document, get_thread, list_recent, changes_since, source_health, task tools)", tm_mcp.READ_TOKEN_FILE),
                        ("Drafter token (send flow: draft_email, draft_whatsapp_message, get_draft, approve_with_owner_words, cancel_draft, list_drafts)", tm_mcp.DRAFTER_TOKEN_FILE)):
        tools, err = list_tools(path); secs.append((title, tools, err))
    md = render(secs, datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"))
    with open(a.out, "w") as f: f.write(md + "\n")
    print(json.dumps({"written": a.out, "read_tools": len(secs[0][1]), "drafter_tools": len(secs[1][1]), "errors": [s[2] for s in secs if s[2]], "elapsed_s": round(time.time() - t0, 2)}))
    return 0 if all(not s[2] for s in secs) else 1


if __name__ == "__main__":
    sys.exit(main())
