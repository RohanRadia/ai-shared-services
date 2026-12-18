# ADR-0004: Snapshot the WhatsApp Session Disk and Enable GCP-Level Deletion Protection on Cloud SQL

Status: proposed
Date: 2026-11-22

Context and problem: The WhatsApp session (`session.db`) lives on PD `context-bridge-session`. Live, that disk has no resource policy and no snapshots. Losing it means re-pairing, and WhatsApp's history-sync is sent only at pairing, so the gap since the last pairing cannot be replayed. Cloud SQL has backups and seven-day PITR, but the live instance reports `deletionProtectionEnabled: false`; Terraform's `deletion_protection` and `prevent_destroy` only protect against Terraform. The `billing-cap` function unlinks billing when the budget trips, and official Google documentation says some resources might be removed while billing is disabled. The question is what minimum durability controls sit underneath the cost cap.

Decision drivers: No data loss (HR-1). A fallback (HR-2). Catch-up (HR-3). Small cost.

Considered options:
- Option A: Rely on `prevent_destroy` and the automated SQL backups only.
- Option B: Add a daily snapshot schedule on the session PD (retain about 7), set `deletion_protection_enabled = true` on Cloud SQL, and take a scheduled SQL export to a regional GCS bucket.
- Option C: Use a regional PD for the session.

Decision: We will take Option B. Chosen because it covers both the accidental-delete case and the billing-disable case for a few cents to tens of cents a month at this data size (an estimate). Option A leaves both gaps. Option C doubles disk cost and still does not help against deletion.

Consequences:
- Good: The session can be restored without a re-link, and the SQL instance cannot be deleted from the console or API by accident.
- Bad: Snapshots and exports are personal data at rest. Security Reviewer should confirm where they live and who can read them.
- Neutral / follow-ups: Practise a restore once.

Confirmation: The plan shows a resource policy attached to `context-bridge-session` and `deletion_protection_enabled = true`. Within 48 hours of apply, at least one snapshot exists.

Links: Baseline review §6.4; brief `04-session-disk-snapshots.md`; brief `03-budget-and-stop-spend-runbook.md`.
