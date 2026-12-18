# ADR-0001: Run the WhatsApp Bridge On Demand So the Platform Fits the Monthly Cap

Status: superseded by ADR-0005
Date: 2026-11-22
Superseded on: 2026-11-22


Context and problem: The owner's card cap is about £20 a month (around $26 at 1.31 USD per GBP) after the Free Trial. During the trial, about $300 of credit is spent first and the card is not charged unless the account is upgraded; the credit expires after 90 days. PR #1 Terraform always creates an `e2-small` VM (`context-bridge`) in `europe-west2` with an external IP and two 10 GiB `pd-balanced` disks. Always on, that is roughly $21.82/month (machine $15.77, disks $2.40, in-use IPv4 $3.65), most of the cap before Cloud SQL. Tonight's live state (observed 01:51 Europe/London) has the VM TERMINATED with `context-bridge-session` READY and attached. The official WhatsApp Help Center says linked devices are disconnected after 30 days of inactivity, and the Android notes on the same article say linked devices log out if the primary phone is unused for 14 days. The question is: what is the bridge's steady-state posture?

Decision drivers: Cost after the trial. Catch-up after downtime. Session durability. London residency. Single-owner operability. Reversibility.

Considered options:
- Option A: Always-on `e2-small` (PR #1 default).
- Option B: Off until pairing; after pairing, on-demand windows (about 1–2 hours every 12 hours) with the session disk retained.
- Option C: Sparse catch-up (for example 1 hour every 3 days).
- Option D: `e2-micro`, always on or on demand.
- Option E: Spot or preemptible VM.
- Option F: Free-tier US region.

Supersession note: On 22 November 2026 the owner chose cost-redesign Option C (always-on small VM in London, keep Cloud SQL, ingest and process on the VM). ADR-0005 records that decision. This record is kept so the on-demand window option and its cost rationale remain recoverable.

Decision: We will take Option B. The default apply does not keep an always-on bridge. Until WhatsApp is paired, the VM stays off (tonight's state). After pairing, a schedule starts the VM for a short window at least every 12 hours and stops it afterwards; the session disk stays attached and is snapshotted (ADR-0004). Chosen because it is the cheapest option that keeps the linked device well inside the 30-day inactivity limit, gives predictable catch-up, and keeps data in London. Option A breaks the cap after the trial. Option C is acceptable only as a holiday mode. Option D is unproven with Docker and the proxy. Option E makes catch-up unpredictable. Option F breaks residency.

Consequences:
- Good: The VM line drops to about $5.60/month at 120 running hours. The session is reused without a new QR.
- Bad: WhatsApp messages can be up to about 12 hours stale. History-sync is still pairing-only, so it is not a catch-up mechanism. Missed live messages depend on WhatsApp redelivery on reconnect, which WhatsApp does not document as a guaranteed queue.
- Neutral / follow-ups: Keep the 10-day `source_health` alert as an early warning. With PR #2's Cloud NAT, a NAT IP retained all month costs about $3.65 even while the VM is off, so on-demand saves less there. Revisit if the owner raises the cap.

Confirmation: The default `terraform plan` does not leave the VM running continuously. A stop/start cycle reconnects without a QR. The first post-trial invoice's VM line is under $8.

Links: Baseline review §5.2, §6; `infra/terraform/vm.tf`; https://faq.whatsapp.com/378279804439436/; brief `01-bridge-on-demand.md`.
