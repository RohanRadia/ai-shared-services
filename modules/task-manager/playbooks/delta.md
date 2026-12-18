# Delta Playbook (Hourly Behind the Gate)

**Formatting: follow `format.md` exactly (overrides Shape below where they differ).**

Run this on your hourly delta schedule (default 08:00–22:00 in the timezone from `config.json`, after Step 0). Do not message anyone except as specified below. All times are converted to the configured timezone (`config.json` `timezone`) before writing notes or notifying the owner.

If Step 0 says to continue, read `config.json` and `preferences.md`, then read the spreadsheet tabs using the read recipe below.

## Step 0 — Run the Gate First

Before reading anything else, ask the gate whether anything changed. The gate is a deterministic script with no judgement in it; it answers "has anything changed since the last committed run?" per source and fails open.

1. Sheet edits do not wake the delta. Do **not** call Drive `getFileMetadata` before the gate. The gate's wake sources are the changes feed (new email, WhatsApp including outgoing WhatsApp, calendar, contacts, transcripts), source health, and due chasers/templates; those fail open. A sheet-only edit waits for the next run started by one of those, or for the morning brief or nightly job.
2. Run `bash scripts/delta_gate.sh` (about 1–3s). `--sheet-modified` is optional and informational only (`info.sheet`); a changed, missing, or bad value never wakes a run.
3. Exit `0` with `{"changed": false}` → **end silently now.** Do not read the sheet, write Run State, write a change-log row, or message anyone. (Gated no-op runs do not update `last_delta_scan_ts`; the heartbeat is `last_gate_run` in `gate_state.json`.)
4. Exit `10` → something changed or could not be checked. The JSON explains why:
   - `sources.changes_feed.items` (new context-layer changes, with `from_cursor`/`next_cursor`): analyse only these. If `sources.changes_feed.truncated` is true, the gate hit its page cap: `next_cursor` is the tip of what it returned, items after it were not fetched, and you must not commit past `next_cursor`. Save the gate's stdout to a file and fetch details with the helper:
     `python3 scripts/fetch_changes.py --json-file <gate_output.json> --group-history --out fetch.json`
     (`--group-history` lists each conversation's recent messages once under `conversations` instead of repeating them on every item).
   - `sources.source_health` changed or `not_ok` non-empty: note it; handle a degraded/down source per Section 1.
   - The sheet is still an **input** on every run that starts: always read the tracker to the last used row (read recipe below) and apply the 15-minute grace window rules, whatever woke the run.
   - `sources.due.due_soon`: a chaser or recurring template is due within ~2 hours; run steps 2.4, 3, and 6 for it.
   - Any `unknown` entry (or no JSON, or exit code other than 0 or 10): fall back to the full manual check for that source (e.g., unknown `changes_feed` → use Run State `last_changes_cursor`). Log the gate failure in the Daily Change Log Summary so it gets fixed promptly.
5. After finishing all sheet writes, **commit** so the gate advances:
   `bash scripts/delta_gate.sh --commit --cursor <value written to Run State last_changes_cursor> --next-due <X>`
   - **Always pass `--cursor`**, set to the exact cursor this run actually processed and handled (see Step 6 below). A commit without `--cursor` leaves the feed cursor unchanged (`cursor_unchanged`), so the next run simply re-reads the changes (never a gap). Never pass a newer live tip or a cursor past unhandled items.
   - `X` is the output of `python3 scripts/task_bookkeeping.py --dump <sheet dumps> next-due` (the earliest chaser date or recurring-template Next Due Date among open rows that has **not yet been surfaced** in `surfaced_chasers.json`, or `none`). If you cannot compute `X`, omit `--next-due` (the gate then treats the due cache as stale after 26h and forces a full pass).
6. **Optional mid-run recheck — at most once per run.** Before committing, you may check once for items that arrived while the pass ran:
   `bash scripts/delta_gate.sh --recheck --cursor <processed next_cursor> [--fetch]`
   (`--cursor` is required and positive; read-only; exit 0 nothing new, 10 new items or unknown). Handle whatever that single look finds in this pass. **Do not look again after that** — anything arriving later stays after the committed cursor and is handled by the next hourly run, morning brief, or nightly job. When `--recheck --fetch` returns items, combine fetches with `python3 scripts/fetch_changes.py --merge-history <first_fetch.json> <recheck_fetch.json>` (unions conversation histories across fetches). If a short reply (e.g. "yes") is unclear from the last 5 messages, fetch more with `python3 scripts/fetch_changes.py <thread_id> --tail N`.

   **Cursor-to-commit (no-gap rule):** commit only the cursor through changes this run actually handled ("handled" = fetched and acted on, noted, or deliberately ignored such as newsletters/bots/existing Source IDs; a fetch `error` or aborted pass is not handled):
   - Recheck returns nothing new (exit 0): commit the cursor already processed.
   - Recheck returns items and all were handled: commit the recheck's `tip` (never a newer live tip).
   - Recheck returns items and some were unhandled: commit the cursor before the first unhandled item (`from_cursor` if none were handled).
   - Recheck is truncated (`truncated: true`): commit at most its `tip` (if all returned items were handled), never beyond.
   - Recheck fails or returns `unknown`: do not retry; commit the cursor already processed.
   - Items skipped by `skip_list.json` or non-document entities count as handled once seen.
7. The morning brief and nightly job must also run the gate commit (`--cursor` and `--next-due`) using the same no-gap rule so the next hourly gate does not redo their work.

Operating rules:
- Cadence: hourly during active hours (default 08:00–22:00 local time). Morning brief and nightly run remain the daily catch-up fallbacks.
- Monthly (first Monday): run an AI-only pass over the same window and compare it with what gated runs processed to catch missed edge cases. Run it immediately if the gate fails or gives unexpected output.

## Helper Scripts: Use Them Instead of Ad-Hoc Scripts

All helpers live under `scripts/` (see `playbooks/README.md` for full flags and self-tests):

| Need | Command |
|---|---|
| Details of changed docs or threads | `python3 scripts/fetch_changes.py --json-file <gate_out.json> --group-history --out fetch.json` or `python3 scripts/fetch_changes.py <id>... [--tail N]` |
| Merge initial fetch + mid-run recheck fetch | `python3 scripts/fetch_changes.py --merge-history fetch.json recheck.json` |
| Prepared delta/brief sheet input | `python3 scripts/task_bookkeeping.py --dump FILE... delta-input [--change-log FILE...]` |
| Mid-run recheck (at most once per run) | `bash scripts/delta_gate.sh --recheck --cursor N [--fetch]` |
| Open rows, chasers, templates, Run State, next ID, Source ID check, date normalisation | `python3 scripts/task_bookkeeping.py --dump FILE... <open\|chasers\|templates\|run-state\|next-id\|source-id-exists\|normalize-date>` |
| Sent-first check across synced Sent mail & outgoing WhatsApp (cap 25/run) | `python3 scripts/task_bookkeeping.py --dump FILE... sent-check-input --ids TSK-1,TSK-2 > sent_in.json` then `python3 scripts/sent_check.py --input sent_in.json` |
| `--next-due` value for gate commit | `python3 scripts/task_bookkeeping.py --dump FILE... next-due` |
| Record chasers reported to owner | `python3 scripts/task_bookkeeping.py --dump FILE... surfaced mark TSK-001 [...]` |
| Build Sheet writes (updates, new rows, change log, Run State) | `python3 scripts/task_bookkeeping.py --dump FILE... payload --plan plan.json` |
| Refresh MCP tool schemas | `python3 scripts/probe_tools.py --out playbooks/TOOLS.md` |

### Sheet Read Recipe

- **Delta and Brief**: `readRange` tracker `A1:F` and `H1:L` down to well past the last used row (e.g. `A1:F2000` and `H1:L2000`), plus `Recurring Task Templates` and `Run State`. Also read `G1:G` and `M1:M` down to the same row purely to feed `delta-input` (do not dump long columns into your prompt context). Do not read column `N` except for rows you plan to update. Save each result as JSON and pass all files via `--dump` (paging via `nextCells` if needed).
- Run `python3 scripts/task_bookkeeping.py --dump FILE... delta-input [--change-log <change_log_dump>...]` and work from its output:
  - `rows`: every non-`ARCHIVED` row (including `DONE` and `DISMISSED`) so new messages can match closed tasks. Matching a closed task means **a dated note only** — later chat activity does not reopen a task the owner marked done or dismissed.
  - `tasks_below_row_600` and `warnings`: if a warning reports truncated coverage or gaps, read further down and rerun before matching.
  - `conversation_links`: tasks whose Sub-Tasks (G) or Notes (M) link a conversation not in Source ID.
  - `archived_match_list`: archived task IDs with their Source ID and conversation links for duplicate protection.
  - `done_rows_archive_evidence`: dated evidence of when each `DONE` row became done (never uses `last_agent_ts`).
- For each row you will update, also read `G<row>`, `M<row>`, and `N<row>` (for the 15-minute grace check via `snapshot-diff --ids TSK-...`) and pass those dumps to `payload`.
- **Nightly**: `A1:L` and `N1:N` down to well past the last used row (e.g. row 2000), plus `M` only when appending notes.

If a helper fails or prints unexpected output, complete the step manually once and note the failure in the Daily Change Log Summary. On a context-layer schema error, run `python3 scripts/probe_tools.py --out playbooks/TOOLS.md` and retry once.

**Surfaced-chaser ledger (`surfaced_chasers.json`)**: tracks which chaser dates have already been shown to the owner so overdue chasers do not wake the gate forever. After reporting chasers to the owner, run `surfaced mark` for exactly those Task IDs; if the owner moves a chaser to a new date, it automatically becomes unsurfaced again.

## 0. Context-Layer Query Method

The personal context layer is a stateless MCP server on Cloud Run (configured in `config.json` `contextLayer`):

- Base URL: `config.json` `contextLayer.mcpBaseUrl` (e.g. `https://context-mcp-example.run.app`)
- MCP endpoint: `config.json` `contextLayer.mcpEndpoint` (e.g. `https://context-mcp-example.run.app/mcp`)
- Readiness (unauthenticated): `GET /readyz` returns HTTP 200.
- Auth: `Authorization: Bearer <token>` loaded from `config.json` `contextLayer.tokenFile` (trimmed). Never log, print, or store the token in the sheet, change log, or chat.
- Protocol: MCP Streamable HTTP (`protocolVersion: 2025-03-26`), JSON responses, stateless.
- Tools used here: `source_health`, `changes_since`, `search`, `list_recent`, `get_thread`, `get_document`, `resolve_person`, and `sent_check`.
- Do **not** use `list_tasks`, `create_task`, or `update_task` on the context layer — the Google Sheet is the system of record.
- Context-layer timestamps are UTC; convert to `config.json` `timezone` before writing notes or notifying.

`source_health` reports per-source status (`email`, `whatsapp`, `calendar`, `contacts`, `plaud`). If a source is missing or not `ok`, skip it rather than assuming silence means no activity.

`changes_since` takes `{cursor: <int>, limit: <int>}` (never pass `0` on a normal run) and returns `{changes: [...], next_cursor}`.

`search` / `list_recent` filter `occurred_at` (not ingest time), so use `changes_since` to detect newly ingested items.

## 1. Failure Handling (Applies to Every Step)

On any failure: increment Run State `consecutive_failures`, write a short error to `last_error`, append one Daily Change Log row with Job `delta` and the error in Summary, and stop. Never leave a half-written tracker batch.

- If `consecutive_failures` reaches `2` and `failure_notified` is not `true`: notify the owner once, in one sentence, explaining what is broken, and set `failure_notified` to `true`.
- On subsequent consecutive failures, retry quietly without spamming.
- On a successful run: set `consecutive_failures` to `0`, clear `last_error`, set `failure_notified` to `false`, and set `last_success_ts` to now.

## 2. Cheap Check (Manual Fallback Only)

Run manually only if the gate is unavailable or reported an unknown source:
1. Read Run State (`last_delta_scan_ts`, `last_changes_cursor`, `consecutive_failures`).
2. Call `source_health`.
3. Call `changes_since` with `cursor=last_changes_cursor`.
4. Read the tracker and run `task_bookkeeping.py --dump ... chasers`.
5. If `changes` is empty, no recurring template is due, and no unsurfaced chaser is due within 2 hours: update `last_delta_scan_ts`, `last_changes_cursor` (unchanged), `last_success_ts`, reset failure counters, commit the gate, and **end silently**.

## 3. Mint Due Recurring Templates

Read `Recurring Task Templates` (`task_bookkeeping.py --dump ... templates`). For each row with `Active?` checked whose `Next Due Date` is today or earlier:

- If `Allow Duplicate?` is false, skip minting when a non-`ARCHIVED` tracker row already has `Source ID = Template:<Template ID>` (or an open row with the same title and workstream).
- Otherwise create a new tracker row as `TO_DO` (not `SUGGESTED`), copy Title, Priority, Workstream, set `Source ID = Template:<Template ID>`, set dates from template notes, write the AI Proposal Snapshot, set `Last Minted` to today, and advance `Next Due Date` per `Cadence`.
- Include these in the same write batch as the rest of the run.

## 4. Scan New Items and Apply Guardrails

Use `fetch_changes.py` for item details; run `search` and `resolve_person` manually when needed. Never create or move a task from a message whose sender is unclear (`sender_unknown` / `is_from_me: null`) — add a dated note only.

Ignore:
- Newsletters, marketing, and no-reply / do-not-reply mail.
- Messages sent by your own AI assistant(s).
- Items whose `Source ID` already exists on any tracker row in any status, including `DISMISSED` and `ARCHIVED`. Standard `Source ID` formats: `Gmail:<threadId>`, `Email:<threadId>`, `WA:<chatId>/<msgId>`, `Cal:<eventId>`, `Manual:<date>`, `Template:<id>`. Key email by thread so replies update the existing row.
- Near-duplicate titles of an already-open row even if the Source ID is new: update the existing row instead.

**15-minute manual-edit grace window:**
- Column N (`AI Proposal Snapshot`) stores JSON of columns B–K as last written by the AI, plus `last_agent_ts`.
- If live B–K matches the snapshot, the AI may update the row.
- If live B–K differs from the snapshot, a human edited the row. Fetch Drive `modifiedTime` only for rows that differ from their snapshot. Do not overwrite Status, Priority, dates, or Title if modified within the last 15 minutes (or if modified time is unknown). You may still append a dated note/sub-task bullet if a relevant message arrived. The nightly job learns from the diff.

**Owner's own sent messages:**
- Outgoing WhatsApp messages arrive in `changes_feed` (often with `sender_unknown`); read them with grouped conversation history and confirm via `sent_check.py` before closing/moving a task.
- If the owner clearly acted on an existing task (e.g., sent an email or handed the next move to the other party), move the task to `WAITING`, set `Waiting On`, and add a dated note + sub-task bullet. Never send anything without explicit owner approval.
- Once the owner has marked a task `DONE` or `DISMISSED`, later messages do not reopen it (dated note only).

**Reply detection:**
- If a `WAITING` or `BLOCKED` row gets an inbound reply requiring action on the owner's side, move it to `TO_DO`, update `Waiting On`, and add a dated sub-task bullet. Before any chaser-driven move, run the sent-first check (Section 4b).

**New commitments and requests:**
- If the owner committed to something or someone asked them to do something, add a `SUGGESTED` row (or `TO_DO` for an explicit same-day commitment). Estimate priority and dates, write a dated note, and include a full AI Proposal Snapshot.

**Auto-archive:**
- If a row is `DONE`, `Done?` is ticked, and there has been no reopen or note for 14 days (counted from when it became `DONE` in dated notes or the Daily Change Log via `done_rows_archive_evidence`, never `last_agent_ts`), set status to `ARCHIVED`. If no done date can be found, leave it unarchived. Never auto-archive `DISMISSED` rows.

## 4b. Sent-First Check (Before Chasing or Nagging)

Run this step **before** surfacing any chaser, **before** any `WAITING`/`BLOCKED` → `TO_DO` chaser move, and **before** nudging the owner to reply:

1. Collect every candidate open row about to be chased or nagged.
2. Build the input with `python3 scripts/task_bookkeeping.py --dump FILE... sent-check-input --ids ...`:
   - `since` must be **when the request arrived**, never midnight and never the row creation date. WhatsApp rows get `"since": "auto"` + `source_id`; fill in RFC3339 `since` or `inbound_message_id` for rows marked `_needs`.
   - Run `python3 scripts/sent_check.py --input <file>` (cap 25 checks/run).
   - Pass its output to `python3 scripts/task_bookkeeping.py --dump FILE... chasers --sent-check-file <sent_check_out.json>`.
3. If the owner uses a native Gmail or Outlook connector, also check Sent mail there whenever the counterpart is a native email thread or `sent_check` returns `none` or `unknown`.
4. Apply verdict rules (respecting the 15-minute manual-edit grace window):
   - **`clear`** (thread-linked reply found; for busy WhatsApp chats verify in conversation history that it answers the request): mark "reply to X" tasks `DONE` (`Done?` ticked), or move to `WAITING` on the other party if the owner handed the next move over; add a dated note `replied <date/time local> (sent-first check)`; **suppress the chaser** (do not notify and do not `surfaced mark`).
   - **`unclear`**: add a dated note only (`possible reply found, match unclear`), keep status unchanged, and list the chaser with that note.
   - **`none`**: proceed normally (after checking native Sent mail if applicable).
   - **`unknown`** (tool unavailable, 403, coverage degraded/stale, or `since_unknown`/`since_midnight_unverified`): fail closed — keep normal chaser behaviour and append `sent check unavailable`.

## 5. Write in One Batch and Audit

Build all tracker updates, new rows, Run State updates (`preset: "delta_success"`), and one Daily Change Log row with `task_bookkeeping.py payload --plan plan.json`, and apply them in one batch via the Sheets connector. Never update the tracker without a Daily Change Log row.

Daily Change Log columns:
- Timestamp (local timezone)
- Job: `delta`
- Rows Changed (Task IDs)
- Summary (short human line)
- Before→After JSON (previous B–K and new B–K for rollback)

Sync `Done?` with status (`TRUE` for `DONE`/`ARCHIVED`, `FALSE` otherwise) and refresh every touched row's AI Proposal Snapshot (`N`) and `last_agent_ts`.

## 6. Notify Owner Only When There Is a Delta Worth Sharing

Stay silent unless at least one of these is true:
- New `SUGGESTED` (or same-day `TO_DO`) tasks were created.
- An existing task changed status (including unblocks: `WAITING`/`BLOCKED` → `TO_DO`).
- An unsurfaced chaser is due within ~2 hours or overdue (and was not suppressed by a `clear` sent-first verdict).
- A 2-consecutive-failure notification is required (Section 1).

Keep notifications concise per `format.md`. Omit empty sections, no preamble, and do not dump the full backlog (that belongs in the morning brief).
