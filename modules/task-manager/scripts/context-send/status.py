#!/usr/bin/env python3
"""Print the state of one context-layer draft as a short JSON summary."""
import json, os, sys, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from context_mcp import Client, Timeout, MCPError

if len(sys.argv) != 2:
    print(json.dumps({"ok": False, "error": "usage: status.sh <draft_id>"})); sys.exit(2)
did = sys.argv[1]
c = Client()
try:
    for attempt in (1, 2):
        try:
            c.connect()
            st, g, err = c.call("get_draft", {"draft_id": did})
            break
        except Timeout:
            if attempt == 2:
                print(json.dumps({"ok": False, "draft_id": did, "error": "timeout"})); sys.exit(5)
except MCPError as e:
    print(json.dumps({"ok": False, "draft_id": did, "error": str(e)})); sys.exit(3)
if err or not isinstance(g, dict) or "state" not in g:
    print(json.dumps({"ok": False, "draft_id": did, "error": "get_draft_failed", "http_status": st, "detail": g})); sys.exit(3)
print(json.dumps({"ok": g["state"] not in ("failed", "cancelled", "expired", "unknown"), "draft_id": did,
                  "class": g.get("risk_class"), "state": g.get("state"), "approved_at": g.get("approved_at"),
                  "sent_at": g.get("sent_at"), "result_code": g.get("result_code")}))
