# Privacy

the owner is the controller of this store. This note describes what the system holds, who processes it, how long it is kept, and how to delete it. The DPIA section is a screening flag for him to complete. It is a product note, not a legal opinion.

## Data classes

| Class | Where it lives | Whose it is |
| --- | --- | --- |
| Mail headers and bodies | `raw_items.payload`, `documents` | the owner and the other people on the message |
| WhatsApp message text, chat and sender JIDs | same, source `whatsapp` | the owner and the other participants |
| Plaud transcripts and speaker labels | same, source `plaud` | People in the recording |
| Calendar events and attendees | same, source `calendar` | the owner and attendees |
| Contact names, emails, phones | same, source `contacts`, plus `identities` | The people in the address book |
| Embeddings | `documents.embedding` (`vector(768)`) | Derived from the text above |
| Tasks and the reasons recorded on them | `tasks`, `task_events` | Written by the assistant from the text above |
| Change summaries | `change_log.summary` | A short slice of a title or task name |

The assistant is outside this repo. It receives tool results. Those results are labelled untrusted because the text was written by other people.

## Purposes

Search across the sources, show a thread, and track a task (proposed, accepted, waiting, done, cancelled) with the document that justified a close. A further purpose, built but switched off, is to send mail or WhatsApp messages in the owner's name after he has approved each one (see "Outbox and send audit" below). Nothing is sent today.

## Processors

| Processor | What it does |
| --- | --- |
| Google Cloud, `europe-west2` | Cloud SQL holds the database. The always-on worker VM runs ingest, processing, the WhatsApp bridge and the (inert) send dispatchers. Cloud Run runs the MCP service and the two housekeeping jobs. Secret Manager holds credentials. Cloud Logging holds operational logs. All in the same region. |
| Apple iCloud | Source of mail, calendar and contacts. The copy in Cloud SQL is a second store. When the mail channel is enabled (it is not), Apple's SMTP server (`smtp.mail.me.com`, port 587) also carries mail the owner has approved, and the message appears in his Sent folder. |
| WhatsApp / Meta | Source of chat once the bridge is paired. The linked-device session file is on the bridge disk. When the WhatsApp channel is enabled (it is not), messages, replies and reactions the owner has approved go out over the same linked device, and approval previews go to his own chat. |
| Google Vertex AI | Only when `EMBEDDER=vertex` (mail/docs) or `NOTES_EMBEDDER=vertex` (notes). The embedder sends text to `gemini-embedding-001` in `europe-west2` only, never a global endpoint. Notes documents use `RETRIEVAL_DOCUMENT`; queries use `RETRIEVAL_QUERY`. The default for both paths is `hash`, which does not leave the process. `NOTES_ENABLED` stays false until step 10. |
| An OpenAI-compatible endpoint | Only when `EMBEDDER=openai` and `OPENAI_BASE_URL` is set. Off unless the owner sets it. |

## Retention

Nothing expires unless a retention variable is set. The variables are `RETENTION_DAYS_EMAIL`, `RETENTION_DAYS_WHATSAPP`, `RETENTION_DAYS_PLAUD`, `RETENTION_DAYS_CALENDAR`, and `RETENTION_DAYS_CONTACTS`. Each value is a positive number of days. `context retention` then deletes raw items of that source whose `received_at` is older than that many days. It is a separate command that runs as the `context_retention` database role. The observer (`housekeeping --mode=observe`) never deletes. Documents of those rows go with them. An identity from that source is removed when the person has no remaining document of that source. People left with no identities are removed.

Unset means keep. `context retention --dry-run` reports the counts and changes nothing. The Cloud Run job `housekeeping-retain` (`--mode=retention`, daily 04:00 Europe/London, `context-housekeeping` service account) runs it and also prunes `sync_requests` older than 30 days.

Cloud SQL keeps 7 automated backups (`retained_backups = 7`) and 7 days of transaction logs for point-in-time recovery (`transaction_log_retention_days = 7`). A delete in the live database remains recoverable from those backups until they age out.

## Deletion

`context purge` takes exactly one selector:

