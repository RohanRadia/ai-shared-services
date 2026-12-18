# Task Delta Gate (`delta_gate.py` / `delta_gate.sh`)

Cheap "has anything changed?" gate in front of the hourly Task Manager delta check. It contains **no judgement or priority logic**: per source it only answers "has anything changed since the last committed run?" and **fails open**: any error, timeout, or uncheckable source counts as changed (exit `10`).

The playbook that drives it is `delta.md` (see Step 0).

## Interface

Check (default):

```bash
bash scripts/delta_gate.sh        # --sheet-modified T is optional, informational only
```

| Exit | Stdout | Meaning |
|---|---|---|
| `0` | `{"changed": false}` | Nothing new in any wake source. End the routine silently; no AI work. |
| `10` | JSON (below) | Something changed, a chaser/template is due within 2h, or a source is unknown. Run the AI pass on only what it lists. |

Exit `10` output shape:

```json
{
  "changed": true,
  "checked_at": "<RFC3339>",
  "reasons": ["changes_feed", "source_health", "due", "unknown:<source>"],
  "sources": {
    "changes_feed": {
      "changed": true,
      "from_cursor": 100,
      "next_cursor": 112,
      "count": 12,
      "truncated": false,
      "by_source": {"whatsapp": 11, "email": 1},
      "items": [{"ID": 101, "Source": "whatsapp", "Entity": "document", "EntityID": "...", "Op": "upsert", "Summary": "...", "CreatedAt": "..."}]
    },
    "source_health": {"changed": false, "not_ok": [], "previous": null, "current": null},
    "due": {"due_soon": false, "next_due_at": "<ISO or null>", "minutes_until": 495}
  },
  "unknown": [{"source": "<name>", "unknown": true, "error": "<text>"}],
  "info": {
    "sheet": {"wakes": false, "supplied": false, "previous": null},
    "sent_email_window": {"since": "<last commit>", "basis": "..."}
  },
  "note": "..."
}
```

Commit (after the AI pass finishes all sheet writes; the gate never touches the canonical Run State cursor in Google Sheets):

```bash
bash scripts/delta_gate.sh --commit --cursor N [--sheet-modified T] [--next-due ISO|YYYY-MM-DD|none]
```

Exit `0` and `{"committed": true, ...}` on success; exit `2` on usage error or nothing to commit. Always pass `--cursor N` matching the value written to Run State `last_changes_cursor` (the cursor this run actually processed and handled — never a newer live tip). A commit without `--cursor` leaves the committed feed cursor unchanged and reports `"cursor_unchanged"`, preventing gaps.

Mid-run re-check (read-only):

```bash
bash scripts/delta_gate.sh --recheck --cursor N [--fetch]
```

Returns anything new since cursor `N` plus the `tip` of what it returned (`recheck.py`). `--cursor` is required and positive (never `0`). Exit `0` nothing new, `10` new or unknown (fail open), `2` usage error. Use at most once per run (`delta.md` Step 0).

## Wake Sources

| Source | How it is checked | Cost |
|---|---|---|
| `changes_feed` | Context-layer `changes_since` from the committed cursor (email, WhatsApp, calendar, contacts, transcripts). Up to 5 pages of 200. | ~0.5s |
| `source_health` | Context-layer `source_health`: status and quarantine count per source vs committed fingerprint. | ~0.5s |
| `sheet` | **Not a wake source.** Optional `--sheet-modified` is logged under `info.sheet` only and never wakes a run. Every run that starts still reads the sheet as input. | none |
| `due` | Local cache written by `--commit --next-due` (earliest unsurfaced chaser or template due date). Due within 2h → changed. Missing or >26h old → unknown → changed. | local |

Fail-open cases (always exit `10`): missing state file or unseeded cursor, context layer unreachable or returning 401/403/5xx, stale/missing due cache, or script timeout/crash.

## State

`gate_state.json` lives next to `delta_gate.py` (and optionally mirrors to `stateBackupDir` configured in `config.json` or `TM_STATE_BACKUP_DIR`; newest `updated_at` wins). Keep `gate_state.json` out of git (it is runtime state). A check that finds changes does not advance the committed cursor, so a failed AI pass is automatically retried on the next run.

## Operation

- First run (or after resetting state): seed the cursor with `bash scripts/delta_gate.sh --commit --cursor <Run State last_changes_cursor> --next-due <X>`.
- Test hooks: `--now <RFC3339>` overrides the clock; `GATE_ENDPOINT_TEST` overrides the MCP endpoint; `--verbose` prints elapsed time to stderr; `--self-test` runs offline unit tests.
- Uses Python 3 standard library only and reads the MCP endpoint, timezone, and read token path from `config.json` (or `TM_MCP_ENDPOINT`, `TM_READ_TOKEN_FILE`, `TM_TIMEZONE`).
