# Task Manager Google Sheet Specification (`SHEET_SPEC.md`)

The Google Sheet is the **system of record** for Module 3 (Task Manager). Create a new Google Sheet with the **four tabs** below, using the exact header names in Row 1 so `scripts/task_bookkeeping.py` discovers every column cleanly by header name.

After creating the sheet, paste its `spreadsheetId`, `spreadsheetUrl`, and tab `gid` values into `config.json` (copied from `playbooks/config.example.json`).

---

## Tab 1: `Task and Chaser Tracker`

Holds every active, suggested, waiting, completed, dismissed, and archived task.

### Row 1 Headers (Columns A–N)

| Col | Header Name | Type / Format | Required | Notes |
|---|---|---|---|---|
| `A` | `Task ID` | Text (`TSK-001`, `TSK-002`, ...) | Yes | Zero-padded 3+ digit monotonic ID. Never reused. |
| `B` | `Bucket / Status` | Enum (Data Validation dropdown) | Yes | One of the 7 allowed statuses below. |
| `C` | `Order` | Integer (`1`, `2`, `3`, ...) | No | Active display rank; resequenced nightly by Status → Priority → Due Date → Task ID. |
| `D` | `Priority` | Enum (Data Validation dropdown) | No | One of `LOW`, `MEDIUM`, `HIGH`, `URGENT`. |
| `E` | `Done?` | Boolean checkbox (`TRUE` / `FALSE`) | No | Google Sheets Checkbox (`Insert → Checkbox`). Synced with Status: `TRUE` for `DONE` and `ARCHIVED`, `FALSE` for all other statuses. (Avoid formulas in this cell because `task_bookkeeping.py payload` writes explicit boolean `true`/`false` values and reads manual checkbox ticks during nightly diffing.) |
| `F` | `Task Title` | Text | Yes | Short, generic title (no sensitive financial figures or secrets). |
| `G` | `Sub-Tasks` | Multi-line text | No | Dated bullet list of steps, replies, and linked conversation IDs (e.g. `• 2026-01-15: Reply received`). |
| `H` | `Workstream / Area` | Text | No | High-level area or project (e.g. `Personal`, `Home`, `Travel`, `Admin`). |
| `I` | `Waiting On / Blocked By` | Text | No | Person, organisation, or prerequisite when Status is `WAITING` or `BLOCKED`. |
| `J` | `Check-In / Chaser Date` | ISO date (`YYYY-MM-DD`) or datetime (`YYYY-MM-DD HH:MM`) | No | Date/time to nudge or follow up. Date-only values count as `00:00` in `config.json` `timezone`. |
| `K` | `Target Completion Date` | ISO date (`YYYY-MM-DD`) | No | Target due date for completion. |
| `L` | `Source ID` | Text | No | Idempotency key preventing duplicate rows across all statuses (including `DISMISSED` and `ARCHIVED`). Formats: `Gmail:<threadId>`, `Email:<threadId>`, `WA:<chatId>/<msgId>`, `Cal:<eventId>`, `Manual:<YYYY-MM-DD>`, `Template:<TMP-ID>`. |
| `M` | `Notes & Context Log` | Multi-line text | No | Chronological dated audit/context notes (`YYYY-MM-DD: ...`). |
| `N` | `AI Proposal Snapshot` | Compact JSON string | No | Machine-managed snapshot of columns `B–K` + `last_agent_ts` written on every AI edit so the assistant can detect manual human edits and honour the 15-minute grace window. |

### Allowed Statuses (Column B)

| Status | Group | `Done?` Checkbox | Meaning |
|---|---|---|---|
| `SUGGESTED` | Open | `FALSE` | Proposed by delta scan; awaiting owner `accept` or `dismiss`. |
| `TO_DO` | Open | `FALSE` | Actionable by the owner. |
| `WAITING` | Open | `FALSE` | Waiting on someone else; tracked by Check-In / Chaser Date (`J`). |
| `BLOCKED` | Open | `FALSE` | Blocked on an external prerequisite or dependency. |
| `DONE` | Closed | `TRUE` | Completed. Stays visible to `delta-input` for 14 days so late messages are noted (never reopened). |
| `DISMISSED` | Closed | `FALSE` | Rejected by owner. Kept permanently so `Source ID` idempotency prevents re-creation. Never auto-archived. |
| `ARCHIVED` | Closed | `TRUE` | Auto-archived from `DONE` after 14 untouched days (counted from dated done evidence, never `last_agent_ts`). |

### Allowed Priorities (Column D)

`URGENT`, `HIGH`, `MEDIUM`, `LOW`

### Column N (`AI Proposal Snapshot`) JSON Format

`scripts/task_bookkeeping.py` writes and compares Column `N` using exact compact JSON (`separators=(",", ":")`) with these 11 keys in order (`SNAP_FIELDS`):

```json
{"status":"TO_DO","order":1,"priority":"HIGH","done":false,"title":"Book annual car service","sub_tasks":"• 2026-01-12: Requested quotes","workstream":"Home","waiting_on":"","chaser_date":"2026-01-14","target_date":"2026-01-20","last_agent_ts":"2026-01-12T08:05:00Z"}
```

