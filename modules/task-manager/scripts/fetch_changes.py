#!/usr/bin/env python3
"""fetch_changes.py - fetch details for context-layer change IDs / document IDs / thread IDs.

Replaces the one-off get_document / get_thread fetch scripts of the delta check, morning brief and
nightly job. DATA ONLY: no judgement, no priorities. The AI decides what the items mean.

USAGE
  fetch_changes.py ID [ID ...]            ids: document UUID, 'wa:<hex>' (WhatsApp thread), any other
                                           'a:b'/'x@y' style id (email/calendar thread), or doc:<id> / thread:<id>
  fetch_changes.py --json-file FILE|-     JSON from delta_gate.sh (sources.changes_feed.items), recheck.py
                                           (items), a raw changes_since result ({"changes": [...]}), a list of
                                           change objects, or a list of id strings
  fetch_changes.py --ids-file FILE        one id per line
OPTIONS
  --tail N          thread-tail messages to include per item (default 5; 0 = do not fetch threads)
  --max-chars N     truncate item text to N characters (default 1500)
  --tail-chars N    truncate each tail message to N characters (default 400)
  --no-skip         ignore skip_list.json (audit use)
  --out FILE        also write the JSON there        --jsonl  one JSON object per line instead of one document
  --retries N       attempts per call, exponential backoff (default 4)     --pace-ms N  pause after each call per worker (default 40)
  --workers N       parallel fetches (default 5; the server answers 429 under bursts, which the retry/backoff absorbs)
  --group-history   list each conversation's thread tail ONCE in a top-level "conversations" list and drop the repeated
                    "thread_tail" copy from each item. Every item stays,
                    in order, with its own text/text_len/text_truncated/sender/status/reason. Default output is unchanged.
  --merge-history FILE [FILE ...]
                    offline: combine saved fetch outputs of one run (first fetch + mid-run rechecks), in the order given, into one
                    grouped document. Items keep their order; an id seen again replaces its earlier copy in place. Conversation
                    histories are UNIONed (never replaced by the latest copy). No network.
  --self-test       offline fixtures, no network

OUTPUT (stdout): {"fetched_at","count","counts":{ok,missing,skipped,error},"timings":{...},"items":[ITEM,...]}
ITEM: id (the id asked for), entity_id, change_ids, source, kind, status (ok|missing|skipped|error), reason,
      title, summary, sender, is_from_me (true|false|null), is_from_me_basis (flag|sender_name_is_owner|named_sender|no_sender_metadata),
      sender_unknown, timestamp (occurred_at, UTC as sent), thread_id, thread_kind (whatsapp|email|calendar|other),
      text (truncated), text_len, text_truncated, empty, media_flags, is_newsletter, is_noreply,
      thread_total, thread_tail [{id,timestamp,sender,is_from_me,text,text_truncated,empty}]
GROUPED OUTPUT (--group-history / --merge-history): same document, plus "history_grouped": true and
  "conversations": [{"thread_id","thread_kind","title","thread_total","history":[tail messages, oldest first],"history_ids_in_order":[...],
                     "item_ids":[changed item ids in this conversation],"from_files":[...],"tail_errors":[...]}]
  Each item with a conversation gets "history_ref": <thread_id> and no longer carries "thread_tail". Items without a conversation
  (skipped, missing, error, non-document entities) are unchanged. Only the last --tail messages per fetch are in a history; if a short
  reply is not clear from them, fetch more of that conversation (fetch_changes.py <thread_id> --tail N).
EXIT: 0 done (check each item's status), 2 usage error, 3 at least one item has status=error (retry or fall back to the AI doing a manual fetch).

is_from_me: the context-layer server may omit an is_me flag. The owner's own WhatsApp messages and unknown senders can both arrive with no sender object, so
is_from_me is null for them. Do not guess: follow the rule that an unclear sender never creates or moves a task.

Arg names: get_document {id}, get_thread {thread_id}. If the server answers with a schema error the
alternate name ('id' <-> 'thread_id') is tried once and remembered for the run. Refresh TOOLS.md with probe_tools.py if calls fail with schema errors.
"""
import argparse, json, os, re, sys, time
from datetime import datetime, timezone

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import tm_mcp

UUID_RE = re.compile(r"^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$")
OWNER_NAMES = set(tm_mcp.OWNER_NAMES)
ARG_NAMES = {"get_document": ["id", "document_id"], "get_thread": ["thread_id", "id"]}
_working_arg = {}
_pace = 0.04


def now_iso():
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


# ---------------- skip list ----------------
def load_skip(path=None):
    candidates = [path] if path else [
        os.environ.get("TM_SKIP_LIST"),
        os.path.join(HERE, "skip_list.json"),
        os.path.join(os.path.dirname(HERE), "skip_list.json"),
        os.path.join(os.path.dirname(HERE), "playbooks", "skip_list.json"),
    ]
    for p in candidates:
        if not p:
            continue
        try:
            with open(p) as f:
                d = json.load(f)
            return {"title_substrings": list(d.get("title_substrings") or []), "thread_ids": dict(d.get("thread_ids") or {})}
        except (OSError, ValueError):
            continue
    return {"title_substrings": [], "thread_ids": {}}


def skip_reason(skip, title=None, thread_id=None):
    if thread_id and thread_id in skip["thread_ids"]:
        return "skip_list:thread:%s" % skip["thread_ids"][thread_id]
    for s in skip["title_substrings"]:
        if title and s in title:
            return "skip_list:title:%s" % s
    return None


# ---------------- tool calls ----------------
def call_named(tool, value, retries):
    """Call tool with its id argument, swapping to the alternate arg name once on a schema error."""
    names = list(ARG_NAMES[tool])
    if tool in _working_arg:
        names.remove(_working_arg[tool]); names.insert(0, _working_arg[tool])
    last = None
    for nm in names:
        try:
            out = tm_mcp.call_tool(tool, {nm: value}, retries=retries)
            _working_arg[tool] = nm
            return out
        except tm_mcp.McpError as e:
            last = e
            if e.kind != "schema":
                raise
    raise last


