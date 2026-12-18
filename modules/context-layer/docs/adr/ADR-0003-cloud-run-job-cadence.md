# ADR-0003: Run Ingest and Processing Every 15 Minutes to Respect the Cloud Run Jobs One-Minute Minimum

Status: superseded by ADR-0005
Date: 2026-11-22
Superseded on: 2026-11-22


Context and problem: Cloud Run jobs bill instance time with a one-minute minimum (https://cloud.google.com/run/pricing). PR #1 schedules `process` every 2 minutes and four ingest jobs every 15 minutes, plus `health` hourly, at 1 vCPU and 512 MiB each. Using the default job rates ($0.000018 per vCPU-second and $0.000002 per GiB-second, a lower bound because `europe-west2` is Tier 2), `process` alone is about 21,600 runs and $24.63 a month, and all jobs together are about $38.58 a month before the roughly $5.22 free-tier credit. Live, all scheduler jobs were PAUSED at 01:51 Europe/London, and `process` had been executing every 2 minutes until 01:48 UTC. Email is treated as stale after 2 hours (`cmd/context/commands.go`).

Decision drivers: Cost after the trial. Freshness for an interactive assistant. Catch-up after an outage. Simplicity.

Considered options:
- Option A: Keep `*/2` processing and schedule the stub sources (PR #1).
- Option B: `ingest-email` and `process` every 15 minutes, `health` hourly, and calendar, contacts, and Plaud unscheduled until implemented.
- Option C: A long-lived worker instead of jobs.
- Option D: Process inside the ingest job.

Supersession note: On 22 November 2026 the owner chose a long-lived VM worker instead of Cloud Run jobs (this record's Option C). ADR-0005 records that decision. The 15-minute cadence and the Cloud Run 1-minute minimum remain useful history; they no longer describe the target posture.

Decision: We will take Option B. That is about 6,480 executions and 388,800 vCPU-seconds a month, roughly $7.39 before free tier and $2–4 after it. Chosen because it removes the largest avoidable cost and still catches up well inside the 2-hour email threshold. Option A breaks the cap. Option C adds moving parts. Option D couples landing and processing failures that the design deliberately keeps apart.

Consequences:
- Good: Steady-state lag is up to about 30 minutes in the worst case (one ingest interval plus one process interval). Stub sources stop producing empty billed runs.
- Bad: Freshness is slower than with a 2-minute process job. A large first backfill should be run by hand.
- Neutral / follow-ups: Unpause `health` as soon as observation is wanted. Add each source's schedule in the PR that implements that source.

Confirmation: `scheduler.tf` has no `*/2`. Stub schedules are gated off by default. The first invoice's Cloud Run job line is compared with the estimate.

Links: Baseline review §5.1; `infra/terraform/scheduler.tf`; `infra/terraform/versions.tf`; brief `02-job-cadence.md`.
