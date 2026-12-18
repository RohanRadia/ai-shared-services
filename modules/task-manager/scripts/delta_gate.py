#!/usr/bin/env python3
"""delta_gate.py - cheap "has anything changed?" gate for the Task Manager delta check.

NO judgement or priority logic lives here. For each source the delta check reads it only
answers "has anything changed since the last committed run?", and fails open (exit 10) on
any error, timeout, or source it cannot check.

Check (default):  delta_gate.py [--sheet-modified <RFC3339 Drive modifiedTime of the sheet>]  (optional, information only)
  exit 0   stdout {"changed": false}         -> nothing new; end the routine, no AI work
  exit 10  stdout JSON with new items        -> run the AI pass on only those items
Commit (after the AI pass has finished writing):
  delta_gate.py --commit [--cursor N] [--sheet-modified T] [--next-due ISO|YYYY-MM-DD|none]
  exit 0 on success, 2 on usage/nothing to commit.
  --cursor N is required to move the feed cursor: without --cursor the committed feed cursor is
  left unchanged (the pending block from the last check is not promoted) and the output says so
  under "cursor_unchanged". Pass the cursor the run actually processed.

Wake sources: changes_feed (context layer changes_since: email/WhatsApp/calendar/contacts/transcripts),
source_health (status per source), due (chaser/recurring-template due cache that the AI pass writes
with --next-due; due within 2h, or cache missing/stale => changed). These fail open.
Sheet: sheet edits do not wake a run. A changed, missing or unreadable --sheet-modified is reported
under "info" only and never wakes the gate. The sheet stays an INPUT: every run that starts (and the
brief and nightly jobs) still reads the tracker to the last used row.
Sent email window: a woken run gets "sent_email_window.since" (the last commit time).
State: gate_state.json next to this script (and optional stateBackupDir from config.json / TM_STATE_BACKUP_DIR).
The canonical Run State cursor in the Google Sheet is never touched by this script.
"""
import argparse, json, os, sys, time, urllib.request, urllib.error
from datetime import datetime, timedelta, timezone

HERE = os.path.dirname(os.path.abspath(__file__))
if HERE not in sys.path:
    sys.path.insert(0, HERE)
import tm_mcp

try:
    from zoneinfo import ZoneInfo
    LOCAL_TZ = ZoneInfo(tm_mcp.TIMEZONE)
except Exception:  # fail open on due parsing, handled below
    LOCAL_TZ = None


def _state_paths(backup_dir=None):
    paths = [os.path.join(HERE, "gate_state.json")]
    bdir = backup_dir if backup_dir is not None else tm_mcp.STATE_BACKUP_DIR
    if bdir:
        paths.append(os.path.join(bdir, "gate_state.json"))
    return paths


STATE_PATHS = _state_paths()
TOKEN_FILE = tm_mcp.READ_TOKEN_FILE
ENDPOINT = os.environ.get("GATE_ENDPOINT_TEST") or tm_mcp.ENDPOINT
PAGE = 200
MAX_PAGES = 5
DUE_WINDOW = timedelta(hours=2)
DUE_CACHE_MAX_AGE = timedelta(hours=26)
HTTP_TIMEOUT = 10


def utcnow(): return datetime.now(timezone.utc)
def iso(dt): return dt.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def parse_ts(s):
    s = s.strip()
    if len(s) == 10 and s[4] == "-" and s[7] == "-":  # a bare date = start of that day in local timezone
        if LOCAL_TZ is None: raise ValueError("no zoneinfo for date-only value")
        return datetime.strptime(s, "%Y-%m-%d").replace(tzinfo=LOCAL_TZ).astimezone(timezone.utc)
    dt = datetime.fromisoformat(s.replace("Z", "+00:00"))
    if dt.tzinfo is None: raise ValueError("timestamp without zone: " + s)
    return dt.astimezone(timezone.utc)