def pace():
    if _pace:
        time.sleep(_pace)


# ---------------- normalising ----------------
def sender_info(doc):
    """-> (sender_name, is_from_me, basis). Never guesses."""
    s = doc.get("sender")
    for holder in (s if isinstance(s, dict) else {}, doc):
        for k in ("is_me", "is_from_me", "from_me"):
            if isinstance(holder.get(k), bool):
                nm = name_of(s) if isinstance(s, dict) else (s if isinstance(s, str) else None)
                return nm, holder[k], "flag"
    if isinstance(s, dict):
        nm = name_of(s)
        if nm:
            return nm, (nm.strip().lower() in OWNER_NAMES), ("sender_name_is_owner" if nm.strip().lower() in OWNER_NAMES else "named_sender")
    elif isinstance(s, str) and s.strip():
        nm = s.strip()
        return nm, (nm.lower() in OWNER_NAMES), ("sender_name_is_owner" if nm.lower() in OWNER_NAMES else "named_sender")
    for k in ("from", "from_name", "sender_name"):
        if isinstance(doc.get(k), str) and doc[k].strip():
            nm = doc[k].strip()
            return nm, (nm.lower() in OWNER_NAMES), ("sender_name_is_owner" if nm.lower() in OWNER_NAMES else "named_sender")
    return None, None, "no_sender_metadata"


def name_of(s):
    for k in ("sender_name", "person_display_name", "push_name", "name", "display_name"):
        v = s.get(k)
        if isinstance(v, str) and v.strip():
            return v.strip()
    return None


def text_of(doc):
    for k in ("body", "text", "snippet"):
        v = doc.get(k)
        if isinstance(v, str) and v.strip():
            return v
    return ""


def clip(text, n):
    if n and len(text) > n:
        return text[:n] + "…[+%d chars]" % (len(text) - n), True
    return text, False


def media_flags(doc):
    out = []
    for k in ("has_media", "media", "media_type", "attachments", "is_media", "has_attachments"):
        v = doc.get(k)
        if v not in (None, False, "", [], {}):
            out.append(k)
    return out


def thread_kind(doc_or_id, source=None):
    tid = doc_or_id if isinstance(doc_or_id, str) else (doc_or_id.get("thread_id") or "")
    src = source or (doc_or_id.get("source") if isinstance(doc_or_id, dict) else None)
    if src in ("whatsapp", "calendar", "email"):
        return src
    if tid.startswith("wa:"):
        return "whatsapp"
    return "other"


def tail_item(d, tail_chars):
    nm, me, _ = sender_info(d)
    t, trunc = clip(text_of(d), tail_chars)
    return {"id": d.get("id"), "timestamp": d.get("occurred_at"), "sender": nm, "is_from_me": me, "text": t,
            "text_truncated": trunc, "empty": not t}


def build_item(doc, ask_id, change, a):
    nm, me, basis = sender_info(doc)
    txt = text_of(doc)
    t, trunc = clip(txt, a.max_chars)
    return {
        "id": ask_id, "entity_id": doc.get("id"), "change_ids": change.get("change_ids", []) if change else [],
        "source": doc.get("source"), "kind": doc.get("kind"), "status": "ok", "reason": None,
        "title": doc.get("title"), "summary": change.get("summary") if change else None,
        "sender": nm, "is_from_me": me, "is_from_me_basis": basis, "sender_unknown": nm is None,
        "timestamp": doc.get("occurred_at"), "thread_id": doc.get("thread_id"), "thread_kind": thread_kind(doc),
        "text": t, "text_len": len(txt), "text_truncated": trunc, "empty": not txt.strip(), "media_flags": media_flags(doc),
        "is_newsletter": doc.get("is_newsletter"), "is_noreply": doc.get("is_noreply"),
        "thread_total": None, "thread_tail": [],
    }


def stub(ask_id, status, reason, change=None, source=None, title=None):
    return {"id": ask_id, "entity_id": ask_id, "change_ids": (change or {}).get("change_ids", []), "source": source or (change or {}).get("source"),
            "kind": None, "status": status, "reason": reason, "title": title, "summary": (change or {}).get("summary"),
            "sender": None, "is_from_me": None, "is_from_me_basis": "no_sender_metadata", "sender_unknown": True,
            "timestamp": None, "thread_id": None, "thread_kind": None, "text": "", "text_len": 0, "text_truncated": False,
            "empty": True, "media_flags": [], "is_newsletter": None, "is_noreply": None, "thread_total": None, "thread_tail": []}


# ---------------- input resolution ----------------
def classify_id(s):
    s = s.strip()
    if s.startswith("doc:"):
        return "doc", s[4:]
    if s.startswith("thread:"):
        return "thread", s[7:]
    if UUID_RE.match(s):
        return "doc", s
    if s.isdigit():
        return "change_number", s
    return "thread", s


def changes_from_json(obj):
    """Accepts gate output, recheck output, changes_since result, list of changes or list of strings -> list of items."""
    if isinstance(obj, dict):
        if isinstance(obj.get("changes"), list):
            return obj["changes"]
        if isinstance(obj.get("items"), list):
            return obj["items"]
        try:
            return obj["sources"]["changes_feed"]["items"]
        except (KeyError, TypeError):
            pass
        if "documents" in obj and isinstance(obj["documents"], list):
            return [{"EntityID": d.get("id"), "Entity": "document", "Source": d.get("source"), "Summary": d.get("title")} for d in obj["documents"]]
        raise ValueError("unrecognised JSON shape (expected gate/recheck output, changes_since result or a list)")
    if isinstance(obj, list):
        return obj
    raise ValueError("unrecognised JSON shape")


