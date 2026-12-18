# Module 1: WhatsApp Connector (WhatsApp-Only Deployment)

This guide deploys **context-layer** on your own Google Cloud project as a standalone **WhatsApp connector** backed by Cloud SQL (Postgres 16 + pgvector), an always-on `e2-micro` worker VM running the `whatsmeow` bridge, and a Cloud Run MCP server for your AI assistant.

Email (IMAP) is completely optional and stays inactive when iCloud/IMAP secrets are left at their placeholder values (`REPLACE_ME`).

---

## 1. Prerequisites

- A Google Cloud project with billing enabled (e.g. `example-gcp-project`, billing account `000000-000000-000000`).
- Local tools installed: `gcloud`, `terraform` (>= 1.14), `docker`, and `go` (matching `go.mod`).
- Owner access via `gcloud auth application-default login` (for local applies), or a standalone GitHub repository for GitHub Actions + Workload Identity Federation.
  - If using GitHub Actions WIF, you will need your repo's immutable numeric `GITHUB_REPOSITORY_ID` and `GITHUB_OWNER_ID` (`gh api repos/<owner>/<repo> --jq '{repo_id: .id, owner_id: .owner.id}'`).
  - If deploying from your own standalone `context-layer` repository, copy the workflow templates from `modules/context-layer/github-workflows/` into `.github/workflows/` at your repo root (GitHub ignores nested `.github/workflows/` directories).
- A smartphone with WhatsApp installed for linked-device QR pairing.

---

## 2. Configure Terraform Variables

Copy the example variable file and fill in your own GCP project details:

```bash
cp infra/terraform/terraform.tfvars.example infra/terraform/terraform.tfvars
```

Minimal WhatsApp-only `infra/terraform/terraform.tfvars`:

```hcl
project_id           = "example-gcp-project"
region               = "europe-west2"
zone                 = "europe-west2-a"
billing_account_id   = "000000-000000-000000"

owner_emails         = "owner@example.com"
alert_email_critical = "owner@example.com"
alert_email          = "owner-alerts@example.com"

# Allow yourself to SSH over IAP to pair WhatsApp:
operator_members     = ["user:owner@example.com"]

# Enable the always-on worker VM (runs WhatsApp bridge + processor):
worker_enabled       = true

# Keep email drafting/dispatch disabled for WhatsApp-only installs:
send_from_address    = ""

# Required container image (built and pushed in Step 3.2):
container_image      = "europe-west2-docker.pkg.dev/example-gcp-project/context-layer/context:latest"

# First-run DB role bootstrap (set back to false after the initial migration completes):
migrate_bootstrap_enabled = true
```

> **Note:** `infra/terraform/terraform.tfvars` is git-ignored. Never commit project IDs, email addresses, or secrets.

---

## 3. Bootstrap and Deploy Infrastructure

1. **Bootstrap state bucket & deployer identity** (one-time per GCP project):
   ```bash
   PROJECT_ID=example-gcp-project \
   BILLING_ACCOUNT_ID=000000-000000-000000 \
   GITHUB_REPO=<your-github-user>/context-layer \
   GITHUB_REPOSITORY_ID=<numeric-repo-id> \
   GITHUB_OWNER_ID=<numeric-owner-id> \
   WIF_PROVIDER_DISABLED=false \
     bash infra/bootstrap/bootstrap.sh
   ```
   (Set `WIF_PROVIDER_DISABLED=true` if you are applying only locally and do not want GitHub Actions WIF enabled yet.)
   See `docs/SETUP.md` for full bootstrap details and GitHub repository variables (`GCP_PROJECT_ID`, `TF_STATE_BUCKET`, `GCP_WORKLOAD_IDENTITY_PROVIDER`, `GCP_DEPLOYER_SA`).

2. **Create Artifact Registry repositories, then build and push the container image**:
   Artifact Registry is managed by Terraform, so create the two repositories first with a targeted apply before pushing:
   ```bash
   cd infra/terraform
   terraform init -backend-config="bucket=example-gcp-project-context-tfstate"
   terraform apply -var-file=terraform.tfvars \
     -target=google_artifact_registry_repository.repo \
     -target=google_artifact_registry_repository.releases

   cd ../..
   gcloud auth configure-docker europe-west2-docker.pkg.dev --quiet
   IMAGE="europe-west2-docker.pkg.dev/example-gcp-project/context-layer/context:latest"
   docker build -t "${IMAGE}" .
   docker push "${IMAGE}"
   ```

