#!/usr/bin/env python3
"""recheck.py - mid-run re-check of the context-layer change feed. DATA ONLY.

Normally called through the gate wrapper:
    bash delta_gate.sh --recheck --cursor N [--fetch] [--tail N ...]
or directly:
    python3 recheck.py --cursor N

--cursor is REQUIRED and must be a positive integer: it is never defaulted and 0 is rejected
(cursor 0 means "from the beginning of history" and must never be used on a normal run).
Use the cursor you hold in this run (Run State last_changes_cursor, or the next_cursor of your last fetch).

Read-only: it never touches gate_state.json or the Run State cursor.

Output JSON: {"mode":"recheck","changed":bool,"from_cursor":N,"tip":M,"count":K,"truncated":bool,"by_source":{},
              "items":[{ID,Source,Entity,EntityID,Op,Summary,CreatedAt}], "elapsed_s":x}
  tip = the next_cursor after the items this recheck returned (equal to from_cursor when nothing is new).
        A run rechecks at most once and stores tip only if it handled every returned item; see delta.md Step 0.
  --fetch adds "details": the fetch_changes.py result for the new items (same --tail/--max-chars options).
Exit: 0 nothing new, 10 new changes (or could not check: "unknown": true, fail open), 2 usage error.
If a call fails with a schema error, refresh TOOLS.md: python3 probe_tools.py
"""
import argparse, json, os, sys, time
from datetime import datetime, timezone

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import tm_mcp

PAGE = 200


def now_iso():
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def parse_cursor(v):
    """Strict: positive int only. Returns int or raises ValueError."""
    if v is None:
        raise ValueError("--cursor is required (never defaults to 0)")
    try:
        n = int(str(v).strip())
    except ValueError:
        raise ValueError("--cursor must be an integer, got %r" % (v,))
    if n <= 0:
        raise ValueError("--cursor must be > 0 (0 replays all history); use the cursor of your last run")
    return n


def recheck(cursor, limit=PAGE, max_pages=5):
    cur, items, truncated, tip = cursor, [], False, cursor
    for page in range(max_pages):
        res = tm_mcp.call_tool("changes_since", {"cursor": cur, "limit": limit})
        ch = res.get("changes") or []
        items += ch
        nc = int(res.get("next_cursor", cur))
        tip = nc
        if len(ch) < limit or nc == cur:
            break
        cur = nc
        if page == max_pages - 1:
            truncated = True
    by = {}
    for c in items:
        by[c.get("Source") or ""] = by.get(c.get("Source") or "", 0) + 1
    out = {"mode": "recheck", "changed": bool(items), "from_cursor": cursor, "tip": tip, "count": len(items),
           "truncated": truncated, "by_source": by,
           "items": [{k: c.get(k) for k in ("ID", "Source", "Entity", "EntityID", "Op", "Summary", "CreatedAt")} for c in items]}
    return out


def cursor_sanity(cursor, state_path=None):
    """Warn (never block) when the cursor is far from the gate's committed cursor. The server answers a
    cursor from the future with an empty result and next_cursor == cursor, which looks like 'nothing new'."""
    paths = [state_path] if state_path else [os.path.join(HERE, "gate_state.json")]
    for p in paths:
        try:
            with open(p) as f:
                ref = int((((json.load(f) or {}).get("sources") or {}).get("changes_feed") or {}).get("cursor"))
        except Exception:
            continue
        if abs(cursor - ref) > 2000:
            return "cursor %d is %d away from the gate's committed cursor %d; check it is the right one (a cursor from the future returns 'nothing new')" % (cursor, abs(cursor - ref), ref)
        return None
    return None


