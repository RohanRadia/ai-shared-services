# ADR-0006: Signal sync_now Through a Postgres Request Table

## Revision 2026-11-22 (Security Reviewer amendments)

Updated after SA-RPT-20261122-02 amendments **M7** and **M8**. MCP has **INSERT (`source`, `requester`) only** and **polls** the row; it does not `LISTEN` (SA-308, SA-309). Rate limits are enforced in the database. The requester comes from PR #4 `AnnotateRequest`. WhatsApp is **out of v1**. The VM may still `LISTEN` on an empty-payload notify and also polls. The previous decision that MCP would LISTEN and wait up to 30 seconds on a notification is withdrawn.

Status: accepted
Date: 2026-11-22
Context and problem: Option C (ADR-0005) adds an MCP tool, `sync_now`, that must start an immediate source delta on the always-on VM. The MCP server runs on Cloud Run. The worker runs on Compute Engine. Both already use Cloud SQL over the private IP. PostgreSQL has no ACL on `NOTIFY`/`LISTEN`, so a notification cannot be the source of truth or carry a command.

Decision drivers: Cost (no new billable product). Stay inside the existing trust boundary. Rate limiting and timeouts that survive multiple MCP instances. Attribution by client. Simplicity for a single owner.

Considered options:
- A `sync_requests` table plus empty-payload `LISTEN/NOTIFY` for the VM, with MCP polling the row.
- MCP itself issues `LISTEN` and holds a connection while waiting.
- A Pub/Sub topic from MCP to the VM.
- A direct HTTP call from MCP to a listener on the VM.

Decision: We will use a `sync_requests` table on Cloud SQL. MCP inserts only `source` and `requester` (the client name from `AnnotateRequest`) and **polls** the row, acquiring and releasing a pooled connection each second, for at most 25 seconds, then returns `timeout` with the id. MCP does not `LISTEN`. Rate limits and “one open request per source” are enforced in the database, not in MCP instance memory. The VM treats `NOTIFY` (empty payload) and the row as a hint, claims with `SKIP LOCKED`, and runs the same parameter-free delta it would run on a timer; it also polls every 30 seconds. v1 sources are `icloud_mail`, `icloud_calendar`, and `icloud_contacts`. WhatsApp returns `unsupported` and does not reconnect from MCP (SA-309). Chosen because signalling stays on the private SQL path, works correctly after Cloud Run scale-to-zero, and cannot be turned into a command channel. Pub/Sub is an extra IAM surface. A direct HTTP listener is a new ingress path. MCP LISTEN would hold connections and is unnecessary.

Consequences:
- Good: Grants can be proven with `has_table_privilege` / `has_column_privilege`. Coalescing and rate limits survive two MCP instances. WhatsApp reconnect loops cannot be triggered from the public tool.
- Bad: A Cloud SQL outage blocks both search and `sync_now`. Polling adds short-lived connections; a waiter cap (2 per instance) and MaxConns 5 are required.
- Neutral / follow-ups: `sync_now` must not reset checkpoints. Housekeeping (`context_retention`) prunes rows after 30 days (ADR-0005, brief 06).

Confirmation: Tests cover INSERT-only for `context_mcp`, CHECK rejection of `whatsapp` and malformed requesters, rate-limit trigger, timeout returning `timeout` plus id, no MCP `LISTEN`, and refusal to reset checkpoints. MCP and the worker use the private SQL URL with `sslmode=require`.

Links: ADR-0005, `2026-11-22-option-c-redesign.md`, SA-RPT-20261122-02 (SA-308, SA-309).
