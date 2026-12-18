# Requirements

Distilled from the owner's 21 Nov 2026 brief and the directional report (`uploads/personal-context-layer.pdf` in the original handover). This is the product, not a changelog. What v0 actually implements is marked. Anything not marked is still to build. See `docs/ROADMAP.md`.

The owner is the owner, UK, timezone Europe/London. His main mail is iCloud (`owner@example.com`). His Apple Account sign-in address can differ from that mailbox. He also has Gmail addresses, which are out of scope until he asks. He works from the UK and wants the data plane in London.

## The problem

An assistant that only sees the chat in front of it misses commitments. The useful version reads mail, WhatsApp, call and meeting transcripts, calendar, and contacts, notices a commitment, tracks it, chases it when it stalls, and closes it when a later message or transcript says it is done. The assistant runtime (Hermes, Claude, a Grok bot, an ADK workflow) must be swappable. The store and the MCP server are the durable piece.

## Sources

| Source | What he needs | v0 |
| --- | --- | --- |
| WhatsApp | Live messages, as much history as a linked device will give, names resolved from JIDs and LIDs back to contacts. Read freely. Send only with rules below. Session must survive redeploy. Prefer a residential egress IP eventually. | Bridge lands messages and keeps the session on a persistent disk. Not paired in this repo. No history import from an iPhone backup. A send path exists (MS-04, MS-05) and is inert: the channel is disabled by default and nothing is sent until the owner enables it. |
| iCloud Mail | IMAP on `imap.mail.me.com:993` with an app-specific password. Delta sync. The agent classifies and files. It does not depend on Gmail fetching iCloud. | Working connector. Read-only IMAP to ingest. Resume from UIDVALIDITY + UID. A mail send path exists (MS-03, over SMTP submission, port 587) and is inert: the channel is disabled, the 587 firewall rule is created disabled, and there is no SMTP credential version. |
| Plaud | Recordings of in-person and phone conversations. Official MCP at `https://mcp.plaud.ai/mcp` (OAuth). Speaker labels from Plaud are hints. Do not attach a fact to a person below a confidence threshold. Spoken header, calendar, and a later voiceprint are the naming signals. | Stub. Checkpoint shape and transcript normaliser only. |
| Calendar | iCloud CalDAV at `caldav.icloud.com`, not the Mac Calendar app. Attendees feed the same person table. | Polled every 5 minutes on the worker (sync-token, else ctag/etag). Deletes tombstoned. |
| Contacts | iCloud CardDAV. Phone, email, and name are how a WhatsApp JID becomes a person. | Polled every 5 minutes on the worker (sync-token, else ctag/etag). Deletes tombstoned. |

Every source is timestamped so a job can pull a delta. Re-running a job must not duplicate or lose a row.

## Store

One database. Hybrid search: full text plus vectors. A person has many handles (email, phone, WhatsApp JID, WhatsApp LID, Plaud speaker). The same human across sources is one person, and a link is not treated as fact until it is confirmed. Unconfirmed handles are an evening review, not a silent merge.

v0 has the tables (`people`, `identities`, `documents`, pgvector, `tsvector`) and does not merge handles. Confirmed is set only for `OWNER_EMAILS`.

## Assistant behaviour

The assistant is outside this repo. It needs:

- Search by words, person, source, and time.
- A thread or chat, and a recent list.
- `changes_since` so a heartbeat can read the delta.
- A task state machine: proposed, accepted, waiting (on whom, until when), done. Each transition remembers the message or transcript that justified it.
- A chaser. A waiting task past its date with no new evidence becomes a draft chase. Silence produces the next rung. He approves before anything is sent.
- Resolve a person, and see source health so a stale mailbox is visible.

v0 exposes those reads and the task updates over MCP, plus draft tools that write intent only (MS-02). It does not run the heartbeat, draft a chase on its own, or send: sending is the worker's dispatcher after his approval, and it is disabled.

## Two workflows he described