3. **Plan, safety-check, and apply core infrastructure & Cloud Run MCP**:
   ```bash
   cd infra/terraform
   terraform plan -var-file=terraform.tfvars -out=plan.tfplan
   terraform show -json plan.tfplan > plan.json
   PLAN_SAFETY_PROJECT=example-gcp-project \
   PLAN_SAFETY_OWNER=user:owner@example.com \
     ../../scripts/check-plan-safety.sh plan.json
   ../../scripts/check-scheduler-plan.sh plan.json
   terraform apply plan.tfplan
   ```

4. **Run initial database migrations, then disable bootstrap privilege**:
   ```bash
   gcloud run jobs execute migrate \
     --project=example-gcp-project \
     --region=europe-west2 \
     --wait
   ```
   Once `migrate` succeeds (which runs `002_roles.sql` using `DATABASE_URL_BOOTSTRAP`), change `migrate_bootstrap_enabled = false` in `infra/terraform/terraform.tfvars` and run another `terraform plan` + safety checks + `terraform apply` so the migrator drops superuser access.

5. **Build, upload, and activate the initial worker binary release**:
   The worker VM does not ship with a pre-installed binary; `context-update.timer` downloads the signed/hashed release named in VM metadata `context-release` into `/opt/context/current/context`.
   ```bash
   cd ../..  # modules/context-layer root
   RELEASE_VERSION="$(date -u +%Y%m%d)-$(git rev-parse --short=7 HEAD)"
   BIN="context-${RELEASE_VERSION}-linux-amd64"
   TMPDIR="$(mktemp -d)"
   CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
     -ldflags="-s -w -X main.version=${RELEASE_VERSION}" \
     -o "${TMPDIR}/${BIN}" ./cmd/context
   RELEASE_SHA="$(sha256sum "${TMPDIR}/${BIN}" | awk '{print $1}')"
   printf '%s  %s\n' "${RELEASE_SHA}" "${BIN}" > "${TMPDIR}/${BIN}.sha256"

   gcloud artifacts generic upload \
     --project=example-gcp-project \
     --location=europe-west2 \
     --repository=context-releases \
     --package=context \
     --version="${RELEASE_VERSION}" \
     --source-directory="${TMPDIR}" \
     --quiet
   rm -rf "${TMPDIR}"

   gcloud compute instances add-metadata context-bridge \
     --project=example-gcp-project \
     --zone=europe-west2-a \
     --metadata="context-release=version=${RELEASE_VERSION} sha256=${RELEASE_SHA}"
   ```
   Wait ~1–2 minutes for `context-update.timer` on the VM to download, verify the SHA-256, and install `/opt/context/current/context`.

Leave the `icloud-username` and `icloud-app-password` secrets at their seeded `REPLACE_ME` placeholder values. The worker treats `REPLACE_ME` as `not_configured` and runs WhatsApp + the document processor without attempting IMAP.

---

## 4. Pair WhatsApp as a Linked Device

The WhatsApp session lives on the dedicated persistent disk (`context-bridge-session`) mounted at `/var/lib/context-bridge` (owned by `context-worker`, mode `0700`). It survives VM restarts and binary upgrades.

1. **Temporarily grant `roles/compute.osAdminLogin` for `sudo`**:
   `operator_members` grants `roles/compute.osLogin` (which has no `sudo`). Grant yourself temporary `osAdminLogin` on the instance for the duration of pairing and remove it immediately afterwards:
   ```bash
   gcloud compute instances add-iam-policy-binding context-bridge \
     --project=example-gcp-project \
     --zone=europe-west2-a \
     --member="user:owner@example.com" \
     --role="roles/compute.osAdminLogin"
   ```

2. **SSH into the worker VM over IAP** (no public SSH port is exposed):
   ```bash
   gcloud compute ssh context-bridge \
     --project=example-gcp-project \
     --zone=europe-west2-a \
     --tunnel-through-iap
   ```

3. **Verify the worker release is installed**, stop `context-worker` briefly, and run the interactive pairing helper as `context-worker` with `--tty` (required to print the QR code to your terminal):
   ```bash
   ls -l /opt/context/current/context
   sudo systemctl stop context-worker
   sudo -u context-worker /opt/context/current/context pair --tty
   ```