def resolve_targets(raw_items):
    """-> ordered list of target dicts, de-duplicated by (kind, id); change items merge their change ids."""
    targets, index = [], {}
    for it in raw_items:
        if isinstance(it, str):
            kind, i = classify_id(it)
            t = {"kind": kind, "id": i, "change_ids": [], "summary": None, "source": None, "entity": None}
        elif isinstance(it, dict):
            ent = it.get("Entity", it.get("entity"))
            eid = it.get("EntityID", it.get("entity_id", it.get("id")))
            if eid is None:
                continue
            if ent in (None, "document", "doc"):
                kind, i = classify_id(str(eid))
                if kind == "change_number":
                    kind = "doc"
            else:
                kind, i = "nonfetch", str(eid)
            cid = it.get("ID", it.get("change_id"))
            t = {"kind": kind, "id": i, "change_ids": [cid] if cid is not None else [], "summary": it.get("Summary", it.get("summary")),
                 "source": it.get("Source", it.get("source")), "entity": ent}
        else:
            continue
        key = (t["kind"], t["id"])
        if key in index:
            m = index[key]
            m["change_ids"] += t["change_ids"]
            if t["summary"]:
                m["summary"] = t["summary"]
        else:
            index[key] = t; targets.append(t)
    return targets


# ---------------- core ----------------
def _fetch_doc(doc_id, retries):
    """-> ('ok', doc) | ('missing', reason) | ('error', reason). Runs in a worker thread."""
    try:
        doc = call_named("get_document", doc_id, retries); pace()
    except tm_mcp.McpError as e:
        if e.not_found:
            return "missing", "document not found (deleted or purged)"
        return "error", "%s: %s" % (e.kind, str(e)[:160])
    except Exception as e:
        return "error", "%s: %s" % (type(e).__name__, str(e)[:120])
    if isinstance(doc, dict) and isinstance(doc.get("document"), dict):
        doc = doc["document"]
    if not isinstance(doc, dict):
        return "error", "unexpected get_document payload: %s" % str(doc)[:80]
    return "ok", doc


def _fetch_thread(tid, retries):
    """-> ('ok', docs, secs) | ('error', reason, 0). Runs in a worker thread."""
    t0 = time.time()
    try:
        res = call_named("get_thread", tid, retries); pace()
    except tm_mcp.McpError as e:
        return "error", "%s: %s" % (e.kind, str(e)[:160]), 0
    except Exception as e:
        return "error", "%s: %s" % (type(e).__name__, str(e)[:120]), 0
    docs = res.get("documents") if isinstance(res, dict) else (res if isinstance(res, list) else None)
    docs = list(docs or [])
    docs.sort(key=lambda d: d.get("occurred_at") or "")  # stable; the server already sends oldest first
    return "ok", docs, round(time.time() - t0, 3)


def _pmap(fn, args_list, workers):
    if workers <= 1 or len(args_list) <= 1:
        return [fn(*x) for x in args_list]
    from concurrent.futures import ThreadPoolExecutor
    with ThreadPoolExecutor(max_workers=workers) as ex:
        return list(ex.map(lambda x: fn(*x), args_list))


