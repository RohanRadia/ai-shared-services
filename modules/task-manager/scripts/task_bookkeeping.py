#!/usr/bin/env python3
"""task_bookkeeping.py - sheet parsing and payload building for Task Manager routines.

DATA ONLY: parsing, normalising, comparing and building write payloads. NO judgement and NO priority logic:
what a row means, what to notify, what to change is decided by the AI pass (delta.md / brief.md / nightly.md).

INPUT  a sheet dump. The routine reads the sheet through the Sheets connector (readRange) and saves the result as JSON
       (the readRange output as-is: {"ranges":[{"sheet","range","content"}]}) or the CSV 'content' strings. Several
       dumps may be combined (paging via nextCells, or column slices such as A1:L400 plus N1:N400); cells are placed by
       their absolute row/column from each range, so overlaps and slices merge correctly. Columns are found by HEADER NAME,
       never by fixed index, so reordered or missing columns work (a missing required column is an error, not a guess).
  --dump FILE            readRange JSON (repeatable)
  --tracker FILE[#A1:L400]    CSV of the Task and Chaser Tracker (optional #range = where the CSV starts; default A1)
  --templates FILE[#range]    CSV of Recurring Task Templates       --run-state FILE[#range]  CSV of Run State
  --now ISO              testing: override the clock (RFC3339)       --config PATH  config.json (tab titles, column letters, statuses, timezone)

SUBCOMMANDS (all print JSON unless stated)
  rows              every tracker row, normalised            [--status A,B] [--ids TSK-1,TSK-2] [--fields id,status,...] [--full]
  open              open rows (SUGGESTED, TO_DO, WAITING, BLOCKED) + counts   [--fields ...] [--full] [--notes-tail N]
  chasers           open rows whose chaser is due now/overdue or within --within-hours (default 2), with a surfaced flag
                    [--within-hours 2] [--only-unsurfaced] [--sent-check-file FILE]
  templates         recurring templates (active, allow duplicate, next due) + which are due + open rows minted from each
  run-state         Run State key/values (duplicate keys reported; first occurrence is the live one)
  next-due          prints the earliest NOT-YET-SURFACED chaser or active-template due date for delta_gate.sh --commit --next-due
                    (plain text: YYYY-MM-DD for date-only, ISO Z for date+time, or 'none')   [--json for the detail]
  surfaced mark ID [ID...]      record that these chasers/templates were surfaced to the owner (value stored = current chaser date)
  surfaced seed --before DATE   bootstrap: treat every open chaser/template due before DATE (local time) as already surfaced
  surfaced show | unmark ID...  inspect / undo
  snapshot-diff     nightly step 1: AI Proposal Snapshot (column N) vs live B-K per non-ARCHIVED row   [--ids TSK-1,TSK-2] [--include-archived] [--full-text] [--sheet-modified T]
                    (a column that was not read, e.g. G, is skipped in the comparison, never reported as a difference)
  next-id           next Task ID (max + 1, zero padded to 3)
  source-id-exists --source-id X     idempotency check against every row in any status
  normalize-date VALUE...           show how a date cell is understood
  payload --plan plan.json          build Sheets write payloads (see PLAN below); never writes anything itself
  delta-input       prepared delta/brief input: every non-ARCHIVED row incl. DONE/DISMISSED (short columns),
                    tasks found below row 600, a compact list of the conversations each task links in Source ID / Sub-Tasks (G) / Notes (M),
                    a short archived match list (id, source, conversation links incl. G/M-only), and done-date evidence for DONE rows
                    [--change-log FILE ...]   (Daily Change Log readRange dumps; optional)
  sent-check-input --ids TSK-1,TSK-2   sent_check.py input with since = request arrival time:
                    WA rows -> since "auto" + source_id; other rows -> since "unknown" + _needs (never midnight)
  --self-test       offline fixtures

PLAN (payload): {"now":optional, "updates":[{"id":"TSK-001","set":{status,order,priority,done,title,sub_tasks,workstream,waiting_on,chaser_date,target_date,source_id},
   "append_sub_tasks":"text","append_notes":"text"}], "new_rows":[{title,status,priority,workstream,waiting_on,chaser_date,target_date,source_id,sub_tasks,notes,order}],
   "log":{"job":"delta","summary":"...","audit_extra":{...},"cursor_before":N,"cursor_after":M},
   "run_state":{"preset":"delta_success|brief_success|nightly_success","cursor":N,"set":{"key":"value"}}}
  Output: {"writes":[{sheet,cells,values,parseInput:false,purpose}], "appends":[{sheet,cells,values,purpose}], "ids_changed", "new_ids", "rejected":[{what,reason}], "warnings"}
  Row edits are ONE writeRange per row over B:N with null (= leave untouched) for unchanged cells; the AI Proposal Snapshot (N) is rebuilt from the
  after-values with last_agent_ts=now for every touched row. A change-log row (timestamp in configured timezone, job, rows changed, summary, Before->After JSON) is built too.
  A row update is REFUSED (listed under "rejected" with the exact range to read) when any of B-K, or the G/M text an append needs, was not read for that row,
  because the snapshot would otherwise be rebuilt wrongly. Read the row's B-K (and G, M when appending) first; for delta/brief that means a single-cell/row read per row to update.
  Dates are written as ISO text (YYYY-MM-DD) like the existing rows; Done? as a boolean; Order as an integer. The caller adds spreadsheetId and runs writeRange/appendRows.

Exit: 0 ok, 2 usage/input error, 3 required column/tab missing. If a connector shape changes, adjust load_dumps(); if the tab layout changes update config.json (tabs.tracker.columns).
"""
import argparse, csv, io, json, os, re, sys
from datetime import datetime, date, timedelta, timezone
from zoneinfo import ZoneInfo

HERE = os.path.dirname(os.path.abspath(__file__))
if HERE not in sys.path:
    sys.path.insert(0, HERE)
import tm_mcp

LOCAL_TZ = ZoneInfo(tm_mcp.TIMEZONE)
UTC = timezone.utc
LEDGER_FILE = "surfaced_chasers.json"

DEFAULT_CONFIG = {
    "timezone": tm_mcp.TIMEZONE,
    "stateBackupDir": tm_mcp.STATE_BACKUP_DIR,
    "tabs": {
        "tracker": {"title": "Task and Chaser Tracker", "columns": {"A": "Task ID", "B": "Bucket / Status", "C": "Order", "D": "Priority", "E": "Done?", "F": "Task Title",
                    "G": "Sub-Tasks", "H": "Workstream / Area", "I": "Waiting On / Blocked By", "J": "Check-In / Chaser Date", "K": "Target Completion Date",
                    "L": "Source ID", "M": "Notes & Context Log", "N": "AI Proposal Snapshot"},
                    "statuses": ["SUGGESTED", "TO_DO", "WAITING", "BLOCKED", "DONE", "DISMISSED", "ARCHIVED"], "priorities": ["LOW", "MEDIUM", "HIGH", "URGENT"]},
        "templates": {"title": "Recurring Task Templates"}, "changeLog": {"title": "Daily Change Log"}, "runState": {"title": "Run State"},
    }
}
OPEN_STATUSES = ["SUGGESTED", "TO_DO", "WAITING", "BLOCKED"]
CLOSED_STATUSES = ["DONE", "DISMISSED", "ARCHIVED"]
DONE_TICKED = ["DONE", "ARCHIVED"]
SNAP_FIELDS = ["status", "order", "priority", "done", "title", "sub_tasks", "workstream", "waiting_on", "chaser_date", "target_date", "last_agent_ts"]

# header (normalised) -> key
def nh(s):
    return re.sub(r"[^a-z0-9]", "", (s or "").lower())

TRACKER_KEYS = {"taskid": "id", "id": "id", "bucketstatus": "status", "status": "status", "bucket": "status", "order": "order", "priority": "priority", "done": "done",
                "tasktitle": "title", "title": "title", "subtasks": "sub_tasks", "workstreamarea": "workstream", "workstream": "workstream",
                "waitingonblockedby": "waiting_on", "waitingon": "waiting_on", "checkinchaserdate": "chaser_date", "chaserdate": "chaser_date",
                "targetcompletiondate": "target_date", "targetdate": "target_date", "sourceid": "source_id", "notescontextlog": "notes",
                "ownernotescontextlog": "notes", "contextlog": "notes", "notes": "notes", "aiproposalsnapshot": "snapshot", "snapshot": "snapshot"}
TEMPLATE_KEYS = {"templateid": "id", "active": "active", "allowduplicate": "allow_duplicate", "title": "title", "priority": "priority", "workstream": "workstream",
                 "cadencecronortext": "cadence", "cadence": "cadence", "lastminted": "last_minted", "nextduedate": "next_due", "notes": "notes"}
BCOLS = ["status", "order", "priority", "done", "title", "sub_tasks", "workstream", "waiting_on", "chaser_date", "target_date"]  # B..K
KEY_TO_HEADER = {"id": "Task ID", "status": "Bucket / Status", "order": "Order", "priority": "Priority", "done": "Done?", "title": "Task Title", "sub_tasks": "Sub-Tasks",
                 "workstream": "Workstream / Area", "waiting_on": "Waiting On / Blocked By", "chaser_date": "Check-In / Chaser Date", "target_date": "Target Completion Date",
                 "source_id": "Source ID", "notes": "Notes & Context Log", "snapshot": "AI Proposal Snapshot"}


class InputError(Exception):
    pass


class MissingColumn(InputError):
    pass


def load_config(path=None):
    global LOCAL_TZ
    cfg = json.loads(json.dumps(DEFAULT_CONFIG))
    c = tm_mcp.load_runtime_config(path)
    if c:
        if c.get("timezone"):
            cfg["timezone"] = c["timezone"]
        if c.get("stateBackupDir") is not None:
            cfg["stateBackupDir"] = c["stateBackupDir"]
        t = (c.get("tabs") or {})
        for k, v in t.items():
            cfg["tabs"].setdefault(k, {}).update({kk: vv for kk, vv in v.items() if kk in ("title", "columns", "statuses", "priorities")})
    tz_name = os.environ.get("TM_TIMEZONE") or cfg.get("timezone") or "UTC"
    try:
        LOCAL_TZ = ZoneInfo(tz_name)
    except Exception:
        LOCAL_TZ = UTC
    return cfg


# ---------------- A1 ranges and the cell grid ----------------
def col_to_idx(letters):
    n = 0
    for ch in letters.upper():
        n = n * 26 + (ord(ch) - 64)
    return n - 1


def idx_to_col(i):
    s = ""
    i += 1
    while i:
        i, r = divmod(i - 1, 26)
        s = chr(65 + r) + s
    return s


def parse_range(rng):
    """'Tab'!A1:L400 | A1:L400 | A:C | 1:5 | A5 | N127:N400  ->  (sheet|None, first_col_idx, first_row)"""
    sheet = None
    if rng and "!" in rng:
        sheet, rng = rng.rsplit("!", 1)
        sheet = sheet.strip("'").replace("''", "'")
    first = (rng or "A1").split(":")[0]
    m = re.fullmatch(r"([A-Za-z]*)(\d*)", first)
    if not m:
        raise InputError("bad range %r" % rng)
    c = col_to_idx(m.group(1)) if m.group(1) else 0
    r = int(m.group(2)) if m.group(2) else 1
    return sheet, c, r


class Tab:
    def __init__(self, name=None):
        self.name, self.cells, self.max_row = name, {}, 0
        self.title = None
        self.ranges = []          # (range string, nextCells or None, truncated flag or None) of the dumps that fed this tab
        self.incomplete = []      # ranges whose dump says more cells follow (nextCells): paging was not finished
        self.covered = {}         # (row, col) -> True for every cell position inside a supplied range (even if the cell is empty)

    def add_csv(self, text, c0=0, r0=1):
        text = text.lstrip("\ufeff")
        for i, row in enumerate(csv.reader(io.StringIO(text))):
            rr = r0 + i
            for j, v in enumerate(row):
                if v != "":
                    self.cells[(rr, c0 + j)] = v
            if any(v != "" for v in row):
                self.max_row = max(self.max_row, rr)

    def get(self, r, c):
        return self.cells.get((r, c), "")

    def header(self):
        """{col_idx: header text} from row 1"""
        return {c: v for (r, c), v in self.cells.items() if r == 1}

    def rows(self):
        return range(2, self.max_row + 1)


def sniff_tab(first_cell):
    f = nh(first_cell)
    return {"taskid": "tracker", "templateid": "templates", "key": "run_state"}.get(f)


def _mark_covered(tab, rng, content, partial=False):
    """Record which cell positions a supplied range covers, so a later command can tell whether a column was read for a row."""
    rr = (rng or "A1").rsplit("!", 1)[-1]
    parts = rr.split(":")
    _, c0, r0 = parse_range(parts[0])
    rows = list(csv.reader(io.StringIO(content.lstrip("\ufeff"))))
    if len(parts) > 1 and parts[1]:
        m = re.fullmatch(r"([A-Za-z]*)(\d*)", parts[1])
        c1 = col_to_idx(m.group(1)) if m and m.group(1) else None
        r1 = int(m.group(2)) if m and m.group(2) else None
    else:
        c1, r1 = c0, r0
    width = max([len(x) for x in rows] or [0])
    last_row = r1 if r1 is not None else r0 + max(len(rows), 1) - 1
    if partial:                       # the dump was cut (nextCells / truncated): only the records actually returned are covered
        last_row = min(last_row, r0 + len(rows) - 1)
    last_col = c1 if c1 is not None else c0 + max(width, 1) - 1
    if (last_row - r0 + 1) * (last_col - c0 + 1) > 400000:
        return
    for r in range(r0, last_row + 1):
        for c in range(c0, last_col + 1):
            tab.covered[(r, c)] = True