# ---------- state ----------
def load_state():
    best, errs = None, []
    for p in STATE_PATHS:
        try:
            with open(p) as f: s = json.load(f)
            if best is None or s.get("updated_at", "") > best.get("updated_at", ""): best = s
        except FileNotFoundError: pass
        except Exception as e: errs.append("%s: %s" % (os.path.basename(os.path.dirname(p)), type(e).__name__))
    return best, errs


def save_state(s):
    s["updated_at"] = iso(utcnow())
    ok = 0
    for p in STATE_PATHS:
        try:
            os.makedirs(os.path.dirname(p), exist_ok=True)
            tmp = p + ".tmp"
            with open(tmp, "w") as f: json.dump(s, f, indent=1, sort_keys=True)
            os.replace(tmp, p); ok += 1
        except Exception as e:
            print("warn: state write failed for %s: %s" % (p, type(e).__name__), file=sys.stderr)
    if ok == 0: raise RuntimeError("could not write gate state anywhere")


# ---------- context layer ----------
_tok = None


def mcp(name, args):
    global _tok
    if _tok is None: _tok = open(TOKEN_FILE).read().strip()
    body = json.dumps({"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": name, "arguments": args}}).encode()
    last = None
    for attempt in range(2):
        try:
            req = urllib.request.Request(ENDPOINT, data=body, headers={"Content-Type": "application/json",
                "Accept": "application/json, text/event-stream", "Authorization": "Bearer " + _tok})
            raw = urllib.request.urlopen(req, timeout=HTTP_TIMEOUT).read().decode()
            if raw.lstrip().startswith(("event:", "data:")):
                raw = [l[5:].strip() for l in raw.splitlines() if l.startswith("data:")][-1]
            r = json.loads(raw)
            if "error" in r: raise RuntimeError("mcp error: " + str(r["error"])[:120])
            res = r["result"]
            if res.get("isError"): raise RuntimeError("tool error: " + str(res.get("content"))[:120])
            return json.loads(res["content"][0]["text"])
        except urllib.error.HTTPError as e:
            last = "HTTP %d" % e.code
            if e.code in (401, 403): break  # auth: retrying will not help
        except Exception as e:
            last = "%s: %s" % (type(e).__name__, str(e)[:100])
        time.sleep(1)
    raise RuntimeError(last)


def check_feed(state, out, unknown):
    prev = ((state or {}).get("sources") or {}).get("changes_feed", {}).get("cursor")
    if prev is None:
        unknown.append({"source": "changes_feed", "unknown": True, "error": "no committed cursor; seed with --commit --cursor <Run State last_changes_cursor>"})
        return None
    cur, items, truncated = int(prev), [], False
    try:
        for page in range(MAX_PAGES):
            res = mcp("changes_since", {"cursor": cur, "limit": PAGE})
            ch = res.get("changes") or []
            items += ch
            nc = int(res.get("next_cursor", cur))
            if len(ch) < PAGE or nc == cur:
                cur = nc; break
            cur = nc
            if page == MAX_PAGES - 1: truncated = True
    except Exception as e:
        unknown.append({"source": "changes_feed", "unknown": True, "error": str(e)})
        return None
    by = {}
    for c in items: by[c.get("Source")] = by.get(c.get("Source"), 0) + 1
    out["changes_feed"] = {"changed": bool(items), "from_cursor": int(prev), "next_cursor": cur, "count": len(items),
        "truncated": truncated, "by_source": by,
        "items": [{k: c.get(k) for k in ("ID", "Source", "Entity", "EntityID", "Op", "Summary", "CreatedAt")} for c in items]}
    return cur


def check_health(state, out, unknown):
    try:
        h = mcp("source_health", {})
        cur = {s["Source"]: {"status": s.get("Status"), "quarantined": s.get("Quarantined", 0)} for s in h["sources"]}
    except Exception as e:
        unknown.append({"source": "source_health", "unknown": True, "error": str(e)}); return None
    prev = ((state or {}).get("sources") or {}).get("source_health", {}).get("fingerprint")
    if prev is None:
        unknown.append({"source": "source_health", "unknown": True, "error": "no committed health fingerprint"})
        return cur
    changed = prev != cur
    bad = sorted(k for k, v in cur.items() if v["status"] != "ok" or v["quarantined"])
    out["source_health"] = {"changed": changed, "not_ok": bad, "previous": prev if changed else None, "current": cur if changed else None}
    return cur


