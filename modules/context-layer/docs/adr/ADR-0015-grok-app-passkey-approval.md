# ADR-0015: Owner Approval in the Grok App via a Passkey-Bound Layer Page

Status: **proposed.** Architect recommendation, aligned with Security Reviewer SA-RPT-45 including addendum r2 (GO in principle, with conditions, 07:55 and 08:00 Europe/London, 30 November 2026) and with Security Reviewer ctx59-r1 / SA-RPT-46 (review <review-id>, 08:17 Europe/London, 30 November 2026): **GO to merge** this docs record as the Option P design, **GO-with-conditions** to start the inert build (M1–M8 now in this ADR and in MS-10 AC14–AC22). Option P is the default. Architect does not merge the PR in this commit. Architect verified the owner's choice of P by reading the primary bot's transcript (primary bot chat, 30 November 2026): he typed the 07:58 Europe/London words quoted in v2.4, and he answered the primary bot's question card "Is a tap plus a Face ID sheet OK for approving sends?" with "Yes, build P" at about 07:59 Europe/London. `verified_by`: the owner, primary bot chat, 30 Nov 2026, verified by Architect reading the transcript. The sentence primary bot relayed at 07:59 — "Yes, P is fine: one tap on the Grok card then Face ID in the sheet. Build P." — is the primary bot's wording of that card answer, not the owner's typed words. the owner's condition is Face ID inside the Grok app, so the AC9 WebAuthn-in-sheet spike is a gate. primary bot relayed at 08:12 Europe/London (not verified; source primary bot): "No then just skill the approval, stick with the card only." There is no Safari fallback. If AC9 fails, the fallback is Option R (card tap only). This is **not a go-live approval**.
Date: 2026-11-30
Deciders: Architect (proposed). Security Reviewer SA-RPT-45 conditions accepted into this record. the owner's Option P choice is verified as above. Option R is the fallback after AC9 failed to meet the in-app sheet condition; the owner's R risk acceptance and CardDAV residual acceptance are recorded below. This is still not a go-live approval: the R flag and the class A gate stay off.

## Context and problem

the owner asked, at 07:51 Europe/London on 30 November 2026 (relayed via primary bot, not verified by Architect), to approve outbound messages from the Grok Bot app, and not to have to go into WhatsApp. D1 and Security Reviewer F01 remain "no bot approves."

The send worker cannot see a Grok card tap. All bots share one box, files, and the owner's logged-in gcloud/browser (SA-RPT-45). An agent-written "approved" row is an agent's say-so; a prompt-injected or confused bot could forge it. That is residual **R61-F1** in its strongest form (Security Reviewer 61-r1 / SA-RPT-43, review <review-id>: a compromised worker can invent a YES; compromise of the worker is compromise of approval). A Google IAP or OIDC check is not sufficient evidence, because a bot on the box can use the same session. A passkey assertion is something a bot cannot complete. A card tap delivered by an agent is something a bot can forge.

WhatsApp self-chat approval (MS-05) is the current path for class B and above, and an alternative for class A. the owner does not want to use it. The existing `ctx-approve` CLI remains a human-run class-A path.

ADR-0014 is **not** this decision. It is reserved for the WhatsApp media bucket (a Proposed, not-built copy already exists in the layer repo), so the two repositories do not assign the same number to different decisions.

## Decision drivers

Integrity of approval (D1 / F01); the owner's request to stay in the Grok app, with Face ID inside that app; proportionality for a single-owner system inside a ~£20/month cap; region `europe-west2`; managed and boring hosting; reversible and inert-by-default build; Security Reviewer SA-RPT-45 conditions, including r2.

## Considered options

- **P (chosen as the default).** A Grok card links to a layer-served page that renders the stored draft in full. the owner approves with a WebAuthn/passkey assertion (Face ID) in the Grok in-app sheet, over a server challenge bound to the draft hash, a single-use nonce, and an expiry of at most 15 minutes.
- **R (conditional fallback, only if AC9 fails).** A card tap alone as the evidence, with the compensating controls and enablement bar in the Decision. It is not a rejected alternative. It is not a page in Safari or the system browser. It stays inert until the owner's own-words risk acceptance is recorded with `verified_by`.

## Decision

We will build **Option P** as the default owner approval channel for outbound drafts, and we will disable WhatsApp self-chat approval by configuration (code retained, with a test that it cannot create an approval).