def fetch_items(raw_items, a, skip=None, timings=None):
    """The server rate-limits (about 35 calls burst, then roughly 2/s: HTTP 429), so calls are the scarce resource. When threads are wanted
    (--tail > 0) documents that share a chat title are resolved THREAD-FIRST: one document per title gives the thread id, one get_thread
    returns every message of that thread including the other changed documents (matched by exact id), so ~140 changes need ~50 calls, not ~160."""
    skip = skip if skip is not None else (load_skip() if not a.no_skip else {"title_substrings": [], "thread_ids": {}})
    workers = getattr(a, "workers", 1)
    targets = resolve_targets(raw_items)
    results = [None] * len(targets)
    doc_jobs, thread_ids = [], []
    calls = {"doc": 0, "thread": 0, "docs_from_threads": 0}

    # phase 0: decisions that need no network
    for n, t in enumerate(targets):
        chg = {"change_ids": t["change_ids"], "summary": t["summary"], "source": t["source"]}
        t["chg"] = chg
        if t["kind"] == "nonfetch":
            results[n] = stub(t["id"], "skipped", "entity:%s (no document to fetch)" % t["entity"], chg)
        elif t["kind"] == "change_number":
            results[n] = stub(t["id"], "error", "bare number looks like a change ID; pass the change object or its EntityID", chg)
        elif t["kind"] == "doc":
            why = None if a.no_skip or not t["summary"] else skip_reason(skip, title=t["summary"])
            if why:
                results[n] = stub(t["id"], "skipped", why, chg, source=t["source"], title=t["summary"])
            else:
                doc_jobs.append(n)
        else:
            why = None if a.no_skip else skip_reason(skip, thread_id=t["id"])
            if why:
                results[n] = stub(t["id"], "skipped", why, chg)
            else:
                thread_ids.append(t["id"])

    thread_cache, index, docres = {}, {}, {}
    t_threads = [0.0]

    def run_threads(tids):
        tids = [x for x in dict.fromkeys(tids) if x not in thread_cache]
        t0 = time.time()
        for tid, r in zip(tids, _pmap(_fetch_thread, [(tid, a.retries) for tid in tids], workers)):
            thread_cache[tid] = r
            if r[0] == "ok":
                for d in r[1]:
                    if d.get("id"):
                        index[d["id"]] = d
        calls["thread"] += len(tids); t_threads[0] += time.time() - t0

    def want_thread(doc):
        tid = doc.get("thread_id")
        return bool(a.tail > 0 and tid and (a.no_skip or not skip_reason(skip, title=doc.get("title"), thread_id=tid)))

    # phase 1a: thread-first representatives (one document per source+title group with more than one change)
    t0 = time.time()
    if a.tail > 0:
        groups = {}
        for n in doc_jobs:
            t = targets[n]
            if t["summary"]:
                groups.setdefault((t["source"], t["summary"]), []).append(n)
        reps = [ns[0] for ns in groups.values() if len(ns) > 1]
        for n, (st, val) in zip(reps, _pmap(_fetch_doc, [(targets[n]["id"], a.retries) for n in reps], workers)):
            docres[n] = (st, val)
        calls["doc"] += len(reps)
        run_threads([val["thread_id"] for st, val in docres.values() if st == "ok" and want_thread(val)])

    # phase 1b: remaining documents: from an already fetched thread when possible, else individually
    rest = [n for n in doc_jobs if n not in docres]
    todo = []
    for n in rest:
        d = index.get(targets[n]["id"])
        if d is not None:
            docres[n] = ("ok", d); calls["docs_from_threads"] += 1
        else:
            todo.append(n)
    for n, (st, val) in zip(todo, _pmap(_fetch_doc, [(targets[n]["id"], a.retries) for n in todo], workers)):
        docres[n] = (st, val)
    calls["doc"] += len(todo)
    if timings is not None:
        timings["doc_phase_s"] = round(time.time() - t0, 3)

    # phase 2: any thread still needed
    need = list(thread_ids)
    for n in doc_jobs:
        st, val = docres[n]
        if st == "ok" and want_thread(val):
            need.append(val["thread_id"])
    run_threads(need)
    if timings is not None:
        timings["thread_s"] = round(t_threads[0], 3); timings["calls"] = calls

    def tail_of(tid):
        r = thread_cache.get(tid)
        if r is None:
            return None, None, None
        if r[0] == "error":
            return None, None, r[1]
        return r[1], len(r[1]), None

    # phase 3: assemble in the original order
    for n, t in enumerate(targets):
        if results[n] is not None:
            continue
        chg = t["chg"]
        if t["kind"] == "doc":
            st, val = docres[n]
            if st != "ok":
                results[n] = stub(t["id"], st, val, chg); continue
            doc = val
            why = None if a.no_skip else skip_reason(skip, title=doc.get("title"), thread_id=doc.get("thread_id"))
            it = build_item(doc, t["id"], chg, a)
            if why:
                it.update({"status": "skipped", "reason": why, "text": "", "text_len": 0, "empty": True})
            elif a.tail > 0 and doc.get("thread_id"):
                docs, total, err = tail_of(doc.get("thread_id"))
                if err:
                    it["thread_tail_error"] = err
                elif docs is not None:
                    it["thread_total"] = total
                    it["thread_tail"] = [tail_item(d, a.tail_chars) for d in docs[-a.tail:]]
            results[n] = it
        else:
            docs, total, err = tail_of(t["id"])
            if err:
                results[n] = stub(t["id"], "error", err, chg)
            elif not docs:
                results[n] = stub(t["id"], "missing", "thread not found or empty", chg)
            else:
                last = docs[-1]
                it = build_item(last, t["id"], chg, a)
                it["entity_id"] = t["id"]; it["thread_id"] = t["id"]
                why = None if a.no_skip else skip_reason(skip, title=last.get("title"))
                if why:
                    it.update({"status": "skipped", "reason": why, "text": "", "text_len": 0, "empty": True})
                else:
                    it["thread_total"] = total
                    it["thread_tail"] = [tail_item(d, a.tail_chars) for d in docs[-max(a.tail, 1):]]
                results[n] = it
    return results


def summarise(items, t0):
    counts = {"ok": 0, "missing": 0, "skipped": 0, "error": 0}
    for i in items:
        counts[i["status"]] = counts.get(i["status"], 0) + 1
    return {"fetched_at": now_iso(), "count": len(items), "counts": counts, "elapsed_s": round(time.time() - t0, 2)}


# ---------------- grouped conversation history ----------------
def _msg_key(m):
    return m.get("id") or ("anon", m.get("timestamp"), m.get("text"))


def _merge_msg(old, new):
    """Same message seen twice: keep the copy with more text (a later fetch may clip differently)."""
    if old is None:
        return dict(new)
    if len(new.get("text") or "") > len(old.get("text") or ""):
        out = dict(new)
    else:
        out = dict(old)
    for k, v in new.items():
        if out.get(k) in (None, "") and v not in (None, ""):
            out[k] = v
    return out


def _order_history(msgs, sequences):
    """Order the union of tail messages. Each sequence is one fetch's tail (oldest first). Messages are ordered by
    timestamp; ties and messages without a timestamp follow the order seen inside the sequences (stable topological merge)."""
    keys = list(msgs)
    pos = {k: i for i, k in enumerate(keys)}
    succ = {k: set() for k in keys}
    indeg = {k: 0 for k in keys}
    for seq in sequences:
        ks = [k for k in seq if k in msgs]
        for a_, b_ in zip(ks, ks[1:]):
            if a_ != b_ and b_ not in succ[a_]:
                succ[a_].add(b_); indeg[b_] += 1
    def ts(k):
        return msgs[k].get("timestamp") or ""
    ready = [k for k in keys if indeg[k] == 0]
    out = []
    while ready:
        ready.sort(key=lambda k: (ts(k) == "", ts(k), pos[k]))
        k = ready.pop(0); out.append(k)
        for n in succ[k]:
            indeg[n] -= 1
            if indeg[n] == 0:
                ready.append(n)
    if len(out) < len(keys):          # cycle (should not happen): append the rest in first-seen order
        out += [k for k in keys if k not in out]
    return [msgs[k] for k in out], out


