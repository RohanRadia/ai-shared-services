# ADR-0005: Run Ingest and Processing on an Always-On e2-micro in London

## Revision 2026-11-22 (Security Reviewer amendments)

Updated after SA-RPT-20261122-02. The worker runs in the locked-down systemd unit and Secret Manager credential model (SA-301, SA-302, SA-303). The public-IP conditions of SA-306 are accepted. Terraform must not set `desired_status = RUNNING` in a way that restarts a kill-switched VM (SA-314). Ingest/process Cloud Run jobs retire, but **two housekeeping Scheduler entries remain** as an independent observer and retention runner (SA-310, SA-311, SA-313). The owner **declined** a one-year E2 CUD; the on-demand total stays under £20. SA-318 (two units) remains an owner decision, not part of this ADR.

Status: accepted

**Owner amendment 2026-11-22 (budget).** GBP 20 a month is guidance, not a hard cap. The budget alerts at GBP 10, 15, 18 and 20 and is a hard stop only at GBP 35 of actual spend, net of credits. A later owner decision the same day makes £35 a real hard cap: the kill switch defaults to on (soft stop of the VM, MCP and the two schedulers; billing is never unlinked). Cloud SQL, disks, snapshots and Artifact Registry keep billing after a trip (about £12–13 a month, estimate in `docs/SETUP.md`). Where this ADR says "hard cap of £20" or "under the cap", read "guidance of £20". See `docs/runbooks/billing-disabled.md`.
Date: 2026-11-22
Context and problem: The platform must stay in `europe-west2`, keep Cloud SQL for managed backups and PITR, and fit a hard cap of £20 a month after the Free Trial, with a stretch target of £15–17. ADR-0001 chose on-demand WhatsApp windows and ADR-0003 chose 15-minute Cloud Run jobs, because an always-on `e2-small` plus frequent jobs broke the cap. The owner has now chosen cost-redesign Option C: one always-on small VM runs the WhatsApp bridge, an IMAP IDLE listener, calendar/contacts polling, and processing; MCP stays on Cloud Run; a `sync_now` tool requests an immediate delta.

Decision drivers: Post-trial cost. London residency. Managed Cloud SQL backups and PITR. No data loss across restart and redeploy. Catch-up after outage. Near-instant mail and a bounded `sync_now`. Single-owner operability. Security Reviewer's go-live conditions for an ephemeral public IP and a consolidated process.

Considered options:
- Keep ADR-0001 and ADR-0003 (on-demand VM windows + 15-minute Cloud Run jobs).
- Always-on `e2-small` with Docker and the Cloud SQL Auth Proxy, as in the v0 Terraform comment.
- Always-on `e2-micro` running one Go binary under a sandboxed systemd unit, private-IP SQL, no Docker and no proxy, with two leftover housekeeping Scheduler jobs.
- Move the database off Cloud SQL, or move the VM to a US free-tier region.

Decision: We will take the always-on `e2-micro` worker in `europe-west2`, without Docker and without the Cloud SQL Auth Proxy, dialling Cloud SQL on its private IP with separate writer and processor roles and pools (SA-319). MCP remains a scale-to-zero Cloud Run service. The ingest, process, and health Cloud Run jobs are retired once the worker is healthy; **a housekeeping Cloud Run job remains**, invoked hourly (observe) and daily (retention as `context_retention`) by two Cloud Scheduler entries, inside the three-job free allowance (SA-310, SA-311). Calendar and contacts poll on the VM (every 5 minutes is acceptable). The VM sits on PR #2's dedicated VPC with Terraform deny-all ingress and IAP `tcp:22` from `35.235.240.0/20` only, an ephemeral unreserved IPv4, Shielded VM / OS Login / no project SSH keys, and no non-loopback listeners (SA-306). Credentials come from Secret Manager at runtime and stay in memory (SA-302). The binary is checksummed and delivered from CI (SA-303). Terraform ignores `desired_status` so an apply cannot restart a kill-switched VM (SA-314). This supersedes ADR-0001 and ADR-0003. Chosen because the 22 November 2026 list-price model in `2026-11-22-option-c-cost.md` shows this on-demand shape at about £19 a month, under the cap, while always-on `e2-small` is about £25 and misses it. The owner declined a committed-use discount; the stretch target of £15–17 is therefore not required of this decision.

Consequences:
- Good: WhatsApp stays linked inside the official 30-day inactivity window. Mail can use IMAP IDLE (refresh ≤ 8 minutes, time-based poison counts — SA-304, SA-305). Processing is event-driven and is not billed at the Cloud Run Jobs one-minute minimum on a tight loop. Cloud SQL backups and PITR remain. An independent housekeeping job can still see a dead VM.
- Bad: 1 GiB of RAM is tight. An OOM or a heavier embedder has no in-cap upgrade path to `e2-small`. The VM is a long-lived failure domain that holds both the WhatsApp session and the iCloud credentials (SA-318 residual). An ephemeral IPv4 is accepted on Security Reviewer's conditions. Cloud SQL keeps billing after a kill-switch trip, so the £20 cap is best-effort (SA-314).
- Neutral / follow-ups: ADR-0006 covers `sync_now`. ADR-0004 still requires session snapshots and SQL deletion protection. Memory is alerted via metrics-only Ops Agent plus a process heartbeat. Egress allowlisting (SA-307) is should-fix before pairing. Do not purchase a CUD; the owner declined it.

Confirmation: CI fitness tests assert the default machine type is `e2-micro`, no `desired_status = "RUNNING"`, startup does not format an existing session disk or write secrets, Cloud SQL stays private with deletion protection, and the only remaining Scheduler jobs are the two housekeeping entries. A memory alert and an `instance/uptime` absence alert fire before or at failure.

Links: `2026-11-22-option-c-cost.md`, `2026-11-22-option-c-redesign.md`, ADR-0001, ADR-0003, ADR-0004, ADR-0006, SA-RPT-20261122-02.