Not built. They sit on the same store.

**Family shopping list.** A WhatsApp group. People add items ("yoghurt"), the bot matches them to known items and reacts. A thumbs-up marks a line bought. Receipt photos become line items and prices. Prediction starts as the median gap between purchases. Price comparison is a later, low-trust suggestion. The bot's own number is a later decision (a cheap UK pay-as-you-go SIM). v0 has no shopping tables, and no bot sends without his approval.

**Claims chasing.** A hotel points refund is the example. Who owes what, the evidence, the channel, the last contact, the next chase date, an escalation ladder. The agent finds the original thread, drafts a chase, he approves, IMAP watches for the reply, silence advances the ladder, a confirming reply closes it. The task fields in v0 (`waiting_on`, `chase_after`, `last_chased_at`, `chase_count`, `evidence`) are the kernel of this, not the workflow.

## Approvals

Read is allowed. A send, a message to a new contact, a payment, or a new payee waits for his approval. Credentials never go into a prompt. The model calls a tool. The tool reads Secret Manager.

**Only the owner approves a send. No bot ever does (D1, F01).** There is no bot approver, no `grokbot-approver` template and no token that lets an agent approve. An approval is one of two acts only he can produce:

1. **The WhatsApp self-chat (MS-05).** The worker sends him a preview in his own "message yourself" chat (class, draft id, expiry, the full body). He long-presses the preview and replies `YES xxxx` or `NO xxxx` from his phone. The database validates the evidence (from him, in the self chat, not the bridge's own device, quoting the preview of that draft, one time) and decides. A forwarded message is never evidence. Class A drafts are also re-checked at that moment: the class A gate must be open and every recipient's exact handle still eligible.
2. **The owner CLI `ctx-approve` (MS-02).** Human-run, in a terminal he is at, with the `owner-approver` token (30 days). It approves class A only, prints the server-rendered preview and requires the first four characters of the draft hash.

Everything else is refused at several layers: the token scope, the client name, and the SQL. Class C (a WhatsApp number that is not an existing contact or chat) is never approved and no row can hold it. A bot drafts (`draft_email`, the two WhatsApp draft tools); it cannot approve, cannot enable a channel, and cannot read another client's drafts. The preview he approves is rendered by the server, never supplied by a client.

Sending is off until he turns it on: each channel has a kill-switch row in the database that is disabled by default and can be enabled only by his owner login at a terminal (`docs/RUNBOOK.md`, "Sending: the kill switch"). Every send is audited in an append-only chain. v0 of the MCP service itself never sends: only the worker's dispatchers do, after approval, and only when a channel is enabled.

## Resilience

Required from the first version, and implemented:

- Every source has a stored checkpoint. Restart pulls the delta, not the world, and never skips a row that was not landed.
- Raw row first, idempotent on `(source, source_id)`, then process. A crash mid-process loses nothing. Re-ingesting is a no-op.
- WhatsApp relies on offline delivery and history sync. Persist the event before acknowledging it. Alert if the device has been offline long enough to risk an unlink (about 14 days; the bridge alerts at 10).
- SIGTERM is a clean shutdown. Cloud Run revisions overlap. Health per source: last success, last error, staleness.
- Cloud SQL backups and point-in-time recovery. Migrations are versioned and run as a deploy step.

## Hosting and cost

Google Cloud, `europe-west2`. He will pay for Cloud SQL. No separate vector database. Smallest sensible Cloud SQL tier, Cloud Run scale-to-zero, no long-lived JSON keys (Workload Identity Federation). The bridge VM is the extra fixed cost. Keep personal data in this project. Do not send the corpus to an endpoint he has not chosen. The hash embedder is the default so a deploy does not call a model until he opts in.

## Explicitly not required for v0

A hosted multi-tenant product, a bot phone number, voiceprints, an iPhone backup importer, Gmail, moving his Apple Account onto a personal domain, and ADK graphs for shopping. Those stay in the roadmap until he asks.
