# Task Manager Helper Scripts

These scripts replace ad-hoc data-fetching and parsing scripts for the delta, morning brief, check-in, and nightly routines. **They do data fetching and parsing only. They contain no judgement and no priority logic**: what a message means, what to change, what to notify, and in what order stays with the AI pass following `delta.md`, `brief.md`, `checkin.md`, and `nightly.md`. Nothing here sends a message, and nothing here writes directly to the Google Sheet (the assistant calls its Sheets connector with the payloads the helper builds).

## Maintenance Rule

Keep every helper script up to date. Review all of them **monthly** (see `ROUTINES.md` — Monthly Audit), and **immediately** on a failure, unexpected output, or owner correction. If a routine hits a script error, perform that step manually once, log the failure in the Daily Change Log, and fix the helper in both the live workspace and your context repo.

The monthly audit: run every `--self-test`, run `probe_tools.py` and diff `TOOLS.md`, verify one live run of each helper, review the past month's helper failures, confirm `skip_list.json` matches your exclusions, and compare one AI-only pass against what the gated runs processed.

## The Helpers

| Helper | What it does | Interface | Self-test |
|---|---|---|---|
| `fetch_changes.py` | Details for change IDs, doc IDs, or thread IDs from the context layer | `fetch_changes.py ID...` or `--json-file FILE\|-` or `--ids-file`; `--tail N` (5), `--max-chars` (1500), `--tail-chars` (400), `--no-skip`, `--out`, `--jsonl`, `--group-history`; offline `--merge-history FILE...`, `--retries`, `--workers`, `--config PATH`. Exit 0 done, 2 usage, 3 any item errored | `--self-test` |
| `recheck.py` / `delta_gate.sh --recheck` | Read-only mid-run check: "Anything new since cursor N?" and the tip of what it returned. Used at most once per run (`delta.md` Step 0). | `delta_gate.sh --recheck --cursor N [--fetch]`. **`--cursor` is required, positive, never defaults to 0.** Exit 0 nothing new, 10 new or unknown (fail open), 2 usage | `--self-test` |
| `task_bookkeeping.py` | Sheet parsing and write-payload building from `readRange` dumps | `--dump FILE` (repeatable) then subcommand: `rows open chasers [--sent-check-file FILE] templates run-state next-due surfaced snapshot-diff next-id source-id-exists normalize-date payload delta-input [--change-log FILE...] sent-check-input`. Exit 0, 2 usage/input, 3 required column or tab missing | `--self-test` |
| `sent_check.py` | Read-only sent-first check across synced Sent email and outgoing WhatsApp via context-layer MCP `sent_check` (fail-closed to `unknown`, cap 25 per run) | `sent_check.py --input FILE\|-` or single check `--task-id ID --since RFC3339 (--counterpart-email\|--counterpart-phone\|--thread-id) [--inbound-message-id ID] [--until RFC3339] [--limit N]`. Exit 0 output, 2 usage | `--self-test` |
| `probe_tools.py` | Regenerates `TOOLS.md` from `tools/list` for the read and drafter tokens (never prints tokens) | `probe_tools.py [--out FILE] [--config PATH]` | `--self-test` |
| `tm_mcp.py` | Shared minimal MCP client & config loader: retries with backoff, client-side token bucket (`TM_MCP_RATE="20,2.0"`), schema-error detection | imported by `fetch_changes.py`, `recheck.py`, `sent_check.py`, `probe_tools.py`, `delta_gate.py` | (covered by their self-tests) |
| `delta_gate.py` / `delta_gate.sh` | Cheap "has anything changed?" gate (see `gate_README.md`) | `delta_gate.sh [--sheet-modified T]`, `--commit --cursor N [--next-due X]`, `--recheck --cursor N` | `--self-test` |
| `config.json` | Runtime config copied from `config.example.json` (git-ignored) | spreadsheet ID, tab layout, timezone, calendars, MCP URL, token paths | — |
| `skip_list.json` | Shared exclusion list copied from `skip_list.example.json` (git-ignored) | read by `fetch_changes.py` | — |
| `TOOLS.md` | Context-layer tool names, arguments, and required fields | refresh with `probe_tools.py` on any schema error | — |
| `surfaced_chasers.json` | Runtime ledger of chaser dates already shown to the owner (git-ignored) | managed by `task_bookkeeping.py surfaced ...` | — |

Every script instructs refreshing `TOOLS.md` (`python3 probe_tools.py`) when a call fails with a schema or argument error.

### `fetch_changes.py` Output

