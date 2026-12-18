# Personal context layer

One store for your email, WhatsApp, Plaud transcripts, calendar and contacts. Ingestion jobs land raw items in Postgres. A separate worker normalises them, links people, and embeds them. An agent reads the store through an MCP server. The agent itself is not in this repo.

A new coding agent should start at `AGENTS.md` (same file as `GEMINI.md`), then `docs/REQUIREMENTS.md`, `docs/DECISIONS.md`, and `docs/ROADMAP.md`.

The first working source is iCloud Mail over IMAP. Calendar and contacts (CalDAV and CardDAV) are polled by the worker VM every 5 minutes. Plaud is a stub. The WhatsApp bridge runs, persists its session, and lands messages, but it has to be paired on the VM before it has anything to sync.

## Architecture

```mermaid
flowchart LR
  subgraph sources [Sources]
    IMAP[iCloud Mail IMAP]
    Cal[CalDAV]
    Card[CardDAV]
    Plaud[Plaud stub]
    WA[WhatsApp whatsmeow]
  end

  subgraph london [Google Cloud europe-west2]
    Jobs[housekeeping jobs]
    MCP[MCP on Cloud Run]
    SQL[(Cloud SQL Postgres 16 + pgvector)]
    SM[Secret Manager]
  end

  VM[Bridge VM + persistent disk]
  Agent[Agent]

  IMAP --> Jobs
  Cal --> Jobs
  Card --> Jobs
  Plaud --> Jobs
  Jobs --> SQL
  WA --> VM
  VM --> SQL
  Proc --> SQL
  MCP --> SQL
  SM --> Jobs
  SM --> MCP
  SM --> VM
  Agent -->|bearer token| MCP
```

The MCP service and housekeeping jobs run on Cloud Run in London, scaling to zero. The always-on worker runs as a single systemd unit (`context-worker`) on one `e2-micro` Compute Engine VM (`context-bridge`), running WhatsApp (`whatsmeow`), IMAP/DAV sync, and the document processor in one Go binary, because a linked WhatsApp device has to stay connected and its session keys have to survive a redeploy. There is no Docker and no Auth Proxy on the VM. Cloud SQL has a private IP only. Cloud Run and the VM dial that address on port 5432 with TLS. By default the VM has an ephemeral public IPv4 and denies all ingress except IAP SSH; `use_cloud_nat = true` gives it no public IP and Cloud NAT egress. An optional WireGuard hop, documented in [docs/SETUP.md](docs/SETUP.md), can later send that VM's traffic out of the home UniFi router. It is not required for v0.

```mermaid
flowchart TD
  Pull[Connector reads its checkpoint] --> Land[Upsert raw_items by source + source_id]
  Land --> Save[Save checkpoint only after the landing succeeds]
  Save --> Claim[Processor claims pending rows]
  Claim --> Norm[Normalise, link people, embed]
  Norm --> Doc[Upsert documents and mark the raw row done]
  Claim -->|crash or error| Retry[Next run reclaims after the lease, or retries a failure]
```

## Resilience

Each source has a checkpoint in `checkpoints`. Email stores UIDVALIDITY, the last UID landed, and HIGHESTMODSEQ when the server returns it. A restart searches for UIDs above that checkpoint and fetches those messages in batches. The checkpoint moves to a UID only after that message is in `raw_items`. An empty fetch does not move it. If the process dies before the write, the next run searches from the same UID again.

Landing is an upsert on `(source, source_id)`. The same bytes are a no-op, including a row that was already processed, so a retry cannot duplicate a message or undo work that finished. A changed payload is the one case that goes back to pending.

Processing is a different step. The worker claims a row, normalises it, and marks it done in the same transaction as the document write. A crash after the claim leaves the row in `processing`. The next claim takes it back once the lease (five minutes) has expired. A normaliser error marks the row failed and the next drain tries again, up to eight attempts.

WhatsApp uses whatsmeow with synchronous acks. The bridge writes the message and returns success before the library sends the receipt. If the write fails, the handler returns failure and the receipt is not sent, so WhatsApp delivers the message again. The session database is a file on a persistent disk, not the container filesystem. If the bridge stays disconnected for ten days it records an error: a linked device is dropped after about fourteen days without the primary phone. History sync is landed message by message. The phone only sends that blob once, at pairing, and whatsmeow deletes it after the handler returns, so a crash in the middle of a blob can lose the tail of that one blob. Live messages are not in that category.

Cloud SQL has automated backups and point-in-time recovery. Migrations are versioned SQL files. Every process applies them under an advisory lock before it serves, and the deploy also runs a `migrate` job.

`source_health` records last success, last error, and staleness. `housekeeping --mode=observe` (Cloud Run job `housekeeping-observe`) exits non-zero when a source is in error or stale and logs `housekeeping observe ok` otherwise; Cloud Scheduler runs it hourly. `housekeeping --mode=retention` (job `housekeeping-retain`) runs daily as `context_retention`.

Deploys of the MCP service add a Cloud Run revision and shift traffic after the readiness check. The old revision keeps serving until the new one is ready. Jobs are not long-lived, so a deploy replaces the next run's image. The worker VM keeps its session disk across restarts; `context-update.timer` downloads new releases from Artifact Registry (`context-releases`), verifies SHA-256, updates `/opt/context/current`, and restarts `context-worker` without touching the session file.