```bash
context purge --source email --older-than 365d
context purge --chat-jid '111@s.whatsapp.net'
context purge --email 'person@example.com'
context purge --raw-id 'UUID'
```

The command prints counts and writes nothing. `--yes` deletes in one transaction:

- matching `raw_items` (documents cascade)
- `task_events.document_id` references to those documents (the foreign key is `ON DELETE SET NULL`)
- identities whose value matches an email address or a chat JID, or, for a whole source, identities from that source. For a 1:1 WhatsApp chat (`--chat-jid`) that includes the counterpart's other WhatsApp identities (the LID or alternate JID they sent as in that chat, and the phone number WhatsApp derived for them, `kind: phone, source: whatsapp`), the WhatsApp-only person that is left empty, its merge-ledger and audit rows, and the chat's opaque thread token. A contacts-sourced person or number is never deleted by a chat purge: the address book is not WhatsApp data. For `--email`, the numbers on the erased contact cards go too (unless another card still lists them)
- **Group chats:** a group purge deletes the group's messages but **keeps shared member identities** (a member's LID, JID and derived number may also appear in 1:1 chats and other groups). To erase a person's identities everywhere, purge their 1:1 chat with `--chat-jid <their JID>`, or purge the whole source with `--source whatsapp`. Their messages in other groups stay until those chats or the source are purged
- people who then have no identities
- merge-ledger rows (`person_merges`, `person_merge_items`) and owner-action audit rows (`identity_audit`) that describe an erased person, identity or document. A merge whose contact number was erased is split first, so the WhatsApp person is its own person again (and is removed if its identities were erased too)
- `change_log` rows whose summary described a deleted document

It then inserts one `change_log` row with `op = 'purge'` and a count-only summary. A second run finds nothing and does not write another row. Logs record the selector kind, the source name when the selector is a source, and the counts. They do not record message text, email addresses, chat JIDs, or raw ids.

To honour a request from someone else to delete their data: run the command for their email address and, separately, for each WhatsApp chat JID, check the dry-run counts, then re-run with `--yes`. Tell them a backup can still hold the rows for up to the backup window above.

`context purge` and `context retention` connect as `context_retention` only (`DATABASE_URL_RETENTION`). They refuse any other database user and never fall back to `DATABASE_URL`. `context_mcp` (MCP and the health job), `context_writer` and `context_processor` hold no `DELETE` on the corpus tables, so a dry run as one of them fails with `permission denied` before it counts anything.

Not covered by purge: `tasks` and `task_events.reason`. A task title or a reason the assistant wrote can quote a deleted message. Purge clears `task_events.document_id` so the evidence link goes, but the free text stays. Delete those rows by hand if a deletion request reaches them.

## WhatsApp sender join and sender object (MS-00a) — Counsel flag

Two derived-data features touch other people's personal data and should be covered by the privacy addendum (a flag for Counsel, not a gate on the work):