A request is bound to the SHA-256 of the canonical draft (channel, exact recipient handle(s), body, attachments, draft id). The page shows that draft in full, recipients included, with no truncation; the hash covers exactly what is shown. The server issues a single-use nonce of at least 128 bits; approve is one-shot; the nonce is consumed atomically at claim; the request expires in at most 15 minutes. Class-A eligibility and the class-A gate are re-checked at create, approve and claim. Only the approval service can insert approval rows, and only after it verifies the passkey assertion. Worker and bot roles are `SELECT` only. Request, approve, consume and send are audited on the existing hash chain, in the same transaction as the state change, with the approver credential id and evidence type `P`. There are no batch or standing approvals. The path is inert by default and CI-gated.

The page is a small Cloud Run service in `europe-west2`, request-based billing, minimum instances 0, using the existing Direct VPC egress to Cloud SQL, with Cloud Run TLS. It holds no send credential and is not hosted on the bridge VM. It uses a dedicated least-privilege service account (no `secretAccessor` on SMTP/IMAP/dispatcher secrets). The WebAuthn RP ID and an allow-list of exact origins are loaded from server-side config / Secret Manager, never from the request `Host` header; a hostname change requires re-enrolment, so a stable custom domain, if used, should be in place before enablement. Enrolment and every assertion set `userVerification: "required"`. Attestation `none` is acceptable. `signCount` is recorded per credential: 0 is accepted; a non-zero value that does not strictly increase is fail-closed, with an alert. The page HTML-escapes every field, sends a tight CSP, approves only via POST, and checks `Origin` against the pinned origin (and a CSRF token if any cookie session exists). GET only renders the draft and, if needed, issues a challenge. Unauthenticated GET of a valid request requires a high-entropy unguessable URL token, the 15-minute expiry, and TLS. IAP / Google login, if used at enablement (a later C3 plan so the phone can reach the page), is optional confidentiality and is not approval evidence.

Only a passkey the owner enrols himself is used. The enrolment CLI has the same bar as `outbox-control enable` / `ctx-approve`: a real TTY, a typed challenge, and it must not run on a machine that agents drive. The enrolment URL is opened on the owner's phone, not in a box browser; a short TTY-only code typed on the phone page binds the first key (SA-RPT-46 M5, critical). IAP cannot bootstrap the first key. Subsequent keys after the same-sitting backup also require an assertion of an already-enrolled passkey. A lost passkey is revoked and replaced the same way. `ctx-approve` remains the class-A fallback; it is TTY-only and **must not live on the agent box**. Class B+ cannot be approved until re-enrolment. Whether the Grok in-app sheet can complete WebAuthn is a required spike (AC9) and a **gate** on enabling P, because the owner's condition is Face ID inside the Grok app. The spike uses a throwaway origin only, enrols no production keys, and revokes throwaway keys afterwards. There is no Safari fallback. The approval-service role cannot create or edit drafts, claim, or send.

**Option R** is designed as the fallback if AC9 fails. P and R ship in one approval service, behind a config flag. Shared controls (hash, nonce, expiry, writer isolation, audit, self-chat off, kill switch, class/gate re-check) are the same. R-specific compensating controls, all mandatory: class A only; at most five sends a day (Europe/London); a hold of at least two minutes with cancel; a post-send email notice to the owner on a channel bots cannot suppress (his Gmail); the full draft on the card, no truncation, hash covering exactly what is shown. Evidence type `R`, auth method `card_tap`. The R flag stays off.

Enabling R required AC9 to have failed (it did: the test page opened in Safari, not in an in-app sheet), Security Reviewer review, the usual gates, and the owner's own-words acceptance of this exact sentence, recorded below with `verified_by`:

> I accept that with tap-only approval, one of my bots, through a fault or an instruction planted in something it read, could approve and send a message as me to a confirmed contact, within 5 a day, a 2-minute cancel hold and an email to me after every send.

The 07:58 "Else R tap card" clause and the 08:12 primary bot-relayed "No then just skill the approval, stick with the card only" were a preference, not that acceptance. The acceptance itself is the 11:40 Europe/London reply recorded in the section below. Cold marketing and batch approval are out of scope. **Hard rule:** "inherent prerequisite" never replaces the per-message tap; every outbound message needs its own card tap, bound to its hash. The R flag stays off until a later reviewed deploy.

Chosen because a passkey assertion is something no bot on the shared box can produce, it meets the verified "Face ID in the grok app" / "Yes, build P" choice without WhatsApp, and the run cost at min 0 fits the monthly cap (see v2.4 §4). R exists only so a failed sheet spike has a designed, limited, still-inert fallback rather than a system-browser path the owner has (via an unverified primary bot relay) declined.

## Consequences