Field types:
- `status`: normalised uppercase string (`TO_DO`, `WAITING`, etc.)
- `order`: integer (or `""` if blank)
- `priority`: uppercase string (`URGENT`, `HIGH`, `MEDIUM`, `LOW`, or `""`)
- `done`: JSON boolean (`true` / `false`)
- `title`, `sub_tasks`, `workstream`, `waiting_on`: strings (`""` if blank)
- `chaser_date`, `target_date`: ISO string (`YYYY-MM-DD` or `YYYY-MM-DDTHH:MM:SSZ`, or `""` if blank)
- `last_agent_ts`: UTC RFC3339 timestamp (`YYYY-MM-DDTHH:MM:SSZ`)

### Recommended Formatting (Optional)

- Freeze Row 1 (`View → Freeze → 1 row`).
- Add Data Validation dropdowns on Column `B` (Statuses) and Column `D` (Priorities).
- Insert Checkboxes on Column `E` (`E2:E2000`).
- Hide or narrow Column `N` (`AI Proposal Snapshot`) so it stays out of visual clutter.

---

## Tab 2: `Daily Change Log`

Append-only audit and rollback log written on every routine or manual chat edit.

### Row 1 Headers (Columns A–E)

| Col | Header Name | Type / Format | Notes |
|---|---|---|---|
| `A` | `Timestamp` | Local timestamp (`YYYY-MM-DD HH:MM <TZ>`) | Generated by `task_bookkeeping.py` in `config.json` `timezone`. |
| `B` | `Job` | Text | One of `delta`, `brief`, `nightly`, `checkin`, `manual`, `audit`. |
| `C` | `Rows Changed` | Comma-separated Task IDs | E.g. `TSK-012, TSK-015` (blank if no rows changed). |
| `D` | `Summary` | Text | Short one-line human description of what ran or changed. |
| `E` | `Before→After JSON` | JSON string | Compact JSON containing `job`, `last_agent_ts`, optional `cursor` (`before`/`after`), `created`, and `updated` (`before`/`after` values for rollback). |

---

## Tab 3: `Run State`

Key-value operational state read and updated by all routines. **Each key must appear only once** (if duplicates exist, `task_bookkeeping.py` uses the first row and emits a warning).

### Row 1 Headers (Columns A–C)

| Col | Header Name | Notes |
|---|---|---|
| `A` | `Key` | Exact key name from the table below. |
| `B` | `Value` | Current value (written by `task_bookkeeping.py payload`). |
| `C` | `Notes` | Optional human notes. |

### Initial Seed Rows (Rows 2–9)

| Row | Key (`A`) | Initial Value (`B`) | Notes (`C`) |
|---|---|---|---|
| 2 | `last_delta_scan_ts` | _(blank)_ | UTC ISO timestamp of last delta pass |
| 3 | `last_changes_cursor` | `0` _(seed to live tip before first run)_ | Last processed context-layer `changes_since` cursor |
| 4 | `last_success_ts` | _(blank)_ | UTC ISO timestamp of last successful run (any job) |
| 5 | `consecutive_failures` | `0` | Resets to `0` on success; alert owner once at `2` |
| 6 | `last_error` | _(blank)_ | Short summary of most recent failure |
| 7 | `failure_notified` | `FALSE` | Boolean; prevents repeat failure alerts |
| 8 | `last_brief_ts` | _(blank)_ | UTC ISO timestamp of last morning brief |
| 9 | `last_nightly_ts` | _(blank)_ | UTC ISO timestamp of last nightly diff-learning run |

> **Seeding `last_changes_cursor`:** Before enabling the hourly delta routine, query `changes_since` (or seed from the latest event ID) so the first run starts at the live tip rather than replaying historical messages, then run `bash scripts/delta_gate.sh --commit --cursor <tip> --next-due none`.

---

## Tab 4: `Recurring Task Templates`

Defines recurring chores or reminders that the delta routine automatically mints into `Task and Chaser Tracker` when due.

### Row 1 Headers (Columns A–J)

| Col | Header Name | Type / Format | Required | Notes |
|---|---|---|---|---|
| `A` | `Template ID` | Text (`TMP-001`, `TMP-002`, ...) | Yes | Unique template ID; minted rows get `Source ID = Template:<TMP-ID>`. |
| `B` | `Active?` | Boolean checkbox (`TRUE` / `FALSE`) | Yes | Only checked rows are evaluated. |
| `C` | `Allow Duplicate?` | Boolean checkbox (`TRUE` / `FALSE`) | No | If `FALSE`, skips minting while a non-`ARCHIVED` task from this template already exists. |
| `D` | `Title` | Text | Yes | Copied to `Task Title` on minted rows. |
| `E` | `Priority` | Enum (`LOW`/`MEDIUM`/`HIGH`/`URGENT`) | No | Copied to `Priority`. |
| `F` | `Workstream` | Text | No | Copied to `Workstream / Area`. |
| `G` | `Cadence (cron or text)` | Text | No | Human cadence or cron expression (e.g. `weekly on Monday`, `monthly on 1st`, `0 9 * * 1`). |
| `H` | `Last Minted` | ISO date (`YYYY-MM-DD`) | No | Updated to today when minted. |
| `I` | `Next Due Date` | ISO date (`YYYY-MM-DD`) | Yes | When `<= today`, the delta routine mints a `TO_DO` row and advances this date per `Cadence`. |
| `J` | `Notes` | Text | No | Default sub-tasks, target-date lead time, or extra context copied onto minted rows. |