1. **Join.** A WhatsApp sender is joined to a CardDAV contact only on an exact E.164 phone number (from the sender's phone JID, `SenderAlt`, or the phone JID whatsmeow maps a LID to). The WhatsApp-only person is re-parented onto the contact's person; every merge is recorded in `person_merges` with the ids it moved (no number, JID or name) so the owner can split it exactly (`context people-unmerge`). A derived `kind: phone` identity is stored for a WhatsApp-only person when no contact holds the number. The join is for display and search only: it never confirms an identity and never makes a recipient eligible for sending. Only an owner action (`context people-confirm`) sets `owner_confirmed_at`.
2. **Sender object.** `search`, `list_recent`, `get_thread` and `get_document` show, on WhatsApp messages, a sender name, the sender's push name, the linked person's display name and id, and a masked handle (last four digits, or `lid`). No JID, LID or full number is returned, and WhatsApp thread ids are opaque tokens. The bridge stores the LID-to-phone mapping and the sender's address-book name in the landed payload so the processor can do the join.

Logs and tool errors carry no JID, number, push name or address-book name (`TestMS00aNoIdentifiersInLogCallsOrErrors`, `TestAC14NoIdentifiersInLogsOrErrors`). Erasure covers the ledger and audit rows (above).

## Bridge logs and snapshots

The WhatsApp worker logs at WARN. Chat JIDs appear only as a short hash, and message text is never logged. The pairing QR is written to a mode 0600 PNG on the session disk, not to the log. The session disk snapshots hold the linked-device keys, which grant access to the WhatsApp account. They are kept for 7 days and are deleted with the disk (`APPLY_RETENTION_POLICY`). On unlink or decommission, delete the snapshots too (see `docs/SETUP.md`).

## DPIA screening: likely required — owner to complete

A DPIA is likely required before WhatsApp history is imported, and it is worth doing before live iCloud mail is un-paused.

Why this is a flag: the store is large-scale relative to one person's life, it holds other people's private and intimate messages, and it derives embeddings from that text. UK GDPR Article 35 is the relevant hook. the owner is the controller and completes the assessment himself, with advice if he wants it. This repository does not record a lawful basis, a completed DPIA, or an accepted residual risk.

Complete before relying on the system for other people's messages:

1. Purpose and whether each source is necessary for it.
2. Whose data is included without them being asked (senders, chat participants, attendees).
3. Retention per source, including the backup window.
4. How a deletion request is carried out, including backups.
5. Who else can reach the corpus (the MCP token, the assistant's other tools, Google as processor).
6. The embeddings: what they memorise and how to delete them (they follow the document row).

## Kill switch and billing

The `billing-cap` function reads only the budget notification (amounts and currency). It never reads the corpus and logs the decision, not message data. At the £35 hard stop (enabled by default) it stops the worker VM and removes MCP's public access, which pauses ingest and access but deletes nothing. Unlinking billing is opt-in and can delete cloud resources, including Cloud SQL and its backups, so it is never done by default (`docs/runbooks/billing-disabled.md`). While the VM is down, WhatsApp messages are not captured by us; WhatsApp redelivers some on reconnect, and the linked device is logged out after about 14 days of the phone being offline or 30 days unused. Session-disk snapshots hold device keys and are retained 7 days.

## Outbox and send audit (MS-01)

The outbox (`outbox.items`) holds drafts for the messaging-send path: the recipient set, the body and, for mail, the rendered MIME. It is reachable only through functions. Thirty days after a row is terminal (ninety days after the claim for an `unknown` row nobody resolved), `housekeeping --mode=retention` scrubs `payload`, `target` and `raw_mime`; the row, its content hash and its audit trail stay. The send audit (`send_audit.events`) holds draft ids, actor names, event codes, risk class and content hashes: no recipient, address, phone number or body. It is kept 400 days for security accountability for sends made in the owner's name (pending Counsel's confirmation) and then purged. The daily `send.audit.tip` log line (last id, row hash, row count) is kept 400 days in an unlocked log bucket. Nothing is sent by this foundation; both channels start disabled.

Email drafts (MS-02) hold the recipient addresses, subject and body the owner is asked to approve, in the outbox, for the same 30 days after they finish (and 24 hours if never approved). `list_send_audit` returns codes, ids and hashes only. Drafting bots see only their own drafts; the approver sees the preview of the draft being approved.

## Sent-folder ingest and the historical backfill (MS-03 / D8) — Counsel flag

From MS-03 the mail source also reads the iCloud **Sent Messages** folder (`IMAP_MAILBOXES` defaults to `INBOX,Sent Messages`). This is needed so that mail sent through the outbox is one document and links to its outbox row, and so that threads show the owner's own replies. It means the first pull ingests **all of the owner's historical sent mail** once: the recipients, subject and body of mail written to third parties, who never saw this system. That is a new category of data about people other than the owner, in the same purposes and retention as the inbox (see Data classes and Retention). the owner decided this on 28 Nov 2026 (D8). **Counsel should be told of the backfill before the first run on production.** The count and date range of the backfill (no subjects or addresses) are to be recorded in the PR from the first real run: not available when this change was written. Erasure of a correspondent works as for the inbox (`context purge --email`); a Sent message to the person is in the same corpus.

**Current state (BUI-31 / Security Reviewer 31-r0):** the deployed worker defaults to `INBOX` (`var.imap_mailboxes = "INBOX"`). BUI-31 widens `IMAPMailboxesGate` and Terraform validation to accept exactly `INBOX` or `INBOX,Sent` (never an unbounded folder list), where `Sent` is a marker resolved strictly to the single mailbox flagged `\Sent` by the server. When `INBOX,Sent` is enabled, the **first** Sent sync is bounded to the last **45 days** (`IMAP_SENT_SINCE_DAYS`, integer `1..45`, default `45`) via `UID SEARCH SINCE`, so older historical sent mail is not backfilled; subsequent syncs index new sent mail only. **Important scope note:** ingested Sent messages are normal email documents in `raw_items` and `documents` — they are visible to `search`, `list_recent`, `get_thread`, `get_document`, and the 90-day prior-contact check (`ClassAEligibleIdentity`), not only to the metadata-only `sent_check` tool. Erasure (`context purge --email`) removes them identically to inbox mail. **Coverage gap:** iCloud Sent ingest covers only mail filed in iCloud's `\Sent` folder; it excludes replies the owner sent from Gmail (Gmail is not ingested). Counsel was notified of Sent ingest on 30 Nov 2026 (no objection).

The dispatcher holds the rendered message (including the recipient set, subject and body) in the outbox row until 30 days after it finishes, as described under the outbox; the SMTP password is a dedicated Apple app-specific password held only in Secret Manager and process memory.

## All-folders mail ingest, sensitivity and the backfill (MS-11) — Counsel flag

Code and tests exist; **nothing is enabled.** `IMAP_FOLDER_MODE` defaults to `list`, which is the behaviour before MS-11: the folders named in `IMAP_MAILBOXES` (the deployed unit pins `INBOX`). `discover` is a later, reviewed env/unit change that needs a C3 plan (`docs/RUNBOOK.md`, "IMAP all-folders ingest").

**What `discover` would read.** INBOX, the folder the server flags `\Sent`, the `\Archive` folder and the user's own folders. **Never:** a folder flagged `\Junk`, `\Trash`, `\Deleted`, `\Drafts`, `\All` (it would duplicate every message), `\Flagged` or `\Important`; a folder with no flag whose name is Junk, Spam, Bulk Mail, Trash, Deleted Messages, Deleted Items, Bin or Drafts (any case, also as the last path part); anything below an excluded folder; `\Noselect` / `\NonExistent` folders. There is deliberately **no setting that re-includes an excluded folder**. Because the account becomes a full mailbox copy (all of the owner's historical mail and the mail he sent, to and from people who never saw this system), **Counsel must be told about the Sent and full-mailbox backfill before `discover` is turned on** (Security Reviewer condition (a); same flag as the Sent backfill above). **Status: Counsel has been notified, DONE, no objection (30 Nov 2026).** Counsel's condition 2 (a confidential employer/customer-domain label) was **withdrawn by Counsel at 08:46 UK on 30 Nov 2026**, citing the owner to Counsel at 08:03 UK ("2 doesn't apply. Skip that for now."); it is not implemented.

