#!/usr/bin/env python3
"""Send one email through the personal context layer in a single command.

Flow: connect -> draft_email -> get_draft (verify render == payload) ->
approve_with_owner_words -> poll get_draft until sent/failed (dispatched on the next dispatcher poll).

Exit codes: 0 ok (sent, or approved with --no-wait); 2 usage/payload error;
3 server refusal; 4 render mismatch; 5 timeout after one retry; 6 not sent
within 4 minutes; 7 ended in failed/cancelled/expired/unknown.
"""
import argparse, datetime as dt, json, os, re, sys, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from context_mcp import Client, Timeout, MCPError

POLL_EVERY = 10
POLL_LIMIT = 240
TERMINAL_BAD = {"failed", "cancelled", "expired", "unknown"}


def now_iso():
    return dt.datetime.now(dt.timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")


def die(code, error, **extra):
    out = {"ok": False, "error": error}
    out.update(extra)
    print(json.dumps(out, ensure_ascii=False))
    sys.exit(code)


def addrs(v, field):
    if v is None:
        return []
    if isinstance(v, str):
        v = [v]
    if not isinstance(v, list):
        die(2, "bad_payload", detail="%s must be a string or list" % field)
    out = []
    for a in v:
        if isinstance(a, dict):
            a = a.get("address")
        if not isinstance(a, str) or not a.strip() or "@" not in a:
            die(2, "bad_payload", detail="%s has an invalid address" % field)
        out.append(a.strip())
    return out


def load_payload(path):
    try:
        p = json.load(open(path, encoding="utf-8"))
    except Exception as e:
        die(2, "bad_payload", detail=str(e))
    mode = p.get("mode", "new")
    if mode != "new":
        die(2, "unsupported_mode", detail="only mode 'new' is supported by this command")
    to = addrs(p.get("to"), "to")
    cc = addrs(p.get("cc"), "cc")
    if not to:
        die(2, "bad_payload", detail="at least one 'to' address is required")
    if p.get("bcc"):
        die(2, "bad_payload", detail="bcc is refused by the server")
    body = p.get("body", p.get("body_text"))
    if not isinstance(body, str) or not body:
        die(2, "bad_payload", detail="'body' (or 'body_text') is required")
    subject = p.get("subject", "")
    key = p.get("idempotency_key")
    if not key or not (8 <= len(key) <= 64):
        die(2, "bad_payload", detail="idempotency_key of 8 to 64 characters is required")
    args = {"mode": "new", "to": [{"address": a} for a in to], "subject": subject,
            "body_text": body, "idempotency_key": key}
    if cc:
        args["cc"] = [{"address": a} for a in cc]
    return p, args, {"from": p.get("from"), "to": to, "cc": cc, "subject": subject, "body": body}


def expected_preview(want, actual_from):
    s = "EMAIL (new)\n"
    s += "From: %s\n" % actual_from
    s += "To: %s\n" % ", ".join(want["to"])
    if want["cc"]:
        s += "Cc: %s\n" % ", ".join(want["cc"])
    s += "Subject: %s\n" % want["subject"]
    s += "\n" + want["body"]
    if not s.endswith("\n"):
        s += "\n"
    return s


def parse_position(v):
    m = re.fullmatch(r"\s*(?:\[?p?t)?(\d+)u?\]?\s*", str(v))
    if not m or int(m.group(1)) <= 0:
        die(2, "bad_position", detail="chat position must look like 598, t598 or pt598u")
    return int(m.group(1))


class Runner:
    def __init__(self, timings):
        self.c = Client()
        self.t = timings
        self.retried = []

    def step(self, label, fn, *a, **kw):
        """Run fn; on a timeout retry exactly once."""
        t0 = time.monotonic()
        try:
            for attempt in (1, 2):
                try:
                    return fn(*a, **kw)
                except Timeout as e:
                    if attempt == 2:
                        die(5, "timeout", step=label, detail=str(e), retried=self.retried)
                    self.retried.append(label)
                    print("timeout in %s, retrying once" % label, file=sys.stderr)
        finally:
            self.t[label + "_s"] = round(time.monotonic() - t0, 3)


def main():
    ap = argparse.ArgumentParser(description="Send one email via the personal context layer.")
    ap.add_argument("payload", help="JSON payload file: from, to, cc, subject, body, idempotency_key")
    ap.add_argument("--words", required=True, help="Owner's exact approval words")
    ap.add_argument("--words-at", required=True, help="RFC3339 time the owner gave approval, e.g. 2026-01-15T10:55:00Z")
    ap.add_argument("--position", required=True, help="chat turn of the owner's approval (e.g. 598, t598 or pt598u)")
    ap.add_argument("--no-wait", action="store_true", help="return right after approval; dispatched on the next dispatcher poll")
    ap.add_argument("--timings", help="write per-step timings (seconds) to this JSON file")
    a = ap.parse_args()

    pos = parse_position(a.position)
    if not a.words.strip() or len(a.words) > 500:
        die(2, "bad_words", detail="owner words must be 1 to 500 characters")
    try:
        dt.datetime.fromisoformat(a.words_at.replace("Z", "+00:00"))
    except Exception:
        die(2, "bad_words_at", detail="words_at must be RFC3339 with a timezone")
    _, args, want = load_payload(a.payload)

    T = {}
    t_all = time.monotonic()
    R = Runner(T)
    try:
        R.step("connect", R.c.connect)

        # 1. draft
        st, d, err = R.step("draft_email", R.c.call, "draft_email", args, 90)
        if err or not isinstance(d, dict) or not d.get("draft_id"):
            die(3, "draft_refused", http_status=st, detail=d)
        draft_id = d["draft_id"]
        summary = {"draft_id": draft_id, "class": d.get("risk_class"), "warnings": d.get("warnings", []),
                   "hold_until": None, "state": d.get("state"), "sent_at": None}

        # 2. get_draft and verify the render matches the payload exactly
        st, g, err = R.step("get_draft", R.c.call, "get_draft", {"draft_id": draft_id})
        if err or not isinstance(g, dict) or "preview" not in g:
            die(3, "get_draft_failed", draft_id=draft_id, http_status=st, detail=g)
        prev = g["preview"]
        m = re.search(r"^From: (.*)$", prev, re.M)
        actual_from = m.group(1) if m else ""
        problems = []
        if want["from"] and want["from"].strip().lower() != actual_from.strip().lower():
            problems.append("from differs: payload %s, render %s" % (want["from"], actual_from))
        exp = expected_preview(want, actual_from)
        if prev != exp:
            problems.append("preview differs from payload")
        if d.get("content_sha256") and g.get("content_sha256") != d.get("content_sha256"):
            problems.append("content hash changed between draft and get_draft")
        if problems:
            die(4, "render_mismatch", draft_id=draft_id, problems=problems, expected=exp, rendered=prev,
                note="not approved; draft left unsent")
        full_hash = g["content_sha256"]
        summary["state"] = g.get("state")

        # If an idempotent replay returned an already-approved/sent draft, don't re-approve.
        if g.get("state") == "draft":
            approve_args = {"draft_id": draft_id, "content_hash": full_hash, "words_at": a.words_at,
                            "verified_by": {"ash_position": pos, "timestamp": now_iso(),
                                            "exact_words": a.words}}
            st, ap_r, err = R.step("approve", R.c.call, "approve_with_owner_words", approve_args)
            if err or not isinstance(ap_r, dict) or not ap_r.get("ok"):
                die(3, "approve_refused", draft_id=draft_id, http_status=st, detail=ap_r)
            summary.update({"hold_until": ap_r.get("hold_until"), "class": ap_r.get("risk_class", summary["class"]),
                            "warnings": ap_r.get("warnings", summary["warnings"]), "state": "approved",
                            "recipients": ap_r.get("recipients")})
        elif g.get("state") in ("approved", "sending"):
            summary["note"] = "draft was already approved (idempotent replay); waiting for send"
        elif g.get("state") == "sent":
            summary.update({"ok": True, "sent_at": g.get("sent_at"), "note": "already sent (idempotent replay)"})
            finish(summary, T, t_all, a.timings)
            return
        else:
            die(7, "draft_not_approvable", **dict(summary, state=g.get("state")))

        if a.no_wait:
            summary["ok"] = True
            summary["note"] = summary.get("note", "approved; dispatched on the next dispatcher poll (no hold). Check with status.sh " + draft_id)
            finish(summary, T, t_all, a.timings)
            return

        # 4. poll
        t_hold = time.monotonic()
        deadline = t_hold + POLL_LIMIT
        polls = 0
        while True:
            time.sleep(min(POLL_EVERY, max(0, deadline - time.monotonic())))
            polls += 1
            try:
                st, g, err = R.c.call("get_draft", {"draft_id": draft_id})
            except Timeout:
                st, g, err = 0, {}, True  # transient; keep polling until the limit
            state = g.get("state") if isinstance(g, dict) else None
            if state:
                summary["state"] = state
            if state == "sent":
                summary.update({"ok": True, "sent_at": g.get("sent_at")})
                break
            if state in TERMINAL_BAD:
                T["hold_and_poll_s"] = round(time.monotonic() - t_hold, 3)
                die(7, "send_" + state, **dict(summary, result_code=g.get("result_code")))
            if time.monotonic() >= deadline:
                T["hold_and_poll_s"] = round(time.monotonic() - t_hold, 3)
                T["polls"] = polls
                die(6, "not_sent_within_4_minutes", **summary)
        T["hold_and_poll_s"] = round(time.monotonic() - t_hold, 3)
        T["polls"] = polls
        finish(summary, T, t_all, a.timings)
    except MCPError as e:
        die(3, "mcp_error", detail=str(e))


def finish(summary, T, t_all, timings_path):
    T["total_s"] = round(time.monotonic() - t_all, 3)
    if timings_path:
        json.dump(T, open(timings_path, "w"), indent=1)
    print(json.dumps(summary, ensure_ascii=False))
    print("timings: " + json.dumps(T), file=sys.stderr)


if __name__ == "__main__":
    main()