def self_test():
    ok = True
    def check(c, m):
        nonlocal ok
        print(("PASS " if c else "FAIL ") + m); ok = ok and c
    for bad in (None, "0", "-3", "abc", "", "1.5"):
        try:
            parse_cursor(bad); check(False, "cursor %r must be rejected" % (bad,))
        except ValueError:
            check(True, "cursor %r rejected" % (bad,))
    check(parse_cursor(" 106065 ") == 106065, "valid cursor parsed")
    feed = [{"ID": i, "Source": "whatsapp" if i % 2 else "email", "Entity": "document", "EntityID": "e%d" % i, "Op": "upsert", "Summary": "s%d" % i, "CreatedAt": "t"} for i in range(101, 111)]
    calls = []
    def fake(body):
        a = json.loads(body)["params"]["arguments"]; calls.append(a)
        c, lim = a["cursor"], a["limit"]
        ch = [x for x in feed if x["ID"] > c][:lim]
        nc = ch[-1]["ID"] if ch else c
        return json.dumps({"jsonrpc": "2.0", "id": 1, "result": {"content": [{"type": "text", "text": json.dumps({"changes": ch, "next_cursor": nc})}]}})
    tm_mcp._TEST_POST = fake; tm_mcp.SLEEP = lambda s: None
    r = recheck(105, limit=200)
    check(r["count"] == 5 and r["tip"] == 110 and r["changed"] and r["from_cursor"] == 105, "returns only changes after the cursor and the new tip")
    r = recheck(110)
    check(r["count"] == 0 and r["tip"] == 110 and not r["changed"], "nothing new: tip stays at cursor")
    r = recheck(100, limit=4, max_pages=2)
    check(r["count"] == 8 and r["truncated"] and r["tip"] == 108, "paging with page cap sets truncated and a resumable tip")
    r = recheck(100, limit=4, max_pages=5)
    check(r["count"] == 10 and not r["truncated"] and r["tip"] == 110, "paging completes across pages")
    import tempfile
    tf = tempfile.NamedTemporaryFile("w", suffix=".json", delete=False); json.dump({"sources": {"changes_feed": {"cursor": 1000}}}, tf); tf.close()
    check(cursor_sanity(100000, tf.name) is not None and cursor_sanity(1500, tf.name) is None and cursor_sanity(5, "/nonexistent.json") is None, "cursor far from the gate's committed cursor is warned about (never blocked)")
    os.unlink(tf.name)
    check(all(a["cursor"] > 0 for a in calls), "never called the server with cursor 0")
    tm_mcp._TEST_POST = None
    print("recheck self-test: " + ("OK" if ok else "FAILED"))
    return 0 if ok else 1


def main(argv=None):
    ap = argparse.ArgumentParser(description="Read-only re-check of the context-layer change feed from a given cursor.")
    ap.add_argument("--cursor"); ap.add_argument("--limit", type=int, default=PAGE); ap.add_argument("--max-pages", type=int, default=5)
    ap.add_argument("--fetch", action="store_true", help="also fetch details for the new items (fetch_changes.py)")
    ap.add_argument("--tail", type=int, default=5); ap.add_argument("--max-chars", type=int, default=1500); ap.add_argument("--tail-chars", type=int, default=400)
    ap.add_argument("--no-skip", action="store_true"); ap.add_argument("--workers", type=int, default=5); ap.add_argument("--self-test", action="store_true")
    ap.add_argument("--config", help="optional path to config.json")
    a = ap.parse_args(argv)
    if a.config:
        s = tm_mcp.resolve_settings(a.config)
        tm_mcp.ENDPOINT = s["endpoint"]
        tm_mcp.READ_TOKEN_FILE = s["read_token_file"]
    if a.self_test:
        return self_test()
    try:
        cursor = parse_cursor(a.cursor)
    except ValueError as e:
        print(json.dumps({"error": str(e)})); return 2
    t0 = time.time()
    try:
        out = recheck(cursor, a.limit, a.max_pages)
        w = cursor_sanity(cursor)
        if w:
            out["warning"] = w
    except Exception as e:
        print(json.dumps({"mode": "recheck", "changed": True, "unknown": True, "from_cursor": cursor, "tip": None,
                          "error": "%s: %s" % (type(e).__name__, str(e)[:160]),
                          "note": "could not check; fall back to changes_since by hand with this cursor"}))
        return 10
    if a.fetch and out["items"]:
        import fetch_changes
        fa = argparse.Namespace(tail=a.tail, max_chars=a.max_chars, tail_chars=a.tail_chars, no_skip=a.no_skip, retries=4, workers=a.workers)
        t1 = time.time(); timings = {}
        items = fetch_changes.fetch_items(out["items"], fa, timings=timings)
        det = fetch_changes.summarise(items, t1); det["timings"] = timings; det["items"] = items
        out["details"] = det
    out["checked_at"] = now_iso(); out["elapsed_s"] = round(time.time() - t0, 2)
    print(json.dumps(out, ensure_ascii=False))
    return 10 if out["changed"] else 0


if __name__ == "__main__":
    sys.exit(main())
