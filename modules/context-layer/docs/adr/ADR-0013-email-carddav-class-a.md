# ADR-0013: Email class A may be satisfied by an exact CardDAV address match

Status: proposed

Architect architecture ruling of 2026-11-29 with Security Reviewer conditions C-1 to C-5 accepted (Security Reviewer 53-r1 / SA-RPT-30, COMMENT review 6100763178 on layer PR #53, 00:44 Europe/London, 29 Nov 2026, against head `7f3993e`). **It is not accepted: the owner has not approved it.** The code implements it (migration 029, `ClassAEligibleIdentity`) and the class A gate that it relies on is closed by default. The canonical copy lives in the ai-context repository; this one is here so the repository records the status.
Date: 2026-11-29
Deciders: Architect (architecture ruling). Security Reviewer agreed with conditions C-1 to C-5. the owner has not approved this.

## Context

v2 §9.1 says class A requires every recipient to be "in contacts, or [to have] received mail or chat from the owner (sent items or outbox sent) in the last 90 days", with the other class-A constraints (no Bcc, ≤ 3 recipients, Reply-To absent or equal to From). v2 C-02 / F02 says "existing contact or a prior outbound message".

v2.2 §2.1 (C-00a-1) and the MS-02 task as filed in ai-context #54 (AC6b, AC6c) narrowed only the **WhatsApp** path: eligibility is the exact JID or LID, via `owner_confirmed_at` or 90-day outbound history to that same handle; never `identities.confirmed`, a person, or a merge. Those two AC lines therefore list only two routes and say nothing about email.

Engineering Lead's layer PR #53 implements, for **email only**, a CardDAV exact-address match (`ClassAEmailInContacts`). The Sent-folder half of AC6c depends on D8; until Sent mail is ingested, email outbound history is the 30 days of outbox `sent` rows, so without a contacts route Phase 1 email class A would be nearly empty. Architect 53-r1 (review 6100744909) confirmed the route conditionally as already within v2 §9.1. Security Reviewer 53-r1 / SA-RPT-30 confirmed it with conditions, and asked Architect to record it explicitly as a v2 §9.1 clarification.

## Decision

This is a **clarification of v2 §9.1**, not a new class and not a change to the v2.2 class-A rules. The routes are:

> email: exact-address match on a CardDAV card, or outbound to that address within 90 days; WhatsApp: owner-confirmed same JID/LID, or outbound to that same JID/LID within 90 days.

Conditions (Security Reviewer C-1 to C-5 / R53-F1 / R53-F3):

1. **C-1.** Exact canonical address only (mailcompose form: lower case, punycode domain), against live (non-tombstoned) `documents.source = 'contacts'` cards only (the owner's own address book, as the CardDAV puller lands them). No name, domain, `person_id`, merge or phone matching, and never `identities.confirmed`. The route is email only; it must not apply to `whatsapp_jid` or `whatsapp_lid`. A fit test must show that nothing other than the CardDAV puller writes `source = 'contacts'` documents. Required eligibility tests remain the five cases in MS-02 AC6d (Architect 53-r1 M2).
2. **C-2.** The other class-A rules are unchanged: at most 3 recipients, Reply-To absent or equal to From, no recipient beyond the computed set, no Bcc, gate closed by default.
3. **C-3 / R53-F3.** The approval card (`get_draft_for_approval` and `ctx-approve`) must show the approver which class-A route applied for each recipient (for example "on a contact card" versus "outbound on <date>"). Store reason codes only, never addresses.
4. **C-4 / R53-F1.** Re-check the send class and the class-A gate at approve time, so closing the gate or revoking or tombstoning a card covers existing drafts. `outbox_approve_token` must refuse with `owner_approval_required` when the `class_a` gate is closed and the draft's class is A; also re-run eligibility on the stored target before approving. This belongs in a new migration, not an edit to 028 once merged. MS-03 `outbox_claim` must repeat the gate check (and, for email class A, current eligibility). `docs/RUNBOOK.md` must state that `people-unconfirm` does not revoke the card route; removing the card does, after the next CardDAV sync. It must also tell the owner to review iCloud Contacts sharing and third-party write access before the send gate is enabled.
5. **C-5.** This ADR, the MS-02 task, and the v2.3 addendum record the clarification above.

Optional hardening, **not a condition** (Security Reviewer): require the card to have been present at least 24 hours before the draft. The first-seen time is not recorded today (`documents.occurred_at` is the card's own timestamp, which a sync can set).

Class A still only relaxes which channel may approve (owner token versus self-chat). It never sends without the human approval step.

## Why

- The design already allows it: v2 §9.1 (table row A) and the "from contacts and from mail or chat that the owner has sent" sentence. v2.2 C-00a-1 narrowed that sentence only for the WhatsApp identity, where an attacker could influence the derived link. For email the recipient is the literal address; there is no join to influence, and the card route never reads `identities`.
- Utility: email owner-confirmation is not supported, the Sent folder is not ingested until D8, and the outbox target is scrubbed after 30 days. Without the card route, Phase 1 email class A would be effectively empty.
- Residual: a card is weaker evidence of owner intent than prior outbound (shared vCard, third-party sync, imported file, role addresses). Spoofing a contact's From still sends the reply to the real contact; a mismatching Reply-To demotes to B. The draft still needs the owner to read the server-rendered preview and type the hash prefix; there is no auto-approve. The remaining risk is CardDAV integrity, bounded by C-1 to C-4.

## Alternatives

- Reject the route and wait for D8 (rejected for Phase 1 utility; v2 already names "in contacts").
- Treat a person, merge, confirmed identity, name or domain as eligible (rejected; C-1, C-00a-1, AC6b).
- Extend the CardDAV shortcut to WhatsApp numbers (rejected; C-00a-1).

## Consequences

- Layer PR #53 may keep the email CardDAV route once the AC6d–AC6f tests, the approve-time re-check, the approval-card route display, the fit test on `source = 'contacts'`, and the RUNBOOK lines land, and once its CI hard gate (gitleaks) is green. This ADR landing does not itself merge or approve #53.
- This is still not the owner's approval. He may later accept, tighten, or withdraw the ruling in his own words.

## Evidence

- Design: `artifacts/infra/ai-context-layer-messaging-send/2026-11-28-v2.md` §9.1 (table row A, and the "from contacts and from mail or chat" sentence) and C-02 / F02; `2026-11-28-v2.2.md` §2.1 (C-00a-1, WhatsApp only); this clarification: `2026-11-29-v2.3.md`.
- Task: `75-tasks/T-2026-11-28-ms-02-mcp-tools.md` AC6b, AC6c, AC6d, AC6e, AC6f; MS-03 claim-time AC; MS-09 RUNBOOK lines.
- Architect 53-r1: https://github.com/example-org/ai-context-layer/pull/53#pullrequestreview-6100744909 (head `7f3993e`, 00:37 Europe/London, 29 Nov 2026).
- Security Reviewer 53-r1 / SA-RPT-30: https://github.com/example-org/ai-context-layer/pull/53#pullrequestreview-6100763178 (head `7f3993e`, 00:44 Europe/London, 29 Nov 2026).
