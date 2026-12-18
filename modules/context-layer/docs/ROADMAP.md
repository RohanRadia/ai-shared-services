# Roadmap

Ordered. Each item is shippable on its own. Do not start a later item by weakening an invariant in `AGENTS.md`. Stubs are named in the "now" line so you do not have to rediscover them.

## 1. Plaud OAuth client

**Now.** `internal/sources/plaud` returns `ErrNotConfigured` when `PLAUD_ACCESS_TOKEN` is empty, `unused`, or `REPLACE_ME`. A real token returns a not-implemented error. `normalize.Plaud` already turns `payload.Plaud` into a transcript document and unconfirmed `plaud_speaker` identities.

**Build.** OAuth against `https://mcp.plaud.ai/mcp` (or the underlying API that MCP wraps). Headless setup is a one-time browser login, documented in `docs/SETUP.md`. Cursor is `last_file_id` and `last_time`. Emit one raw item per recording. Do not treat Plaud's speaker names as confirmed.

**Done when.** A recording created after the checkpoint lands once, a second run lands nothing, the document is searchable, and speakers are `confirmed = false`.

## 2. CalDAV

**Now (brief 05 shipped).** `internal/sources/caldav` pulls through `internal/sources/dav` and is polled every 5 minutes by the worker. The paragraph below is the original plan. URL default `https://caldav.icloud.com`. Username and password are `ICLOUD_USERNAME` and `ICLOUD_APP_PASSWORD`. `normalize.Calendar` exists.

**Build.** Discover the principal and calendar home. Sync-collection with the stored sync-token per calendar path (`Cursor.Calendars`). Source id is the event UID. A 410 clears that token and does a full sync, which stays idempotent. The Apple username may differ from `owner@example.com`.

**Done when.** An event created in iCloud appears after one job, an unchanged second run is a no-op, and a deleted or edited event updates the same `source_id` rather than inserting a second row.

## 3. CardDAV

