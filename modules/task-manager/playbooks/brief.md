# Morning Brief Playbook

**Formatting: follow `format.md` exactly (overrides Shape below where they differ).**

Send this at your configured morning brief time (default 08:00 in the timezone from `config.json`), in the owner's chat. Follow this playbook when the brief routine runs. If the run fails, follow the failure rules in `delta.md` (increment `consecutive_failures`; after 2 consecutive failures notify the owner once in one sentence; retry quietly; reset on success).

Read `config.json`, `preferences.md`, the tracker, Run State, and today's events from every calendar listed in `config.json` (`calendars[]`) via your calendar connector or the context layer (`search` / `list_recent` with `source=calendar`, filtered to today in the configured timezone). Remember the context layer is read-only: if you suggest blocking time and the owner agrees, only write the block if a calendar write tool is configured and reachable.

Use the helper scripts for the sheet data (read recipe and commands in `delta.md`; read the short columns down to well past the last used row, not just row 600): `task_bookkeeping.py --dump ... open`, `sent_check.py --input <file>`, `task_bookkeeping.py --dump ... chasers --sent-check-file <out>` (overdue / today / soon, with the surfaced flag and sent-check verdict), and `run-state`. The helpers only parse and fetch; ordering, caps, and wording stay your judgement.

## Sent-First Check (Before Sections 1 and 3)

Before listing any reply task in Section 1 or any due chaser in Section 3, run the sent-first check as defined in `delta.md` section 4b:
- `since` = when the request arrived, never midnight: build the input with `task_bookkeeping.py --dump ... sent-check-input --ids ...` and fill in the request arrival time only for rows marked `_needs`.
- Run `python3 scripts/sent_check.py --input <file>` for open reply tasks and due/overdue chasers (covers synced Sent email and outgoing WhatsApp via `counterpart_phone` or `wa:` thread) and pass its output to `task_bookkeeping.py --dump ... chasers --sent-check-file <out>`.
- If the owner also uses Gmail or Outlook via a native connector, check Sent mail there for threads in that mailbox or whenever `sent_check` returns `none` or `unknown`.
- Respect the 15-minute manual-edit grace window (`delta.md` section 4).
- **`clear`**: do **not** list the item; mark the reply task `DONE` (`Done?` ticked) when the row was "reply to X", or move to `WAITING` on the other party when the owner handed the next move over; add a dated note `replied <date/time local> (sent-first check)`; and do not run `surfaced mark` for it.
- **`unclear`**: add a dated note only (`possible reply found, match unclear`), do not change status, and list the item with that note.
- **`none`**: list as normal (after checking native Sent mail if applicable).
- **`unknown`** (tool unavailable, 403, or coverage degraded/stale): list as normal with the caveat `sent check unavailable`.

The brief must fit roughly one phone screen per section. Cap the lists; do not dump every open row.

## Sections (In Order)

**1. Today's focus and the next 3–4 days** (max ~8 items)

`TO_DO` and `URGENT`/`HIGH` `WAITING`-with-a-chaser-today items (after running the sent-first check on reply tasks), ordered by: overdue first, then today's target/chaser, then `URGENT`, then `HIGH`, then the rest of the next 3–4 days by date. One line each: `TSK-0xx — Title (priority, due {date}, {waiting-on if any})` (include the note if sent-check was `unclear`, or `sent check unavailable` if `unknown`).

**2. Remaining `TO_DO` backlog** (max ~6, then "+N more")

Open `TO_DO` items not already shown in Section 1, by Order then priority. If more than 6 remain, show 6 and end with `+N more on the sheet`.

**3. Suggested tasks to triage, and due chasers**

- `SUGGESTED` items, one line each, so the owner can accept or dismiss.
- `WAITING` or `BLOCKED` items whose Check-In / Chaser Date is today or overdue (after running the sent-first check; omit `clear`, include the note for `unclear`, append `sent check unavailable` for `unknown`). One line plus who we are waiting on.

**4. Today's calendar, with free slots and 1–2 suggested task blocks**

List today's events from all configured calendars (`config.json` `calendars[]`), with times in the configured timezone and which calendar they came from. Then list the obvious free gaps. Suggest at most one or two `[TASK BLOCK]` holds that fit the free gaps and Section 1 work. Do not write them to the calendar unless the owner says yes and a calendar write tool is available.

**Close** with one short question: which suggestions to accept or dismiss, and whether to block time.

## Shape & Post-Send Bookkeeping

Lead with a one-line header per `format.md`. No preamble, no recap of yesterday's process. Terse. Omit empty sections rather than writing "None".

After sending:
1. Run `task_bookkeeping.py ... surfaced mark TSK-...` for the chasers you actually listed (never for chasers suppressed by a `clear` sent-first verdict).
2. Build any tracker updates (from `clear`/`unclear` sent-first results) together with the Run State and Daily Change Log writes using `payload --plan` (preset `brief_success`).
3. Commit the gate: `bash scripts/delta_gate.sh --commit --cursor <last_changes_cursor> --next-due <task_bookkeeping.py ... next-due>`. Pass the exact cursor this job processed and handled — never a later live tip and never past unhandled items.
4. If a helper fails or prints something unexpected, note it in the Daily Change Log Summary (do not message the owner about it unless the 2-failure threshold trips) and complete that step manually.

Update Run State `last_brief_ts` and `last_success_ts`, reset failure counters, and write one Daily Change Log row with Job `brief` (note "brief sent; no tracker writes" when no tracker rows changed).