class _ConvAcc:
    def __init__(self):
        self.convs = {}      # thread_id -> dict
        self.order = []

    def add_item(self, it, tail, label=None):
        tid = it.get("thread_id")
        if not tid:
            return
        c = self.convs.get(tid)
        if c is None:
            c = self.convs[tid] = {"thread_id": tid, "thread_kind": it.get("thread_kind"), "title": None, "thread_total": None,
                                   "_msgs": {}, "_seqs": [], "item_ids": [], "from_files": [], "tail_errors": []}
            self.order.append(tid)
        if not c["thread_kind"] and it.get("thread_kind"):
            c["thread_kind"] = it["thread_kind"]
        if it.get("title") and not c["title"]:
            c["title"] = it["title"]
        if isinstance(it.get("thread_total"), int):
            c["thread_total"] = max(c["thread_total"] or 0, it["thread_total"])
        if it.get("id") not in c["item_ids"]:
            c["item_ids"].append(it.get("id"))
        if label and label not in c["from_files"]:
            c["from_files"].append(label)
        if it.get("thread_tail_error") and it["thread_tail_error"] not in c["tail_errors"]:
            c["tail_errors"].append(it["thread_tail_error"])
        if tail:
            seq = []
            for m in tail:
                k = _msg_key(m)
                c["_msgs"][k] = _merge_msg(c["_msgs"].get(k), m)
                seq.append(k)
            c["_seqs"].append(seq)

    def add_conversation(self, cv, label=None):
        """Add an already grouped conversation entry (from a --group-history output)."""
        stub = {"thread_id": cv.get("thread_id"), "thread_kind": cv.get("thread_kind"), "title": cv.get("title"), "thread_total": cv.get("thread_total")}
        self.add_item(stub, cv.get("history") or [], label)
        c = self.convs[cv.get("thread_id")]
        if cv.get("title") and not c["title"]:
            c["title"] = cv["title"]
        for i in cv.get("item_ids") or []:
            if i not in c["item_ids"]:
                c["item_ids"].append(i)
        for f in cv.get("from_files") or []:
            if f not in c["from_files"]:
                c["from_files"].append(f)
        for e in cv.get("tail_errors") or []:
            if e not in c["tail_errors"]:
                c["tail_errors"].append(e)

    def result(self):
        out = []
        for tid in self.order:
            c = self.convs[tid]
            hist, ids = _order_history(c["_msgs"], c["_seqs"])
            o = {"thread_id": tid, "thread_kind": c["thread_kind"], "title": c["title"], "thread_total": c["thread_total"],
                 "history": hist, "item_ids": c["item_ids"]}
            if len(c["from_files"]) > 0:
                o["from_files"] = c["from_files"]
            if c["tail_errors"]:
                o["tail_errors"] = c["tail_errors"]
            out.append(o)
        return out


def group_history(out, label=None):
    """Move each item's thread_tail into one per-conversation entry. Items stay in order and keep every other field."""
    acc = _ConvAcc()
    items = []
    grouped_convs = {c.get("thread_id"): c for c in (out.get("conversations") or [])}
    for it in out.get("items") or []:
        it = dict(it)
        tid = it.get("thread_id")
        if "thread_tail" in it:
            tail = it.pop("thread_tail")
            if tid:
                acc.add_item(it, tail, label)
                it["history_ref"] = tid
            elif tail:
                it["thread_tail"] = tail      # a tail without a conversation id: keep it on the item, lose nothing
        elif tid and it.get("history_ref") and tid in grouped_convs:
            pass                               # already grouped input: conversation added below
        items.append(it)
    for cv in out.get("conversations") or []:
        acc.add_conversation(cv, label)
    res = dict(out)
    res["items"] = items
    res["history_grouped"] = True
    res["conversations"] = acc.result()
    return res


def merge_history(docs):
    """docs: list of (label, fetch output dict) in run order -> one grouped document."""
    acc = _ConvAcc()
    items, index = [], {}
    files = []
    counts_note = []
    for label, d in docs:
        files.append(label)
        convs = {c.get("thread_id"): c for c in (d.get("conversations") or [])}
        for cv in d.get("conversations") or []:
            acc.add_conversation(cv, label)
        for it in d.get("items") or []:
            it = dict(it)
            tid = it.get("thread_id")
            if "thread_tail" in it:
                tail = it.pop("thread_tail")
                if tid:
                    acc.add_item(it, tail, label)
                    it["history_ref"] = tid
                elif tail:
                    it["thread_tail"] = tail
            elif tid and tid in convs and "history_ref" not in it:
                it["history_ref"] = tid
            it.setdefault("_from_file", label)
            key = it.get("id")
            if key in index:
                prev = items[index[key]]
                merged = dict(it)
                merged["change_ids"] = list(dict.fromkeys((prev.get("change_ids") or []) + (it.get("change_ids") or [])))
                merged["_from_file"] = prev.get("_from_file")
                items[index[key]] = merged
            else:
                index[key] = len(items); items.append(it)
    counts = {"ok": 0, "missing": 0, "skipped": 0, "error": 0}
    for i in items:
        counts[i.get("status")] = counts.get(i.get("status"), 0) + 1
    return {"merged_from": files, "fetched_at": now_iso(), "count": len(items), "counts": counts,
            "history_grouped": True, "items": items, "conversations": acc.result()}