**Folder of each message.** Each stored email records every place it was seen (`email_locations`: folder, UIDVALIDITY, UID). A message in INBOX and Archive is one document with two location rows. Folder names can be personal, so logs carry only counts and roles. Locations are deleted with the message (foreign key cascade from the raw row), so every erasure route that removes a message removes them. Each location also records the folder's **role** (`inbox`, `sent`, `archive`, `user`, migration 035), from the server's SPECIAL-USE flag or the Sent-name fallback. No log line, logged error or `source_health` detail carries a folder name (MS-11b): they carry the role and a per-run index such as `user#3`, which is not derived from the name. The one place a name is kept is the database: `email_locations.folder` and `ingest_quarantine.mailbox` (rows that exist so the owner can find the message; they are erased with it).

**Duplicate Message-IDs (MS-11b).** A Message-ID is a header the sender writes. If a second message arrives under a Message-ID that already has a stored row but different content, the stored row, its text and its document are **not** overwritten: the newcomer is quarantined (`ingest_quarantine`, reason `MIDCX`, no content), no location is recorded for it, and `housekeeping --mode=observe` fails until the owner reviews it. The same message seen again in another folder (same content) stays one document with one more location. **Residual:** a message with **no** Message-ID header is keyed by `mailbox:UIDVALIDITY:UID`, so the same message in two folders becomes two documents (pinned by `TestMS11bMissingMessageIDResidualTwoFoldersTwoDocuments`); a message moved between folders appears twice.

