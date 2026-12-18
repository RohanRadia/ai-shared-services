# Task Manager Routines (`ROUTINES.md`)

Generic scheduled routine definitions for your AI assistant (e.g., Grok Bot Routines). Adjust schedules to your own timezone (configured in `config.json` `timezone`) and update the workspace paths to match where you installed `modules/task-manager/`.

> **Tip:** Before activating these routines for the first time, seed `Run State` `last_changes_cursor` to the live feed tip and run `bash scripts/delta_gate.sh --commit --cursor <tip> --next-due none`.

---

## 1. Morning Brief

- **Name:** `Task Manager — Morning Brief`
- **Schedule:** Daily at `08:00` local time (`0 8 * * *`)
- **Destination:** Owner's primary chat
- **Prompt:**
  ```text
  Run the Morning Brief playbook at <workspace>/task-manager/playbooks/brief.md,
  formatting output strictly per <workspace>/task-manager/playbooks/format.md.
  Read config.json and preferences.md first. Use scripts/task_bookkeeping.py and
  scripts/sent_check.py (plus native Sent mail if configured) for the sent-first
  check before listing reply tasks or due chasers. Pull today's events from all
  calendars listed in config.json. After sending the brief, mark reported chasers
  surfaced, write Run State and Daily Change Log via payload --plan
  (preset brief_success), and commit delta_gate.sh with the exact processed cursor
  and --next-due.
  ```

---

## 2. Hourly Delta Check (Behind Gate)

- **Name:** `Task Manager — Hourly Delta Check`
- **Schedule:** Hourly during active hours, e.g. `08:00–22:00` local time (`0 8-22 * * *`)
- **Destination:** Owner's primary chat (silent on no-op or when nothing meets the notify criteria)
- **Prompt:**
  ```text
  Run the Delta playbook at <workspace>/task-manager/playbooks/delta.md,
  formatting any notification per <workspace>/task-manager/playbooks/format.md.
  Start at Step 0 by running `bash <workspace>/task-manager/scripts/delta_gate.sh`.
  If exit code is 0 ({"changed": false}), end silently immediately with no sheet
  reads, no writes, and no chat message.
  If exit code is 10, fetch details with scripts/fetch_changes.py --group-history,
  read the tracker to well past the last used row via scripts/task_bookkeeping.py
  delta-input, run the sent-first check (Section 4b) before surfacing any chaser,
  apply batch updates via payload --plan (preset delta_success), commit the gate
  with the exact handled cursor and --next-due, and notify the owner ONLY if
  Section 6 criteria are met.
  ```

---

## 3. Nightly Diff-Learning & Housekeeping

- **Name:** `Task Manager — Nightly Learning`
- **Schedule:** Daily at `00:00` local time (`0 0 * * *`)
- **Destination:** Silent (never message the owner except on the 2-consecutive-failure rule)
- **Prompt:**
  ```text
  Run the Nightly Diff-Learning playbook at <workspace>/task-manager/playbooks/nightly.md.
  Stay completely silent unless consecutive_failures reaches 2 (delta.md Section 1).
  Read tracker columns A1:L and N1:N down to well past the last used row, run
  scripts/task_bookkeeping.py snapshot-diff, record any clear recurring owner
  correction patterns in playbooks/preferences.md (dated), sync Done? checkboxes,
  resequence active Order values, auto-archive DONE rows untouched for 14 days
  (using dated done evidence, never last_agent_ts), reset AI Proposal Snapshots
  to live values, log one Daily Change Log row (Job nightly), update Run State
  (preset nightly_success), and commit delta_gate.sh with the processed cursor
  and --next-due.
  ```

---

## 4. Inactivity Check-In (Optional)

- **Name:** `Task Manager — Inactivity Check-In`
- **Schedule:** Optional mid-afternoon or evening nudge, e.g. weekdays at `16:30` local time (`30 16 * * 1-5`)
- **Destination:** Owner's primary chat (silent if nothing remains after sent-first check)
- **Prompt:**
  ```text
  Run the Inactivity Check-In playbook at <workspace>/task-manager/playbooks/checkin.md,
  formatted per <workspace>/task-manager/playbooks/format.md.
  Before nudging the owner about any overdue reply or due chaser, run the mandatory
  sent-first check (scripts/task_bookkeeping.py sent-check-input -> scripts/sent_check.py,
  plus native Sent mail if configured). Suppress items with verdict "clear" (update
  the sheet instead), note "unclear" items, and flag "unknown" items as
  "sent check unavailable". Stay completely silent if nothing remains to nudge.
  ```

---

## 5. Monthly Helper Scripts & Gate Audit

- **Name:** `Task Manager — Monthly Audit`
- **Schedule:** First Monday of every month at `09:00` local time (`0 9 1-7 * 1`)
- **Destination:** Owner's primary chat (brief summary only if issues or drift are found)
- **Prompt:**
  ```text
  Run the monthly Task Manager audit (see playbooks/README.md and playbooks/delta.md):
  1. Run `--self-test` on every helper script in <workspace>/task-manager/scripts/
     (delta_gate.py, fetch_changes.py, probe_tools.py, recheck.py, sent_check.py,
     task_bookkeeping.py).
  2. Run `python3 scripts/probe_tools.py --out playbooks/TOOLS.md` and check for
     any MCP schema changes.
  3. Review the past month's Daily Change Log entries for helper errors, gate
     fallbacks, or duplicate Run State keys.
  4. Verify skip_list.json still matches the owner's intended exclusions.
  5. Perform one AI-only delta check over the most recent window (bypassing the
     gate) and compare against what gated runs processed to verify nothing was missed.
  6. Log the audit result in Daily Change Log (Job: audit) and send the owner a
     short summary only if fixes or attention are needed.
  ```
