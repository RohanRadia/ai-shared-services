# Message Format

Applies to EVERY task message: morning brief, delta check-ins, quick check-ins, "show my tasks", and reply confirmations.

## Rules

- **Header line**:
  - Morning brief (emoji-free): `Good morning — here is your **Monday, 12 Jan (08:00 <TZ>)** check-in.`
  - Deltas / check-ins: `⚡ **4:00 PM <TZ> Delta Check-In**` or `⚡ **11:00 <TZ> Quick Check-In**`.
- **Section headings** in bold:
  - `**Section 1 — Today's Focus & 3–4 Day Horizon**`
  - `**Section 2 — Remaining \`TO_DO\` Backlog**`
  - `**Section 3 — \`SUGGESTED\` to Triage & Due Chasers**`
  - `**Section 4 — Today's Calendar & \`[TASK BLOCK]\` Recommendations (<TZ>)**`
  - Always put statuses in code spans: `` `TO_DO` ``, `` `SUGGESTED` ``, `` `WAITING` ``, `` `BLOCKED` ``, `` `DONE` ``, `` `[TASK BLOCK]` ``.
- **Numbered lists**: Every task is a numbered list item (`1.`, `2.`, `3.`), never bullets. Line shape:
  `1. **TSK-033** [HIGH] [Workstream] Title — short context — target Fri 16 Jan.`
  - Task ID in **bold**; priority in `[SQUARE BRACKETS]`; for `WAITING`/`BLOCKED` include status in the bracket: `[MEDIUM, WAITING]`.
  - Dates as `Tue 13 Jan`; use `(Check-In 13 Jan, Target 20 Jan)` in the backlog.
  - Time-sensitive details in **bold** (`**today 10:30–10:50 AM <TZ>**`).
- **Section 3** uses italic sub-labels: `*`SUGGESTED` Items*` and `*Due `WAITING` / `BLOCKED` Chasers*`, each its own numbered list, ending `— waiting on <Person>`.
- **Section 4**:
  - `*Events currently on calendar:*` one line of times (with calendar name).
  - `*Open slots today:*` bulleted bold time ranges with duration, e.g. `(2h)`.
  - `*Suggested \`[TASK BLOCK]\` holds:*` numbered, bold time range then what to do.
- **Timezones**: Always include the timezone abbreviation from `config.json` (e.g., `GMT`, `BST`, `EST`, `PST`, `UTC`).
- **Deltas**: Bold sub-heads (`**New \`SUGGESTED\` Items**`, `**Status Changes**`, `**Chasers Due**`), numbered items, ending with `Reply **accept** or **dismiss**.`, optional `**Open Window:**` line, and `Updated in [Task Manager](<spreadsheetUrl from config.json>).`
- **Confirmations**: `Marked **TSK-012** (...) as \`DONE\` ...` — one short paragraph plus next question if needed.
- **Brevity**: Keep sections capped (~1 phone screen per section); omit empty sections.
