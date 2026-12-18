# Inactivity Check-In Playbook

Follow this playbook when the inactivity check-in routine runs. All shared rules (sheet read recipe, 15-minute manual-edit grace window, `payload --plan` writes, `surfaced mark`, and failure handling) live in `delta.md`.

## Sent-First Check (Required Before Nudging)

Before nudging the owner about anything they may owe a reply on, run the sent-first check exactly as in `delta.md` section 4b:

1. Build the input with `python3 scripts/task_bookkeeping.py --dump FILE... sent-check-input --ids ...` so `since` is the time the request arrived (WhatsApp rows: `"since": "auto"` + `source_id`; fill in the request arrival time only for rows marked `_needs`; never midnight; an unknown request time gives verdict `unknown`). Run `python3 scripts/sent_check.py --input <file>` for each candidate row (covers synced Sent email and outgoing WhatsApp via `counterpart_phone` or `wa:` thread), and pass its output to `task_bookkeeping.py --dump FILE... chasers --sent-check-file <out>`.
2. If the owner uses a native Gmail or Outlook connector, also check Sent mail there whenever the counterpart is a native email thread or `sent_check` returns `none` or `unknown`.
3. Apply the verdict rules (respecting the 15-minute manual-edit grace window in `delta.md` section 4):
   - **`clear`**: do **not** nudge. Mark the reply task `DONE` (`Done?` ticked) when the row was "reply to X" (or move to `WAITING` on the other party if the owner handed the next move over), add the dated note `replied <date/time local> (sent-first check)`, and suppress the chaser (do not mark surfaced).
   - **`unclear`**: add the dated note only (`possible reply found, match unclear`), do not change status, and nudge as normal with that note.
   - **`none`**: nudge as normal (after checking native Sent mail if applicable).
   - **`unknown`** (tool unavailable, 403, or coverage degraded/stale): fail closed — nudge as normal with the caveat `sent check unavailable`.
4. **Stay silent if nothing remains** after suppressing `clear` items. Commit any tracker updates and change-log row via `task_bookkeeping.py payload --plan` as in `delta.md`.