- Good: under P, approval evidence is server-verifiable; D1/F01 hold; the owner stays in the Grok app; self-chat and R61-F2 go away; cost is request-based and scale-to-zero; the change is reversible (flag the new path off; self-chat stays in tree, still off until explicitly re-enabled and re-reviewed). A single service can ship P or R without a second design later if AC9 fails.
- Bad: the owner must enrol a passkey for P; a new public endpoint and a credential store exist and need review; WebAuthn inside the Grok sheet is unverified until the spike, and if it fails P cannot be enabled; under R, a bot can still forge a tap, which is a residual the owner accepted in the required words at 11:40 Europe/London on 30 November 2026 (recorded below); AC9 failed the in-app sheet condition, so P in the Grok sheet is not the path; a compromised approval service (as opposed to a bot role) could still write an approval — that service's role and network exposure are the new trust boundary, flagged for Security Reviewer.
- Neutral / follow-ups: Security Reviewer ctx59-r1 / SA-RPT-46 is GO to merge the docs record and GO-with-conditions to start the inert build (M1–M8 now in the ACs). The WebAuthn-in-sheet spike was the gate before P enablement; AC9 failed the in-app sheet condition, so the path is Option R. the owner's R risk acceptance and CardDAV residual acceptance are recorded below; they do not enable the R flag or open the class-A gate; `ctx-approve` is unchanged and must not live on the agent box; layer ADR numbering keeps 0014 for media. Enablement of P also needs the implementation review, the AC9 pass, and a C3 saved plan for any new public endpoint / IAM / secret.

## Confirmation

MS-10 acceptance criteria and fitness tests: self-chat cannot create an approval; bot and worker roles cannot insert approvals; the approval-service role cannot draft, claim or send; nonce reuse and expiry fail closed; a hash change after edit, or a truncated view, refuses; the challenge is bound to the draft hash and nonce; `userVerification` is required; `signCount` is checked; enrolment is owner-only, off the agent box, with a TTY code for the first key; the path is inert by default; the R flag is off; R limits (class A, five a day, hold-with-cancel, post-send notice) are tested and cannot be skipped by a bot; the AC9 spike enrolled no production keys. Security Reviewer ctx59-r1 / SA-RPT-46 reviewed the docs record; Security Reviewer MS10-AC9-r1 and MS10-R-r1 / SA-RPT-45 addendum r3 record the AC9 result and the acceptances below. An implementation review, including M1–M8 and the six R controls, is still required before enablement. Architect does not merge this PR in this commit.

## Links

- Design: `artifacts/infra/ai-context-layer-messaging-send/2026-11-30-v2.4.md`
- Task: `75-tasks/T-2026-11-30-ms-10-grok-app-approval.md`
- Security Reviewer SA-RPT-45 including r2 and addendum r3 (MS10-R-r1, 30 Nov 2026); Security Reviewer ctx59-r1 / SA-RPT-46 review <review-id>; Security Reviewer MS10-AC9-r1; Security Reviewer 61-r1 / SA-RPT-43 review <review-id> (R61-F1); Security Reviewer SA-RPT-33 (CardDAV residual)
- ADR-0013 (email CardDAV class A)

## Acceptance record (30 November 2026, Europe/London)

These records do not enable anything. The R flag, `APPROVAL_R_RISK_ACCEPTANCE_VERIFIED_BY`, the database R gate and the class A gate stay off or closed. No command in this change opens them.

**AC9.** the owner ran the throwaway test from the Grok app on iPhone (iOS 18.7). The page opened in Safari, not in an in-app sheet (`AC9 env=ios-safari`, Face ID itself succeeded). P in the Grok sheet therefore fails his condition (no Safari fallback). At 11:33 Europe/London he chose the R fallback: "We can try tap only for now". Security Reviewer MS10-AC9-r1: AC9 passed on security grounds (Safari completed UV passkey create/get); P fails only because it is not an in-app sheet.

**Option R risk acceptance (MS10-R-r1 / SA-RPT-45 addendum r3).** At 11:40 Europe/London on 30 November 2026, the owner was shown the exact SA-RPT-45 r2 sentence:

> I accept that with tap-only approval, one of my bots, through a fault or an instruction planted in something it read, could approve and send a message as me to a confirmed contact, within 5 a day, a 2-minute cancel hold and an email to me after every send.

He replied, verbatim:

> Yes that's fine, I'm not typing that out.  You will also be careful and make it a constitutional position not to do it without prior approval either at the time of sending or it was an inherent prerequisite to facilitate and action

`verified_by`: the owner, Engineering Lead chat, 11:40 Europe/London, 30 November 2026, in reply to that shown sentence. Security Reviewer MS10-R-r1 treats this as his own-words acceptance.

**Hard rule (same message).** No message is ever sent as the owner unless he approved that message at send time. "Inherent prerequisite" never replaces the per-message tap: every outbound message needs its own card tap, bound to its hash.