def load_dumps(dump_paths, cfg, csv_inputs):
    """-> {'tracker': Tab, 'templates': Tab, 'run_state': Tab} (only those present)"""
    titles = {nh(cfg["tabs"]["tracker"]["title"]): "tracker", nh(cfg["tabs"]["templates"]["title"]): "templates", nh(cfg["tabs"]["runState"]["title"]): "run_state",
              nh(cfg["tabs"]["changeLog"]["title"]): "change_log"}
    tabs = {}
    def put(kind, text, c0, r0, title=None, rng=None, nxt=None, trunc=None, fname=None):
        t = tabs.setdefault(kind, Tab(kind))
        if title:
            t.title = title
        t.add_csv(text, c0, r0)
    def sections(obj):
        if isinstance(obj, dict) and "ranges" not in obj and "content" in obj and ("range" in obj or "sheet" in obj):
            obj = {"ranges": [obj]}          # a single readRange result saved on its own
        if isinstance(obj, dict) and isinstance(obj.get("ranges"), list):
            return [(x.get("sheet"), x.get("range"), x.get("content") or "", x.get("nextCells"), obj.get("truncated")) for x in obj["ranges"]]
        if isinstance(obj, dict) and isinstance(obj.get("tabs"), dict):
            out = []
            for k, v in obj["tabs"].items():
                if isinstance(v, str):
                    out.append((k, None, v, None, None))
                elif isinstance(v, dict):
                    out.append((v.get("sheet") or k, v.get("range"), v.get("content") or "", v.get("nextCells"), obj.get("truncated")))
            return out
        raise InputError("unrecognised dump JSON (expected readRange output {ranges:[...]} or {tabs:{title:csv}})")
    for p in dump_paths:
        try:
            with open(p) as f:
                obj = json.load(f)
        except (OSError, ValueError) as e:
            raise InputError("cannot read dump %s: %s" % (p, e))
        for sheet, rng, content, nxt, trunc in sections(obj):
            _, c0, r0 = parse_range(rng) if rng else (None, 0, 1)
            kind = titles.get(nh((sheet or "").strip("'")))
            if kind is None:
                first = next(csv.reader(io.StringIO(content)), [""])
                kind = sniff_tab(first[0] if first else "") if (r0 == 1 and c0 == 0) else None
            if kind is None:
                raise InputError("cannot tell which tab the range %r (sheet %r) belongs to; pass it as --tracker/--templates/--run-state" % (rng, sheet))
            put(kind, content, c0, r0, sheet)
            t_ = tabs[kind]
            t_.ranges.append({"range": rng, "nextCells": nxt, "truncated": trunc, "file": os.path.basename(p)})
            _mark_covered(t_, rng, content, partial=bool(nxt) or trunc is True)
            if nxt:
                t_.incomplete.append({"range": rng, "nextCells": nxt, "file": os.path.basename(p)})
    for kind, spec in csv_inputs:
        path, _, rng = spec.partition("#")
        try:
            with open(path) as f:
                content = f.read()
        except OSError as e:
            raise InputError("cannot read %s: %s" % (path, e))
        _, c0, r0 = parse_range(rng) if rng else (None, 0, 1)
        put(kind, content, c0, r0)
    return tabs


# ---------------- value parsing ----------------
TRUE = {"true", "yes", "y", "1", "checked", "x", "tick", "ticked"}
FALSE = {"false", "no", "n", "0", "", "unchecked"}


def parse_bool(v):
    if isinstance(v, bool):
        return v
    s = str(v).strip().lower()
    if s in TRUE:
        return True
    if s in FALSE:
        return False
    return None


def parse_int(v):
    s = str(v).strip()
    if re.fullmatch(r"-?\d+(\.0+)?", s):
        return int(float(s))
    return s if s else ""


def norm_status(s):
    return re.sub(r"[\s\-]+", "_", (s or "").strip().upper())


MONTHS = {m: i + 1 for i, m in enumerate(["jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"])}
ZONES = {"gmt": UTC, "utc": UTC, "z": UTC, "bst": timezone(timedelta(hours=1))}


def _mk(y, mo, d, hh=None, mi=0, ss=0, tz=None):
    if hh is None:
        return date(y, mo, d)
    naive = datetime(y, mo, d, hh, mi, ss)
    return naive.replace(tzinfo=tz or LOCAL_TZ)


def parse_when(raw):
    """Understand a date cell. Returns dict {raw, kind: empty|date|datetime|unparsed, iso, due_utc (aware datetime|None), fmt, ambiguous}.
    date-only values are due at 00:00 in configured local timezone. Never guesses a missing year."""
    out = {"raw": raw if raw is not None else "", "kind": "empty", "iso": "", "due_utc": None, "fmt": None, "ambiguous": False}
    if isinstance(raw, (int, float)) and not isinstance(raw, bool):
        raw = repr(raw) if isinstance(raw, float) else str(raw)
    s = ("" if raw is None else str(raw)).strip()
    if not s:
        return out
    val, fmt, amb = None, None, False
    m = re.fullmatch(r"(\d{5})(\.\d+)?", s)
    if m and 20000 <= float(s) <= 80000:
        days = float(s)
        base = datetime(1899, 12, 30) + timedelta(days=days)
        if days == int(days):
            val, fmt = base.date(), "excel_serial"
        else:
            val, fmt = base.replace(microsecond=0, tzinfo=LOCAL_TZ), "excel_serial_datetime"
    if val is None:
        m = re.fullmatch(r"(\d{4})-(\d{2})-(\d{2})(?:[T ]\s*(\d{1,2}):(\d{2})(?::(\d{2})(?:\.\d+)?)?\s*(Z|GMT|BST|UTC|[+-]\d{2}:?\d{2})?)?", s, re.I)
        if m:
            y, mo, d = int(m.group(1)), int(m.group(2)), int(m.group(3))
            try:
                if m.group(4) is None:
                    val, fmt = date(y, mo, d), "iso_date"
                else:
                    z = m.group(7)
                    tz = None
                    if z:
                        zl = z.lower()
                        if zl in ZONES:
                            tz = ZONES[zl]
                        else:
                            sign = 1 if zl[0] == "+" else -1
                            zz = zl[1:].replace(":", "")
                            tz = timezone(sign * timedelta(hours=int(zz[:2]), minutes=int(zz[2:])))
                    val, fmt = _mk(y, mo, d, int(m.group(4)), int(m.group(5)), int(m.group(6) or 0), tz), ("iso_datetime_tz" if z else "iso_datetime_local")
            except ValueError:
                val = None
    if val is None:
        m = re.fullmatch(r"(\d{1,2})[/.\-](\d{1,2})[/.\-](\d{2}|\d{4})(?:[ T]+(\d{1,2}):(\d{2})(?::(\d{2}))?)?", s)
        if m:
            a, b, y = int(m.group(1)), int(m.group(2)), int(m.group(3))
            if y < 100:
                y += 2000
            d, mo = a, b                     # UK order first
            if mo > 12 and d <= 12:
                d, mo = b, a                 # clearly month/day
                fmt = "us_numeric"
            else:
                fmt = "uk_numeric"
                amb = (a <= 12 and b <= 12 and a != b)
            try:
                val = _mk(y, mo, d, int(m.group(4)) if m.group(4) else None, int(m.group(5) or 0), int(m.group(6) or 0))
            except ValueError:
                val = None
    if val is None:
        t = re.sub(r"(\d)(st|nd|rd|th)\b", r"\1", s, flags=re.I).replace(",", " ")
        t = re.sub(r"^(mon|tue|tues|wed|thu|thur|thurs|fri|sat|sun)[a-z]*\.?\s+", "", t, flags=re.I)
        m = re.fullmatch(r"(\d{1,2})\s+([A-Za-z]{3,9})\.?\s+(\d{4})(?:\s+(?:at\s+)?(\d{1,2}):(\d{2})(?::(\d{2}))?)?", t.strip())
        m2 = re.fullmatch(r"([A-Za-z]{3,9})\.?\s+(\d{1,2})\s+(\d{4})(?:\s+(?:at\s+)?(\d{1,2}):(\d{2})(?::(\d{2}))?)?", t.strip()) if not m else None
        try:
            if m and m.group(2)[:3].lower() in MONTHS:
                val = _mk(int(m.group(3)), MONTHS[m.group(2)[:3].lower()], int(m.group(1)), int(m.group(4)) if m.group(4) else None, int(m.group(5) or 0), int(m.group(6) or 0)); fmt = "text_date"
            elif m2 and m2.group(1)[:3].lower() in MONTHS:
                val = _mk(int(m2.group(3)), MONTHS[m2.group(1)[:3].lower()], int(m2.group(2)), int(m2.group(4)) if m2.group(4) else None, int(m2.group(5) or 0), int(m2.group(6) or 0)); fmt = "text_date"
        except ValueError:
            val = None
    if val is None:
        out.update({"kind": "unparsed"}); return out
    out["fmt"], out["ambiguous"] = fmt, amb
    if isinstance(val, datetime):
        u = val.astimezone(UTC)
        out.update({"kind": "datetime", "iso": u.strftime("%Y-%m-%dT%H:%M:%SZ"), "due_utc": u})
    else:
        out.update({"kind": "date", "iso": val.isoformat(), "due_utc": datetime(val.year, val.month, val.day, tzinfo=LOCAL_TZ).astimezone(UTC)})
    return out


def gate_form(w):
    """value for delta_gate.sh --next-due: YYYY-MM-DD (00:00 local) or ISO Z."""
    return w["iso"]


def local_today(now):
    return now.astimezone(LOCAL_TZ).date()


def now_from(args):
    if getattr(args, "now", None):
        s = args.now.strip()
        w = parse_when(s)
        if w["due_utc"] is None:
            raise InputError("--now must be RFC3339, got %r" % args.now)
        return w["due_utc"] if w["kind"] == "datetime" else w["due_utc"]
    return datetime.now(UTC).replace(microsecond=0)


