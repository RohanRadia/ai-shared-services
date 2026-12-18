# Module 2: Optional Email Long-Term Storage (IMAP)

This guide adds **IMAP email ingestion and long-term searchable storage** to an existing **context-layer** deployment (see [MODULE_WHATSAPP.md](MODULE_WHATSAPP.md) for the base GCP + Cloud SQL + worker setup).

---

## Do You Need This Module?

> **Gmail and Outlook users can skip this module.**
> If your primary mailbox is Gmail or Microsoft Outlook/365, use **Grok Bot's built-in Gmail or Outlook connector** instead of running a separate IMAP mirror. You get native OAuth, instant push/search, and zero extra infrastructure to maintain.

**When IMAP long-term storage *is* useful:**
- **iCloud Mail** (or Fastmail / self-hosted / custom IMAP providers) where no native OAuth connector is available.
- **Multi-year searchable archives**: keeping years of mail normalised in your own Postgres + pgvector database alongside WhatsApp messages so your AI assistant can search across channels and people in one query.
- **Offline / deterministic retention**: retaining immutable `raw_items` + `documents` with full auditability and custom retention policies.

---

## 1. Prerequisites

- Base context-layer deployment running on GCP ([MODULE_WHATSAPP.md](MODULE_WHATSAPP.md)).
- An IMAP-accessible mailbox and an **app-specific password** (recommended; never use your primary account password):
  - **iCloud Mail:** generate an app-specific password at `account.apple.com` (default host `imap.mail.me.com`, port `993`).
  - **Other IMAP providers:** by default `infra/terraform/network.tf` restricts worker egress on port `993` to Apple iCloud IPs (`17.0.0.0/8`) and `context-worker.service` connects to `imap.mail.me.com:993`. To use another IMAP provider (such as Fastmail or a custom server), add a systemd drop-in on `context-bridge` setting `IMAP_HOST` and `IMAP_PORT`, **and** add your provider's destination CIDR/port to the egress firewall rules in `infra/terraform/network.tf`.

---

## 2. Store IMAP Credentials in Secret Manager

Terraform creates the secret containers (`icloud-username` and `icloud-app-password`) seeded with `REPLACE_ME` placeholders. Add real secret versions directly in GCP Secret Manager so credentials never enter git or Terraform state:

```bash
printf '%s' 'owner@example.com' | gcloud secrets versions add icloud-username \
  --project=example-gcp-project \
  --data-file=-

printf '%s' '<your-app-specific-password>' | gcloud secrets versions add icloud-app-password \
  --project=example-gcp-project \
  --data-file=-
```

The `context-bridge` worker VM service account already has least-privilege `secretAccessor` on these two secrets and fetches them into memory at startup.

---

## 3. Configure Terraform Variables

Update `infra/terraform/terraform.tfvars` to match your email address and desired mailboxes:

```hcl
# Your own email address(es), comma-separated, used to distinguish sent vs received mail:
owner_emails         = "owner@example.com"
alert_email_critical = "owner@example.com"

# Mailboxes to ingest (comma-separated). Default is "INBOX".
# Use "INBOX,Sent" to include sent mail for thread/reply tracking.
imap_mailboxes       = "INBOX,Sent"

# Optional: enable iCloud CalDAV (calendar) and CardDAV (contacts) polling:
dav_enabled          = false
```

Apply the updated plan (using `scripts/check-plan-safety.sh` as shown in [MODULE_WHATSAPP.md](MODULE_WHATSAPP.md)), then restart the worker unit so it loads the new secrets and metadata:

```bash
gcloud compute ssh context-bridge \
  --project=example-gcp-project \
  --zone=europe-west2-a \
  --tunnel-through-iap \
  --command="sudo systemctl restart context-worker"
```

---

## 4. Optional: Outbound Email Drafts & Approval Notices

By default, Module 2 is **strictly read-only**. Outbound SMTP egress (port 587), `mail_dispatch_enabled`, and the database `outbox.control` kill switch are all disabled.

If you later choose to enable email drafting/sending (always gated by per-message owner approval):
1. Set `send_from_address = "owner@example.com"` in `terraform.tfvars` (and optionally pin `OWNER_SEND_FROM_EMAIL=owner@example.com` in the worker environment).
2. If enabling Option R post-send email notices, set `NOTICE_TO_EMAIL` (matching `approval_notice_to` in Terraform) and populate `approval-notice-smtp-password` in Secret Manager.
3. Follow the gated enablement checklist in [docs/RUNBOOK.md](docs/RUNBOOK.md).

---

## 5. Verify Email Ingestion

1. **Check worker logs** on `context-bridge`:
   ```bash
   gcloud compute ssh context-bridge \
     --project=example-gcp-project \
     --zone=europe-west2-a \
     --tunnel-through-iap \
     --command="sudo journalctl -u context-worker -n 50 --no-pager"
   ```
   Look for IMAP pull / IDLE log lines reporting `landed=...` with zero authentication errors.

2. **Query via MCP**:
   Run a `search` tool call through your AI assistant (filtering by `source: "email"` or searching a known subject line) and verify recent messages appear.

3. **Checkpoint safety**:
   IMAP advances its UID checkpoint only after `raw_items` is durably written, and content-hashing deduplicates messages across folders or `UIDVALIDITY` resets. If a mailbox ever needs a full re-scan, run `context ingest --source email --once --reset-checkpoint` (see [docs/RUNBOOK.md](docs/RUNBOOK.md)).
