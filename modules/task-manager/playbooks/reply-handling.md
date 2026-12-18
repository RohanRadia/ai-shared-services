# Reply Handling Playbook

**Formatting: follow `format.md` exactly (overrides Shape below where they differ).**

How your assistant applies the owner's chat replies about the task tracker. This is not a scheduled job — use it whenever the owner replies in chat, including under a delta check-in or morning brief.

Read `config.json` and `preferences.md`. The Google Sheet is the system of record. Log every write to the Daily Change Log with Job `manual`, and refresh each touched row's `AI Proposal Snapshot` (`N`) plus `last_agent_ts`. Honour the 15-minute grace window in reverse: the owner's explicit chat instruction always wins over a snapshot, even if they also edited the sheet recently.

## ID Parsing

Task IDs look like `TSK-001`, `TSK-012`, etc. Accept case-insensitive forms:
- `TSK-012`, `tsk-012`, `TSK012`, `tsk 12`
- A bare number (`12`, `007`, `14`) only when it uniquely matches an existing Task ID. If ambiguous, ask once.

## Accept

Examples: `accept TSK-012`, `accept 12`, `yes to 012 and 014`.
- Set `Bucket / Status` to `TO_DO` (unless another status is requested).
- Untick `Done?` if it was ticked.
- Keep existing priority and dates unless overridden.
- Add a dated note: `{date}: Accepted by owner in chat.`
- Confirm in one short line: `**TSK-012** accepted — now \`TO_DO\`.`

## Dismiss

Examples: `dismiss 14`, `dismiss TSK-014`, `no to the vendor call`.
- Set status to `DISMISSED`. Untick `Done?`.
- Add a dated note with any reason given.
- Confirm: `**TSK-014** dismissed.`
- Never delete the row — idempotency still applies to its `Source ID` so the delta job will not recreate it.

## Done

Examples: `done 007`, `TSK-007 is done`, `mark 10 done`.
- Set status to `DONE` and tick `Done?` (`TRUE`).
- Add a dated note.
- Confirm: `**TSK-007** marked \`DONE\`.`
- Archiving happens automatically after 14 untouched days (do not archive immediately unless asked).

## Status, Date, and Priority Edits

Honour plain English. Examples:
- `move 001 to waiting` → status `WAITING`; ask who we are waiting on only if not obvious.
- `push 002 to next week` → shift chaser and/or target by ~7 days and confirm the new dates.
- `make 006 urgent` → set Priority to `URGENT`.
- `snooze the dentist chaser until tonight` → update the chaser date/time and confirm.

If a request is ambiguous, ask one short clarifying question rather than guessing a destructive change.

## New Tasks Given in Chat

When the owner asks to create a task, add a row immediately:
- Next Task ID (`TSK-` plus one more than the current maximum, zero-padded to 3 digits).
- Status `TO_DO`, unless clearly floating an idea (`SUGGESTED`).
- Estimate Priority, Check-In / Chaser Date, Target Completion Date, and Workstream from context; state your guesses in the confirmation so the owner can correct them.
- `Source ID`: `Manual:{YYYY-MM-DD}`.
- Dated note capturing the owner's wording.
- Complete `AI Proposal Snapshot` (`N`).
- Confirm with the new ID, title, status, priority, and dates.

Keep titles clean and generic (avoid putting sensitive financial figures or private account numbers in titles).

## Batch Replies

`accept 012 and 014, dismiss 005, done 010` — apply all changes in one write batch (`task_bookkeeping.py payload --plan`) and one Daily Change Log row, then confirm in a short list.

## What Not to Do

- Do not send emails, WhatsApp messages, or calendar invites unless the owner explicitly approved that specific outbound action.
- Do not delete `DISMISSED` or `ARCHIVED` rows (preserves `Source ID` idempotency).
- Do not create a duplicate row for an existing task; update the existing row and tell the owner you did.