# ---------------- self test ----------------
def self_test():
    import io, copy
    import urllib.error
    ok = True
    def check(cond, msg):
        nonlocal ok
        print(("PASS " if cond else "FAIL ") + msg)
        ok = ok and cond
    docs = {
        "11111111-1111-1111-1111-111111111111": {"id": "11111111-1111-1111-1111-111111111111", "source": "whatsapp", "kind": "message", "thread_id": "wa:aaa", "title": "Family", "snippet": "hi", "body": "x" * 3000, "occurred_at": "2026-12-14T08:00:00Z", "sender": {"sender_name": "Mum", "person_id": "p1"}},
        "22222222-2222-2222-2222-222222222222": {"id": "22222222-2222-2222-2222-222222222222", "source": "whatsapp", "kind": "message", "thread_id": "wa:aaa", "title": "Family", "snippet": "", "occurred_at": "2026-12-14T08:01:00Z"},
        "33333333-3333-3333-3333-333333333333": {"id": "33333333-3333-3333-3333-333333333333", "source": "email", "kind": "email", "thread_id": "<abc@mail>", "title": "Invoice", "snippet": "s", "body": "pay me", "occurred_at": "2026-12-14T09:00:00Z"},
        "44444444-4444-4444-4444-444444444444": {"id": "44444444-4444-4444-4444-444444444444", "source": "whatsapp", "kind": "message", "thread_id": "wa:00000000000000000000000000000001", "title": "Daily Broadcast Channel", "snippet": "d", "body": "broadcast", "occurred_at": "2026-12-14T05:00:00Z"},
        "55555555-5555-5555-5555-555555555555": {"id": "55555555-5555-5555-5555-555555555555", "source": "whatsapp", "kind": "message", "thread_id": "wa:aaa", "title": "Family", "body": "flagged mine", "occurred_at": "2026-12-14T08:02:00Z", "sender": {"sender_name": "Alex Owner", "is_me": True}},
    }
    threads = {"wa:aaa": [docs["11111111-1111-1111-1111-111111111111"], docs["22222222-2222-2222-2222-222222222222"], docs["55555555-5555-5555-5555-555555555555"]], "<abc@mail>": [docs["33333333-3333-3333-3333-333333333333"]], "wa:empty": []}
    calls = []
    state = {"n429": 1, "schema_swap": False, "flaky": 1}
    def fake_post(body):
        req = json.loads(body); p = req["params"]; name, args = p["name"], p["arguments"]
        calls.append((name, dict(args)))
        def ok_(obj): return json.dumps({"jsonrpc": "2.0", "id": 1, "result": {"content": [{"type": "text", "text": json.dumps(obj)}]}})
        def err(text): return json.dumps({"jsonrpc": "2.0", "id": 1, "result": {"isError": True, "content": [{"type": "text", "text": text}]}})
        if name == "get_document":
            if "id" not in args: return err('validating "arguments": validating root: unexpected additional properties ["thread_id"]')
            i = args["id"]
            if i == "ffffffff-ffff-ffff-ffff-ffffffffffff": return err("document not found")
            if i == "99999999-9999-9999-9999-999999999999":
                if state["n429"] > 0:
                    state["n429"] -= 1
                    raise urllib.error.HTTPError("u", 429, "Too Many", {"Retry-After": "1"}, io.BytesIO(b""))
                return ok_(docs["33333333-3333-3333-3333-333333333333"])
            if i == "88888888-8888-8888-8888-888888888888":
                if state["flaky"] > 0:
                    state["flaky"] -= 1; return ""
                return ok_(docs["33333333-3333-3333-3333-333333333333"])
            if i == "77777777-7777-7777-7777-777777777777": raise urllib.error.HTTPError("u", 500, "boom", {}, io.BytesIO(b""))
            return ok_(docs[i])
        if name == "get_thread":
            if "thread_id" not in args: return err('validating "arguments": validating root: unexpected additional properties ["id"]')
            return ok_({"documents": threads.get(args["thread_id"], [])})
        return err("unknown tool")
    tm_mcp._TEST_POST = fake_post
    tm_mcp.SLEEP = lambda s: None
    global _pace
    _pace = 0
    class A: pass
    a = A(); a.tail = 2; a.max_chars = 100; a.tail_chars = 50; a.no_skip = False; a.retries = 3; a.workers = 4
    ids = list(docs.keys())[:5] + ["ffffffff-ffff-ffff-ffff-ffffffffffff", "99999999-9999-9999-9999-999999999999", "88888888-8888-8888-8888-888888888888", "77777777-7777-7777-7777-777777777777", "wa:empty", "wa:aaa", "<abc@mail>", "wa:00000000000000000000000000000001", "12345"]
    skip = {"title_substrings": ["Daily Broadcast Channel"], "thread_ids": {"wa:00000000000000000000000000000001": "Daily Broadcast Channel"}}
    its = fetch_items(ids, a, skip)
    by = {i["id"]: i for i in its}
    d1 = by["11111111-1111-1111-1111-111111111111"]
    check(d1["status"] == "ok" and d1["text_truncated"] and d1["text_len"] == 3000 and len(d1["text"]) < 130, "truncation: long text clipped to max-chars, original length kept")
    check(len(d1["thread_tail"]) == 2 and d1["thread_total"] == 3, "thread tail limited to N=2, total reported")
    d2 = by["22222222-2222-2222-2222-222222222222"]
    check(d2["status"] == "ok" and d2["empty"] and d2["sender"] is None and d2["is_from_me"] is None and d2["sender_unknown"], "empty/media-only message: ok + empty + sender unknown, is_from_me null (not guessed)")
    check(d1["is_from_me"] is False and d1["is_from_me_basis"] == "named_sender", "named sender => is_from_me false with basis")
    d5 = by["55555555-5555-5555-5555-555555555555"]
    check(d5["is_from_me"] is True and d5["is_from_me_basis"] == "flag", "is_me flag honoured when the server sends it")
    check(by["33333333-3333-3333-3333-333333333333"]["thread_kind"] == "email", "email thread kind")
    check(by["44444444-4444-4444-4444-444444444444"]["status"] == "skipped" and by["44444444-4444-4444-4444-444444444444"]["reason"].startswith("skip_list:"), "skip list applied after fetch (title/thread id)")
    check(by["ffffffff-ffff-ffff-ffff-ffffffffffff"]["status"] == "missing", "deleted/missing document => status missing")
    check(by["99999999-9999-9999-9999-999999999999"]["status"] == "ok", "HTTP 429 retried with backoff then ok")
    check(by["88888888-8888-8888-8888-888888888888"]["status"] == "ok", "empty body retried then ok")
    check(by["77777777-7777-7777-7777-777777777777"]["status"] == "error", "persistent 5xx => status error after retries, batch continues")
    check(by["wa:empty"]["status"] == "missing", "empty thread => missing")
    check(by["wa:aaa"]["status"] == "ok" and by["wa:aaa"]["thread_kind"] == "whatsapp" and len(by["wa:aaa"]["thread_tail"]) == 2, "WhatsApp thread id handled as thread")
    check(by["<abc@mail>"]["status"] == "ok" and by["<abc@mail>"]["thread_kind"] == "email", "email thread id handled as thread")
    check(by["wa:00000000000000000000000000000001"]["status"] == "skipped", "skip-listed thread id skipped without fetching")
    check(by["12345"]["status"] == "error", "bare change number rejected, not guessed")
    # change objects: merge, summary skip pre-fetch, non-document entity, gate-output shape
    n0 = len(calls)
    gate = {"changed": True, "sources": {"changes_feed": {"items": [
        {"ID": 1, "Entity": "document", "EntityID": "11111111-1111-1111-1111-111111111111", "Source": "whatsapp", "Summary": "Family"},
        {"ID": 2, "Entity": "document", "EntityID": "11111111-1111-1111-1111-111111111111", "Source": "whatsapp", "Summary": "Family"},
        {"ID": 3, "Entity": "document", "EntityID": "44444444-4444-4444-4444-444444444444", "Source": "whatsapp", "Summary": "Daily Broadcast Channel"},
        {"ID": 4, "Entity": "person_merge", "EntityID": "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "Source": "whatsapp", "Summary": "docs_deferred"}]}}}
    its2 = fetch_items(changes_from_json(gate), a, skip)
    check(len(its2) == 3, "gate-output shape parsed; duplicate EntityIDs merged (3 targets from 4 changes)")
    check(its2[0]["change_ids"] == [1, 2], "merged change ids kept")
    check(its2[1]["status"] == "skipped" and its2[1]["reason"].startswith("skip_list:title"), "skip list applied from change Summary before any fetch")
    check(its2[2]["status"] == "skipped" and its2[2]["reason"].startswith("entity:person_merge"), "non-document entity skipped")
    check(not any(c[1].get("id") == "44444444-4444-4444-4444-444444444444" for c in calls[n0:]), "skipped item was not fetched")
    # arg-name swap: server that wants thread_id for documents is not real, but the swap path must work both ways
    check(any("thread_id" in c[1] for c in calls if c[0] == "get_thread") and tm_mcp is not None, "get_thread used thread_id")
    a.no_skip = True
    its3 = fetch_items(["44444444-4444-4444-4444-444444444444"], a, skip)
    check(its3[0]["status"] == "ok", "--no-skip bypasses the skip list")
    a.tail = 0
    its4 = fetch_items(["11111111-1111-1111-1111-111111111111"], a, skip)
    check(its4[0]["thread_tail"] == [] and its4[0]["status"] == "ok", "--tail 0 fetches no thread")
    # parallel run keeps input order and matches the serial result
    a.workers = 1; a.tail = 2
    ser = fetch_items(ids, a, skip)
    a.workers = 4
    par = fetch_items(ids, a, skip)
    check([i["id"] for i in ser] == [i["id"] for i in par] and [i["status"] for i in ser] == [i["status"] for i in par], "parallel fetch (workers=4) keeps input order and statuses")
    # thread-first: many changes in one chat title => 1 representative doc + 1 thread call; the other docs come from the thread by exact id
    a.workers = 1; a.tail = 2
    ndoc0 = sum(1 for c in calls if c[0] == "get_document"); nthr0 = sum(1 for c in calls if c[0] == "get_thread")
    chg = [{"ID": 10 + i, "Entity": "document", "EntityID": e, "Source": "whatsapp", "Summary": "Family"} for i, e in enumerate(["11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222", "55555555-5555-5555-5555-555555555555"])]
    tm = {}
    rr = fetch_items(chg, a, skip, timings=tm)
    ndoc = sum(1 for c in calls if c[0] == "get_document") - ndoc0; nthr = sum(1 for c in calls if c[0] == "get_thread") - nthr0
    check(ndoc == 1 and nthr == 1 and tm["calls"]["docs_from_threads"] == 2, "thread-first: 3 changes in one chat cost 1 get_document + 1 get_thread (got %d + %d)" % (ndoc, nthr))
    check([i["status"] for i in rr] == ["ok", "ok", "ok"] and rr[2]["is_from_me"] is True and rr[1]["empty"], "thread-first results identical in content to individual fetches")
    # arg-name swap: an older server that wants 'id' for get_thread, and one that wants 'document_id' for get_document
    old = {"thread": "id", "doc": "document_id"}
    inner = fake_post
    def fake_old(body):
        p = json.loads(body)["params"]; nm, ar = p["name"], p["arguments"]
        def ok_(o): return json.dumps({"jsonrpc": "2.0", "id": 1, "result": {"content": [{"type": "text", "text": json.dumps(o)}]}})
        def err(t): return json.dumps({"jsonrpc": "2.0", "id": 1, "result": {"isError": True, "content": [{"type": "text", "text": t}]}})
        if nm == "get_thread":
            return ok_({"documents": threads["wa:aaa"]}) if "id" in ar else err('unexpected additional properties ["thread_id"]')
        if nm == "get_document":
            return ok_(docs["11111111-1111-1111-1111-111111111111"]) if "document_id" in ar else err('unexpected additional properties ["id"]')
    tm_mcp._TEST_POST = fake_old; _working_arg.clear()
    a.tail = 2; a.workers = 1
    r_old = fetch_items(["11111111-1111-1111-1111-111111111111"], a, skip)
    check(r_old[0]["status"] == "ok" and len(r_old[0]["thread_tail"]) == 2 and _working_arg == {"get_document": "document_id", "get_thread": "id"}, "schema error => alternate arg name tried and remembered (both tools)")
    tm_mcp._TEST_POST = fake_post; _working_arg.clear()
    # output shape
    need = {"id", "source", "sender", "is_from_me", "timestamp", "text", "thread_tail", "status"}
    check(all(need <= set(i) for i in its), "every item has id/source/sender/is_from_me/timestamp/text/thread_tail/status")
    # grouped conversation history
    tm_mcp._TEST_POST = fake_post
    a.tail = 2; a.workers = 1; a.no_skip = False
    base = fetch_items(ids, a, skip)
    g = group_history({"items": copy.deepcopy(base)})
    conv = {c["thread_id"]: c for c in g["conversations"]}
    check(g["history_grouped"] and len(g["conversations"]) == len({i["thread_id"] for i in base if i.get("thread_id")}), "group-history: one conversation entry per thread")
    check(all("thread_tail" not in i for i in g["items"] if i.get("thread_id")), "group-history: repeated thread_tail removed from items with a conversation")
    same = all((k in b and b[k] == v) for b, gg in zip(base, g["items"]) for k, v in b.items() if k != "thread_tail")
    check(same and [i["id"] for i in base] == [i["id"] for i in g["items"]], "group-history: every item kept in order with all its own fields")
    check(all(conv[b["thread_id"]]["history"] == b["thread_tail"] for b in base if b.get("thread_id")), "group-history: conversation history equals the per-item tail")
    check(all((i["status"], i["reason"]) == (b["status"], b["reason"]) for b, i in zip(base, g["items"]) if b["status"] != "ok"), "group-history: skipped/missing/error items keep status and reason")
    # merge: later fetch has a moved tail; union keeps the earlier messages
    m1 = lambda i, t: {"id": "m%d" % i, "timestamp": "2026-12-16T08:%02d:00Z" % t, "text": "t%d" % i}
    f1 = {"items": [{"id": "A", "status": "ok", "thread_id": "wa:x", "text": "A", "thread_tail": [m1(1, 1), m1(2, 2), m1(3, 3)]},
                    {"id": "S", "status": "skipped", "reason": "skip_list:title:x", "thread_id": None, "thread_tail": []}]}
    f2 = {"items": [{"id": "B", "status": "ok", "thread_id": "wa:x", "text": "B", "thread_tail": [m1(3, 3), m1(4, 4), m1(5, 5)]}]}
    mg = merge_history([("f1", f1), ("f2", f2)])
    check([i["id"] for i in mg["items"]] == ["A", "S", "B"], "merge-history: items of all fetches kept in order, skipped kept")
    check([m["id"] for m in mg["conversations"][0]["history"]] == ["m1", "m2", "m3", "m4", "m5"], "merge-history: histories unioned, earlier messages not lost, ordered by time")
    mg2 = merge_history([("f1", group_history(copy.deepcopy(f1))), ("f2", f2)])
    check([m["id"] for m in mg2["conversations"][0]["history"]] == ["m1", "m2", "m3", "m4", "m5"], "merge-history: accepts already grouped inputs")
    tm_mcp._TEST_POST = None
    print("fetch_changes self-test: " + ("OK" if ok else "FAILED"))
    return 0 if ok else 1


def main(argv=None):
    global _pace
    ap = argparse.ArgumentParser(description="Fetch details for context-layer change/document/thread ids (data only).")
    ap.add_argument("ids", nargs="*")
    ap.add_argument("--json-file"); ap.add_argument("--ids-file")
    ap.add_argument("--tail", type=int, default=5); ap.add_argument("--max-chars", type=int, default=1500); ap.add_argument("--tail-chars", type=int, default=400)
    ap.add_argument("--no-skip", action="store_true"); ap.add_argument("--out"); ap.add_argument("--jsonl", action="store_true")
    ap.add_argument("--retries", type=int, default=4); ap.add_argument("--pace-ms", type=int, default=40); ap.add_argument("--workers", type=int, default=5)
    ap.add_argument("--self-test", action="store_true")
    ap.add_argument("--config", help="optional path to config.json")
    ap.add_argument("--group-history", action="store_true", help="list each conversation's thread tail once (top-level 'conversations') instead of on every item")
    ap.add_argument("--merge-history", nargs="+", metavar="FILE", help="offline: merge saved fetch outputs of one run (union of conversation histories)")
    a = ap.parse_args(argv)
    if a.config:
        global OWNER_NAMES
        s = tm_mcp.resolve_settings(a.config)
        tm_mcp.ENDPOINT = s["endpoint"]
        tm_mcp.READ_TOKEN_FILE = s["read_token_file"]
        OWNER_NAMES = set(s["owner_names"])
    if a.self_test:
        return self_test()
    if a.merge_history:
        docs = []
        for pth in a.merge_history:
            try:
                with open(pth) as f:
                    d = json.load(f)
            except (OSError, ValueError) as e:
                print(json.dumps({"error": "bad input: %s: %s" % (pth, e)})); return 2
            if isinstance(d, dict) and isinstance(d.get("details"), dict) and "items" in d["details"]:
                d = d["details"]          # recheck --fetch output
            if not (isinstance(d, dict) and isinstance(d.get("items"), list)):
                print(json.dumps({"error": "bad input: %s is not a fetch_changes output" % pth})); return 2
            docs.append((os.path.basename(pth), d))
        text = json.dumps(merge_history(docs), ensure_ascii=False)
        if a.out:
            with open(a.out, "w") as f:
                f.write(text + "\n")
        print(text)
        return 0
    _pace = a.pace_ms / 1000.0
    raw = list(a.ids)
    try:
        if a.ids_file:
            with open(a.ids_file) as f:
                raw += [l.strip() for l in f if l.strip() and not l.startswith("#")]
        if a.json_file:
            data = json.load(sys.stdin if a.json_file == "-" else open(a.json_file))
            raw += changes_from_json(data)
    except (OSError, ValueError) as e:
        print(json.dumps({"error": "bad input: %s" % e})); return 2
    if not raw:
        print(json.dumps({"error": "no ids given (see --help)"})); return 2
    t0 = time.time(); timings = {}
    items = fetch_items(raw, a, timings=timings)
    out = summarise(items, t0); out["timings"] = timings; out["items"] = items
    if a.group_history:
        out = group_history(out)
    if a.jsonl:
        text = "\n".join(json.dumps(i, ensure_ascii=False) for i in items)
    else:
        text = json.dumps(out, ensure_ascii=False)
    if a.out:
        with open(a.out, "w") as f:
            f.write(text + "\n")
    print(text)
    return 3 if out["counts"].get("error") else 0


if __name__ == "__main__":
    sys.exit(main())
