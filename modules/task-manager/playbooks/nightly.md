# Nightly Diff-Learning Playbook

Run at midnight (`00:00` in the timezone configured in `config.json`). Stay silent — never message the owner from this job, including on a clean success. If the job fails, follow `delta.md` Section 1 failure rules (increment `consecutive_failures`, record `last_error`; after 2 consecutive failures notify the owner once in one sentence, then retry quietly; reset on success). That failure notice is the only message this job may send.

Read `config.json`, `preferences.md`, and every non-`ARCHIVED` tracker row (`ARCHIVED` rows can be skipped except when syncing the `Done?` checkbox).

Use the helper scripts (read recipe in `delta.md`): read `A1:L` and `N1:N` via `readRange` **down to well past the last used row** (for example `A1:L2000` and `N1:N2000`), save them as JSON files, and pass each via `--dump`. Check `task_bookkeeping.py --dump ... delta-input` warnings to ensure no rows below row 600 were missed. Because sheet edits do not wake the hourly delta, this nightly job and the morning brief are the fallbacks that pick up sheet-only edits.

## 1. Diff the AI Proposal Snapshot Against Live B–K

For each non-`ARCHIVED` row, parse column `N` (`AI Proposal Snapshot`) and compare it against live columns `B–K` (`Bucket / Status`, `Order`, `Priority`, `Done?`, `Task Title`, `Sub-Tasks`, `Workstream / Area`, `Waiting On / Blocked By`, `Check-In / Chaser Date`, `Target Completion Date`).

Run:
```bash
python3 scripts/task_bookkeeping.py --dump FILE... snapshot-diff [--sheet-modified <T>]
```
This outputs compact JSON of every field where live values differ from the last AI snapshot (normalised dates and text, plus the 15-minute grace-window flag). These diffs represent the owner's manual corrections since the last snapshot reset.

## 2. Learn Patterns Into `preferences.md`

Only add a preference when the same kind of correction has shown up clearly or represents an obvious standing habit. Examples to watch for once there is real evidence:
- Date retargeting habits (typical chaser lead time, whether targets get pushed out or pulled in).
- Priority promotions/demotions (categories consistently raised or lowered).
- Status habits (e.g., moving sent-email tasks to `WAITING`, or dismissing a recurring class of suggestions).
- Naming/workstream conventions the owner consistently rewrites.

Date each new bullet (`YYYY-MM-DD`). Do not invent habits from a single noisy edit. Do not delete seed preferences unless a later pattern clearly contradicts them (if so, amend and date the change).

## 3. Housekeeping on the Sheet

- **Sync `Done?` checkbox with status**: checked (`TRUE`) for `DONE` and `ARCHIVED`; unchecked (`FALSE`) otherwise. If the checkbox and status disagree, status wins unless the only change since the snapshot is the checkbox itself (in which case ticking `Done?` promotes the row to `DONE`).
- **Resequence `Order`** for non-`ARCHIVED`, non-`DISMISSED` rows: `1..N` grouped by Status (`TO_DO`, then `WAITING`, then `BLOCKED`, then `SUGGESTED`), within each group by Priority (`URGENT`, `HIGH`, `MEDIUM`, `LOW`), then chaser/target date (sooner first), then Task ID. Leave `DISMISSED` and `ARCHIVED` rows outside the active sequence.
- **Auto-archive**: if a `DONE` row has `Done?` ticked and has been untouched for 14 days (counted from when it became `DONE` in dated notes or the Daily Change Log — never `last_agent_ts`), set status to `ARCHIVED` and keep `Done? = TRUE`. Never auto-archive `DISMISSED` rows.
- Build the batch writes with `python3 scripts/task_bookkeeping.py --dump FILE... payload --plan plan.json` (preset `nightly_success`).
- **Reset snapshots**: set every processed row's `AI Proposal Snapshot` (`N`) to its current live `B–K` values with `last_agent_ts = now`. Never revert the owner's live edits back to the old snapshot.

## 4. Log and Stay Silent

Write one Daily Change Log row with Job `nightly` listing the Task IDs whose Order, status, checkbox, or snapshot changed (summarise bulk snapshot resets rather than pasting every JSON blob). Update Run State `last_nightly_ts` and `last_success_ts`, and reset failure counters.

Then commit the gate:
```bash
bash scripts/delta_gate.sh --commit --cursor <last_changes_cursor> --next-due <task_bookkeeping.py ... next-due>
```
Pass the cursor this job actually processed (never a newer live tip). Do not message the owner. If a helper fails or prints unexpected output, record it in the Daily Change Log Summary and complete the step manually.
