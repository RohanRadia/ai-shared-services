---
name: task-write
description: >-
  Load only when creating or updating a row in the Task Manager Google Sheet
  (TSK-IDs): defaults for new vs existing row, SUGGESTED vs TO_DO, and guessed
  priority/dates. Not needed for read-only briefs or deltas with no writes.
---
# Task-Write Defaults

These are defaults, not rigid rules. The owner's explicit words always win. If you deviate from a default, note why in one short clause in the row note or your confirmation.

## 1. New Row or Existing Row

- Before creating a row, check `Source ID` (`Gmail:<threadId>`, `Email:<threadId>`, `WA:<chatId>/<msgId>`, `Cal:<eventId>`, `Manual:<date>`, `Template:<id>`) against every row in every status, including `DISMISSED` and `ARCHIVED`.
- Email is keyed by thread, not individual message, so a new reply updates the existing row.
- If an open row has a near-identical title and workstream, update that row and add a dated note instead of creating a duplicate.
- Recurring families belong on one monitor row with dated notes rather than one row per alert. Check `preferences.md` for user-specific monitor rows.
- Tell the owner when you updated an existing row instead of creating a new one.

## 2. Status for a New or Updated Row

- From a delta scan (a commitment or incoming request): `SUGGESTED`.
- Use `TO_DO` for a clear same-day commitment or a recurring template mint.
- Given by the owner in chat: `TO_DO` (use `SUGGESTED` only if they are floating an idea).
- If the owner acted on a task (sent an email, made a call, or handed the next move to the other party — e.g. "let me know when", asking them to propose a time or redraft something): move it to `WAITING`, set `Waiting On`, and add a dated sub-task noting what was done. Keep any minor side question as a sub-task rather than holding the whole row in `TO_DO`.
- If the owner says done or closed, set `DONE` and `Done? = TRUE`.
- **Sender attribution matters.** If a WhatsApp item's sender or `is_from_me` is missing or unclear, never guess the author. Do not create a row or change status from it — add a dated note marked `sender unknown` only.
- **Sent-first check.** Before chasing or nudging the owner to reply, run `sent_check.py` (plus native Gmail/Outlook Sent if configured). If a clear thread-linked reply exists, mark the reply task `DONE` (or `WAITING` on the other party) and suppress the chaser. If `unclear`, add a dated note only without changing status. If `unknown`, keep normal behaviour and note `sent check unavailable`.

## 3. Priority and Dates

- Estimate priority, chaser date, target date, and workstream from context; do not ask the owner to fill them in manually.
- Priority defaults:
  - `URGENT`: needed today or blocking money, travel, or critical deadlines.
  - `HIGH`: needed within ~3 days, or involving financial, family, or travel commitments.
  - `MEDIUM`: default for normal tasks.
  - `LOW`: ideas or someday items.
- State your estimates in the confirmation so the owner can adjust them.
- On updates, keep existing priority and dates unless the owner overrides them.

## 4. Writing the Row

- Write a short dated note (`YYYY-MM-DD:`) and dated sub-task bullets, plus a complete `AI Proposal Snapshot` (column `N`) matching columns `B–K`.
- If live columns `B–K` differ from the snapshot, the owner edited the row manually: do not overwrite their status, priority, dates, or title — only append notes.
- Assign the next free `TSK-ID` from the sheet (`task_bookkeeping.py next-id`) and build writes with `task_bookkeeping.py payload --plan`.

## 5. Self-Check

- Monthly, run one task write without relying on shortcuts and compare against these defaults.
- Whenever the owner corrects a status, priority, or duplicate habit, update `preferences.md` or this skill immediately.