One JSON object with `items[]`. Per item: `id`, `entity_id`, `change_ids`, `source`, `kind`, `status` (`ok` | `missing` | `skipped` | `error`) and `reason`, `title`, `summary`, `sender`, `is_from_me` (`true`/`false`/`null`) with `is_from_me_basis`, `sender_unknown`, `timestamp` (UTC; convert to configured local timezone), `thread_id`, `thread_kind`, `text` (truncated, with `text_len`, `text_truncated`, `empty`, `media_flags`), `is_newsletter`, `is_noreply`, `thread_total`, `thread_tail[]`.

- WhatsApp thread IDs (`wa:...`) and email thread IDs are handled; a document ID is a UUID. Both argument names are tried (`id`/`document_id`, `thread_id`/`id`) and the working one is remembered.
- It fetches thread-first: changed documents are grouped by chat title, one representative document gives the thread ID, and one `get_thread` call returns the rest.
- **When the server sends no `is_me` flag**, `is_from_me` is `null` unless sender metadata matches `ownerNames` in `config.json` (`sender_name_is_owner`) or clearly names someone else (`named_sender`). An unclear sender never creates or moves a task (note only).
- Calls are rate-limited by the MCP server; the client-side token bucket (`TM_MCP_RATE`) keeps requests smooth without excessive 429s.

### Grouped Conversation History and `delta-input`

- `fetch_changes.py --group-history`: adds `history_grouped: true` and `conversations[]`, one entry per conversation (`thread_id`, `thread_kind`, `title`, `thread_total`, `history`, `item_ids`). Items stay in order with `history_ref` instead of duplicating `thread_tail`.
- `fetch_changes.py --merge-history FILE...`: offline merge combining the initial fetch and a mid-run recheck fetch (`recheck --fetch` files are read from `details`). Conversation histories are unioned in chronological order so earlier messages are never dropped.
- `task_bookkeeping.py ... delta-input [--change-log FILE...]`: prepares the delta/brief sheet input: non-archived rows (including `DONE` and `DISMISSED`), `tasks_below_row_600`, coverage warnings, `conversation_links` found in Sub-Tasks (G) or Notes (M), `archived_match_list`, and `done_rows_archive_evidence` (never using `last_agent_ts` and never listing `DISMISSED` rows as archive candidates).

### `task_bookkeeping.py` Essentials

- Input: `readRange` JSON (`{"ranges":[{"sheet","range","content"}]}` or single-range `{"sheet","range","content"}`) or CSV via `--tracker/--templates/--run-state FILE[#range]`. Slices and pages merge by absolute cell position. Columns are found by header name (missing required header exits 3). Tab titles, column letters, and timezone come from `config.json`.
- Status sets: open = `SUGGESTED`, `TO_DO`, `WAITING`, `BLOCKED`; closed = `DONE`, `DISMISSED`, `ARCHIVED`.
- `next-due` prints the earliest chaser or active-template due date not yet surfaced (for `delta_gate.sh --commit --next-due`).
- `payload --plan plan.json` returns `writes` / `appends` ready for `writeRange` / `appendRows`, plus `rejected` and `warnings`. Refuses row updates if `B–K` (or `G`/`M` when appending) were not read for that row.

### Read Recipe for Routines

- **Delta and Brief**: `readRange` tracker `A1:F` and `H1:L` down to well past the last used row (e.g. row 2000), plus `G1:G` and `M1:M` to feed `delta-input`, plus the `Recurring Task Templates` and `Run State` tabs. For each row to update, also read `G<row>`, `M<row>`, and `N<row>` for the 15-minute grace check.
- **Nightly**: `A1:L` and `N1:N` down to well past the last used row, plus `M` only where appending notes.
- Save each `readRange` result as JSON and pass every file with `--dump`. Page with `nextCells` if truncated.

## Secrets & Config

No tokens, spreadsheet IDs, personal names, or email addresses are stored in this repository. Runtime values live in git-ignored `config.json` (copied from `config.example.json`) or environment variables (`TM_MCP_ENDPOINT`, `TM_READ_TOKEN_FILE`, `TM_DRAFTER_TOKEN_FILE`, `TM_TIMEZONE`, `TM_OWNER_NAMES`, `TM_STATE_BACKUP_DIR`). Tokens are read from local files and are never printed.

## Intentionally Not Scripted

Order resequencing judgement, the 14-day auto-archive decision, the 15-minute grace decision (the helper only supplies the flag), notify/ignore and classification calls, person lookups (`search`, `resolve_person`), sender attribution when metadata is missing, skip-list curation, and the Google Sheets connector calls themselves.