**Now (brief 05 shipped).** `internal/sources/carddav` pulls through `internal/sources/dav`; the vCard `REV` is the payload timestamp but `normalize.Contact` still stamps `occurred_at` with `time.Now()` (not fixed here). `normalize.Contact` maps emails and phones onto identities. `occurred_at` is `time.Now()` inside the normaliser, which is wrong for a real sync. Put a stable timestamp on the payload (the card's revision time) before this ships.

**Build.** Address-book home, sync-token per book, source id is the vCard UID.

**Done when.** A contact added on the phone is one person with email and phone handles, and a rename updates that person instead of creating another.

## 4. Vertex embeddings by default, and a backfill

**Now.** `EMBEDDER=hash` in Terraform and compose. `internal/embed/remote.go` implements Vertex and an OpenAI-compatible endpoint. Documents already have `embedding vector(768)`. Search fuses full text and cosine distance.

**Build.** Enable `aiplatform.googleapis.com`, set `embedder=vertex`, and add a one-shot job that re-embeds rows whose embedding came from the hash model (put the embedder name in `documents.metadata` first, or the backfill cannot tell them apart). Keep the column at 768.

**Done when.** A paraphrase that shares no rare keywords still ranks the right document above an unrelated one, and re-running the backfill does not rewrite rows that are already on Vertex.

## 5. WhatsApp bridge: pairing and a complete live path

**Now.** `internal/bridge` opens a SQLite session, prints a QR code, sets desktop platform and a 365-day history request (the phone still decides), lands `events.Message` before ack, and walks `events.HistorySync` the same way. Media becomes a placeholder such as `[audio]`. No send. The VM startup script is `infra/vm/startup.sh.tftpl`.

**Build.** Prove a pairing on the VM and a reconnect after `systemctl restart` without a new QR code. Persist contacts and LID mappings from whatsmeow events into `identities` (still unconfirmed until CardDAV or the owner agrees). Download media to a bucket or a bytea only if he asks. Document the one-shot history blob: a crash mid-blob can lose the tail, and the fix is to land the raw blob before parsing it.

**Done when.** A message sent to his phone while the VM is up is one `whatsapp` row. Restarting the process does not unlink the device and does not duplicate the row. Ten days offline sets `source_health` to `error`. The session file is on the data disk, checked by reading `WHATSAPP_SESSION_DIR` inside the container.

## 6. People across sources

**Now.** `linkIdentity` creates a person per new `(kind, value)`. A JID and its `SenderAlt` LID are two rows. `confirmed` is only for owner emails. `resolve_person` looks up one handle.

**Built in MS-00a (WhatsApp group sender identity).** The bridge captures the `GetPNForLID` phone JID and the address-book name at land time (`payload.WhatsApp.SenderPN`, `SenderContactName`, kept out of the content hash). `Finish` joins a sender to a contact only on an exact E.164 match (`waid.Resolve`, the CardDAV `normalisePhone`), fails closed on a LID/PN disagreement, a malformed JID, a number on two differently named cards, or a person that is not WhatsApp-only, and re-parents the WhatsApp-only person onto the contacts person (`store.joinSender`, ledger in migration 020). `context people-backfill` (dry run unless `--apply`) applies the same rules to stored rows; `context people-unmerge` and `context people-confirm` are the owner-only undo and confirm. The four read tools show a masked sender object. `Store.ClassAEligibleIdentity` is the seam for MS-02: true only for an owner-confirmed identity (the outbound-history half is MS-02's). Historical LID-only senders (rows landed before the bridge captured `GetPNForLID`) join on that LID's next message: the content-hash invariant keeps finished rows `done`, so old rows never gain `sender_pn`, and the backfill only uses a phone `SenderAlt`. A merge moves every document of the person, so the history follows. This is by design, not a defect; a one-shot bridge-side re-enrich is the alternative if the owner wants it sooner. **MS-02 requirement:** send policy must call `Store.ClassAEligibleIdentity`, never `identities.confirmed` (what `resolve_person` returns is identity-level, not class A) and never `person_id`; and a `wa:` thread token is a read handle only, never a way to find a recipient. Still not built: the evening queue tool, merging two WhatsApp-only people (LID and phone), and other-source joins (email addresses to a phone).

**Build (remaining).** The resolution order from the design report: LID-to-phone map, WhatsApp address-book name, CardDAV by phone, then push name at low confidence. Same person, many handles. Nothing is written onto a person as fact until `confirmed`. An evening queue is the unconfirmed identities, exposed as an MCP tool, not a new app.

**Done when.** A WhatsApp sender who is also an email correspondent is one `person_id` after the phone match, and a search by that person returns both sources. An unknown LID stays unconfirmed and does not inherit someone else's mail.

## 7. Heartbeat and chaser

**Now.** `changes_since` and the task fields (`chase_after`, `last_chased_at`, `chase_count`, `waiting_on_person_id`). No process reads them on a timer. The legal transitions are in `store.CanTransition`.

**Build.** A job, every 15 to 30 minutes, that reads `changes_since` and proposes or advances tasks. The model is called by the outside assistant. This repo should expose the delta and the due-chase list, and record the transition with the evidence document id. Draft the chase text. Do not send it.

**Done when.** A fixture "please allocate someone" email can be turned into a `proposed` task by a documented tool call, moved to `waiting` with a chase date, and returned by `list_tasks` `due_for_chase` once that date passes. A second reply in the thread is the evidence that moves it.

## 8. Shopping list and receipts

**Now.** Not in the schema.

**Build.** Tables for items, list lines, and purchases. Inbound path is WhatsApp messages and reactions in one configured group, landed like any other message, then a deterministic matcher. Receipt photos need a vision step outside this repo. Store the extracted lines. Start prediction as a median gap, not a trained model.

**Done when.** "yoghurt" creates a line, a thumbs-up marks it bought, and a second "yoghurt" does not create a duplicate open line. No message is sent to the group.

## 9. Claims

**Now.** A task can hold evidence JSON and a chase date. There is no claim type.

**Build.** A claim is a task plus structured fields: who owes what, channel, last contact, escalation step. Opening one searches mail for the original thread and attaches those document ids. Closing one requires a document, not a bare status flip, once you are ready to enforce that.

**Done when.** The hotel-points example can be represented, listed as due, and closed with the reply's document id. Nothing is emailed.

## 10. Outbound send, with approval

**Now.** No send tool. Keep it that way until an approval record exists.

**Build.** A `drafts` table and an MCP tool that creates a draft. A second tool sends only a draft in `approved` state, and only into a thread that already has inbound mail or messages. New contacts and anything more than a handful an hour stay blocked. WhatsApp send uses the existing session, with a read receipt and a delay, and still only after approval. The read MCP and the send MCP should be separate tokens when this exists.

**Done when.** An unapproved draft cannot be sent, an approved draft sends once, and a retry does not send twice.

## 11. Alerting on staleness

**Now.** `source_health` is updated by the runner and the bridge. The hourly `housekeeping-observe` Cloud Run job exits 1 on `error`, `degraded` or stale sources (email 30 min, calendar and contacts 15 min, WhatsApp 2 h or disconnected over 6 h, Plaud 48 h) and logs `housekeeping observe ok` otherwise; every completed run also logs the `housekeeping observe ran` heartbeat that the 3-hour absence alert watches (metric `housekeeping_observe_ran`). `not_configured` does not fail. Nobody is paged until brief 07 adds the alerts.

**Build.** A Cloud Monitoring alert on that job's failure, or a log-based alert when the bridge logs the 10-day message. Do not page on `not_configured` before he has loaded secrets.

**Done when.** Stopping the email job for longer than the threshold makes the health job fail, and he can see that without reading SQL.

## 12. WireGuard egress

**Now.** Steps 8 in `docs/SETUP.md`. The VM egresses from a Google address (an ephemeral public IP by default, or Cloud NAT with `use_cloud_nat = true`). Ingress is IAP SSH only.

**Build.** Only when he wants WhatsApp to egress from home. Keep the metadata server (`169.254.169.254`), the subnet `10.8.0.0/20`, and the Cloud SQL peering range `10.90.0.0/16` off the tunnel. Do not commit `wg0.conf`.

**Done when.** `curl -4 ifconfig.me` on the VM is the home address, the worker still reaches Cloud SQL on its private IP, and a redeploy does not drop the tunnel or the session.

## 13. Cost guardrails

**Now.** `db-f1-micro`, disk autoresize capped at 50 GB, Cloud Run max 2 and min 0, `cpu_idle` on the MCP service, zonal SQL, bridge is `e2-small`. No budget alert.

**Build.** A billing budget on the project at a level he picks (the README estimate is roughly the SQL instance plus the VM). Cap Cloud Run job parallelism. Confirm the bridge VM can be stopped without deleting the session disk.

**Done when.** A budget alert exists, and stopping the VM leaves `google_compute_disk.bridge_session` intact.

## Known gaps and risks

- IMAP stores `HIGHESTMODSEQ` but does not fetch flag-only changes. go-imap v1 has no CHANGEDSINCE. New mail is covered by UID. Flag updates are not.
- History sync is delivered once, at pairing. The handler lands messages and then returns. whatsmeow deletes the blob after that. A kill during the handler loses the remainder of that blob. Land the raw blob as its own `raw_items` row before parsing if you need that to be crash-safe.
- The bridge refuses `/tmp` itself and allows a subdirectory, so tests can use `t.TempDir()`. Production must set `WHATSAPP_SESSION_DIR` to the disk mount. A container with an empty env var already fails closed.
- Identity inserts can orphan a `people` row if two workers race. The unique violation path now rolls the new person back to a savepoint (the processor role has no DELETE since migration 006), so the orphan no longer persists. Since Option C brief 03 the worker's `processor` task is a second one whenever the Cloud Run `process` job also runs (until brief 06): stop the `process` Scheduler job at cutover.
- `Finish` and `Land` are idempotent. A changed email body resets the raw row to `pending` and re-embeds. Good. A CardDAV normaliser that stamps `time.Now()` would rewrite `occurred_at` on every process. Do not copy that.
- The MCP service is public at the Cloud Run IAM layer and private at the bearer token. Named tokens rotate without a new revision (`scripts/rotate-mcp-token.sh`). The legacy `mcp-auth-token` still works until that env var is removed. OAuth 2.1 / MCP authorization (PKCE, dynamic client registration, protected-resource metadata) is not built. Add it when an assistant requires that flow; until then each client has its own named token.
- Hash embeddings will pollute semantic ranking until the backfill in item 4 records which model wrote the vector.
- `db-f1-micro` may be refused in `europe-west2`. The variable is the escape hatch. Do not silently move the instance to another region.
- Placeholder secrets are real Secret Manager versions. `latest` becomes the real password only after `scripts/set-secret.sh`. An apply must not add a new `REPLACE_ME` version.
- Tests truncate the shared database. Do not point `TEST_DATABASE_URL` at Cloud SQL.

## Improvement ideas, not commitments

- Record the embedder name on the document so backfill is obvious.
- Land the WhatsApp history blob before expanding it.
- A `context reset-failed` command that sets `failed` rows with exhausted attempts back to `pending`.
- Cloud SQL IAM database authentication, in place of the per-role passwords, once the app uses the Go connector instead of the built-in socket. The roles and grants stay.
- Per-mailbox IMAP checkpoint is already a map. Add `Sent Messages` only after proving the iCloud name, and keep the hash independent of the folder.
- The evening review can be `list identities where confirmed = false`, ordered by count of documents. No new UI required.