def check_sheet(state, args, info):
    """Information only: never adds a wake reason or an unknown entry."""
    prev = ((state or {}).get("sources") or {}).get("sheet", {}).get("modified_time")
    if not args.sheet_modified:
        info["sheet"] = {"wakes": False, "supplied": False, "previous": prev}
        return None
    try: changed = None if prev is None else parse_ts(prev) != parse_ts(args.sheet_modified)
    except Exception as e:
        info["sheet"] = {"wakes": False, "supplied": True, "error": "bad modifiedTime: " + str(e)[:80]}; return None
    info["sheet"] = {"wakes": False, "supplied": True, "edited_since_commit": changed, "modified_time": args.sheet_modified, "previous": prev}
    return args.sheet_modified


def check_due(state, now, out, unknown):
    due = (state or {}).get("due")
    if not due or "set_at" not in due:
        unknown.append({"source": "due", "unknown": True, "error": "no due cache; AI pass must commit --next-due"}); return
    try:
        age = now - parse_ts(due["set_at"])
        if age > DUE_CACHE_MAX_AGE:
            unknown.append({"source": "due", "unknown": True, "error": "due cache stale (%dh old)" % (age.total_seconds() // 3600)}); return
        nd = due.get("next_due_at")
        if nd is None:
            out["due"] = {"due_soon": False, "next_due_at": None}; return
        nd_dt = parse_ts(nd)
        soon = nd_dt <= now + DUE_WINDOW
        out["due"] = {"due_soon": soon, "next_due_at": nd, "minutes_until": int((nd_dt - now).total_seconds() // 60)}
    except Exception as e:
        unknown.append({"source": "due", "unknown": True, "error": str(e)[:100]})


# ---------- modes ----------
def do_check(args):
    t0 = time.time()
    now = parse_ts(args.now) if args.now else utcnow()
    state, errs = load_state()
    unknown = [{"source": "state", "unknown": True, "error": "state file unreadable: " + e} for e in errs]
    if state is None and not errs:
        unknown.append({"source": "state", "unknown": True, "error": "no gate_state.json; first run needs --commit --cursor N --next-due X"})
    out, info = {}, {}
    cursor = check_feed(state, out, unknown)
    health = check_health(state, out, unknown)
    sheet_m = check_sheet(state, args, info)  # information only: never a wake reason
    check_due(state, now, out, unknown)
    reasons = [k for k, v in out.items() if v.get("changed") or v.get("due_soon")] + ["unknown:" + u["source"] for u in unknown]
    reasons = [r for r in reasons if r not in ("sheet", "unknown:sheet")]  # belt and braces
    if not reasons:
        if state is not None:
            state["last_gate_run"] = iso(utcnow()); state["last_result"] = "no_change"
            try: save_state(state)
            except Exception: pass
        print(json.dumps({"changed": False}))
        if args.verbose: print("elapsed_s=%.2f" % (time.time() - t0), file=sys.stderr)
        return 0
    state = state or {}
    state["pending"] = {"changes_feed_cursor": cursor, "source_health": health, "sheet_modified_time": sheet_m, "observed_at": iso(utcnow())}
    state["last_gate_run"] = iso(utcnow()); state["last_result"] = "changed"
    try: save_state(state)
    except Exception as e: unknown.append({"source": "state", "unknown": True, "error": "state write failed: " + str(e)[:80]})
    info["sent_email_window"] = {"since": (state or {}).get("last_commit"), "basis": "last committed run (gate_state last_commit)" if (state or {}).get("last_commit") else "unknown: no committed run; use Run State last_delta_scan_ts"}
    res = {"changed": True, "checked_at": iso(utcnow()), "reasons": reasons, "sources": out, "unknown": unknown, "info": info,
           "note": "Analyse these items; the sheet is still an input (read the tracker to the last used row). Then run: delta_gate.sh --commit --cursor N --next-due <earliest un-notified chaser/template due, or none>"}
    print(json.dumps(res, ensure_ascii=False))
    if args.verbose: print("elapsed_s=%.2f" % (time.time() - t0), file=sys.stderr)
    return 10


def do_commit(args):
    state, errs = load_state()
    state = state or {"version": 1, "sources": {}}
    src = state.setdefault("sources", {})
    pend = state.get("pending") or {}
    did = []
    # Never promote the pending cursor silently. Only an explicit --cursor moves the feed cursor,
    # so an omitted --cursor cannot commit a tip the run did not process.
    cur = args.cursor
    cursor_note = None
    if cur is None:
        cursor_note = ("no --cursor given: feed cursor left unchanged at %s (pending observation %s not promoted). "
                       "Re-run with --cursor <cursor this run processed> to move it."
                       % (((src.get("changes_feed") or {}).get("cursor")), pend.get("changes_feed_cursor")))
    if cur is not None:
        src["changes_feed"] = {"cursor": int(cur)}; did.append("cursor=%s" % cur)
    hl = pend.get("source_health")
    if hl is None:  # no check observation to promote (e.g. brief/nightly commit): observe now, best effort
        try:
            h = mcp("source_health", {})
            hl = {s["Source"]: {"status": s.get("Status"), "quarantined": s.get("Quarantined", 0)} for s in h["sources"]}
        except Exception as e:
            print("warn: could not observe health: " + str(e), file=sys.stderr)
    if hl is not None:
        src["source_health"] = {"fingerprint": hl}; did.append("health")
    sm = args.sheet_modified or pend.get("sheet_modified_time")
    if sm: src["sheet"] = {"modified_time": sm}; did.append("sheet")
    if args.next_due is not None:
        nd = None if args.next_due.lower() == "none" else args.next_due
        if nd is not None: parse_ts(nd)  # validate
        state["due"] = {"next_due_at": nd, "set_at": iso(utcnow())}; did.append("due=%s" % nd)
    if not did:
        if cursor_note and state.get("sources") is not None and (src.get("changes_feed") or {}).get("cursor") is not None:
            print(json.dumps({"committed": True, "set": [], "cursor_unchanged": cursor_note})); return 0
        out = {"committed": False, "error": "nothing to commit"}
        if cursor_note: out["cursor_unchanged"] = cursor_note
        print(json.dumps(out)); return 2
    state["pending"] = None; state["last_commit"] = iso(utcnow()); state["version"] = 1
    save_state(state)
    res = {"committed": True, "set": did}
    if cursor_note: res["cursor_unchanged"] = cursor_note
    print(json.dumps(res))
    return 0


def self_test():
    """Offline tests of the commit path. Uses a temp dir and a fake source_health."""
    import tempfile, io, contextlib, shutil
    global STATE_PATHS, mcp
    ok = True
    def check(c, m):
        nonlocal ok
        print(("PASS " if c else "FAIL ") + m); ok = ok and c
    tmp = tempfile.mkdtemp(prefix="gate_selftest_")
    live = list(STATE_PATHS)
    STATE_PATHS = [os.path.join(tmp, "gate_state.json"), os.path.join(tmp, "store", "gate_state.json")]
    def fake_mcp(name, a):
        return {"sources": [{"Source": "email", "Status": "ok", "Quarantined": 0}]}
    mcp = fake_mcp
    def fresh(pending=100636, committed=100503):
        st = {"version": 1, "sources": {"changes_feed": {"cursor": committed}},
              "pending": None if pending is None else {"changes_feed_cursor": pending, "source_health": None, "sheet_modified_time": None},
              "due": {"next_due_at": None, "set_at": iso(utcnow())}, "updated_at": iso(utcnow())}
        with open(STATE_PATHS[0], "w") as f: json.dump(st, f)
    def state():
        with open(STATE_PATHS[0]) as f: return json.load(f)
    def commit(*argv):
        ns = argparse.Namespace(commit=True, cursor=None, sheet_modified=None, next_due=None)
        it = iter(argv)
        for a in it:
            if a == "--cursor": ns.cursor = int(next(it))
            elif a == "--next-due": ns.next_due = next(it)
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf): rc = do_commit(ns)
        return rc, json.loads(buf.getvalue())
    fresh()
    rc, out = commit("--cursor", "100501", "--next-due", "none")
    check(rc == 0 and state()["sources"]["changes_feed"]["cursor"] == 100501 and "cursor_unchanged" not in out, "commit --cursor N sets the feed cursor to N")
    fresh()
    rc, out = commit("--next-due", "none")
    check(rc == 0 and state()["sources"]["changes_feed"]["cursor"] == 100503 and "cursor_unchanged" in out, "commit without --cursor leaves the feed cursor unchanged (pending not promoted)")
    check(state()["pending"] is None and any(x.startswith("due=") for x in out.get("set", [])), "commit without --cursor still commits due and clears pending")
    fresh()
    rc, out = commit()
    check(rc == 0 and state()["sources"]["changes_feed"]["cursor"] == 100503 and "cursor_unchanged" in out, "bare commit without --cursor does not promote pending")
    fresh(pending=None, committed=None)
    rc, out = commit("--next-due", "none")
    check(state()["sources"]["changes_feed"].get("cursor") is None, "no committed cursor and no --cursor: still unseeded (next check fails open)")
    fresh(pending=None, committed=None)
    rc, out = commit("--cursor", "100000", "--next-due", "none")
    check(rc == 0 and state()["sources"]["changes_feed"]["cursor"] == 100000, "seeding with --cursor still works")
    fresh()
    rc, out = commit("--cursor", "100503")
    check(rc == 0 and state()["sources"]["changes_feed"]["cursor"] == 100503, "committing the processed cursor equal to the committed one is fine")
    check(all(os.path.realpath(x) not in [os.path.realpath(y) for y in STATE_PATHS] for x in live), "self-test used temp state only")
    shutil.rmtree(tmp, ignore_errors=True)
    print("delta_gate self-test: " + ("OK" if ok else "FAILED"))
    return 0 if ok else 1


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--commit", action="store_true")
    ap.add_argument("--cursor", type=int)
    ap.add_argument("--sheet-modified")
    ap.add_argument("--next-due")
    ap.add_argument("--now", help="testing only: override current time (RFC3339)")
    ap.add_argument("--config", help="optional path to config.json")
    ap.add_argument("--verbose", action="store_true")
    ap.add_argument("--self-test", action="store_true", help="offline commit tests on a temp state; never touches live gate state")
    args = ap.parse_args()
    if args.config:
        global STATE_PATHS, TOKEN_FILE, ENDPOINT, LOCAL_TZ
        s = tm_mcp.resolve_settings(args.config)
        STATE_PATHS = _state_paths(s["state_backup_dir"])
        TOKEN_FILE = s["read_token_file"]
        ENDPOINT = os.environ.get("GATE_ENDPOINT_TEST") or s["endpoint"]
        try:
            from zoneinfo import ZoneInfo
            LOCAL_TZ = ZoneInfo(s["timezone"])
        except Exception:
            LOCAL_TZ = None
    if args.self_test:
        return self_test()
    try:
        return do_commit(args) if args.commit else do_check(args)
    except SystemExit: raise
    except BaseException as e:
        if args.commit:
            print(json.dumps({"committed": False, "error": "%s: %s" % (type(e).__name__, str(e)[:120])})); return 2
        print(json.dumps({"changed": True, "reasons": ["unknown:gate"], "unknown": [{"source": "gate", "unknown": True, "error": "%s: %s" % (type(e).__name__, str(e)[:120])}]}))
        return 10


if __name__ == "__main__":
    sys.exit(main())