**Class A and Sent mail (MS-11b).** For email, "the owner wrote to this address in the last 90 days" counts a message if any current (not superseded) location of it has role `sent`, so a message first read from Archive and later seen in Sent counts. Rows stored before migration 035 have no role; for a document with no role at all, the old test (the folder name the message was first read from matches Sent, Sent Messages, Sent Items or Sent Mail) still applies. That fallback goes away in practice as old documents age past 90 days.

**Deletes and moves are not propagated (MS-11b).** If a message is deleted from the mailbox, moved to Trash or Junk, or moved to another folder on the server, the corpus does **not** follow: the document and its earlier locations stay until `context purge` or a retention run removes them. The corpus can therefore hold mail that no longer exists in the mailbox. This is the same fact as in `docs/RUNBOOK.md`, "IMAP all-folders ingest".

**Sensitivity.** Every email document is third-party data and is `personal` (`documents.sensitivity`: the default, and the CHECK allows nothing below it). No ingest code writes the column. It is not yet used to filter any tool; that is a decision for the owner before `discover` is on.

**Where mail may be shown to a model.** Mail documents are never given to the tidy-up judge or the reconcile code: the judge reads the memory notes repository only (`reconcile.JudgeRefusal` refuses any source other than notes). Mail is returned by the MCP read tools that search or read the corpus (`search`, `get_thread`, `list_recent`, `get_document`, `resolve_person`, `changes_since`) to the clients whose scope lists them; MS-11 does not change those tools or scopes.

**Erasure and backups (Counsel condition 3).** `context purge --email ADDRESS` deletes the raw row, the document (its text and its 768-number embedding are columns of the document row; there are no separate mail chunks) and the location rows, matched on From, To, Cc, Bcc and Reply-To. Tested. Backups cannot be tested from code: Cloud SQL automated backups (7) and 7 days of transaction logs still hold a purged message until they age out, so a purged message is recoverable by restore for **up to 7 days**; a restore from backup would bring it back, so after any restore the purge must be re-run for every erasure request received since the backup (keep the list). The gap is that nobody can delete a message from an existing backup.

**Merged people (Round 108).** Since `MergeDocMoveLimit` is 0, an MS-00a merge leaves a WhatsApp-only person's older documents on that person and reads resolve the merge ledger (migration 057). Erasure covers the whole alias set: the identity steps test documents on every person merged into the one being checked, and every people delete first re-homes documents that resolved through it, as a document move would have. Each purge that touched a merged person records the alias-set size and the merge ids it covered in its `change_log` purge row (ids only, no personal data). Residual, not changed by Round 108: Cloud SQL backups keep the pre-erase rows (documents still on the merged-away person, the merge ledger) until they age out, as above; nothing deletes them from an existing backup.

**Retention of the backfill: PLACEHOLDER, the owner's decision.** "Keep until the owner says otherwise" (no `RETENTION_DAYS_EMAIL` set) is written here only as the default that applies when nothing is decided. It has not been approved. the owner decides the retention before `discover` is enabled. **Status: PENDING.** The placeholder is not an approval, and D6 covers GCS originals and voice, not the SQL mail corpus. Also open before `discover` (Security Reviewer C-6): MCP and retrieval do not filter by `documents.sensitivity`.

## Mailbox sync: moves, deletes and the 2-year purge (MS-11c) — FULL PRIVACY REVIEW and Counsel flag

Source: the owner, 30 November 2026: "Forever for now. But ... when mail is moved between folders or deleted in iCloud, that should then reflect in our database. If a mail is deleted, then our database marks it as deleted but retains it for an additional 2 years. After which it actually deletes it from our database too."

