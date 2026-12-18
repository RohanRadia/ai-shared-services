#!/usr/bin/env python3
"""Cancel one context-layer email draft (works until the draft is dispatched:
before approval or while approved and not yet claimed).
After dispatch, cancel_draft returns already_dispatched.
cancel_draft takes {draft_id} only; the optional reason is printed locally, never sent."""
import json, os, sys
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from context_mcp import Client, Timeout, MCPError

ALREADY_DISPATCHED_STATES = {"sending", "sent", "unknown"}
ALREADY_DISPATCHED_MSG = "already dispatched: the message is being sent or has been sent and cannot be cancelled."


def _is_already_dispatched(res):
    if not isinstance(res, dict):
        return False
    err_val = res.get("error")
    if err_val == "already_dispatched" or res.get("code") == "already_dispatched" or res.get("error_code") == "already_dispatched":
        return True
    if isinstance(err_val, dict) and err_val.get("code") == "already_dispatched":
        return True
    return False

if len(sys.argv) not in (2, 3):
    print(json.dumps({"ok": False, "error": "usage: cancel.sh <draft_id> [reason]"})); sys.exit(2)
did = sys.argv[1]
reason = sys.argv[2] if len(sys.argv) == 3 else "cancelled by assistant on owner request"
c = Client()
try:
    for attempt in (1, 2):
        try:
            c.connect()
            st, r, err = c.call("cancel_draft", {"draft_id": did})
            st2, g, err2 = c.call("get_draft", {"draft_id": did})
            break
        except Timeout:
            if attempt == 2:
                print(json.dumps({"ok": False, "draft_id": did, "error": "timeout"})); sys.exit(5)
except MCPError as e:
    print(json.dumps({"ok": False, "draft_id": did, "error": str(e)})); sys.exit(3)
state = g.get("state") if isinstance(g, dict) else None
cancel_result = r if err else None
if state == "cancelled":
    result = "cancelled"
elif state in ALREADY_DISPATCHED_STATES or _is_already_dispatched(cancel_result) or _is_already_dispatched(r):
    result = "already_dispatched"
else:
    result = "not_cancelled"
out = {"ok": state == "cancelled", "result": result, "draft_id": did, "state": state,
       "sent_at": g.get("sent_at") if isinstance(g, dict) else None,
       "reason_local": reason, "cancel_result": cancel_result}
if result == "already_dispatched":
    out["message"] = ALREADY_DISPATCHED_MSG
print(json.dumps(out))
sys.exit(0 if state == "cancelled" else 7)