> **GitHub Actions workflows:** Template workflows live in `github-workflows/` (`ci.yml`, `deploy.yml`) because GitHub ignores nested `.github/workflows/` directories inside monorepos. If you extract `modules/context-layer/` into your own standalone repository, copy `github-workflows/*.yml` to `.github/workflows/` at the root of that repo.

## Layout

| Path | What it is |
| --- | --- |
| `cmd/context` | One binary: `migrate`, `mcp`, `ingest`, `process`, `bridge`, `worker`, `pair`, `devimap`, `health` |
| `migrations` | Schema, applied in order |
| `internal/ingest` | Checkpoint, idempotent landing, claim and retry |
| `internal/sources/imap` | Working IMAP connector |
| `internal/sources/plaud` | Stub with the checkpoint shape and a normaliser |
| `internal/sources/dav`, `caldav`, `carddav` | Read-only DAV client, sync-token or ctag/etag delta, tombstones; iCalendar and vCard parsers |
| `internal/bridge` | whatsmeow session on disk and the landing path |
| `internal/mcp` | Search, thread, recent, tasks, health, change feed |
| `github-workflows` | Template GitHub Actions workflows (`ci.yml`, `deploy.yml`); copy to `.github/workflows/` when deploying from your own standalone repo |
| `infra/bootstrap` | State bucket and Workload Identity Federation, run once |
| `infra/terraform` | Cloud SQL, Cloud Run, Scheduler, secrets, the bridge VM |
| `docs/SETUP.md` | The owner's one-time checklist |
| `docs/RUNBOOK.md` | Worker VM runbook: pairing, releases, memory budget, egress, restore drill |

## Local stack

```bash
docker compose up --build
```

That starts Postgres with pgvector, a fixture IMAP server, a migrate step, the email ingest loop, the processor, and the MCP server on port 8080. The bearer token is `local-dev-token`.

```bash
curl -s http://127.0.0.1:8080/healthz
```

Point an MCP client at `http://127.0.0.1:8080/mcp` with `Authorization: Bearer local-dev-token`. After the first ingest loop, `search` for `loft project` returns the fixture thread. Compose runs ingest, process, and MCP as separate database roles. The migrate step still uses the local superuser so it can apply grants.

To run the same flow against iCloud from the host, put the app-specific password in the environment (see `.env.example`) and run `context ingest --source email --once` then `context process --once`. Nothing in the repo contains a secret.

Tests need the compose Postgres:

```bash
docker compose up -d postgres
export TEST_DATABASE_URL=postgres://context:context@127.0.0.1:5432/context?sslmode=disable
go test -p 1 ./...
```

The tests cover idempotent landing, a connector crash that must resume from the checkpoint, a failed normaliser that is retried, and a claimed row whose worker dies and is reclaimed after the lease. They also pull the fixture mailbox through the real IMAP client and search it through the MCP server.

## Embeddings

`EMBEDDER=hash` is the default. It hashes tokens into the same 768-dimensional space the column uses, so hybrid search runs without a model. It is lexical, not semantic. Set `EMBEDDER=vertex` (and `VERTEX_PROJECT`) for `gemini-embedding-001` at 768 dimensions, or `EMBEDDER=openai` for any compatible `/embeddings` endpoint. The Terraform variable `embedder` defaults to `hash` so the first deploy does not need the Vertex API.

## Tasks

States are `proposed`, `accepted`, `waiting`, `done` and `cancelled`. `proposed` can become `accepted` or `cancelled`. `accepted` can become `waiting`, `done` or `cancelled`. `waiting` can go back to `accepted`, or on to `done` or `cancelled`. `done` and `cancelled` stay where they are. Moving to `waiting` sets a chase date, three days out when the caller does not pass one. `list_tasks` with `due_for_chase` returns waiting tasks whose chase date has passed and which have not been chased since. `update_task` with `record_chase` stamps that chase.

## Cost

Cloud SQL is `db-f1-micro` with a 10 GB SSD, zonal, backups on. That is the small tier from the design report, on the order of $10–15 a month in London. Cloud Run stays at zero instances between calls and should sit inside the free tier at this volume. The worker VM is an always-on `e2-micro` with a 10 GB `pd-standard` boot disk and a 10 GB `pd-standard` session disk (ADR-0005). Cloud NAT, about a pound a month plus data, is created only with `use_cloud_nat = true`. Direct VPC egress has no connector charge. A hash embedder costs nothing. Vertex embeddings at personal volume are well under a dollar.

## What is not in v0

- Plaud OAuth against `https://mcp.plaud.ai/mcp`. The checkpoint (`last_file_id`, `last_time`) and the transcript normaliser are in place.
- Unsupervised sending of WhatsApp or email. Outbound sending is disabled by default (`outbox.control` rows are `disabled`) and requires explicit per-message owner approval before dispatch.
- An iPhone backup import for WhatsApp history older than what the phone sends at pairing.
- WireGuard. The steps are in the setup guide and nothing in Terraform requires them.