def iso_z(dt):
    return dt.astimezone(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")


# ---------------- tracker / templates / run state models ----------------
def build_colmap(tab, keys, required, what, letter_headers=None):
    """Columns are found by header text in row 1. Only when the required headers are present, extra columns that were read
    WITHOUT their header cell (e.g. a single-cell read of G126) are resolved through the config.json column letters."""
    hdr = tab.header()
    colmap, seen = {}, set()
    for c, text in sorted(hdr.items()):
        k = keys.get(nh(text))
        if k and k not in seen:
            colmap[k] = c; seen.add(k)
    missing = [r for r in required if r not in colmap]
    if missing:
        raise MissingColumn("%s: required column(s) %s not found by header. Headers seen: %s" % (what, missing, [t for _, t in sorted(hdr.items())]))
    if letter_headers:
        have = {c for (r, c) in tab.cells if r > 1}
        for letter, htext in letter_headers.items():
            c = col_to_idx(letter); k = keys.get(nh(htext))
            if k and k not in colmap and c not in hdr and c in have:
                colmap[k] = c
    return colmap


def read_tracker(tabs, cfg):
    tab = tabs.get("tracker")
    if tab is None:
        raise MissingColumn("no tracker data supplied (--tracker FILE or --dump FILE)")
    cm = build_colmap(tab, TRACKER_KEYS, ["id", "status"], "tracker", cfg["tabs"]["tracker"].get("columns"))
    rows, dups, skipped, idseen = [], [], 0, {}
    for r in tab.rows():
        tid = tab.get(r, cm["id"]).strip()
        if not re.fullmatch(r"TSK-\d+", tid):
            if any(tab.get(r, c) for c in cm.values()):
                skipped += 1
            continue
        if tid in idseen:
            dups.append(tid); continue
        idseen[tid] = r
        g = lambda k: tab.get(r, cm[k]) if k in cm else None
        ch, tg = g("chaser_date"), g("target_date")
        row = {"id": tid, "sheet_row": r, "status": norm_status(g("status")), "status_raw": g("status"), "order": parse_int(g("order")) if g("order") is not None else None,
               "priority": (g("priority") or "").strip().upper() if g("priority") is not None else None,
               "done": parse_bool(g("done")) if g("done") is not None else None, "title": g("title"), "sub_tasks": g("sub_tasks"),
               "workstream": g("workstream"), "waiting_on": g("waiting_on"), "chaser_raw": ch, "target_raw": tg, "source_id": g("source_id"),
               "notes": g("notes"), "snapshot_raw": g("snapshot")}
        row["chaser"] = parse_when(ch) if ch is not None else None
        row["target"] = parse_when(tg) if tg is not None else None
        row["is_open"] = row["status"] not in CLOSED_STATUSES and row["status"] != ""
        row["status_known"] = row["status"] in OPEN_STATUSES + CLOSED_STATUSES
        rows.append(row)
    return {"rows": rows, "colmap": cm, "dups": dups, "skipped_rows": skipped, "tab": tab}


def read_templates(tabs):
    tab = tabs.get("templates")
    if tab is None:
        return None
    cm = build_colmap(tab, TEMPLATE_KEYS, ["id", "active", "next_due"], "templates")
    out = []
    for r in tab.rows():
        tid = tab.get(r, cm["id"]).strip()
        if not tid:
            continue                     # junk rows like ',FALSE,FALSE'
        g = lambda k: tab.get(r, cm[k]) if k in cm else ""
        out.append({"id": tid, "sheet_row": r, "active": parse_bool(g("active")) is True, "allow_duplicate": parse_bool(g("allow_duplicate")) is True,
                    "title": g("title"), "priority": g("priority"), "workstream": g("workstream"), "cadence": g("cadence"),
                    "last_minted": g("last_minted"), "next_due_raw": g("next_due"), "next_due": parse_when(g("next_due")), "notes": g("notes")})
    return out


def read_run_state(tabs):
    tab = tabs.get("run_state")
    if tab is None:
        return None
    hdr = {nh(v): c for c, v in tab.header().items()}
    kc, vc, nc = hdr.get("key"), hdr.get("value"), hdr.get("notes")
    if kc is None or vc is None:
        raise MissingColumn("run_state: Key/Value headers not found")
    d, rows, dups = {}, {}, []
    for r in tab.rows():
        k = tab.get(r, kc).strip()
        if not k:
            continue
        if k in d:
            dups.append({"key": k, "row": r, "ignored_value": tab.get(r, vc)}); continue
        d[k] = tab.get(r, vc); rows[k] = r
    return {"values": d, "rows": rows, "duplicates": dups, "notes_col": nc, "value_col": vc}


# ---------------- surfaced ledger ----------------
def ledger_paths(cfg=None):
    paths = [os.path.join(HERE, LEDGER_FILE)]
    bdir = (cfg or {}).get("stateBackupDir") or os.environ.get("TM_STATE_BACKUP_DIR") or tm_mcp.STATE_BACKUP_DIR
    if bdir:
        paths.append(os.path.join(bdir, LEDGER_FILE))
    return paths


def load_ledger(paths=None):
    best = None
    for p in (paths or ledger_paths()):
        try:
            with open(p) as f:
                s = json.load(f)
            if best is None or s.get("updated_at", "") > best.get("updated_at", ""):
                best = s
        except (OSError, ValueError):
            pass
    return best or {"version": 1, "entries": {}}


def save_ledger(led, paths=None):
    led["updated_at"] = iso_z(datetime.now(UTC)); ok = 0
    for p in (paths or ledger_paths()):
        try:
            os.makedirs(os.path.dirname(p), exist_ok=True)
            with open(p + ".tmp", "w") as f:
                json.dump(led, f, indent=1, sort_keys=True)
            os.replace(p + ".tmp", p); ok += 1
        except OSError:
            pass
    if not ok:
        raise InputError("could not write the surfaced ledger anywhere")


def is_surfaced(led, key, current_iso):
    e = (led.get("entries") or {}).get(key)
    return bool(e) and e.get("chaser") == current_iso


# ---------------- commands ----------------
def public_row(r, full=False, notes_tail=0, fields=None):
    o = {"id": r["id"], "sheet_row": r["sheet_row"], "status": r["status"], "order": r["order"], "priority": r["priority"], "done": r["done"], "title": r["title"],
         "workstream": r["workstream"], "waiting_on": r["waiting_on"],
         "chaser": r["chaser"]["iso"] if r["chaser"] else None, "chaser_raw": r["chaser_raw"], "chaser_kind": r["chaser"]["kind"] if r["chaser"] else None,
         "target": r["target"]["iso"] if r["target"] else None, "target_raw": r["target_raw"], "source_id": r["source_id"], "status_known": r["status_known"]}
    if full:
        o["sub_tasks"] = r["sub_tasks"]; o["notes"] = r["notes"]
    if notes_tail and r.get("notes"):
        o["notes_tail"] = r["notes"][-notes_tail:]
    if fields:
        o = {k: o.get(k) for k in fields}
    return o


def need(tabs, cfg):
    return read_tracker(tabs, cfg)


def cmd_rows(a, tabs, cfg):
    T = need(tabs, cfg)
    rows = T["rows"]
    if a.status:
        want = {norm_status(x) for x in a.status.split(",")}; rows = [r for r in rows if r["status"] in want]
    if a.ids:
        want = {x.strip().upper() for x in a.ids.split(",")}; rows = [r for r in rows if r["id"] in want]
    fields = a.fields.split(",") if a.fields else None
    return {"count": len(rows), "duplicates": T["dups"], "skipped_rows": T["skipped_rows"], "rows": [public_row(r, a.full, 0, fields) for r in rows]}


def cmd_open(a, tabs, cfg):
    T = need(tabs, cfg)
    op = [r for r in T["rows"] if r["is_open"]]
    counts = {}
    for r in T["rows"]:
        counts[r["status"]] = counts.get(r["status"], 0) + 1
    fields = a.fields.split(",") if a.fields else None
    return {"open_count": len(op), "counts_by_status": counts, "total_rows": len(T["rows"]), "unknown_status_rows": [r["id"] for r in T["rows"] if not r["status_known"]],
            "duplicates": T["dups"], "rows": [public_row(r, a.full, a.notes_tail, fields) for r in op]}


def chaser_candidates(T, now, window_h, led):
    out, unparsed = [], []
    for r in T["rows"]:
        if not r["is_open"]:
            continue
        w = r["chaser"]
        if not w or w["kind"] == "empty":
            continue
        if w["kind"] == "unparsed":
            unparsed.append({"id": r["id"], "status": r["status"], "title": r["title"], "chaser_raw": r["chaser_raw"]}); continue
        out.append((r, w))
    return out, unparsed


def load_sent_check(path):
    try:
        with open(path) as f:
            obj = json.load(f)
    except (OSError, ValueError) as e:
        raise InputError("cannot read sent-check file %s: %s" % (path, e))
    if not isinstance(obj, dict) or not isinstance(obj.get("results"), list):
        raise InputError("sent-check file %s must be JSON with a 'results' list" % path)
    by_id = {}
    for item in obj["results"]:
        if not isinstance(item, dict):
            continue
        tid = str(item.get("task_id") or "").strip().upper()
        if not tid:
            continue
        verdict = item.get("verdict")
        if verdict not in ("clear", "unclear", "none", "unknown"):
            verdict = "unknown"
        matches = item.get("matches") if isinstance(item.get("matches"), list) else []
        entry = {"verdict": verdict, "matches": list(matches)}
        if item.get("error"):
            entry["error"] = item["error"]
        by_id[tid] = entry
    return by_id


def cmd_chasers(a, tabs, cfg):
    T = need(tabs, cfg); now = now_from(a); led = load_ledger(a._ledger_paths or ledger_paths(cfg))
    sc_path = getattr(a, "sent_check_file", None)
    sc_map = load_sent_check(sc_path) if sc_path else None
    cands, unparsed = chaser_candidates(T, now, a.within_hours, led)
    horizon = now + timedelta(hours=a.within_hours); today = local_today(now)
    rows = []
    for r, w in cands:
        if w["due_utc"] > horizon:
            continue
        due_day = w["due_utc"].astimezone(LOCAL_TZ).date()
        bucket = "overdue" if due_day < today else ("today" if w["due_utc"] <= now else "soon")
        s = is_surfaced(led, r["id"], w["iso"])
        if a.only_unsurfaced and s:
            continue
        o = public_row(r); o.update({"due_at": iso_z(w["due_utc"]), "bucket": bucket, "surfaced": s, "ambiguous_date": w["ambiguous"]})
        if sc_map is not None:
            sc_hit = sc_map.get(r["id"])
            o["sent_check"] = dict(sc_hit) if sc_hit is not None else {"verdict": "not_checked"}
        rows.append(o)
    rows.sort(key=lambda o: (o["due_at"], o["id"]))
    res = {"now": iso_z(now), "within_hours": a.within_hours, "count": len(rows), "unsurfaced_count": sum(1 for o in rows if not o["surfaced"]), "chasers": rows,
           "unparsed_chasers": unparsed}
    if sc_map is not None:
        counts = {k: 0 for k in ("clear", "unclear", "none", "unknown", "not_checked")}
        for o in rows:
            v = o["sent_check"]["verdict"]
            counts[v] = counts.get(v, 0) + 1
        res["sent_check_clear"] = counts["clear"]
        res["sent_check_unclear"] = counts["unclear"]
        res["sent_check_none"] = counts["none"]
        res["sent_check_unknown"] = counts["unknown"]
        res["sent_check_not_checked"] = counts["not_checked"]
    return res


def cmd_sent_check_input(a, tabs, cfg):
    """Build sent_check.py input whose since is the REQUEST ARRIVAL time, never midnight.
    WA:<chat>/<doc> rows -> since "auto" + source_id (sent_check.py reads that message's occurred_at and thread).
    Other rows -> since "unknown" plus a _needs hint; the AI adds the request time (or inbound_message_id) from the
    thread, else sent_check.py returns verdict unknown (since_unknown). Data only; no judgement."""
    if not a.ids:
        raise InputError("sent-check-input needs --ids TSK-1,TSK-2")
    T = need(tabs, cfg)
    want = [x.strip().upper() for x in a.ids.split(",") if x.strip()]
    by = {r["id"]: r for r in T["rows"]}
    out = []
    for tid in want:
        r = by.get(tid)
        if r is None:
            out.append({"task_id": tid, "since": "unknown", "_needs": "row not found in the dump"}); continue
        sid = (r.get("source_id") or "").strip()
        m = re.match(r"^WA:([^/\s]+)/([^/\s]+)$", sid)
        if m:
            out.append({"task_id": tid, "since": "auto", "source_id": sid})
        elif sid.startswith("Gmail:"):
            out.append({"task_id": tid, "since": "unknown", "thread_id": sid[len("Gmail:"):], "source_id": sid,
                        "_needs": "request arrival time (RFC3339) as since, or inbound_message_id; otherwise the check returns unknown"})
        else:
            out.append({"task_id": tid, "since": "unknown", "source_id": sid,
                        "_needs": "one counterpart selector and the request arrival time; otherwise the check returns unknown"})
    return out


def cmd_templates(a, tabs, cfg):
    T = need(tabs, cfg) if "tracker" in tabs else None
    tp = read_templates(tabs)
    if tp is None:
        raise MissingColumn("no templates data supplied (--templates FILE or --dump FILE)")
    now = now_from(a); today = local_today(now); out = []
    for t in tp:
        w = t["next_due"]
        due = bool(t["active"] and w["kind"] in ("date", "datetime") and (w["due_utc"].astimezone(LOCAL_TZ).date() <= today if w["kind"] == "date" else w["due_utc"] <= now))
        o = {"id": t["id"], "sheet_row": t["sheet_row"], "active": t["active"], "allow_duplicate": t["allow_duplicate"], "title": t["title"], "priority": t["priority"],
             "workstream": t["workstream"], "cadence": t["cadence"], "last_minted": t["last_minted"], "next_due": w["iso"] or None, "next_due_raw": t["next_due_raw"],
             "next_due_kind": w["kind"], "due_today_or_earlier": due, "notes": t["notes"]}
        if T:
            o["open_rows_from_template"] = [r["id"] for r in T["rows"] if (r["source_id"] or "").strip() == "Template:" + t["id"] and r["status"] != "ARCHIVED"]
        out.append(o)
    return {"now": iso_z(now), "count": len(out), "templates": out}


def cmd_run_state(a, tabs, cfg):
    rs = read_run_state(tabs)
    if rs is None:
        raise MissingColumn("no run-state data supplied (--run-state FILE or --dump FILE)")
    return {"values": rs["values"], "duplicate_keys": rs["duplicates"]}


def cmd_next_due(a, tabs, cfg):
    T = need(tabs, cfg); now = now_from(a); led = load_ledger(a._ledger_paths or ledger_paths(cfg))
    cands, unparsed = chaser_candidates(T, now, 0, led)
    best, total_unsurfaced = None, 0
    items = []
    for r, w in cands:
        if not is_surfaced(led, r["id"], w["iso"]):
            items.append((w["due_utc"], "chaser", r["id"], w))
    tp = read_templates(tabs)
    if tp is not None:
        for t in tp:
            w = t["next_due"]
            if t["active"] and w["kind"] in ("date", "datetime") and not is_surfaced(led, t["id"], w["iso"]):
                items.append((w["due_utc"], "template", t["id"], w))
    items.sort(key=lambda x: (x[0], x[2]))
    detail = {"next_due": gate_form(items[0][3]) if items else "none", "source": ({"kind": items[0][1], "id": items[0][2]} if items else None),
              "unsurfaced_candidates": len(items), "templates_checked": tp is not None, "unparsed_chasers": unparsed, "now": iso_z(now)}
    return detail


def cmd_surfaced(a, tabs, cfg):
    lpaths = a._ledger_paths or ledger_paths(cfg)
    led = load_ledger(lpaths); ent = led.setdefault("entries", {})
    sub = a.sub
    if sub == "show":
        return {"count": len(ent), "entries": ent}
    if sub == "unmark":
        gone = [i for i in a.ids if ent.pop(i, None) is not None]
        save_ledger(led, lpaths); return {"unmarked": gone}
    T = need(tabs, cfg) if "tracker" in tabs else None
    tp = read_templates(tabs) if "templates" in tabs else None
    now = now_from(a); stamp = iso_z(now)
    cur = {}
    if T:
        for r in T["rows"]:
            if r["is_open"] and r["chaser"] and r["chaser"]["kind"] in ("date", "datetime"):
                cur[r["id"]] = r["chaser"]
    if tp:
        for t in tp:
            if t["active"] and t["next_due"]["kind"] in ("date", "datetime"):
                cur[t["id"]] = t["next_due"]
    if sub == "mark":
        done, unknown = [], []
        for i in a.ids:
            i = i.strip().upper()
            if i in cur:
                ent[i] = {"chaser": cur[i]["iso"], "surfaced_at": stamp, "by": a.by}; done.append(i)
            else:
                unknown.append(i)
        save_ledger(led, lpaths)
        return {"marked": done, "not_found_or_no_chaser": unknown}
    if sub == "seed":
        if not a.before:
            raise InputError("surfaced seed needs --before YYYY-MM-DD")
        cutoff = parse_when(a.before)
        if cutoff["kind"] != "date":
            raise InputError("--before must be a plain date YYYY-MM-DD")
        n = 0
        for i, w in cur.items():
            if w["due_utc"] < cutoff["due_utc"] and not is_surfaced(led, i, w["iso"]):
                ent[i] = {"chaser": w["iso"], "surfaced_at": stamp, "by": "seed<" + a.before}; n += 1
        save_ledger(led, lpaths)
        return {"seeded": n, "before": a.before, "total_entries": len(ent),
                "assumption": "every open chaser/template dated before %s is treated as already surfaced" % a.before}
    raise InputError("surfaced needs mark|seed|show|unmark")


def norm_for_compare(field, v):
    if v is None:
        v = ""
    if field == "done":
        b = parse_bool(v); return b if b is not None else v
    if field == "order":
        return parse_int(v) if v != "" else ""
    if field in ("chaser_date", "target_date"):
        w = parse_when(v)
        return w["iso"] if w["kind"] in ("date", "datetime") else (str(v).strip() if v != "" else "")
    if field in ("status", "priority"):
        return norm_status(str(v)) if field == "status" else str(v).strip().upper()
    if isinstance(v, str):
        return v.replace("\r\n", "\n")
    return v


def cmd_snapshot_diff(a, tabs, cfg):
    T = need(tabs, cfg)
    if "snapshot" not in T["colmap"]:
        raise MissingColumn("snapshot-diff needs the AI Proposal Snapshot column (N); read it too, e.g. --dump with a range N1:N<last>")
    now = now_from(a); res = {"rows_checked": 0, "rows_with_diffs": 0, "skipped_archived": 0, "no_snapshot": [], "unparseable_snapshot": [], "diffs": []}
    if a.sheet_modified:
        w = parse_when(a.sheet_modified)
        if w["kind"] == "datetime":
            age = (now - w["due_utc"]).total_seconds() / 60
            res["sheet_modified"] = {"iso": w["iso"], "age_minutes": round(age, 1), "within_15_minutes": age < 15}
    only = {x.strip() for x in a.ids.split(",") if x.strip()} if a.ids else None
    for r in T["rows"]:
        if only is not None and r["id"] not in only:
            continue
        if r["status"] == "ARCHIVED" and not a.include_archived:
            res["skipped_archived"] += 1; continue
        raw = r["snapshot_raw"]
        if not raw:
            res["no_snapshot"].append(r["id"]); continue
        try:
            snap = json.loads(raw)
            if not isinstance(snap, dict):
                raise ValueError("not an object")
        except ValueError:
            res["unparseable_snapshot"].append(r["id"]); continue
        res["rows_checked"] += 1
        fields = {}
        for f in BCOLS:
            live = {"status": r["status"], "order": r["order"], "priority": r["priority"], "done": r["done"], "title": r["title"], "sub_tasks": r["sub_tasks"],
                    "workstream": r["workstream"], "waiting_on": r["waiting_on"], "chaser_date": r["chaser_raw"], "target_date": r["target_raw"]}[f]
            if live is None:
                continue                  # column not in the dump: cannot compare
            lv, sv = norm_for_compare(f, live), norm_for_compare(f, snap.get(f))
            if lv != sv:
                if f == "sub_tasks" and not a.full_text:
                    ls, ss = str(lv), str(sv)
                    fields[f] = {"snapshot_len": len(ss), "live_len": len(ls), "live_extends_snapshot": ls.startswith(ss), "appended": ls[len(ss):][:600] if ls.startswith(ss) else None, "live_tail": ls[-300:]}
                else:
                    fields[f] = {"snapshot": sv, "live": lv}
        if fields:
            res["rows_with_diffs"] += 1
            lat = snap.get("last_agent_ts"); item = {"id": r["id"], "sheet_row": r["sheet_row"], "last_agent_ts": lat, "fields": fields}
            w = parse_when(lat) if lat else None
            if w and w["kind"] == "datetime":
                item["snapshot_age_minutes"] = round((now - w["due_utc"]).total_seconds() / 60, 1)
            res["diffs"].append(item)
    return res


# ---------------- delta-input ----------------
LINK_RE = re.compile(r"\b(WA|Gmail|Cal|Plaud|Email)\s*:\s*([^\s/,;)\]\}\"'<>]+)", re.I)
LINK_PREFIX = {"wa": "WA", "gmail": "Gmail", "cal": "Cal", "plaud": "Plaud", "email": "Email"}
DONE_PHRASE = re.compile(
    r"\bmarked\s+(?:as\s+)?done\b|\bconfirmed\s+done\b|\bsaid\s+(?:this\s+is\s+|it'?s\s+|that'?s\s+)?done\b|\bclosed\s+(?:as|it\s+as)\s+done\b"
    r"|(?:\u2192|->)\s*DONE\b|\bset\s+(?:to\s+)?DONE\b|\bmoved\s+to\s+DONE\b",
    re.I)
ALREADY_DONE = re.compile(r"\balready\s+(?:marked\s+(?:as\s+)?)?done\b|\bstays\s+DONE\b|\bdid\s+not\s+reopen\s+this\s+DONE|\bnot\s+(?:yet\s+)?(?:marked\s+)?done\b|\breopened\b", re.I)
REOPEN_PHRASE = re.compile(r"DONE\s*(?:\u2192|->)\s*(?:TO_DO|SUGGESTED|WAITING|BLOCKED)\b|\breopened\b|\bmoved\s+back\s+to\b", re.I)
NOTE_DATE_RE = re.compile(
    r"^\s*(?:[\u2022\-*]\s*)?(?:\[)?(\d{4}-\d{2}-\d{2}(?:[ T]\d{1,2}:\d{2}(?::\d{2})?(?:\s*(?:\u2013|-)\s*\d{1,2}:\d{2})?\s*(?:Z|GMT|BST|UTC)?)?"
    r"|\d{1,2}\s+[A-Za-z]{3,9}\.?\s+\d{4}(?:\s+\d{1,2}:\d{2}(?:\s*(?:\u2013|-)\s*\d{1,2}:\d{2})?\s*(?:GMT|BST|UTC)?)?)")


def conversation_links(text):
    """Ordered distinct conversation keys ('WA:<chat>', 'Gmail:<thread>', ...) mentioned in a cell. Message ids after '/' are dropped."""
    out = []
    for m in LINK_RE.finditer(text or ""):
        key = "%s:%s" % (LINK_PREFIX.get(m.group(1).lower(), m.group(1)), m.group(2).strip(".:"))
        if key not in out:
            out.append(key)
    return out


def _line_date(line):
    m = NOTE_DATE_RE.match(line or "")
    if not m:
        return None
    s = m.group(1)
    s = re.sub(r"(\d{1,2}:\d{2}(?::\d{2})?)\s*(?:\u2013|-)\s*\d{1,2}:\d{2}", r"\1", s)   # time range: use the start
    s = s.replace("T", " ") if re.match(r"\d{4}-\d{2}-\d{2}T", s) else s
    s = s.strip()
    zone = None
    mz = re.search(r"\s+(GMT|BST|UTC|Z)$", s, re.I)
    if mz and not re.match(r"\d{4}-", s):
        zone, s = mz.group(1), s[:mz.start()].strip()
    w = parse_when(s)
    if w["kind"] == "datetime" and zone:
        naive = w["due_utc"] + timedelta(hours=0)
        # parse_when read a zone-less text datetime as local; re-read it in the stated zone
        lon = naive.astimezone(LOCAL_TZ).replace(tzinfo=ZONES[zone.lower()])
        u = lon.astimezone(UTC)
        return {"iso": u.strftime("%Y-%m-%dT%H:%M:%SZ"), "kind": "datetime", "utc": u}
    if w["kind"] in ("date", "datetime"):
        return {"iso": w["iso"], "kind": w["kind"], "utc": w["due_utc"]}
    return None


def _utc_of(d):
    return d["utc"] if d else None


NOTE_START_RE = re.compile(r"(?<=[.\)])\s*(?=(?:\d{4}-\d{2}-\d{2}|\d{1,2}\s+(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)[a-z]*\.?\s+\d{4})\b)", re.I)


def _around(text, rx, n):
    """Excerpt of n chars around the first match of rx (so the done statement is visible)."""
    m = rx.search(text)
    if not m or len(text) <= n:
        return text[:n]
    s0 = max(0, m.start() - n // 3)
    return ("..." if s0 else "") + text[s0:s0 + n] + ("..." if s0 + n < len(text) else "")


def _note_lines(text):
    """Split a notes/sub-tasks cell into entries: newlines, plus entries that were run together without a newline."""
    out = []
    for ln in (text or "").split("\n"):
        out += [x for x in NOTE_START_RE.split(ln) if x.strip()]
    return out


def done_evidence(row, log_events):
    """Collect candidate evidence for WHEN a DONE row became done, from dated notes (M), dated sub-task bullets (G) and the
    Daily Change Log. Returns data only: the archive decision stays with the AI. Never uses last_agent_ts."""
    ev, undated = [], []
    for col, text in (("M", row.get("notes")), ("G", row.get("sub_tasks"))):
        for line in _note_lines(text):
            if not DONE_PHRASE.search(line) or ALREADY_DONE.search(line):
                continue
            d = _line_date(line)
            item = {"from": "notes" if col == "M" else "sub_tasks", "date": d["iso"] if d else None, "text": _around(line.strip(), DONE_PHRASE, 110)}
            (ev if d else undated).append(item if d else item)
    for e in log_events.get(row["id"], []):
        ev.append(e)
    dated = [e for e in ev if e.get("date")]
    def key(e):
        w = parse_when(e["date"])
        return w["due_utc"] or datetime.min.replace(tzinfo=UTC)
    dated.sort(key=key)
    chosen = dated[-1] if dated else None
    basis = "latest done statement" if dated else None
    if dated:
        # distinct dates: prefer the LATEST statement that the row became done (a reopen + later done moves the date forward)
        distinct = sorted({e["date"] for e in dated})
        reopened = []
        for col, text in (("M", row.get("notes")), ("G", row.get("sub_tasks"))):
            for line in _note_lines(text):
                if REOPEN_PHRASE.search(line) and not re.search(r"not\s+reopen|did\s+not\s+reopen|do\s+not\s+reopen", line, re.I):
                    d = _line_date(line)
                    reopened.append({"from": "notes" if col == "M" else "sub_tasks", "date": d["iso"] if d else None, "text": line.strip()[:160]})
        row["_reopen_mentions"] = reopened
    # latest dated line of any kind in notes/sub-tasks (a later note means the row was touched after it became done)
    last_note = None
    for col, text in (("M", row.get("notes")), ("G", row.get("sub_tasks"))):
        for line in _note_lines(text):
            d = _line_date(line)
            if d and (last_note is None or d["utc"] > last_note["utc"]):
                last_note = {"utc": d["utc"], "iso": d["iso"], "from": "notes" if col == "M" else "sub_tasks", "text": line.strip()[:160]}
    return dated, undated, chosen, last_note


def read_change_log(paths):
    """Daily Change Log dumps -> ({task_id: [events where the row became DONE]}, info)."""
    events, info = {}, {"files": [], "rows": 0, "incomplete": []}
    for p in paths or []:
        try:
            with open(p) as f:
                obj = json.load(f)
        except (OSError, ValueError) as e:
            raise InputError("cannot read change log %s: %s" % (p, e))
        ranges = obj.get("ranges") if isinstance(obj, dict) else None
        if ranges is None:
            raise InputError("change log %s is not a readRange dump" % p)
        for x in ranges:
            info["files"].append(os.path.basename(p))
            if x.get("nextCells") or obj.get("truncated"):
                info["incomplete"].append({"file": os.path.basename(p), "range": x.get("range"), "nextCells": x.get("nextCells"), "truncated": obj.get("truncated")})
            rows = list(csv.reader(io.StringIO((x.get("content") or "").lstrip("\ufeff"))))
            if not rows:
                continue
            hdr = [nh(h) for h in rows[0]]
            start = 1 if any("timestamp" in h for h in hdr) else 0
            def col(name, default):
                for i, h in enumerate(hdr):
                    if name in h:
                        return i
                return default
            ct, cj, cr, cs, cb = col("timestamp", 0), col("job", 1), col("rowschanged", 2), col("summary", 3), col("beforeafter", 4)
            for rr in rows[start:]:
                if len(rr) <= ct or not rr[ct].strip():
                    continue
                info["rows"] += 1
                ts = rr[ct].strip()
                ids = re.findall(r"TSK-\d+", rr[cr] if len(rr) > cr else "")
                summary = rr[cs] if len(rr) > cs else ""
                ba = None
                if len(rr) > cb and rr[cb].strip():
                    try:
                        ba = json.loads(rr[cb])
                    except ValueError:
                        ba = None
                for tid in dict.fromkeys(ids):
                    became = False; detail = None
                    if isinstance(ba, dict):
                        node = ba.get(tid)
                        if node is None and isinstance(ba.get("updated"), dict):
                            node = ba["updated"].get(tid)
                        if isinstance(node, dict):
                            before = (node.get("before") or {}).get("status") if isinstance(node.get("before"), dict) else None
                            after = (node.get("after") or {}).get("status") if isinstance(node.get("after"), dict) else None
                            if after == "DONE" and before != "DONE":
                                became, detail = True, "%s -> DONE" % (before or "?")
                            elif after is None and tid in (ba.get("created") or []) and False:
                                pass
                    if not became and isinstance(ba, dict) is False or not became:
                        # summary fallback: 'TSK-x ... DONE' with a done verb, only when the row lists this id
                        if re.search(r"(?:\u2192|->)\s*DONE\b|\bmarked\s+(?:as\s+)?done\b|\bset\s+to\s+DONE\b|\bstatus\s+DONE\b", summary, re.I) and len(ids) == 1:
                            became, detail = True, "summary: " + summary[:120]
                    if became:
                        w = parse_when(ts)
                        events.setdefault(tid, []).append({"from": "change_log", "date": w["iso"] if w["kind"] in ("date", "datetime") else None,
                                                           "text": "%s | %s" % (detail, summary[:140])})
    return events, info


def cmd_delta_input(a, tabs, cfg):
    T = need(tabs, cfg)
    tab = T["tab"]; cm = T["colmap"]
    now = now_from(a)
    warnings = []
    col_letter = {v: k for k, v in cm.items()}
    def read_for(r, key):
        if key not in cm:
            return False
        return bool(tab.covered.get((r, cm[key]))) or bool(tab.get(r, cm[key]))
    # coverage of the Task ID column: how far down was column A read?
    idc = cm["id"]
    a_rows = [r for (r, c) in tab.covered if c == idc]
    a_covered_to = max(a_rows) if a_rows else None
    last_task_row = max([r["sheet_row"] for r in T["rows"]] or [0])
    for inc in tab.incomplete:
        warnings.append("dump %s range %s was cut (nextCells %s): page it before relying on this input" % (inc["file"], inc["range"], inc["nextCells"]))
    a_contig = 1
    while tab.covered.get((a_contig + 1, idc)):
        a_contig += 1
    a_gaps = [r for r in range(a_contig + 1, (a_covered_to or 0) + 1) if not tab.covered.get((r, idc))]
    if a_covered_to is not None and a_covered_to <= 600:
        warnings.append("column A (Task ID) was read only down to row %d: new rows can land below row 600; read A1:A and L1:L well past the last used row" % a_covered_to)
    if a_gaps:
        warnings.append("column A (Task ID) was not read for rows %d-%d between the rows that were read: tasks there would be missed; read A%d:A%d"
                        % (a_gaps[0], a_gaps[-1], a_gaps[0], a_gaps[-1]))
    if a_covered_to is not None and last_task_row >= a_covered_to:
        warnings.append("the last task row (%d) is the last row read in column A (%d): there may be more rows below; read further down" % (last_task_row, a_covered_to))
    below = [r for r in T["rows"] if r["sheet_row"] > 600]
    log_events, log_info = read_change_log(getattr(a, "change_log", None) or [])
    for inc in log_info["incomplete"]:
        warnings.append("change log dump %s is incomplete (nextCells %s, truncated %s): done dates from the log may be missing" % (inc["file"], inc["nextCells"], inc["truncated"]))
    rows_out, archived, links_out, done_out = [], [], [], []
    missing_gm = []
    for r in T["rows"]:
        sr = r["sheet_row"]
        g_read, m_read = read_for(sr, "sub_tasks"), read_for(sr, "notes")
        src_links = conversation_links(r["source_id"])
        g_links = conversation_links(r["sub_tasks"]) if g_read else []
        m_links = conversation_links(r["notes"]) if m_read else []
        all_links = list(dict.fromkeys(src_links + g_links + m_links))
        only_gm = [k for k in all_links if k not in src_links]
        if not (g_read and m_read):
            missing_gm.append(r["id"])
        link_entry = {"id": r["id"], "status": r["status"], "source_id": r["source_id"], "conversations": all_links}
        if only_gm:
            link_entry["only_in_g_or_m"] = only_gm
        if not (g_read and m_read):
            link_entry["g_read"], link_entry["m_read"] = g_read, m_read
        if only_gm or not (g_read and m_read):
            links_out.append(link_entry)       # only tasks where G/M add a conversation (or G/M were not read)
        if r["status"] == "ARCHIVED":
            archived.append({"id": r["id"], "sheet_row": sr, "source_id": r["source_id"], "conversations": all_links})
            continue
        o = public_row(r)
        for k in ("chaser_raw", "target_raw", "chaser_kind", "status_known"):   # compact: the raw/derived duplicates are not needed for matching
            if k in o and (k == "status_known" and o[k] is True or k != "status_known" and (o.get(k) or "") == (o.get(k.split("_")[0]) or "")):
                o.pop(k)
        rows_out.append(o)
        if r["status"] == "DONE":
            dated, undated, latest, last_note = done_evidence(r, log_events)
            e = {"id": r["id"], "sheet_row": sr, "done_checkbox": r["done"], "done_date": latest["date"] if latest else None,
                 "done_date_from": latest["from"] if latest else None, "evidence": dated, "undated_done_mentions": undated}
            if latest:
                w = parse_when(latest["date"])
                e["days_since_done"] = round((now - w["due_utc"]).total_seconds() / 86400, 2) if w["due_utc"] else None
            else:
                e["days_since_done"] = None
                e["note"] = "done date not found in dated notes, sub-tasks%s: leave unarchived" % (" or the change log" if log_info["files"] else " (no change log supplied)")
            if last_note:
                e["last_dated_note"] = {"date": last_note["iso"], "from": last_note["from"], "text": last_note["text"]}
                if latest and last_note["utc"] > parse_when(latest["date"])["due_utc"]:
                    e["note_after_done"] = True
            if not (g_read and m_read):
                e["g_read"], e["m_read"] = g_read, m_read
            if r.get("_reopen_mentions"):
                e["reopen_mentions"] = r["_reopen_mentions"]
            done_out.append(e)
    if missing_gm:
        warnings.append("G and/or M not read for %d row(s) (e.g. %s): conversation links that live only in G/M cannot be listed for them; read G and M for those rows"
                        % (len(missing_gm), ", ".join(missing_gm[:8])))
    counts = {}
    for r in T["rows"]:
        counts[r["status"]] = counts.get(r["status"], 0) + 1
    return {
        "generated_at": iso_z(now), "data_only": "prepared input for the AI pass; no status is decided here",
        "counts_by_status": counts, "last_task_row": last_task_row, "column_a_read_to_row": a_covered_to, "column_a_read_continuously_to_row": a_contig,
        "tasks_below_row_600": [{"id": r["id"], "sheet_row": r["sheet_row"], "status": r["status"]} for r in below],
        "rows": rows_out,
        "rows_note": "every non-ARCHIVED row, including DONE and DISMISSED, so a new message can be matched to it. A DONE or closed row is matched and noted, never reopened by the delta on its own.",
        "archived_match_list": archived,
        "archived_note": "ARCHIVED rows: id, source and conversation links only (including links found only in G/M), for the duplicate guard.",
        "conversation_links": links_out,
        "done_rows_archive_evidence": done_out,
        "archive_rule": "Existing rule only: DONE + Done? ticked + no reopen or note for 14 days -> ARCHIVED, counted from when the task became done (dated notes or Daily Change Log), never last_agent_ts; no done date -> leave unarchived. DISMISSED is not auto-archived by the existing rule. The AI decides.",
        "change_log": log_info, "duplicates": T["dups"], "warnings": warnings,
    }


def next_task_id(T, extra=0):
    mx = max([int(r["id"][4:]) for r in T["rows"]] or [0]) + 1 + extra
    return "TSK-%03d" % mx


def cmd_next_id(a, tabs, cfg):
    T = need(tabs, cfg); return {"next_id": next_task_id(T), "max_existing": max([r["id"] for r in T["rows"]] or [None], key=lambda x: int(x[4:]) if x else -1)}


def cmd_source_id(a, tabs, cfg):
    T = need(tabs, cfg); want = a.source_id.strip().lower()
    hits = [{"id": r["id"], "status": r["status"]} for r in T["rows"] if (r["source_id"] or "").strip().lower() == want]
    return {"source_id": a.source_id, "exists": bool(hits), "rows": hits}


def cmd_normalize(a, tabs, cfg):
    out = []
    for v in a.values:
        w = parse_when(v); out.append({"raw": v, "kind": w["kind"], "iso": w["iso"], "format": w["fmt"], "ambiguous": w["ambiguous"], "due_at": iso_z(w["due_utc"]) if w["due_utc"] else None})
    return {"values": out}


# ---------------- payload generator ----------------
def snap_value(field, v):
    if field == "order":
        return parse_int(v) if v not in (None, "") else ""
    if field == "done":
        return bool(parse_bool(v))
    if field in ("chaser_date", "target_date"):
        w = parse_when(v); return w["iso"] if w["kind"] in ("date", "datetime") else (str(v).strip() if v not in (None, "") else "")
    return "" if v is None else v


def local_stamp(now):
    return now.astimezone(LOCAL_TZ).strftime("%Y-%m-%d %H:%M %Z")


def cmd_payload(a, tabs, cfg):
    try:
        with open(a.plan) as f:
            plan = json.load(f)
    except (OSError, ValueError) as e:
        raise InputError("cannot read plan: %s" % e)
    T = need(tabs, cfg); tcfg = cfg["tabs"]["tracker"]
    statuses, priorities = set(tcfg.get("statuses") or []), set(tcfg.get("priorities") or [])
    now = parse_when(plan["now"])["due_utc"] if plan.get("now") else now_from(a); stamp = iso_z(now)
    by_id = {r["id"]: r for r in T["rows"]}
    letter = {}
    cols_cfg = {v: k for k, v in (tcfg.get("columns") or {}).items()}
    for k, h in KEY_TO_HEADER.items():
        letter[k] = cols_cfg.get(h) or (idx_to_col(T["colmap"][k]) if k in T["colmap"] else None)
    for k in ("status", "order", "priority", "done", "title", "sub_tasks", "workstream", "waiting_on", "chaser_date", "target_date", "source_id", "notes", "snapshot"):
        if letter.get(k) is None:
            raise MissingColumn("no column letter known for %s (add it to config.json tabs.tracker.columns)" % k)
        if k in T["colmap"] and idx_to_col(T["colmap"][k]) != letter[k]:
            raise MissingColumn("header %s is in column %s in the dump but config.json says %s; fix config.json or the dump range" % (KEY_TO_HEADER[k], idx_to_col(T["colmap"][k]), letter[k]))
    out = {"now": stamp, "writes": [], "appends": [], "ids_changed": [], "new_ids": [], "rejected": [], "warnings": []}
    changes_audit, created_audit = {}, {}
    sheet = T["tab"].title or tcfg["title"]
    SETTABLE = ["status", "order", "priority", "done", "title", "sub_tasks", "workstream", "waiting_on", "chaser_date", "target_date", "source_id"]
    for u in plan.get("updates") or []:
        rid = str(u.get("id", "")).strip().upper(); row = by_id.get(rid)
        if not row:
            out["rejected"].append({"what": rid or "?", "reason": "no such Task ID in the dump"}); continue
        unread = [k for k in BCOLS if (row[k] if k not in ("chaser_date", "target_date") else row[k.replace("_date", "_raw")]) is None]
        if unread:
            out["rejected"].append({"what": rid, "reason": "the AI Proposal Snapshot is rebuilt from B-K, but %s (%s) not in the dump for this row; read %s%d:%s%d for it and add that as another --dump" % (
                ", ".join(unread), "columns" if len(unread) > 1 else "column", letter[unread[0]], row["sheet_row"], letter[unread[-1]], row["sheet_row"])}); continue
        cur = {"status": row["status"], "order": row["order"], "priority": row["priority"], "done": row["done"], "title": row["title"], "sub_tasks": row["sub_tasks"] or "",
               "workstream": row["workstream"], "waiting_on": row["waiting_on"], "chaser_date": row["chaser_raw"], "target_date": row["target_raw"], "source_id": row["source_id"],
               "notes": row["notes"] or ""}
        new = dict(cur); sets = dict(u.get("set") or {}); bad = None
        for k, v in sets.items():
            if k not in SETTABLE:
                bad = "field %r is not settable" % k; break
            if k == "status":
                v = norm_status(v)
                if statuses and v not in statuses:
                    bad = "status %r not in %s" % (v, sorted(statuses)); break
            elif k == "priority":
                v = str(v).strip().upper()
                if v and priorities and v not in priorities:
                    bad = "priority %r not in %s" % (v, sorted(priorities)); break
            elif k == "done":
                b = parse_bool(v)
                if b is None:
                    bad = "done %r is not a boolean" % (v,); break
                v = b
            elif k == "order":
                v = parse_int(v)
                if v != "" and not isinstance(v, int):
                    bad = "order %r is not an integer" % (v,); break
            elif k in ("chaser_date", "target_date"):
                w = parse_when(v)
                if w["kind"] == "unparsed":
                    bad = "%s %r is not a date I can parse" % (k, v); break
                v = w["iso"] if w["kind"] != "empty" else ""
            new[k] = v
        if bad:
            out["rejected"].append({"what": rid, "reason": bad}); continue
        if "status" in sets and "done" not in sets and new["status"] != cur["status"]:
            new["done"] = new["status"] in DONE_TICKED          # Done? checkbox follows status (delta.md / nightly.md)
        if (u.get("append_sub_tasks") and row["sub_tasks"] is None) or (u.get("append_notes") and row["notes"] is None):
            out["rejected"].append({"what": rid, "reason": "append needs the existing Sub-Tasks (G) / Notes (M) text but that column is not in the dump; read G%d / M%d and add it as another --dump" % (row["sheet_row"], row["sheet_row"])}); continue
        if u.get("append_sub_tasks"):
            new["sub_tasks"] = (cur["sub_tasks"] or "").rstrip() + ("\n" if (cur["sub_tasks"] or "").strip() else "") + u["append_sub_tasks"]
        if u.get("append_notes"):
            new["notes"] = (cur["notes"] or "").rstrip() + ("\n" if (cur["notes"] or "").strip() else "") + u["append_notes"]
        changed = [k for k in new if norm_for_compare(k, new[k]) != norm_for_compare(k, cur[k])]
        snap = {f: snap_value(f, new.get(f)) for f in SNAP_FIELDS if f != "last_agent_ts"}
        snap["last_agent_ts"] = stamp
        snap_json = json.dumps({k: snap[k] for k in SNAP_FIELDS}, ensure_ascii=False, separators=(",", ":"))
        # one write per row over B..N; null = untouched
        c0, c1 = col_to_idx("B"), col_to_idx("N")
        vals = [None] * (c1 - c0 + 1)
        def setv(key, v):
            vals[col_to_idx(letter[key]) - c0] = v
        for k in changed:
            setv(k, new[k] if new[k] is not None else "")
        setv("snapshot", snap_json)
        first = idx_to_col(c0)
        out["writes"].append({"sheet": sheet, "cells": "%s%d:%s%d" % (first, row["sheet_row"], idx_to_col(c1), row["sheet_row"]), "values": [vals], "parseInput": False,
                              "purpose": "update %s (%s)" % (rid, ", ".join(changed) or "snapshot only")})
        out["ids_changed"].append(rid)
        if changed:
            changes_audit[rid] = {"before": {k: cur[k] for k in changed}, "after": {k: new[k] for k in changed}}
    # new rows
    existing_src = {(r["source_id"] or "").strip().lower(): r["id"] for r in T["rows"] if (r["source_id"] or "").strip()}
    n_new = 0
    for nr in plan.get("new_rows") or []:
        src = (nr.get("source_id") or "").strip()
        if src and src.lower() in existing_src:
            out["rejected"].append({"what": nr.get("title", "new row"), "reason": "duplicate_source_id: %s already on %s (idempotency, any status)" % (src, existing_src[src.lower()])}); continue
        status = norm_status(nr.get("status") or "SUGGESTED")
        if statuses and status not in statuses:
            out["rejected"].append({"what": nr.get("title"), "reason": "status %r invalid" % status}); continue
        pr = str(nr.get("priority") or "MEDIUM").strip().upper()
        if priorities and pr not in priorities:
            out["rejected"].append({"what": nr.get("title"), "reason": "priority %r invalid" % pr}); continue
        dates, bad = {}, None
        for k in ("chaser_date", "target_date"):
            w = parse_when(nr.get(k))
            if w["kind"] == "unparsed":
                bad = "%s %r not parseable" % (k, nr.get(k)); break
            dates[k] = w["iso"] if w["kind"] != "empty" else ""
        if bad or not (nr.get("title") or "").strip():
            out["rejected"].append({"what": nr.get("title") or "new row", "reason": bad or "title is required"}); continue
        tid = next_task_id(T, n_new); n_new += 1
        order = parse_int(nr["order"]) if nr.get("order") not in (None, "") else int(tid[4:])
        after = {"status": status, "order": order, "priority": pr, "done": status in DONE_TICKED, "title": nr["title"], "sub_tasks": nr.get("sub_tasks") or "", "workstream": nr.get("workstream") or "",
                 "waiting_on": nr.get("waiting_on") or "", "chaser_date": dates["chaser_date"], "target_date": dates["target_date"]}
        snap = dict(after); snap["last_agent_ts"] = stamp
        snap_json = json.dumps({k: snap[k] for k in SNAP_FIELDS}, ensure_ascii=False, separators=(",", ":"))
        rowvals = [tid, status, order, pr, after["done"], after["title"], after["sub_tasks"], after["workstream"], after["waiting_on"], dates["chaser_date"], dates["target_date"], src, nr.get("notes") or "", snap_json]
        out["appends"].append({"sheet": sheet, "cells": "A1:N", "values": [rowvals], "parseInput": False, "purpose": "new row %s" % tid})
        out["new_ids"].append(tid)
        if src:
            existing_src[src.lower()] = tid
        created_audit[tid] = {k: after[k] for k in ("status", "priority", "title", "workstream", "chaser_date", "target_date")}; created_audit[tid]["source_id"] = src
    # change log
    lg = plan.get("log")
    if lg:
        ids = lg.get("rows_changed") or (out["ids_changed"] + out["new_ids"])
        audit = {"job": lg.get("job"), "last_agent_ts": stamp}
        if lg.get("cursor_before") is not None or lg.get("cursor_after") is not None:
            audit["cursor"] = {"before": lg.get("cursor_before"), "after": lg.get("cursor_after")}
        if created_audit:
            audit["created"] = created_audit
        if changes_audit:
            audit["updated"] = changes_audit
        audit.update(lg.get("audit_extra") or {})
        log_sheet = cfg["tabs"]["changeLog"]["title"]
        out["appends"].append({"sheet": log_sheet, "cells": "A1:E", "values": [[local_stamp(now), lg.get("job"), ", ".join(ids), lg.get("summary") or "", json.dumps(audit, ensure_ascii=False)]],
                               "parseInput": False, "purpose": "Daily Change Log row"})
    # run state
    rsp = plan.get("run_state")
    if rsp:
        rs = read_run_state(tabs)
        if rs is None:
            out["warnings"].append("run_state requested but no Run State dump given; nothing built")
        else:
            sets = {}
            pre = rsp.get("preset")
            reset = {"consecutive_failures": 0, "last_error": "", "failure_notified": False}
            if pre == "delta_success":
                if rsp.get("cursor") is None:
                    raise InputError("preset delta_success needs run_state.cursor")
                sets.update({"last_delta_scan_ts": stamp, "last_changes_cursor": int(rsp["cursor"]), "last_success_ts": stamp}); sets.update(reset)
            elif pre == "brief_success":
                sets.update({"last_brief_ts": stamp, "last_success_ts": stamp}); sets.update(reset)
            elif pre == "nightly_success":
                sets.update({"last_nightly_ts": stamp, "last_success_ts": stamp}); sets.update(reset)
            elif pre:
                raise InputError("unknown run_state preset %r" % pre)
            sets.update(rsp.get("set") or {})
            notes = rsp.get("notes") or {}
            rs_sheet = cfg["tabs"]["runState"]["title"]
            vcol = idx_to_col(rs["value_col"])
            for k, v in sets.items():
                if k not in rs["rows"]:
                    out["warnings"].append("Run State has no key %r (not written)" % k); continue
                out["writes"].append({"sheet": rs_sheet, "cells": "%s%d" % (vcol, rs["rows"][k]), "values": [[v]], "parseInput": False, "purpose": "Run State %s" % k})
                if k in notes and rs["notes_col"] is not None:
                    out["writes"].append({"sheet": rs_sheet, "cells": "%s%d" % (idx_to_col(rs["notes_col"]), rs["rows"][k]), "values": [[notes[k]]], "parseInput": False, "purpose": "Run State %s note" % k})
            if rs["duplicates"]:
                out["warnings"].append("Run State has duplicate keys %s; the FIRST occurrence of each was written" % sorted({d["key"] for d in rs["duplicates"]}))
    return out


# ---------------- self-test ----------------
def self_test():
    global LOCAL_TZ
    orig_tz = LOCAL_TZ
    LOCAL_TZ = ZoneInfo("Europe/London")
    ok = True
    def check(c, m):
        nonlocal ok
        print(("PASS " if c else "FAIL ") + m); ok = ok and c
    W = lambda s: parse_when(s)
    check(W("46362")["iso"] == "2026-12-06" and W("46362")["fmt"] == "excel_serial", "Excel serial 46362 -> 2026-12-06")
    check(W("46362.5")["kind"] == "datetime" and W("46362.5")["iso"] == "2026-12-06T12:00:00Z", "Excel serial with fraction -> datetime (London 12:00 in winter)")
    check(W("2026-12-14")["kind"] == "date" and W("2026-12-14")["due_utc"] == datetime(2026, 12, 14, tzinfo=UTC), "ISO date due 00:00 London (= 00:00Z in winter)")
    check(W("2026-07-14")["due_utc"] == datetime(2026, 7, 13, 23, 0, tzinfo=UTC), "ISO date in summer due 23:00Z the day before (BST)")
    check(W("2026-11-28 12:31 GMT")["iso"] == "2026-11-28T12:31:00Z", "'YYYY-MM-DD HH:MM GMT'")
    check(W("2026-07-01 12:31 BST")["iso"] == "2026-07-01T11:31:00Z", "BST suffix converted to UTC")
    check(W("2026-12-14T09:00:00Z")["iso"] == "2026-12-14T09:00:00Z" and W("2026-12-14T09:00:00+01:00")["iso"] == "2026-12-14T08:00:00Z", "RFC3339 Z and offset")
    check(W("2026-12-14 15:30")["iso"] == "2026-12-14T15:30:00Z", "naive datetime = London local")
    check(W("14/12/2026")["iso"] == "2026-12-14" and W("14/12/2026 09:30")["iso"] == "2026-12-14T09:30:00Z", "UK d/m/Y with and without time")
    check(W("12/13/2026")["iso"] == "2026-12-13" and W("12/13/2026")["fmt"] == "us_numeric", "m/d/Y accepted only when unambiguous (month > 12)")
    check(W("04/12/2026")["ambiguous"] and W("04/12/2026")["iso"] == "2026-12-04", "ambiguous d/m flagged, UK order used")
    check(W("7 Dec 2026")["iso"] == "2026-12-07" and W("7th December 2026")["iso"] == "2026-12-07" and W("Mon 7 Dec 2026")["iso"] == "2026-12-07" and W("Dec 7, 2026")["iso"] == "2026-12-07", "textual dates incl. ordinals and weekday")
    check(W("Mon 7 Dec")["kind"] == "unparsed" and W("ASAP")["kind"] == "unparsed" and W("31/02/2026")["kind"] == "unparsed", "no-year / words / impossible dates are unparsed, never guessed")
    check(W("")["kind"] == "empty" and W("  ")["kind"] == "empty", "empty")
    ISO = parse_when
    check(norm_status("to do") == "TO_DO" and norm_status("In-Progress ") == "IN_PROGRESS", "status normalisation")
    # ---- fixtures ----
    TRK_AL = (
        'Task ID,Bucket / Status,Order,Priority,Done?,Task Title,Sub-Tasks,Workstream / Area,Waiting On / Blocked By,Check-In / Chaser Date,Target Completion Date,Source ID\n'
        'TSK-001,TO_DO,1,HIGH,FALSE,"Multi-line, ""quoted"" title","line1\nline2",Home,,2026-12-06,2026-12-07,WA:abc/1\n'
        'TSK-002,WAITING,2,MEDIUM,FALSE,Wait for reply,,Work,Bob,46362,46368,Gmail:t1\n'
        'TSK-003,DONE,3,LOW,TRUE,Done thing,,Home,,2026-12-01,,Manual:2026-12-01\n'
        'TSK-004,SUGGESTED,4,HIGH,FALSE,Suggested today,,Home,,2026-12-14,2026-12-15,WA:def/2\n'
        'TSK-005,SUGGESTED,5,LOW,FALSE,Chaser later today,,Home,,2026-12-14 15:00,,WA:def/3\n'
        'TSK-006,BLOCKED,6,LOW,FALSE,Words as date,,Home,,ASAP,,WA:def/4\n'
        'TSK-007,ARCHIVED,7,LOW,TRUE,Old,,Home,,2026-11-01,,Manual:old\n'
        ',,,,,,,,,,,\n'
        'TSK-008,to do,8,HIGH,FALSE,Odd status case,,Home,,2026-12-14,,Manual:x\n'
    )
    snap = lambda d: json.dumps(d, separators=(",", ":"))
    S1 = snap({"status": "TO_DO", "order": 1, "priority": "HIGH", "done": False, "title": 'Multi-line, "quoted" title', "sub_tasks": "line1", "workstream": "Home", "waiting_on": "", "chaser_date": "2026-12-06", "target_date": "2026-12-07", "last_agent_ts": "2026-12-14T00:10:00Z"})
    S2 = snap({"status": "WAITING", "order": "2", "priority": "MEDIUM", "done": "FALSE", "title": "Wait for reply", "sub_tasks": "", "workstream": "Work", "waiting_on": "Bob", "chaser_date": "2026-12-06", "target_date": "2026-12-10", "last_agent_ts": "2026-12-14T00:10:00Z"})
    col_n = 'AI Proposal Snapshot\n"%s"\n"%s"\n\n\n\n\n\n\n\n' % (S1.replace('"', '""'), S2.replace('"', '""'))
    dump = {"ranges": [{"sheet": "Task and Chaser Tracker", "range": "'Task and Chaser Tracker'!A1:L4", "content": "\n".join(TRK_AL.split("\n")[:4])},
                       {"sheet": "Task and Chaser Tracker", "range": "'Task and Chaser Tracker'!A4:L12", "content": "\n".join(TRK_AL.split("\n")[4:]).rstrip("\n")},   # continuation page (nextCells)
                       {"sheet": "Task and Chaser Tracker", "range": "'Task and Chaser Tracker'!N1:N12", "content": col_n},                                              # column slice
                       {"sheet": "Task and Chaser Tracker", "range": "'Task and Chaser Tracker'!M1:M3", "content": "Notes & Context Log\nn1\nn2\n"},
                       {"sheet": "Recurring Task Templates", "range": "'Recurring Task Templates'!A1:J4", "content": "Template ID,Active?,Allow Duplicate?,Title,Priority,Workstream,Cadence (cron or text),Last Minted,Next Due Date,Notes\nTMP-001,TRUE,FALSE,Daily check,HIGH,Purchasing,daily,2026-12-13,2026-12-14,note\nTMP-002,FALSE,TRUE,Off,LOW,X,weekly,,2026-12-01,\n,FALSE,FALSE\n"},
                       {"sheet": "Run State", "range": "'Run State'!A1:C12", "content": "Key,Value,Notes\nlast_delta_scan_ts,2026-12-13T21:59:00Z,n\nlast_changes_cursor,316065,n\nlast_success_ts,x,\nconsecutive_failures,0,\nlast_error,,\nfailure_notified,FALSE,\nlast_brief_ts,2026-12-13T07:58:00Z,\nlast_nightly_ts,y,\nlast_brief_ts,2026-12-06T07:58:00.000Z\nlast_success_ts,old\n"}]}
    import tempfile
    tmp = tempfile.mkdtemp(); dp = os.path.join(tmp, "dump.json")
    with open(dp, "w") as f:
        json.dump(dump, f)
    cfg = load_config("/nonexistent")
    LOCAL_TZ = ZoneInfo("Europe/London")
    tabs = load_dumps([dp], cfg, [])
    T = read_tracker(tabs, cfg)
    ids = [r["id"] for r in T["rows"]]
    check(ids == ["TSK-001", "TSK-002", "TSK-003", "TSK-004", "TSK-005", "TSK-006", "TSK-007", "TSK-008"], "continuation page + blank junk row merged; 8 rows (got %s)" % ids)
    r1 = T["rows"][0]
    check(r1["title"] == 'Multi-line, "quoted" title' and r1["sub_tasks"] == "line1\nline2", "multi-line and quoted cells parsed")
    check(r1["snapshot_raw"] is not None and T["rows"][1]["snapshot_raw"] is not None and T["rows"][2]["snapshot_raw"] in (None, ""), "column slice N merged by absolute position")
    check(T["rows"][1]["chaser"]["iso"] == "2026-12-06" and T["rows"][1]["chaser"]["fmt"] == "excel_serial", "serial in the chaser column read as a date")
    check(T["rows"][7]["status"] == "TO_DO" and T["rows"][7]["is_open"], "status 'to do' normalised to TO_DO")
    check(r1["sheet_row"] == 2 and T["rows"][3]["sheet_row"] == 5, "sheet row numbers follow the ranges")
    class NS:  # argparse stand-in
        def __init__(s, **k): s.__dict__.update(dict(now="2026-12-14T10:00:00Z", within_hours=2, only_unsurfaced=False, sent_check_file=None, status=None, ids=None, fields=None, full=False, notes_tail=0, _ledger_paths=[os.path.join(tmp, "led.json")], sheet_modified=None, include_archived=False, full_text=False)); s.__dict__.update(k)
    o = cmd_open(NS(), tabs, cfg)
    check(o["open_count"] == 6 and o["counts_by_status"].get("DONE") == 1 and o["counts_by_status"].get("ARCHIVED") == 1, "open rows exclude DONE/ARCHIVED (6 open)")
    ch = cmd_chasers(NS(), tabs, cfg)
    cid = [c["id"] for c in ch["chasers"]]
    check("TSK-004" in cid and "TSK-001" in cid and "TSK-002" in cid and "TSK-003" not in cid and "TSK-007" not in cid, "chasers: today and overdue, closed rows excluded")
    check("TSK-005" not in cid, "chaser at 15:00 not due at 10:00 (outside the 2h window)")
    ch2 = cmd_chasers(NS(now="2026-12-14T13:30:00Z"), tabs, cfg)
    check("TSK-005" in [c["id"] for c in ch2["chasers"]] and [c["bucket"] for c in ch2["chasers"] if c["id"] == "TSK-005"] == ["soon"], "chaser inside the 2h window is 'soon'")
    check(ch["unparsed_chasers"] and ch["unparsed_chasers"][0]["id"] == "TSK-006", "unparseable chaser listed, not guessed")
    bk = {c["id"]: c["bucket"] for c in ch["chasers"]}
    check(bk["TSK-001"] == "overdue" and bk["TSK-004"] == "today", "buckets overdue vs today")
    check("sent_check_clear" not in ch and all("sent_check" not in c for c in ch["chasers"]), "chasers output unchanged when --sent-check-file is absent")
    sc_fixture = {"checked_at": "2026-12-14T13:29:00Z", "results": [
        {"task_id": "TSK-001", "verdict": "clear", "coverage": {"status": "ok"}, "matches": [{"channel": "email", "document_id": "d1", "occurred_at": "2026-12-14T12:00:00Z", "thread_id": "t1", "subject": "Re: Hi", "match": "thread_link", "confidence": "clear", "reasons": ["in_reply_to"]}], "error": None},
        {"task_id": "TSK-002", "verdict": "unclear", "coverage": {"status": "ok"}, "matches": [{"channel": "email", "document_id": "d2", "occurred_at": "2026-12-14T11:00:00Z", "thread_id": "t2", "subject": "Other", "match": "counterpart_only", "confidence": "unclear", "reasons": ["address_only"]}], "error": None},
        {"task_id": "TSK-004", "verdict": "none", "coverage": {"status": "ok"}, "matches": [], "error": None},
        {"task_id": "TSK-008", "verdict": "unknown", "coverage": {"status": "unknown"}, "matches": [], "error": "tool_missing"},
    ], "summary": {"clear": 1, "unclear": 1, "none": 1, "unknown": 1}}
    sc_path = os.path.join(tmp, "sent_check.json")
    with open(sc_path, "w") as f:
        json.dump(sc_fixture, f)
    ch_sc = cmd_chasers(NS(now="2026-12-14T13:30:00Z", sent_check_file=sc_path), tabs, cfg)
    check([c["id"] for c in ch_sc["chasers"]] == [c["id"] for c in ch2["chasers"]], "--sent-check-file keeps exact same chaser rows and order (never drops rows)")
    sc_by = {c["id"]: c["sent_check"] for c in ch_sc["chasers"]}
    check(sc_by["TSK-001"]["verdict"] == "clear" and len(sc_by["TSK-001"]["matches"]) == 1 and sc_by["TSK-002"]["verdict"] == "unclear" and sc_by["TSK-004"]["verdict"] == "none" and sc_by["TSK-008"]["verdict"] == "unknown" and sc_by["TSK-008"]["error"] == "tool_missing" and sc_by["TSK-005"] == {"verdict": "not_checked"}, "sent_check attached per task_id; missing ids get not_checked")
    check(ch_sc["sent_check_clear"] == 1 and ch_sc["sent_check_unclear"] == 1 and ch_sc["sent_check_none"] == 1 and ch_sc["sent_check_unknown"] == 1 and ch_sc["sent_check_not_checked"] == 1, "sent_check_* counts attached")
    try:
        cmd_chasers(NS(sent_check_file=os.path.join(tmp, "missing.json")), tabs, cfg)
        check(False, "missing --sent-check-file must fail")
    except InputError:
        check(True, "missing --sent-check-file raises InputError")
    # ledger / next-due
    nd = cmd_next_due(NS(), tabs, cfg)
    check(nd["next_due"] == "2026-12-06" and nd["source"]["id"] == "TSK-001", "next-due = earliest unsurfaced (overdue counts)")
    cmd_surfaced(NS(sub="seed", before="2026-12-14", by="t", ids=[]), tabs, cfg)
    nd = cmd_next_due(NS(), tabs, cfg)
    check(nd["next_due"] == "2026-12-14" and nd["source"]["id"] in ("TMP-001", "TSK-004", "TSK-008"), "after seeding overdue as surfaced, next-due = today's earliest unsurfaced (got %s %s)" % (nd["next_due"], nd["source"]))
    cmd_surfaced(NS(sub="mark", ids=["TSK-004", "TMP-001", "TSK-008", "TSK-999"], by="delta"), tabs, cfg)
    nd = cmd_next_due(NS(), tabs, cfg)
    check(nd["next_due"] == "2026-12-14T15:00:00Z" and nd["source"]["id"] == "TSK-005", "marked items drop out; next unsurfaced is the 15:00 chaser")
    cmd_surfaced(NS(sub="mark", ids=["TSK-005"], by="delta"), tabs, cfg)
    nd = cmd_next_due(NS(), tabs, cfg)
    check(nd["next_due"] == "none", "everything surfaced => none (the gate can go quiet)")
    # changed chaser date => no longer surfaced
    T2 = json.loads(json.dumps(dump)); T2["ranges"][0]["content"] = T2["ranges"][0]["content"].replace("2026-12-06,2026-12-07", "2026-12-20,2026-12-21", 1)
    p2 = os.path.join(tmp, "d2.json"); json.dump(T2, open(p2, "w"))
    nd2 = cmd_next_due(NS(), load_dumps([p2], cfg, []), cfg)
    check(nd2["next_due"] == "2026-12-20", "a re-dated chaser counts as not surfaced again")
    tp = cmd_templates(NS(), tabs, cfg)
    check(tp["count"] == 2 and tp["templates"][0]["due_today_or_earlier"] and not tp["templates"][1]["due_today_or_earlier"], "templates: junk row ignored, inactive not due, active due today")
    rs = cmd_run_state(NS(), tabs, cfg)
    check(rs["values"]["last_brief_ts"] == "2026-12-13T07:58:00Z" and len(rs["duplicate_keys"]) == 2, "Run State duplicates reported, first occurrence wins")
    # snapshot diff
    sd = cmd_snapshot_diff(NS(), tabs, cfg)
    d1 = [d for d in sd["diffs"] if d["id"] == "TSK-001"][0]
    check(set(d1["fields"]) == {"sub_tasks"} and d1["fields"]["sub_tasks"]["live_extends_snapshot"], "snapshot diff: TSK-001 only sub_tasks differs (appended text)")
    d2 = [d for d in sd["diffs"] if d["id"] == "TSK-002"][0]
    check(set(d2["fields"]) == {"target_date"}, "snapshot diff: order '2' vs 2, done 'FALSE' vs false and serial 46362 vs '2026-12-06' are equal; only target_date differs (got %s)" % sorted(d2["fields"]))
    check("TSK-004" in sd["no_snapshot"] and sd["skipped_archived"] == 1, "no-snapshot rows listed; ARCHIVED skipped")
    sd2 = cmd_snapshot_diff(NS(sheet_modified="2026-12-14T09:50:00Z"), tabs, cfg)
    check(sd2["sheet_modified"]["within_15_minutes"] is True, "grace-window flag computed from sheet modified time")
    # header robustness
    reord = {"ranges": [{"sheet": "Task and Chaser Tracker", "range": "A1:D3", "content": "Task Title,Task ID,Priority,Bucket / Status\nHello,TSK-010,HIGH,WAITING\nWorld,TSK-011,LOW,DONE\n"}]}
    p3 = os.path.join(tmp, "d3.json"); json.dump(reord, open(p3, "w"))
    T3 = read_tracker(load_dumps([p3], cfg, []), cfg)
    check([ (r["id"], r["status"], r["title"]) for r in T3["rows"]] == [("TSK-010", "WAITING", "Hello"), ("TSK-011", "DONE", "World")], "columns found by header name, reordered/missing columns fine")
    try:
        nh_tab = Tab("tracker"); nh_tab.add_csv("TSK-001,TO_DO\n")
        read_tracker({"tracker": nh_tab}, cfg)
        check(False, "headerless dump must fail")
    except MissingColumn:
        check(True, "missing header row => MissingColumn error, no fixed-index guessing")
    # delta-style cheap read (no G/M) + single-cell G read for the row to update
    cheap = {"ranges": [{"sheet": "Task and Chaser Tracker", "range": "A1:F4", "content": "Task ID,Bucket / Status,Order,Priority,Done?,Task Title\nTSK-001,TO_DO,1,HIGH,FALSE,One\nTSK-002,WAITING,2,LOW,FALSE,Two\nTSK-003,DONE,3,LOW,TRUE,Three\n"}]}
    pc = os.path.join(tmp, "cheap.json"); json.dump(cheap, open(pc, "w"))
    plan_c = {"now": "2026-12-14T10:30:00Z", "updates": [{"id": "TSK-002", "set": {"priority": "HIGH"}}]}
    ppc = os.path.join(tmp, "plan_c.json"); json.dump(plan_c, open(ppc, "w"))
    try:
        rejected = cmd_payload(NS(plan=ppc), load_dumps([pc], cfg, []), cfg)["rejected"]
    except MissingColumn:
        rejected = [{"reason": "missing column"}]
    check(rejected and "not in the dump for this row" in rejected[0]["reason"], "update refused when B-K columns needed to rebuild the snapshot (here G..K) were not read (would corrupt the snapshot)")
    gcell = {"ranges": [{"sheet": "Task and Chaser Tracker", "range": "G3", "content": "old text"}]}
    pg = os.path.join(tmp, "g.json"); json.dump(gcell, open(pg, "w"))
    Tc = read_tracker(load_dumps([pc, pg], cfg, []), cfg)
    check(Tc["rows"][1]["sub_tasks"] == "old text", "single-cell G read (no header cell) resolved through the config.json column letters")
    check(cmd_next_id(NS(), tabs, cfg)["next_id"] == "TSK-009" and cmd_source_id(NS(source_id="manual:old"), tabs, cfg)["exists"], "next-id and case-insensitive Source ID lookup (any status)")
    # payload
    plan = {"now": "2026-12-14T10:30:00Z", "updates": [{"id": "TSK-002", "set": {"status": "TO_DO", "chaser_date": "15/12/2026"}, "append_sub_tasks": "• 2026-12-14: reply came", "append_notes": "2026-12-14: note"},
                                                         {"id": "TSK-001", "set": {"status": "DONE"}}, {"id": "TSK-404", "set": {"status": "DONE"}}, {"id": "TSK-003", "set": {"status": "BOGUS"}}],
            "new_rows": [{"title": "New thing", "chaser_date": "2026-12-16", "source_id": "WA:new/1", "notes": "n"}, {"title": "Dup", "source_id": "WA:abc/1"}],
            "log": {"job": "delta", "summary": "s", "cursor_before": 1, "cursor_after": 2}, "run_state": {"preset": "delta_success", "cursor": 316200}}
    pp = os.path.join(tmp, "plan.json"); json.dump(plan, open(pp, "w"))
    pay = cmd_payload(NS(plan=pp), tabs, cfg)
    w2 = [w for w in pay["writes"] if w["purpose"].startswith("update TSK-002")][0]
    check(w2["cells"] == "B3:N3" and w2["values"][0][0] == "TO_DO" and w2["values"][0][8] == "2026-12-15" and w2["values"][0][1] is None, "update = one B:N write for the row, ISO date, untouched cells null")
    check(w2["values"][0][4] is None and w2["values"][0][5] == "• 2026-12-14: reply came" and w2["values"][0][11] == "n2\n2026-12-14: note", "sub-tasks and notes (M) appended after the existing text with a newline")
    sj = json.loads(w2["values"][0][-1])
    check(list(sj) == SNAP_FIELDS and sj["status"] == "TO_DO" and sj["done"] is False and sj["order"] == 2 and sj["chaser_date"] == "2026-12-15" and sj["last_agent_ts"] == "2026-12-14T10:30:00Z", "snapshot keys/order/types match the existing format, last_agent_ts = now")
    w1 = [w for w in pay["writes"] if w["purpose"].startswith("update TSK-001")][0]
    check(w1["values"][0][3] is True, "status DONE ticks Done? automatically")
    check({r["what"] for r in pay["rejected"]} >= {"TSK-404", "TSK-003", "Dup"}, "unknown id, invalid status and duplicate Source ID rejected with reasons")
    check(pay["new_ids"] == ["TSK-009"], "new row gets next Task ID")
    ap = [x for x in pay["appends"] if x["purpose"].startswith("new row")][0]["values"][0]
    check(ap[0] == "TSK-009" and ap[1] == "SUGGESTED" and ap[4] is False and ap[9] == "2026-12-16" and len(ap) == 14, "new row is a full A:N row with snapshot")
    lg = [x for x in pay["appends"] if x["purpose"] == "Daily Change Log row"][0]["values"][0]
    check(lg[0] == "2026-12-14 10:30 GMT" and lg[1] == "delta" and "TSK-002" in lg[2] and json.loads(lg[4])["updated"]["TSK-002"]["before"]["status"] == "WAITING", "change-log row: London timestamp, ids, Before->After JSON")
    rsw = {w["purpose"]: w for w in pay["writes"] if w["purpose"].startswith("Run State")}
    check(rsw["Run State last_changes_cursor"]["cells"] == "B3" and rsw["Run State last_changes_cursor"]["values"] == [[316200]], "Run State preset writes the cursor to the first (live) key row")
    check(any("duplicate keys" in w for w in pay["warnings"]), "duplicate Run State keys warned about")
    check(all(not any(isinstance(v, str) and "mcp-token" in v for v in row) for w in pay["writes"] for row in w["values"]), "no token material in payloads")
    # delta-input
    import tempfile
    tmpd = tempfile.mkdtemp()
    hdr = "Task ID,Bucket / Status,Order,Priority,Done?,Task Title,Sub-Tasks,Workstream / Area,Waiting On / Blocked By,Check-In / Chaser Date,Target Completion Date,Source ID,Notes & Context Log,AI Proposal Snapshot"
    lines = [hdr,
             'TSK-001,SUGGESTED,1,HIGH,FALSE,Group follow up,"In the Contact A 1:1 (WA:11111111111111111111111111111111/abc) they asked",PS,,,WA:22222222222222222222222222222222/2a3d,note,{}',
             'TSK-002,DONE,2,LOW,TRUE,Old done,,H,,,,Manual:x,"2026-11-20: Owner confirmed done in chat.",{}',
             'TSK-003,DONE,3,LOW,TRUE,Done no date,,H,,,,Manual:y,no dated done statement here,{}',
             'TSK-004,DISMISSED,4,LOW,FALSE,Dismissed,,H,,,,Manual:z,"2026-11-01: Dismissed by owner.",{}',
             'TSK-005,ARCHIVED,5,LOW,TRUE,Archived,,H,,,,Manual:a,"Seen in the Contact B 1:1 (WA:99999999999999@lid/2849)",{}']
    lines += [",,,,,,,,,,,,, "] * (1014 - len(lines) - 1)
    lines.append("TSK-216,SUGGESTED,216,HIGH,FALSE,Far row,,H,,,,WA:33333333333333333333333333333333/7ab0,,{}")
    full = os.path.join(tmpd, "full.json")
    json.dump({"ranges": [{"sheet": "Task and Chaser Tracker", "range": "'Task and Chaser Tracker'!A1:N1100", "content": "\n".join(lines)}]}, open(full, "w"))
    class DA: pass
    da = DA(); da.now = "2026-12-16T11:00:00Z"; da.change_log = []
    di = cmd_delta_input(da, load_dumps([full], load_config(), []), load_config())
    ids = [r["id"] for r in di["rows"]]
    check(di["tasks_below_row_600"] == [{"id": "TSK-216", "sheet_row": 1014, "status": "SUGGESTED"}] and "TSK-216" in ids, "delta-input: task below row 600 found and listed")
    check({"TSK-002", "TSK-003", "TSK-004"} <= set(ids) and "TSK-005" not in ids, "delta-input: DONE and DISMISSED stay in rows; ARCHIVED left out of rows")
    l1 = [e for e in di["conversation_links"] if e["id"] == "TSK-001"]
    check(bool(l1) and l1[0].get("only_in_g_or_m") == ["WA:11111111111111111111111111111111"], "delta-input: conversation linked only in Sub-Tasks (G) is listed")
    a5 = [e for e in di["archived_match_list"] if e["id"] == "TSK-005"][0]
    check("WA:99999999999999@lid" in a5["conversations"], "delta-input: archived match list includes a conversation link found only in Notes")
    de = {e["id"]: e for e in di["done_rows_archive_evidence"]}
    check(de["TSK-002"]["done_date"] == "2026-11-20" and de["TSK-003"]["done_date"] is None and "leave unarchived" in de["TSK-003"].get("note", ""), "delta-input: done date from dated note; missing done date -> leave unarchived")
    check("TSK-004" not in de, "delta-input: DISMISSED is not an archive candidate")
    short2 = os.path.join(tmpd, "short2.json")
    json.dump({"ranges": [{"sheet": "Task and Chaser Tracker", "range": "'Task and Chaser Tracker'!A1:F600", "content": "Task ID,Bucket / Status,Order,Priority,Done?,Task Title\nTSK-001,SUGGESTED,1,HIGH,FALSE,Group follow up"}]}, open(short2, "w"))
    di2 = cmd_delta_input(da, load_dumps([short2], load_config(), []), load_config())
    check(any("only down to row 600" in w for w in di2["warnings"]), "delta-input: warns when column A was read only to row 600")
    class SA: pass
    sa = SA(); sa.ids = "TSK-216,TSK-001,TSK-999"
    si = {e["task_id"]: e for e in cmd_sent_check_input(sa, load_dumps([full], load_config(), []), load_config())}
    check(si["TSK-216"]["since"] == "auto" and si["TSK-216"]["source_id"].startswith("WA:"), "sent-check-input: WA row -> since auto + source_id (no midnight)")
    check(si["TSK-001"]["since"] == "unknown" and "_needs" in si["TSK-001"], "sent-check-input: non-WA row -> since unknown + _needs")
    check(si["TSK-999"]["since"] == "unknown", "sent-check-input: missing row -> unknown")
    LOCAL_TZ = orig_tz
    print("task_bookkeeping self-test: " + ("OK" if ok else "FAILED"))
    return 0 if ok else 1


# ---------------- CLI ----------------
def main(argv=None):
    ap = argparse.ArgumentParser(description="Sheet parsing and payload building for the Task Manager routines (data only).")
    ap.add_argument("cmd", nargs="?", choices=["rows", "open", "chasers", "templates", "run-state", "next-due", "surfaced", "snapshot-diff", "next-id", "source-id-exists", "normalize-date", "payload", "delta-input", "sent-check-input"])
    ap.add_argument("rest", nargs="*")
    ap.add_argument("--dump", action="append", default=[]); ap.add_argument("--tracker", action="append", default=[]); ap.add_argument("--templates", action="append", default=[]); ap.add_argument("--run-state", action="append", default=[])
    ap.add_argument("--now"); ap.add_argument("--config"); ap.add_argument("--self-test", action="store_true")
    ap.add_argument("--status"); ap.add_argument("--ids"); ap.add_argument("--fields"); ap.add_argument("--full", action="store_true"); ap.add_argument("--notes-tail", type=int, default=0)
    ap.add_argument("--within-hours", type=float, default=2.0); ap.add_argument("--only-unsurfaced", action="store_true"); ap.add_argument("--sent-check-file"); ap.add_argument("--json", action="store_true")
    ap.add_argument("--before"); ap.add_argument("--by", default="delta"); ap.add_argument("--source-id"); ap.add_argument("--plan")
    ap.add_argument("--change-log", action="append", default=[]); ap.add_argument("--include-archived", action="store_true"); ap.add_argument("--full-text", action="store_true"); ap.add_argument("--sheet-modified"); ap.add_argument("--ledger")
    a = ap.parse_args(argv)
    if a.self_test:
        return self_test()
    if not a.cmd:
        ap.error("a subcommand is required")
    a._ledger_paths = [a.ledger] if a.ledger else None
    cfg = load_config(a.config)
    a.sub = None; a.values = []
    if a.cmd == "surfaced":
        if not a.rest or a.rest[0] not in ("mark", "seed", "show", "unmark"):
            print(json.dumps({"error": "surfaced needs mark|seed|show|unmark"})); return 2
        a.sub, a.ids = a.rest[0], a.rest[1:]
    elif a.cmd == "normalize-date":
        a.values = a.rest
    try:
        inputs = [("tracker", x) for x in a.tracker] + [("templates", x) for x in a.templates] + [("run_state", x) for x in a.run_state]
        tabs = load_dumps(a.dump, cfg, inputs) if (a.dump or inputs) else {}
        fn = {"rows": cmd_rows, "open": cmd_open, "chasers": cmd_chasers, "templates": cmd_templates, "run-state": cmd_run_state, "next-due": cmd_next_due, "surfaced": cmd_surfaced,
              "snapshot-diff": cmd_snapshot_diff, "next-id": cmd_next_id, "source-id-exists": cmd_source_id, "normalize-date": cmd_normalize, "payload": cmd_payload, "delta-input": cmd_delta_input, "sent-check-input": cmd_sent_check_input}[a.cmd]
        res = fn(a, tabs, cfg)
    except MissingColumn as e:
        print(json.dumps({"error": str(e), "kind": "missing_column_or_tab"})); return 3
    except InputError as e:
        print(json.dumps({"error": str(e)})); return 2
    if a.cmd == "next-due" and not a.json:
        print(res["next_due"])
    else:
        print(json.dumps(res, ensure_ascii=False))
    return 0


if __name__ == "__main__":
    sys.exit(main())