4. Open **WhatsApp → Linked Devices → Link a Device** on your phone and scan the ASCII QR code printed in your terminal. Wait for confirmation that the session saved cleanly (by default `context pair` stays up for ~10 minutes after pairing to land the initial history sync, then exits `0`).

5. **Start the worker again and watch the bridge connect**:
   ```bash
   sudo systemctl start context-worker
   sudo journalctl -u context-worker -n 50 --no-pager
   ```

6. **Revoke the temporary `roles/compute.osAdminLogin` binding** (from your local shell):
   ```bash
   gcloud compute instances remove-iam-policy-binding context-bridge \
     --project=example-gcp-project \
     --zone=europe-west2-a \
     --member="user:owner@example.com" \
     --role="roles/compute.osAdminLogin"
   ```

Messages land into `raw_items` before `whatsmeow` sends receipts (land-before-ack), and the processor normalises and indexes them into `documents` automatically.

---

## 5. Wire Up MCP to Your AI Assistant

1. **Retrieve your Cloud Run MCP URL**:
   ```bash
   gcloud run services describe context-mcp \
     --project=example-gcp-project \
     --region=europe-west2 \
     --format='value(status.url)'
   ```

2. **Mint a scoped bearer token** (stored as SHA-256 hashes in Secret Manager `mcp-auth-tokens`, reloaded automatically within ~1 minute without redeploying):
   ```bash
   GCP_PROJECT_ID=example-gcp-project \
     ./scripts/rotate-mcp-token.sh add assistant-ro 2027-01-01T00:00:00Z \
       --token-file ~/.mcp-token-read \
       --tools search,get_thread,list_recent,get_document,resolve_person,changes_since,sent_check,source_health,sync_now \
       --sync-sources icloud_mail,icloud_calendar,icloud_contacts
   ```
   - `rotate-mcp-token.sh` **never** prints the plaintext token to stdout; it writes it exclusively to `--token-file` (mode `0600`, refusing to overwrite an existing file).
   - You can pass either `--tools ...` (with optional `--sync-sources ...`) or `--template <grokbot-box|claude-code|box-reconcile|grokbot-drafter|primary-bot-drafter|owner-audit>`. (The optional expiry argument must be RFC3339, e.g. `2027-01-01T00:00:00Z`.)
   - Note: `approve_with_owner_words` / `context-send` requires the literal token name and template `primary-bot-drafter`.
   - Point your MCP client or scripts at `~/.mcp-token-read` (or copy it safely from that file into your assistant's secret store without echoing it into logs or chat transcripts).
   - Once your named token is verified, revoke the seeded `primary` entry:
     ```bash
     GCP_PROJECT_ID=example-gcp-project ./scripts/rotate-mcp-token.sh revoke primary
     ```

3. **Configure your MCP client**:
   - **Endpoint:** `https://<your-context-mcp-url>/mcp`
   - **Transport:** Streamable HTTP
   - **Header:** `Authorization: Bearer <token-from-token-file>`

By default, outbound sending is disabled (`outbox.control` rows are `disabled`, `whatsapp_dispatch_enabled = false`). Even if you later enable outbound drafting, every outbound message requires explicit per-message owner approval before dispatch.

---

## 6. Verify Health

1. **Cloud Run MCP readiness** (unauthenticated `/readyz` checks DB connectivity; `/mcp` requires bearer auth):
   ```bash
   curl -fsS "https://<your-context-mcp-url>/readyz"
   ```

2. **Worker VM service & logs** (the worker runs no HTTP health listener by default; check systemd status and recent logs from inside `context-bridge` over IAP SSH):
   ```bash
   systemctl is-active context-worker
   sudo journalctl -u context-worker -n 50 --no-pager
   ```
   *(If you only need read-only log verification without `osAdminLogin`, check Cloud Logging or run `gcloud run jobs execute housekeeping-observe --project=example-gcp-project --region=europe-west2 --wait`.)*

3. **End-to-end search check**:
   Send a test message to yourself or an active chat on WhatsApp, wait a few seconds for the processor (`LISTEN context_landed`), and query the `source_health` and `search` MCP tools from your AI assistant. You should see the normalised WhatsApp message with `source: "whatsapp"`.

For deeper operational procedures (binary updates, rollbacks, backup/restore drills, and spend-cap kill switch), see [docs/RUNBOOK.md](docs/RUNBOOK.md).
