# context-send: one-command email send through the personal context layer

Helper scripts for drafting, verifying, approving, polling, and cancelling outbound emails through the context-layer MCP server.

## Files

- `send-email.sh`: wrapper around `send_email.py`. Runs the full draft → verify → approve → poll flow.
- `status.sh <draft_id>`: wrapper around `status.py`. Prints a draft's current state.
- `cancel.sh <draft_id> [reason]`: wrapper around `cancel.py`. Cancels a draft before it is dispatched (before approval, or while `approved` and not yet claimed by the dispatcher).
- `context_mcp.py`: minimal MCP-over-HTTP client (Python standard library only). Reads the endpoint and drafter token path from `config.json` (or `TM_MCP_ENDPOINT` / `TM_DRAFTER_TOKEN_FILE`) and never prints the token.

## Configuration

Set `contextLayer.mcpEndpoint` and `contextLayer.drafterTokenFile` in `config.json`, or pass environment variables:

```bash
export TM_MCP_ENDPOINT="https://context-mcp-example.run.app/mcp"
export TM_DRAFTER_TOKEN_FILE="/home/box/.mcp-token-drafter"
```

## Usage

Payload JSON (`from` is optional and only checked against the render, because the server fixes the From address; `to` and `cc` accept strings or `{"address": "..."}` objects; `body_text` is accepted as an alias of `body`):

```json
{
  "from": "owner@example.com",
  "to": ["recipient@example.com"],
  "cc": [],
  "subject": "Subject",
  "body": "Plain text body",
  "idempotency_key": "<unique key, 8 to 64 chars>"
}
```

```bash
# Send and wait until it is sent (dispatched on the next dispatcher poll, ~15-20s)
./send-email.sh payload.json --words "Yes, send it" --words-at 2026-01-15T10:55:00Z --position t120

# Approve and return immediately; check later
./send-email.sh payload.json --words "Yes, send it" --words-at 2026-01-15T10:55:00Z --position t120 --no-wait
./status.sh <draft_id>
```

`--position` accepts `120`, `t120`, or `pt120u`. `--timings FILE` writes per-step timings in seconds to `FILE`; timings also print to stderr.

Only use `--words`, `--words-at`, and `--position` from the owner's own explicit approval in chat. The server requires the owner's real words and the true timestamp.

## What `send-email.sh` Does

1. MCP `initialize` + `notifications/initialized`.
2. `draft_email` (mode `new`).
3. `get_draft`, then rebuilds the canonical preview from the payload (`EMAIL (new)` / From / To / Cc / Subject / blank line / body) and requires it to be byte-identical, with an unchanged content hash.
4. `approve_with_owner_words` with the full hash, `words_at`, and `verified_by` (`ash_position`, `timestamp`, `exact_words` — the wire schema expected by context-layer).
5. Polls `get_draft` every 10s until `sent`, a terminal failure (`failed`, `cancelled`, `expired`, `unknown`), or 4 minutes (skipped with `--no-wait`).

A timeout is retried once, then the command fails. Any refusal or mismatch exits non-zero with a JSON error; a mismatch leaves the draft unapproved.

Output (stdout), one JSON line:

```json
{"draft_id": "...", "class": "B", "warnings": [], "hold_until": "...", "state": "sent", "sent_at": "...", "ok": true}
```

Exit codes:
- `0`: ok (`sent`, or `approved` with `--no-wait`)
- `2`: usage or payload error
- `3`: server refusal
- `4`: render mismatch (draft left unapproved)
- `5`: timeout after retry
- `6`: not sent within 4 minutes
- `7`: failed, cancelled, expired, or unknown

## Cancel

```bash
./cancel.sh <draft_id> [reason]
```

Cancels one email draft before dispatch (before approval, or while `approved` and not yet claimed by the dispatcher). No extra approval is needed to cancel. `cancel_draft` accepts `draft_id` only; the optional reason is printed locally (`reason_local`) and never sent to the server.

- Exit `0`: `result` is `cancelled`, `state` is `cancelled`.
- Exit `7`: not cancelled. If already claimed/sent, `result` is `already_dispatched`.
- Exit `2`: usage error. Exit `3`: server refusal. Exit `5`: timeout after retry.
