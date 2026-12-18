# Module 3: Task Manager (Google Sheets + Helper Scripts)

A personal task, chaser, and morning-briefing system backed by a 4-tab Google Sheet as the system of record, a cheap fail-open change gate, deterministic Python helper scripts, and AI playbooks.

## What's Included

- **`SHEET_SPEC.md`** — Exact schema for the 4-tab Google Sheet (`Task and Chaser Tracker`, `Daily Change Log`, `Run State`, `Recurring Task Templates`).
- **`ROUTINES.md`** — Copy-ready scheduled routine definitions (Morning Brief, Hourly Delta Check, Nightly Diff-Learning, Inactivity Check-In, Monthly Audit).
- **`playbooks/`** — Operating instructions and templates for your assistant:
  - `delta.md` — Hourly gated delta check, sent-first verification, batch writes, and notifications.
  - `brief.md` — Daily morning brief with calendar free-slot analysis.
  - `nightly.md` — Silent nightly snapshot diffing, preference learning, order resequencing, and 14-day auto-archive.
  - `checkin.md` — Optional inactivity check-in with mandatory sent-first check.
  - `reply-handling.md` — Handling chat commands (`accept`, `dismiss`, `done`, snooze, new tasks).
  - `format.md` — Consistent phone-friendly message formatting.
  - `preferences.md` — Starter user preferences template (updated by nightly learning).
  - `config.example.json` — Generic runtime configuration template (copy to `config.json`, git-ignored).
  - `skip_list.example.json` — Generic chat exclusion template (copy to `skip_list.json`, git-ignored).
  - `TOOLS.md` — Cached MCP tool schemas (refreshed by `scripts/probe_tools.py`).
  - `README.md` & `gate_README.md` — Detailed helper script and gate documentation.
- **`scripts/`** — Zero-dependency Python 3 (stdlib only) data helpers and Bash wrappers:
  - `tm_mcp.py` — Shared MCP HTTP client, token-bucket rate limiter, and `config.json` loader.
  - `delta_gate.py` / `delta_gate.sh` — Fail-open change gate.
  - `fetch_changes.py` — Thread-first context-layer fetcher with `--group-history` and `--merge-history`.
  - `recheck.py` — Read-only mid-run feed recheck.
  - `sent_check.py` — Fail-closed sent-first verifier.
  - `task_bookkeeping.py` — Sheet parser, chaser/template checker, snapshot differ, and `payload` generator.
  - `probe_tools.py` — Refreshes `TOOLS.md` from MCP `tools/list`.
  - `context-send/` — Single-command email draft/verify/approve/poll/cancel CLI (`send-email.sh`, `status.sh`, `cancel.sh`).
- **`skills/`** — Thin skill recipes for your assistant (`task-write`, `context-email-send`).

## Quick Setup

1. Create the 4-tab Google Sheet following [SHEET_SPEC.md](SHEET_SPEC.md).
2. Copy `playbooks/config.example.json` to `config.json` and fill in your `spreadsheetId`, `ownerName` / `ownerNames`, `timezone`, `calendars`, and `contextLayer` settings (or set `TM_MCP_ENDPOINT`, `TM_READ_TOKEN_FILE`, `TM_DRAFTER_TOKEN_FILE`, `TM_TIMEZONE`).
3. Copy `playbooks/skip_list.example.json` to `skip_list.json` and add any noisy broadcast groups to exclude.
4. Verify all scripts locally:
   ```bash
   for s in delta_gate.py fetch_changes.py probe_tools.py recheck.py sent_check.py task_bookkeeping.py; do
     python3 scripts/$s --self-test
   done
   ```
5. Refresh `playbooks/TOOLS.md` (`python3 scripts/probe_tools.py --out playbooks/TOOLS.md`) if using Module 1/2.
6. Seed `Run State` `last_changes_cursor` and run `bash scripts/delta_gate.sh --commit --cursor <tip> --next-due none`.
7. Create the scheduled routines from [ROUTINES.md](ROUTINES.md).