**CardDAV residual acceptance (class A and R sending).** At 11:42 Europe/London on 30 November 2026, the owner was shown Security Reviewer's exact sentence (SA-RPT-33 / SA-RPT-45 r3):

> I accept that any email address on one of my iCloud contact cards counts as a confirmed contact, so anyone who can edit my contacts could make that address sendable.

He replied, verbatim:

> Yes I agree

`verified_by`: the owner, Engineering Lead chat, 11:42 Europe/London, 30 November 2026, in reply to that shown sentence. The class A gate still stays closed until a later reviewed enablement.

## Addendum: the R post-send notice mailer (migration 038, built, inert)

The notice row is queued in the R claim transaction; the mailer that emails it is now built as `internal/approvalmail`, started by `approval-serve`, running as `context_approval` only and only while `APPROVAL_R_ENABLED` is on (no new flag). It reads the queue through `outbox_notice_pending` and marks a row sent through `outbox_notice_mark_sent` after the SMTP server accepted the message; 038 moves EXECUTE on both from `context_dispatcher` to `context_approval`. The recipient is `APPROVAL_NOTICE_TO` (the owner's own address, never from a draft, never logged). The body has the channel, the 8-hex hash prefix and sent / not sent, nothing else. A stable `Message-ID` per notice keeps a re-send after a crash the same message. Failures retry with backoff, log `approval.notice.send_failed` and leave the row queued. The notice cannot be suppressed by a bot: no bot role can read, mark, update or delete it, and while any notice is queued `outbox_claim` returns `notice_unsent` for the next R row (the draft keeps waiting; nothing is claimed, consumed or cancelled; P is unaffected). This is a notice to the owner, not a send as the owner, and it never replaces the per-message tap. No SMTP secret is granted to the approval service account in this change, so enabling R still needs a reviewed credential path; until then the mailer fails closed.

## Addendum: notice hardening (MS-10c, migration 040; Security Reviewer 70-r1)

- **Content (R-70-1).** The notice to the owner names the draft's recipient(s) (To, Cc and Bcc) and subject (email) or the handle (WhatsApp), with the channel, the 8-hex hash prefix and sent / not sent. `outbox_notice_pending` returns the target and `payload->>'subject'` only; the body, raw MIME, the draft's Message-ID and every other payload field never reach the mailer. A row whose recipient, handle or subject cannot be read is not sent (it stays queued, and `approval.notice.send_failed` carries a reason code, never an address or text). Logs never carry `APPROVAL_NOTICE_TO`, a draft recipient or a body.
- **Credential (R-70-2).** The mailer's SMTP password is the dedicated secret `approval-notice-smtp-password`: a container in Terraform with no version (the container itself is not count-gated), readable by the approval service account only (secret-level binding, count-gated with the service), mounted as `APPROVAL_NOTICE_SMTP_PASSWORD`. The shared `icloud-smtp-app-password` stays the bridge's alone. the owner adds the version by hand before R is enabled. Egress is still `PRIVATE_RANGES_ONLY`, so delivery stays blocked (fail closed) until a later reviewed egress change.
- **Audit.** `outbox_notice_mark_sent` appends a `notice_sent` event (actor `approval_service`, detail = the notice id only) in the same transaction as the mark. Round 76 (migration 044): an SMTP 250 is acceptance for submission, not delivery, so the mailer now calls `outbox_notice_mark_unconfirmed` instead (state `unconfirmed`, event `notice_unconfirmed`, detail notice id and code `smtp_accepted`); `context_approval` no longer has EXECUTE on `outbox_notice_mark_sent`. `unconfirmed` satisfies the `notice_unsent` gate as `sent` did.
- **Wiring.** The mailer starts whenever `APPROVAL_R_ENABLED` is on, even with P off; with both off no database is opened and nothing starts. Round 88: a selectable R also serves its HTTP routes (`/r/*`, `/static/*`) with P off; the P routes (`/a/*`, `/enrol*`) stay 503 without P.
- the owner's hard rule is unchanged: no message is sent as the owner without his per-message approval at send time. The notice is a note to him after the fact and never replaces the tap.

## Later amendment (Round 88 / t422u, 1 December 2026)

The 11:40 rule stands for every outbound message after the three hash-bound t422u
test-window slots. Security Reviewer (r83, 10:22 Europe/London, 1 Dec 2026) ruled those
three may be pre-approved: hash-bound, recipient-fixed, with the plain text
shown. Round 88 records the owner's instruction to send them automatically through
the flag-gated migrator hook `outbox_t422u_slot_preapprove` (migration 048).
They still take the 120 s hold, the post-send notice, the daily cap, and the
gates. A normal R card tap is required for everything after them.