- **Indefinite retention (DPIA, Counsel).** Mail that is still in iCloud is kept in the corpus with no end date. This replaces the MS-11b "PENDING" retention placeholder once the sync is enabled. Counsel must record it in the DPIA.
- **Deleted in iCloud.** The location row gets `deleted_at` (and the document, when no live location remains). Nothing is deleted at detection. Two years after `deleted_at`, the daily `housekeeping --mode=retention` job (`context_retention`) hard-deletes the raw item, document (and its embedding), locations and change-log rows, plus email identities and people left with no email document. Each run is audited with a count-only `change_log` row (`deleted_mail raw_items=...`) and a count-only log line.
- **Moves** become a closed source location (`moved_at`) and a live destination location; there is one document (Message-ID match). A message with no Message-ID cannot be matched across folders and is left as it was (residual). iCloud "delete" is a move to Trash, which is not an allowlisted folder, so it reads as a delete.
- **Fail closed.** A changed UIDVALIDITY, a folder that is missing or could not be read in full, or a mass vanish (more than 25 UIDs, or 25% or more of a folder's live rows with at least 3) marks nothing and sets `source_health` degraded.
- **Hidden by default (Counsel DPIA v3).** A document marked deleted (`documents.deleted_at`) is excluded from MCP `search`, `list_recent`, `get_thread` and `get_document`, from `changes_since` summaries (the row stays so a cursor advances, the subject is blanked), from anything that quotes a document into a draft or prompt (`Store.GetDocument`), and from the tidy-up judge (`reconcile.RefDeleted`; the judge reads note chunks only, never `documents`). Deleted mail is reachable only through `Store.LegalHoldSearch` and `Store.LegalHoldGetDocument`, for an owner or retention command with a legal-hold or restore reason; no MCP tool, no `cmd/context` command and no judge code calls them yet (`TestMS11cLegalHoldReadsAreNotReachableFromMCPOrJudge`). A document that gains a live location again is visible again. A restore command is not built.
- **Person erasure overrides the hold.** `context purge --email` (`SelectorEmail`) hard-deletes the person's mail at once, including mail inside the 2-year hold; it does not wait for `deleted_at + 2 years`.
- **Outbox references.** Neither the 2-year purge nor person erasure deletes a raw row that `outbox.items.raw_item_id` still points at (a sent draft's Sent copy); the row, its document and embedding stay, and the count is reported as skipped. The check is a narrow SECURITY DEFINER function (migration 039) and fails closed: if it cannot answer, nothing is deleted. Nothing clears that reference today, so such a row stays until a later change (open item for Counsel/Architect); erasure of that person's mail is therefore incomplete for sent-draft copies.
- **What a hard delete removes.** The raw item (its payload is the only place a message or attachment is stored; attachments are not kept as separate files or rows), the document and its pgvector embedding, locations, `change_log` rows for the document, the link from task evidence events (the event stays, `document_id` is nulled), and merge-ledger rows. `TestMS11cHardDeleteCoverage` and `TestMS11cEveryReferenceToMailDataIsAccountedFor` pin it. Notes and summaries in the memory repository and `note_chunks` are not derived from mail rows in the database and are not touched; free-text task titles, bodies and `tasks.evidence` written by an agent are not scrubbed (open item for Counsel).
- **Backups (Counsel).** Checked `infra/terraform/sql.tf`: `backup_configuration` has `retained_backups = 7`, `retention_unit = COUNT` (daily backups, about 7 days) and `transaction_log_retention_days = 7`. That is **not** a gap over 30 days: a hard-deleted row can persist in backups and PITR for at most about 7 days. No Terraform was changed. If the retention is ever raised above 30 days, a hard delete would be outlived by backups and this must be recorded as a gap first.
- **Until the flag is on** (`IMAP_MAILBOX_SYNC_ENABLED`, default false) behaviour is exactly as MS-11b: deletes and moves are not propagated and the corpus can diverge from the mailbox.

## Recipients, bodies and erasure scope for the send path (MS-01 to MS-05)

What the send path stores, where, and for how long. All of it is in Cloud SQL in `europe-west2`.

| Store | Holds | Kept |
| --- | --- | --- |
| `outbox.items` (reachable only through functions) | The recipient set (email addresses, or a WhatsApp chat JID), subject, body, for mail the rendered MIME (`raw_mime`), and the content hash. Approval previews and acknowledgements are rows of the same table; the WhatsApp preview text is also a message in the owner's own chat on his phone and WhatsApp's servers. | Body, target and `raw_mime` are scrubbed 30 days after the row is terminal (90 days after the claim for an `unknown` row nobody resolved; 24 hours if never approved). The row, its hash and its state history stay. The scrub has a 30-day floor in SQL: nothing erases a draft's content sooner. |
| `send_audit.events` | Draft ids, actor names, event codes, risk class, content hashes. No recipient, address, number or body. | 400 days, then purged. A daily tip line (last id, hash, row count) is kept 400 days in an unlocked log bucket. Pending Counsel's confirmation of the purpose. |
| `raw_items` and `documents` | The sent message as it comes back: for mail, the Sent-folder copy (with the recipients, subject and body); for WhatsApp, the echo of the sent message. One document per message. A self-chat reply that approves a draft is landed `suppressed` with no text, and the preview and acknowledgement echoes get no document. | As the source (see Retention). |
| The self chat on the owner's phone | The full text of each approval preview (up to 4,000 characters), his `YES`/`NO`, and the acknowledgements. | Until he deletes them on his phone. Not stored by this system. |

Erasure scope today, stated plainly:

- `context purge` covers the corpus (`raw_items`, `documents`, `identities` and the rest listed under Deletion). That removes the Sent-folder copy, the WhatsApp echo and an approved message's document for the person or chat you purge. It runs as `context_retention` and does not reach the outbox schemas.
- **The outbox has no per-person erase.** A draft's recipient and body can be removed only by the 30-day scrub above (which has a 30-day floor in the database). The audit rows carry no recipient, so there is nothing personal to erase there. Extending `context purge` to scrub the outbox rows for an erased handle at once (C-12b) is **not built**; it is follow-on work with the media lifecycle. If a deletion request lands inside the 30-day window, tell the person (and Counsel) that the draft survives until the scrub, and that a backup can hold it for the backup window.
- Cloud SQL backups hold the outbox like everything else, for up to the backup window.

## Media and voice (MS-06 and MS-07, not built) — Counsel flag

Nothing in this repository captures WhatsApp media or voice notes, stores an object, creates a bucket or calls a generative model. This section records the decisions made on 28 Nov 2026 so that Counsel's DPIA addendum (C-11) can be written against them, and reserves the places the addendum will fill in. **MS-06 and MS-07 are not to be filed or built until that addendum exists.** The lifecycle Terraform (bucket, lifecycle rule, bucket IAM) is MS-06 and is **not** in the repository.

Decided by the owner (15:24 Europe/London, 28 Nov 2026, D5 and D6):

- Voice and image enrichment will be wanted after Counsel's addendum (D5).
- **Originals are retained for 3 years** (1,095 days) in a private Standard-class bucket in London.
- **Voice audio is retained for 3 years unless Counsel says otherwise** (D6). It is voice from other people.
- **No signed-URL grant.** Nothing will hand out a link to an object, and no service account gets the token-creator role. Originals are fetched by the owner out of band.
- **Erasure (C-12b) is unchanged by the 3-year hold:** a specific person's request still deletes their objects immediately, not at the end of the retention period. The procedure must cover outbox payloads and `raw_mime`, `media.items` (which holds the media key), bucket objects, enrichment documents, previews and audit. Today only the corpus part exists (above); the media part ships with MS-06.

**What Counsel should be told** (so the addendum covers it):

1. Third-party voice notes and images may be kept for 3 years, each with its transcript or description as a separate document.
2. Transcription and description would use a generative model on Vertex AI, `europe-west2` only. **The Vertex generative-use settings (data governance, logging, any prompt retention) are reserved for the addendum and are not decided here.** Nothing generative is wired today; the embedder is `hash` by default.
3. The one-off iCloud Sent-folder backfill (D8, under "Sent-folder ingest" above) and the WhatsApp sender join (MS-00a, above).
4. The 400-day send-audit retention and the outbox scrub window (above).
