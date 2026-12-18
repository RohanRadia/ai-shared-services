# Setup

From an empty Google account to the first deploy. Do the steps in order. Commands assume `gcloud` and Terraform 1.5 or newer are installed, and that `gcloud auth login` and `gcloud auth application-default login` have been run.

The GitHub repository is `<your-github-user>/ai-shared-services`. Nothing below creates a long-lived JSON key.

## 1. Create the project

1. Open https://console.cloud.google.com/projectcreate and create a project. Pick a project id, for example `owner-context`. This guide calls it `PROJECT_ID`.
2. Link a billing account: https://console.cloud.google.com/billing/linkedaccount?project=PROJECT_ID
3. Confirm the id:

```bash
gcloud projects describe PROJECT_ID --format='value(projectId)'
export PROJECT_ID=PROJECT_ID
```

## 2. Bootstrap state and Workload Identity

This creates the Terraform state bucket, the deployer service account, and the GitHub Actions identity pool. It does not create a key.

```bash
export PROJECT_ID=PROJECT_ID
export REGION=europe-west2
export GITHUB_REPO=<your-github-user>/ai-shared-services
bash infra/bootstrap/bootstrap.sh
```

The script prints a JSON object. You need these five values in the next step:

- `GCP_PROJECT_ID`
- `GCP_REGION`
- `GCP_WORKLOAD_IDENTITY_PROVIDER` (the long `projects/.../providers/github` string)
- `GCP_DEPLOYER_SA` (ends in `@PROJECT_ID.iam.gserviceaccount.com`)
- `TF_STATE_BUCKET`

Keep the `infra/bootstrap/terraform.tfstate` file somewhere private, or rely on re-running the script: the resources use fixed ids, so a second apply is a no-op. Do not commit the state file.

## 3. GitHub Actions variables

Repo → Settings → Secrets and variables → Actions → Variables. Add the five values from the bootstrap output. There are no Actions secrets. The deploy authenticates with Workload Identity Federation.

From a machine that can write to the repo:

```bash
cd /path/to/ai-context-layer
gh variable set GCP_PROJECT_ID --body "$PROJECT_ID"
gh variable set GCP_REGION --body "europe-west2"
gh variable set GCP_WORKLOAD_IDENTITY_PROVIDER --body "PASTE_THE_PROVIDER_RESOURCE_NAME"
gh variable set GCP_DEPLOYER_SA --body "context-deployer@${PROJECT_ID}.iam.gserviceaccount.com"
gh variable set TF_STATE_BUCKET --body "${PROJECT_ID}-context-tfstate"
```

## 4. First deploy

Run the Deploy workflow from the Actions tab on `main` (it is dispatch-only; a merge never deploys). The workflow builds the image, applies `infra/terraform`, and runs the `migrate` job.

Terraform creates placeholder secret versions so the jobs can start before you have an app-specific password. Email, calendar, contacts and Plaud record `not_configured` until step 5 (calendar and contacts have no Cloud Run job any more; the worker VM polls them). The database password and the MCP bearer token are generated and stored in Secret Manager. They are not printed in the workflow log.

Cloud SQL takes several minutes the first time. The workflow allows an hour. The instance is created with a private IP only, on the `context-layer` VPC. Cloud Run reaches it through Direct VPC egress on port 5432. The worker VM reaches the same private IP directly. By default the VM has an ephemeral public IPv4 for egress and the VM's Cloud NAT is not created (a separate Direct VPC NAT, `context-layer-direct-vpc`, exists only for the ALL_TRAFFIC Cloud Run egress of the approval service and the notice self-test job, with one reserved external IPv4 `context-layer-direct-vpc-nat` (`MANUAL_ONLY`) whose RFC 5321 address literal `[x.x.x.x]` is passed to both as `SMTP_EHLO`; roughly $3.60 to $5 a month at low use plus the reserved address); set `-var=use_cloud_nat=true` for no VM public IP and Cloud NAT egress (section 7).

If `db-f1-micro` is rejected in `europe-west2`, re-run apply with `-var=sql_tier=db-g1-small` (edit `scripts/deploy.sh` or the Terraform variable) and note it. That tier costs more.

If Cloud Run refuses `allUsers` on the MCP service, the project has an organisation policy blocking public invokers. This project is personal, so the policy usually does not apply. The service still checks the bearer token itself. Without `allUsers`, an agent that is not a Google identity cannot connect.

## 5. Load the iCloud app-specific password

Create the password at https://account.apple.com/account/manage (Sign-In and Security → App-Specific Passwords). Use a new one for this system. The username is the Apple Account address you sign in with, which may not be `owner@example.com`.

```bash
export PROJECT_ID=example-gcp-project
export GCP_PROJECT_ID="$PROJECT_ID"
printf '%s' 'you@example.com' | bash scripts/set-secret.sh icloud-username
printf '%s' 'the-app-specific-password' | bash scripts/set-secret.sh icloud-app-password
```

`scripts/set-secret.sh` with no stdin prompts without echoing. Adding a version does not require a redeploy. The worker re-reads the secret at start (and after a login failure); restart `context-worker` to pick up a new version.

Mail, calendar and contacts are pulled by the worker VM (IMAP IDLE, the 5-minute DAV poller, and `sync_now`); the processor runs there too. There are no ingest or process Cloud Run jobs. To pull now, call `sync_now` from the assistant.

### Reset the email checkpoint

Rarely needed: if a pull advanced the INBOX cursor without landing mail. It is a one-shot operator action on the VM; nothing scheduled ever passes `--reset-checkpoint`. Stop `context-worker` first so only one process pulls. Landing is an upsert on `(source, source_id)`, so reading the mailbox again does not duplicate rows.

```bash
sudo systemctl stop context-worker
sudo -u context-worker /opt/context/current/context ingest --source email --once --reset-checkpoint
sudo systemctl start context-worker
```

The next ingest log should include `exists`, `uidnext`, `uidvalidity`, and a `uids` count greater than 0 when the mailbox is not empty.

Plaud stays unused until its OAuth client exists. Leave the `plaud-access-token` secret as `unused`.

## 6. Point an agent at the MCP server

```bash
gcloud run services describe context-mcp --region europe-west2 --project "$PROJECT_ID" --format='value(status.url)'
# The legacy mcp-auth-token secret is off by default (RT-07). Issue a named
# token; the plaintext goes to the file, never the terminal:
#   scripts/rotate-mcp-token.sh add cursor --token-file ~/.cursor-mcp-token --tools search,get_thread,list_recent,get_document
```

The endpoint is `https://THE_URL/mcp`. Send `Authorization: Bearer THE_TOKEN` using a named token from `scripts/rotate-mcp-token.sh`. The server is stateless, which is what Cloud Run scale-to-zero needs. Tools: `search`, `get_thread`, `list_recent`, `get_document`, `resolve_person`, `list_tasks`, `create_task`, `update_task`, `source_health`, `changes_since`, `sync_now`. Each token may call only the tools in its registry entry (default deny, VL-00): see "Per-client tool scopes" below.

### `sync_now`

`sync_now` takes one argument, `source`: `icloud_mail`, `icloud_calendar` or `icloud_contacts`. It asks the worker VM to run the same delta its timer would run, and waits up to 25 seconds for the answer. The reply is one fixed line built from the result code (`ok`, `no_change`, `source_error`, `busy`, `unsupported`, `timeout`), the new-item count and the request id. On `timeout` the request is still running; check `source_health` later. WhatsApp is not a v1 source and returns `unsupported`; MCP never reconnects the bridge and never resets a checkpoint.

How it works (ADR-0006, revised): the tool inserts `(source, requester)` into `sync_requests` and polls that row once a second. It does not `LISTEN`. The worker (`sync-now` task, writer role) hears an empty-payload `NOTIFY sync_request`, or its 30-second poll, claims the row with `FOR UPDATE SKIP LOCKED` and runs the source. For mail it runs the same delta function as the IMAP IDLE task (one per-source lock, one checkpoint), not a second IMAP loop. The requester is the client name from the bearer token (`AnnotateRequest`), so it must match `^[a-z0-9_.:-]{1,64}$`; `scripts/rotate-mcp-token.sh` names that fit are fine, and a client whose name does not is refused. Limits live in the database: one open request per source (a second caller gets the same request id), 10 requests per client per 10 minutes, 60 per hour overall, and at most 2 waiting calls per MCP instance (more get `busy`). The worker runs at most one manual delta per source per 30 seconds. Migration `010_sync_requests.sql` creates the table and, if it is missing, the `context_retention` role.

### Per-client tool scopes (VL-00): deploy order

Every registry entry carries `tools` (and optionally `sync_sources`); the server refuses any tool not listed, and `sync_now` any source not listed. An entry with no `tools` key can call nothing. The legacy `MCP_AUTH_TOKEN` is deny-all: it authenticates but can call no tool, so move any client still using it to a named token first.

**Before deploying the release that adds scopes, run once:** `bash scripts/rotate-mcp-token.sh migrate-existing`. It gives every entry without a `tools` key the `existing` template (the eleven tools and the three iCloud sources) and prints only the names it changed. Skipping it locks every named client out, including the seeded `primary`, until it is run. That is fail-closed, not insecure; running it afterwards fixes it within about a minute. A fresh deploy that seeds `primary` needs the same command.

Notes and reconcile clients use `--template grokbot-box|claude-code|box-reconcile`. Those tokens expire: default 90 days, longer is refused, and the server loads an entry that breaks the rule as default-deny.

### Retire the original bearer token

Revoking the registry name `primary` does not revoke the legacy token. The same secret is still injected as `MCP_AUTH_TOKEN` until you deploy with the legacy toggle off. Do these steps in order, after mail is flowing and before WhatsApp pairing:

1. Issue a named token for each client. `add` prints the plaintext once. The secret stores a sha256 hash. An optional second argument is an RFC3339 expiry.

   ```bash
   export GCP_PROJECT_ID="$PROJECT_ID"
   bash scripts/rotate-mcp-token.sh add cursor --token-file ~/.cursor-mcp-token --tools search,get_thread,list_recent,get_document,resolve_person,list_tasks,create_task,update_task,source_health,changes_since --sync-sources icloud_mail,icloud_calendar,icloud_contacts
   bash scripts/rotate-mcp-token.sh list
   ```

   `add` needs `--template` or `--tools`: a token with no tool list can call nothing.

2. Point each client at its new token. A warm instance loads the registry within about a minute.
3. Revoke the seeded name. This does not disable the legacy env token.

   ```bash
   bash scripts/rotate-mcp-token.sh revoke primary
   ```

4. Deploy with the legacy token omitted. Pass `-var=mcp_legacy_token_enabled=false` on a saved plan. Do not use `-auto-approve`. `scripts/deploy.sh` reads `MCP_LEGACY_TOKEN_ENABLED` (default `false`) for later deploys; this step is still a inspected plan.

   ```bash
   terraform -chdir=infra/terraform plan -input=false -out=legacy-off.tfplan \
     -var="project_id=${PROJECT_ID}" \
     -var="region=${REGION}" \
     -var="container_image=${NEW_IMAGE}" \
     -var="mcp_legacy_token_enabled=false"
   terraform -chdir=infra/terraform show -json legacy-off.tfplan > infra/terraform/legacy-off.tfplan.json
   scripts/check-scheduler-plan.sh infra/terraform/legacy-off.tfplan.json
   terraform -chdir=infra/terraform apply -input=false legacy-off.tfplan
   ```

   The Cloud Run service then has no `MCP_AUTH_TOKEN` env, and `context-mcp` loses accessor on `mcp-auth-token`.
5. Disable, then destroy, every version of `mcp-auth-token`.

   ```bash
   gcloud secrets versions list mcp-auth-token --project "$PROJECT_ID" --format='value(name)'
   gcloud secrets versions disable VERSION --secret=mcp-auth-token --project "$PROJECT_ID"
   gcloud secrets versions destroy VERSION --secret=mcp-auth-token --project "$PROJECT_ID"
   ```

6. Confirm the old token gets 401 and a named token still gets a successful `search`.

`revoke` refuses to remove the last named token while `MCP_LEGACY_TOKEN_ENABLED` is `false`, unless you pass `--force`. That avoids locking every client out. With the legacy token still enabled, revoking the last name is allowed because the env token remains.

The server allows 60 requests a minute per client and 120 per source IP, on each instance (the service runs at most two). Requests larger than 1 MiB are rejected. Every tool call is an `mcp.audit` log line: client name, tool, status, result size, IP. The line does not include the arguments or the message text.

### IMAP IDLE on the worker, and `--reset-checkpoint`

The `imap-idle` goroutine runs in the sync tasks (the default single unit, or `context worker --only=sync`). It reads the iCloud login from Secret Manager into memory (`worker.ICloudCredentials`) and uses the writer role. IDLE is refreshed every 8 minutes at most (`IDLE_REFRESH` above 8m is refused). The password is sent only after implicit TLS or STARTTLS (`IMAP_TLS=false` is refused for a remote host). After a drop or a failed delta it restarts the session after 30 s, 1 m, 2 m, 4 m, 8 m, then every 15 m (jittered, reset once a session catches up), catching up from the checkpoint first; three reconnects in 10 minutes show `source_health` as `degraded`. Until the iCloud secrets are loaded it logs `imap idle not started` and waits. It never passes `--reset-checkpoint`; that stays a one-shot operator action on `context ingest`. Stop `context-worker` before running it.

## 7. The worker VM and pairing WhatsApp

The worker VM is `context-bridge` in `europe-west2-a`: an always-on `e2-micro` running one binary as one systemd unit, `context-worker` (`context worker`, user `context-worker`). There is no Docker and no Cloud SQL Auth Proxy. The IMAP and processing goroutines arrive in later briefs and register in `cmd/context/worker.go`. Procedures, the memory budget, the egress policy and the restore drill are in [RUNBOOK.md](RUNBOOK.md); this section is the setup checklist.

Network. Default (`use_cloud_nat = false`): one ephemeral public IPv4 for the VM; the only Cloud NAT is the Direct VPC NAT for ALL_TRAFFIC Cloud Run egress (the firewall still decides what may leave). Ingress is denied everywhere (explicit rule, priority 65000) except IAP SSH (`35.235.240.0/20`, port 22, tag `context-bridge`). Egress is an allow-list (Apple, Cloud SQL, Google APIs, Meta ranges for WhatsApp, Debian mirrors) with a deny-all at priority 65000. **Check the Meta, Google and Debian ranges in `variables.tf` before the first apply** (RUNBOOK, "Egress policy"): they are unverified, and a wrong list stops WhatsApp or Secret Manager from being reachable. The workers listen on nothing but loopback. The address changes if the VM is stopped and started. Set `use_cloud_nat = true` for the PR #2 posture: no VM public IP and egress through Cloud NAT, about a pound a month more. Either way Cloud SQL has no public IP. Log alerts watch the exposure: any VPC firewall-rule change, any VPC or subnetwork change, and any `accessConfig` (public IP) change to `context-bridge`. Firewall-rule and `context-bridge` control-plane changes are ERROR and email the one iCloud channel (`alert_email_critical`); VPC or subnetwork changes are WARNING and record-only (RUNBOOK, "Alert routing (BUI-24)"). The log metrics exist even with `manage_alerts = false`. The VM has Secure Boot, vTPM, integrity monitoring, OS Login and `block-project-ssh-keys` on.

Operators. Set the Terraform variable `operator_members` (for example `["user:you@example.com"]`) to allow SSH over IAP. That grants `roles/compute.osLogin`, which has no sudo. Pairing and restarting units need sudo: grant `roles/compute.osAdminLogin` on the instance by hand for the time you need it (RUNBOOK, "Pairing the phone").

Storage. The session file lives on the disk `context-bridge-session`, mounted at `/var/lib/context-bridge` (mode 0700, owned by `context-worker`), with the session under `whatsapp/`. The startup script formats that disk only when `blkid -p` finds no signature at all. Replacing the VM boot disk does not delete the session disk (`prevent_destroy` is set). A daily snapshot (03:00 UTC, 7 days, `europe-west2`, kept to its retention even if the disk is deleted) is attached by `snapshots.tf`. Snapshots hold the device keys, so nobody gets `compute.snapshots.*` day to day.

Secrets. Nothing secret is in the image, the startup script, an environment file, a unit file, the instance metadata, or on disk. Each unit reads what it needs from Secret Manager with the VM's service account when it starts, and holds it in memory: `database-url-writer` for the whatsapp unit, `database-url-processor` for the processor task (brief 03; a separate role, never the writer URL), and the iCloud login for the sync unit once brief 02 uses it. The service account can read exactly those four secrets, plus `database-url-notes` (VL-01; the secret has no version until a later step). The writer URL is checked to log in as `context_writer`; the postgres and migrator logins are refused. Role cutover needs no VM reset: the writer secret does not change. The writer role exists only after the `migrate` job has applied `002_roles.sql`; until then the WhatsApp goroutine retries with backoff and the process stays up.

Binary. The release job (Deploy workflow, dispatched by hand on `main`) builds a static binary with `-trimpath`, uploads it to the `context-releases` Artifact Registry repository, and writes its version and SHA-256 to the VM's `context-release` metadata. The VM's `context-update` timer downloads it with the VM's own identity, verifies the SHA-256 and only then switches `/opt/context/current` and restarts both units. A failed check leaves the running version in place and logs `release_verify_failed`. Nothing is pushed to the VM over SSH or from a laptop, and `scripts/deploy.sh` run elsewhere does not release. The units do not start until the first release exists. The deploy workflow's first step stops the run when the VM is stopped (a spend-cap trip) unless you dispatch it with `override_spend_cap=true`.

Existing VM. The startup script runs at boot. Terraform changes its content in the instance metadata but does not re-run it; after an apply that changes the unit or the script, run `sudo google_metadata_script_runner startup` on the VM, or reset it. The script removes leftover `context-whatsapp` / `context-sync` units, any `worker.env`, and `/usr/local/bin/context`.

To pair, and to check the units:

```bash
gcloud compute ssh context-bridge --zone europe-west2-a --tunnel-through-iap --project "$PROJECT_ID"
sudo journalctl -u context-worker -f
```

Until the phone is linked, `context-worker` logs `whatsapp_not_paired` and waits; it never prints a QR code. Pairing is a manual command, not a unit: stop the unit, run `sudo -u context-worker /opt/context/current/context pair --tty`, scan, start the unit (full steps in the RUNBOOK). The bridge asks the phone for a desktop-style history sync. The phone decides how far back that goes, and it only sends the blob at pairing, so `context pair` stays up for ten minutes after the scan to land it.

To restart a unit without losing the session:

```bash
gcloud compute ssh context-bridge --zone europe-west2-a --tunnel-through-iap --project "$PROJECT_ID" \
  --command 'sudo systemctl restart context-worker'
```

A linked device is removed by WhatsApp after about 14 days if the primary phone never comes online. The bridge writes an error into `source_health` after 10 days disconnected. The VM is meant to stay on; stopping it for a holiday is what that clock measures, not a redeploy. The workers set no health listener. For a local check, set `WORKER_HEALTH_ADDR=127.0.0.1:9090` in a systemd drop-in; non-loopback addresses are refused.

## 8. Optional: send bridge traffic out of the house

Skip this until you want a residential IP. The VM's egress is a Google address (its ephemeral public IP, or Cloud NAT when `use_cloud_nat = true`), so `curl -4 ifconfig.me` is not your home address. WhatsApp is more relaxed about a single personal session than about many cloud sessions, and the design report's preference is still a residential IP. When you want that:

1. On the UniFi gateway, create a WireGuard server and a peer for this VM. Note the gateway endpoint, the peer public key, and the allowed IPs (`0.0.0.0/0` if the VM's default route should go through home).
2. SSH to the VM and install WireGuard: `sudo apt-get update && sudo apt-get install -y wireguard`.
3. Write `/etc/wireguard/wg0.conf` with the peer config. `chmod 600` the file.
4. `sudo systemctl enable --now wg-quick@wg0`.
5. Confirm the egress address is the home connection: `curl -4 ifconfig.me`.
6. Keep Cloud SQL traffic off the tunnel. Traffic to the metadata server (`169.254.169.254`), the subnet `10.8.0.0/20`, and the Cloud SQL peering range `10.90.0.0/16` must not go through the tunnel. A typical WireGuard config with `Table = off` plus a policy rule, or AllowedIPs that exclude those ranges, is safer than a blanket default route. If the worker cannot reach Cloud SQL after the tunnel comes up, the default route is stealing that traffic: fix the routes before restarting the worker.

Do not commit `wg0.conf`. It is a credential.

## 9. Check health

The Cloud Run job `housekeeping-observe` is the independent observer. Cloud Scheduler runs it hourly (scheduler `housekeeping-observe`, `--mode=observe`, Europe/London, no overrides). It reads `source_health` with the read-only MCP database URL and exits non-zero, logging at ERROR, when a source is stale: email 30 minutes, calendar and contacts 15 minutes (three polls), Plaud 48 hours, WhatsApp without a success for 2 hours, or `disconnected`/`error` for more than 6 hours (the bridge itself errors at 10 days; WhatsApp unlinks a phone that has been offline about 14 days). A source in `error` or `degraded` also fails it. `not_configured` does not. A healthy run logs `housekeeping observe ok`; every run that completed its checks logs `housekeeping observe ran`, which the 3-hour absence alert watches (unhealthy sources still exit 1 and fire `job_failed`). It is not the only signal: brief 07 adds an uptime absence alert on the worker.

```bash
gcloud run jobs execute housekeeping-observe --region europe-west2 --project "$PROJECT_ID" --wait
```

A source shows `degraded` when the IMAP puller skipped a UID that SEARCH listed and FETCH never returned. It skips only after three confirmations at least 10 minutes apart that span at least 60 minutes (pulls inside the 10 minute gap do not count, and a later successful fetch clears the clock). `source_health.degraded_detail` lists the mailbox and UIDs, never content. The observer fails while any source is `degraded`, and a clean pull does not clear it. Look at the UIDs in the mailbox yourself. `--reset-checkpoint` (above) clears the poison list and the flag and reads the mailbox again.

### Retention and purge

Neither the observer nor MCP deletes anything. Deletion is `context purge` (one selector at a time, counts only unless `--yes`, or `--dry-run` explicitly) and `context retention` (raw items older than `RETENTION_DAYS_<SOURCE>`). Both connect as `context_retention` through `DATABASE_URL_RETENTION` and refuse any other database user. Terraform creates that user and the `database-url-retention` secret. Only the `context-housekeeping` service account reads it, and only through the `housekeeping-retain` job (`--mode=retention`), which Cloud Scheduler runs daily at 04:00 Europe/London (scheduler `housekeeping-retain`). That run applies `RETENTION_DAYS_*` (keeps everything while they are unset) and deletes finished `sync_requests` older than 30 days. `context_writer` and `context_processor` have no DELETE. See `docs/PRIVACY.md` before you set the variables.

```bash
gcloud run jobs execute housekeeping-retain --region europe-west2 --project "$PROJECT_ID" --wait
# Set retention in Terraform (no ignore_changes hides a hand edit):
#   retention_days = { email = 730 }   # terraform.tfvars, then plan and apply
```

### Scheduler budget and the brief 06 destroy list

The project has exactly two Cloud Scheduler jobs, `housekeeping-observe` and `housekeeping-retain`: two of the three free jobs per billing account (paused jobs count). Check that no other project on the billing account uses the third before adding any.

Apply brief 06 only after seven days of healthy ingest on the VM with the old ingest, process and health schedulers paused (`gcloud scheduler jobs pause ...`). Rollback before then is `gcloud scheduler jobs resume`; after apply it is a revert of the PR and an apply. `terraform plan` must destroy exactly:

- Cloud Run jobs `ingest-email`, `ingest-plaud`, `process`, `health`, `retention` (`google_cloud_run_v2_job.ingest["email"]`, `.ingest["plaud"]`, `.process[0]`, `.health[0]`, `.retention[0]`)
- Cloud Scheduler jobs `ingest-email`, `ingest-plaud`, `process`, `health`, `retention`
- Invoker bindings `scheduler_ingest["email"]`, `scheduler_ingest["plaud"]`, `scheduler_process[0]`, `scheduler_health[0]`, `scheduler_retention[0]`, and `scheduler_token_creator` on the old account
- Service accounts `context-ingest`, `context-processor`, `context-health`, `context-scheduler`, `context-retention`
- Their project bindings (`sql_client` and `registry_reader` for ingest, processor, health; `vertex` for processor; `retention_registry_reader`) and secret accessors (`health_db`, `ingest_db`, `processor_db`, `ingest_icloud_user`, `ingest_icloud_pass`, `ingest_plaud`, `retention_db`)

It creates `context-housekeeping`, jobs `housekeeping-observe` and `housekeeping-retain`, the two scheduler jobs, a `run.invoker` binding on each job, the token-creator binding, its `registry_reader["housekeeping"]` binding and its two secret accessors. No scheduler body carries `overrides`. It must not replace `google_sql_database_instance.main` or `google_compute_disk.bridge_session`. Afterwards `gcloud iam service-accounts list` shows `context-mcp`, `context-migrator`, `context-bridge`, `context-housekeeping`, `billing-cap`, `context-deployer` and any WIF deployer.

Migration `007_purge_role_hardening.sql` must have run (the `migrate` job) before the role can connect.

### Decommission and snapshots

Session disk snapshots contain the WhatsApp linked-device keys. They follow the disk (`on_source_disk_delete = APPLY_RETENTION_POLICY`), but a snapshot taken before you delete the disk still lives for its 7-day retention. When you unlink the device or retire the bridge, also delete them, and unlink the device in WhatsApp on the phone first:

```bash
gcloud compute snapshots list --project "$PROJECT_ID" --filter="sourceDisk~context-bridge-session" --format="value(name)"
gcloud compute snapshots delete SNAPSHOT_NAME --project "$PROJECT_ID"
```

Keep `compute.snapshots.*` and `compute.disks.createSnapshot` to the owner.

> PRs #3, #4 and #5 are superseded by the Option C stack (their bodies will be updated later). Do not merge them alongside it: PR #4 has its own `004_purge_grants.sql`, and ours is `007_purge_role_hardening.sql`.

## Standing apply procedure

Every `terraform apply` in this repo, by hand or from `scripts/deploy.sh`, follows the same four steps. The scheduler check refuses a plan that pauses, deletes or replaces a Cloud Scheduler job (the kill switch pauses them on purpose; a routine apply must not). Never apply an unchecked plan, never plan again between the check and the apply, and never `apply -auto-approve`.

```bash
cd infra/terraform
terraform plan -input=false -out=<file> <same -var flags as the apply>
terraform show -json <file> > <file>.json
../../scripts/check-scheduler-plan.sh <file>.json     # exit 1 = policy fail, 2 = bad input
terraform apply -input=false <file>                   # that same plan file
rm -f <file> <file>.json                              # plan files are not for git
```

`scripts/check-scheduler-plan.sh [--allow-pause-change] <plan.json>` exits 1 on any delete or replace of a `google_cloud_scheduler_job`, and on any change to `paused` in either direction. `--allow-pause-change` permits only an in-place `paused` update (a deliberate pause or resume); it never permits delete or replace. A plan file without `resource_changes` exits 2. `scripts/check-plan-safety.sh <plan.json>` runs after it on every plan (RUNBOOK, "Applying Terraform").

### Targeted apply: the `housekeeping_observe_ran` metric (PR 22a)

After merge, apply only the new log metric, so the known MCP scaling artefact on `google_cloud_run_v2_service.mcp[0]` stays out of the plan:

```bash
terraform -chdir=infra/terraform plan -input=false -out=observe-ran.tfplan \
  -target=google_logging_metric.housekeeping_observe_ran <same -var flags as the apply>
terraform -chdir=infra/terraform show -json observe-ran.tfplan > infra/terraform/observe-ran.tfplan.json
scripts/check-scheduler-plan.sh infra/terraform/observe-ran.tfplan.json
terraform -chdir=infra/terraform apply -input=false observe-ran.tfplan
```

The plan must show exactly one create (`google_logging_metric.housekeeping_observe_ran`). The absence alert policy still watches `housekeeping_observe_ok` until the next targeted apply below.

### Targeted apply: switch the absence policy to `_ran` (PR 22b)

Merge and apply this only after the step-10 image is deployed and the `housekeeping_observe_ran` metric shows hourly data points. Target the alert policy only, so the MCP scaling artefact stays out:

```bash
terraform -chdir=infra/terraform plan -input=false -out=observe-policy.tfplan \
  -target=google_monitoring_alert_policy.housekeeping_observe_absent[0] <same -var flags as the apply>
terraform -chdir=infra/terraform show -json observe-policy.tfplan > infra/terraform/observe-policy.tfplan.json
scripts/check-scheduler-plan.sh infra/terraform/observe-policy.tfplan.json
terraform -chdir=infra/terraform apply -input=false observe-policy.tfplan
```

The plan must show exactly one change (`google_monitoring_alert_policy.housekeeping_observe_absent[0]`, filter and docs onto `housekeeping_observe_ran`, `notification_prompts = ["OPENED"]`). Do not apply if the plan includes any other resource.

## Upgrading an existing deployment

Do this once, by hand, when moving a project that already has Cloud SQL and the bridge VM onto this security change. Do not run `terraform apply -auto-approve` for either phase. The instance and the session disk are updated in place. `deletion_protection`, API `deletion_protection_enabled`, and `prevent_destroy` stay. Re-run a failed step only after reading the error. Do not delete the instance or the disk to clear an error.

Workloads always use the per-role secrets (`database-url-mcp`, `-writer`, `-processor`); the postgres URL is only the migrate job's bootstrap secret. `container_image` has no default and must be non-empty. Pinning `app_image` to the serving image keeps the running revision unchanged in phase 1.

### Before either plan

The deployer service account needs three roles it did not have on the first bootstrap: `roles/logging.configWriter` (metrics, sinks and log buckets; not log read — this replaced `roles/logging.admin`), `roles/monitoring.admin`, and `roles/servicenetworking.networksAdmin`. Re-run bootstrap. It is idempotent and does not rotate secrets or touch Cloud SQL.

```bash
export PROJECT_ID=PROJECT_ID
export REGION=europe-west2
export GITHUB_REPO=<your-github-user>/ai-shared-services
bash infra/bootstrap/bootstrap.sh
```

Initialise Terraform against the state bucket, from a machine that can assume `context-deployer`:

```bash
export TF_STATE_BUCKET="${PROJECT_ID}-context-tfstate"
terraform -chdir=infra/terraform init -input=false -backend-config="bucket=${TF_STATE_BUCKET}"
```

Read the image that is serving now. Phase 1 pins the app services to it. The migrate job still takes the new image. `scripts/deploy.sh` is not the path for phase 2. Phase 2 is the plan in this section. The container image lives at `spec.template.spec.containers[0]`, not `spec.template.containers[0]`.

```bash
SERVING="$(gcloud run services describe context-mcp --region "$REGION" --project "$PROJECT_ID" --format=json | python3 -c 'import json,sys; doc=json.load(sys.stdin); print((doc.get("spec") or {}).get("template",{}).get("spec",{}).get("containers",[{}])[0].get("image") or "")')"
test -n "$SERVING" || { echo "serving image lookup was empty; expected spec.template.spec.containers[0].image" >&2; exit 1; }
NEW_IMAGE="${REGION}-docker.pkg.dev/${PROJECT_ID}/context-layer/context:THE_TAG_YOU_PUSHED"
```

### Phase 1

`app_image` pinned to `$SERVING`. This creates the VPC, Private Service Access, the database roles and secrets, turns on API deletion protection, moves Cloud SQL to a private IP, and gives Cloud Run a path to that IP. App services keep the image that is already serving.

```bash
terraform -chdir=infra/terraform plan -input=false -out=phase1.tfplan \
  -var="project_id=${PROJECT_ID}" \
  -var="region=${REGION}" \
  -var="container_image=${NEW_IMAGE}" \
  -var="app_image=${SERVING}" \
  -var="migrate_bootstrap_enabled=true"
```

Open the plan and stop if it shows any of these:

- replace or destroy of `google_sql_database_instance.main`, `google_compute_disk.bridge_session`, `google_sql_database.context`, or `google_sql_user.postgres`
- a destroy of any `google_project_iam_member` other than `jobs_sql`, `jobs_aiplatform`, and `jobs_registry`

These five addresses move, they are not destroyed and recreated: `mcp_sql` → `sql_client["mcp"]`, `bridge_sql` → `sql_client["bridge"]`, `mcp_aiplatform` → `vertex["mcp"]`, `mcp_registry` → `registry_reader["mcp"]`, `bridge_registry` → `registry_reader["bridge"]`. The plan should say each "has moved to" its new address. Replacing `google_compute_instance.bridge` and `google_compute_firewall.iap_ssh`, and destroying `google_service_account.jobs`, is expected.

When the plan matches that, run `terraform show -json` and `scripts/check-scheduler-plan.sh` on it, then apply the saved plan. Do not plan again between the inspection and the apply.

```bash
terraform -chdir=infra/terraform show -json phase1.tfplan > infra/terraform/phase1.tfplan.json
scripts/check-scheduler-plan.sh infra/terraform/phase1.tfplan.json
terraform -chdir=infra/terraform apply -input=false phase1.tfplan
```

### Migrate

```bash
gcloud run jobs execute migrate --region "$REGION" --project "$PROJECT_ID" --wait
```

The job must succeed before phase 2. It applies `002_roles.sql`. If `context_migrator` cannot DDL yet, it retries as the postgres bootstrap URL.

### Phase 2

`app_image` set to the new image. The worker already reads `database-url-writer`, so the VM needs no reset for the cutover. The session disk stays attached.

```bash
terraform -chdir=infra/terraform plan -input=false -out=phase2.tfplan \
  -var="project_id=${PROJECT_ID}" \
  -var="region=${REGION}" \
  -var="container_image=${NEW_IMAGE}" \
  -var="app_image=${NEW_IMAGE}" \
```

Use the same abort rules as phase 1. Then:

```bash
terraform -chdir=infra/terraform show -json phase2.tfplan > infra/terraform/phase2.tfplan.json
scripts/check-scheduler-plan.sh infra/terraform/phase2.tfplan.json
terraform -chdir=infra/terraform apply -input=false phase2.tfplan
```

Read the plan first. Expected for the Option C change: the `context-bridge` instance is replaced (new machine type, boot disk type, Secure Boot) and reattaches the session disk; `google_compute_router.nat` and `google_compute_router_nat.nat` are destroyed unless `use_cloud_nat=true`; the bridge's `cloudsql.client` and Artifact Registry bindings are destroyed, and its release-repository reader binding, firewall rules (the deny-ingress rule moves to priority 65000; egress allow and deny rules are added) and the `context-releases` repository are created. The old release bucket, if one exists, is dropped from state and left in place. Abort if the plan replaces or destroys `google_sql_database_instance.main` or `google_compute_disk.bridge_session`.

Later deploys, once the live service references `database-url-mcp`, are one apply with an explicit `container_image`. They still go through `plan -out` and a look at the plan. `scripts/deploy.sh` is not the path for this first cutover.

### Downtime

Cloud SQL is unavailable while it restarts to take the private IP and the log flags. That is often several minutes and can be longer the first time Private Service Access is created. Ingest jobs fail and the next scheduled run retries. Rows already in `raw_items` stay there. MCP calls fail until the new revision is serving. That revision dials the private IP on port 5432 through Direct VPC egress. The worker drops for the VM replacement. The session file is the same disk, so a new QR code is not required when the disk mounts. A message that arrives while the database is unreachable is not acked; WhatsApp delivers it again.

### Checks

```bash
gcloud sql instances describe context-layer --project "$PROJECT_ID" \
  --format='yaml(ipAddresses,settings.ipConfiguration.ipv4Enabled)'
gcloud compute instances describe context-bridge --zone europe-west2-a --project "$PROJECT_ID" \
  --format='value(networkInterfaces[0].accessConfigs)'
```

The SQL output should list a `PRIVATE` address and `ipv4Enabled: false`. With the default `use_cloud_nat = false` the access-config list shows one ephemeral `ONE_TO_ONE_NAT`; with `use_cloud_nat = true` it is empty. Then call MCP with the existing bearer token. `search` should answer.

The legacy bearer token is retired by default (`mcp_legacy_token_enabled=false`): the `mcp-auth-token` secret is not created and `MCP_AUTH_TOKEN` is not mounted. Its value is also the hash behind the registry name `primary`, so add a replacement and revoke `primary` with the runbook in section 6 and `docs/runbooks/security-retest-fixes.md`. `manage_alerts` (default true) creates the alert policies and one iCloud notification channel, `alert_email_critical` (validated to be the owner address). Every policy has a severity; CRITICAL and the ERROR security and data-loss policies email that channel (unexpected secret reads: any single read; rejected MCP tokens; Cloud SQL down), and the rest are record-only in the console and `gcloud` (failed Cloud Run jobs among them). `alert_email` no longer creates a channel; do not set it empty (BUI-24, SA-RPT-111).

The migrate job no longer mounts the postgres superuser URL (`migrate_bootstrap_enabled=false`). Only the first run of `002_roles.sql` on a database that does not have it needs that URL, so pass `-var="migrate_bootstrap_enabled=true"` on the phase 1 plan above and leave it off for phase 2 and everything after. After `002` runs, `context_migrator` owns the tables, including `schema_migrations`, and applies later migrations itself. Before migration `011_dav_tombstones.sql` can run as `context_migrator`, Cloud SQL's `postgres` must once grant `CREATE ON SCHEMA public TO context_migrator WITH GRANT OPTION` (002 only grants CREATE, without GRANT OPTION, and the migrator does not own `public`). 011 uses that to grant `context_retention` CREATE on `public` only for `ALTER FUNCTION ... OWNER`, then revokes it. Rehearse this grant on the restore-test instance, then run 003–011 as `context_migrator` there, before production. To rotate the postgres password, change `postgres_password_rotation`; see `docs/runbooks/security-retest-fixes.md`.

**Before migration `025_outbox_send_audit.sql` (MS-01):** it creates the schemas `outbox` and `send_audit`, so `context_migrator` needs `CREATE` on the database once, granted by Cloud SQL's `postgres`: `GRANT CREATE ON DATABASE context TO context_migrator;`. Without it the migration stops with a message that names the role and database; nothing is half-applied. 025 sends nothing and enables nothing: both channels are born disabled, and no DSN secret or SQL user exists for `context_dispatcher` until MS-03/04. Rehearse it on the restore-test instance with 003 onward.

Cloud Run database URLs are `postgres://ROLE:PASSWORD@PRIVATE_IP:5432/context?sslmode=require`. The `/cloudsql` volume is not mounted. The worker VM uses the same style of URL for `context_writer`, with no proxy. Every Cloud Run workload reads a per-role URL with the same host and `sslmode`.

## GitHub: who can deploy

The deployer service account can read every secret, so a deploy must be a deliberate human act. On GitHub Free with a private repository there are no environment reviewers, deployment-branch policies, branch protection or rulesets (the API returns 403), so the gates are in the workflow and in Google Cloud (SA-RPT-20261124-19):

1. `deploy.yml` runs only on `workflow_dispatch`. Merging to `main` never deploys. Start a deploy from Actions → Deploy → Run workflow, on `main`. The deploy job also checks `github.ref == 'refs/heads/main'`. `environment: production` is only a label; nothing enforces it.
2. Only the deploy job has `id-token: write`, and checkouts do not keep the `GITHUB_TOKEN`.
3. The workload-identity provider (`infra/bootstrap/main.tf`) accepts a GitHub token only when `repository_id` matches `var.github_repository_id` (placeholder `0000000000`), `repository_owner_id` matches `var.github_repository_owner_id` (placeholder `00000000`), `ref` is `refs/heads/main`, `event_name` is `workflow_dispatch` and `workflow_ref` is `<your-github-user>/ai-shared-services/.github/workflows/deploy.yml@refs/heads/main`. It does not use the `environment` claim. The deployer's `workloadIdentityUser` binding is on `attribute.repository_id/<github_repository_id>`.
4. The provider stays `disabled` in code (`wif_provider_disabled`, default true). Re-enabling it is the owner's step-10 action: apply `infra/bootstrap` with `-var=wif_provider_disabled=false` through a saved plan. The Deploy workflow is also `disabled_manually` until then.
5. Anyone holding a GitHub credential that can push to `main` and dispatch workflows can still deploy. Keep agent tokens without Actions write.

### Pinned actions

Every `uses:` in `.github/workflows` is pinned to a 40-character commit SHA with the tag in a comment, and `internal/fit` fails on an unpinned one. `.github/dependabot.yml` proposes weekly bumps as pull requests; review the new SHA against the tag before merging.

## Embeddings, later

The deploy uses the hash embedder, which is enough for hybrid search to run and costs nothing. For real semantic search, enable the API and change the Terraform variable `embedder` to `vertex`, then redeploy:

```bash
gcloud services enable aiplatform.googleapis.com --project "$PROJECT_ID"
```

The runtime service accounts already have `roles/aiplatform.user`. The model is `gemini-embedding-001` in `europe-west2` at 768 dimensions, which matches the column.

## Calendar and contacts (CalDAV and CardDAV)

Set `-var dav_enabled=true`, apply (an in-place metadata update of the VM, key `context-dav-enabled`) and run `sudo systemctl restart context-worker` to start the polls; it defaults to false so mail can go live first. See `docs/RUNBOOK.md` "Enabling calendar and contacts" for the acceptance checks. `DAV_ENABLED=true` overrides it for local runs. Nothing else new to create. Calendar and contacts use the same Apple Account address (`icloud-username`) and the same app-specific password (`icloud-app-password`) as mail, read from Secret Manager by the worker VM. The VM polls `https://caldav.icloud.com` and `https://contacts.icloud.com` every 5 minutes, and `sync_now` with `icloud_calendar` or `icloud_contacts` runs the same poll on demand. It adds no cost: it is one more task in the existing `context-worker` unit, and the existing Apple egress rule (`17.0.0.0/8`, tcp 443) already covers it.

- The app-specific password must be one you generated at account.apple.com for this use. If Apple refuses it for CalDAV, the poll records `error` in `source_health` and the old checkpoint stays.
- The client is read-only: it sends only `OPTIONS`, `PROPFIND`, `REPORT` and `GET`, only over HTTPS, and sends the password only to `*.icloud.com`. A redirect or a link to another host is refused.
- A resource over 10 MiB is skipped and `source_health` for that source goes `degraded` with a count (no names). A run stops reading at 100 MiB and resumes next poll. Photos and attachments are never stored.
- A card or event deleted on the phone is removed from the corpus (id and time are kept in `tombstones`). A full listing runs once a week to catch a delete the server did not report. Two guards stop a wrong answer from wiping data: a collection missing from discovery on two passes at least an hour apart has its items tombstoned (one absence does nothing), and a pass that would delete more than max(20, 50%) of a collection's items is held until a full listing at least an hour later agrees.
- Recurring events keep the rule and up to 1000 occurrences within 400 days of the first start.

## Budget and kill switch (brief 07)

£20 a month is guidance. The live budget (35 GBP, `INCLUDE_ALL_CREDITS`) emails at £10, £15, £18 and £20 and is a hard stop only at £35 of actual spend, net of credits. The £35 cap is **real** (owner decision 22 Nov 2026 15:00 GMT, Europe/London): `billing_cap_action` defaults to `stop_spend`, so at £35 the function stops the VM first, then removes the public invoker from `context-mcp`, then pauses the two housekeeping jobs, and keeps billing linked. Rehearse with `billing_cap_dry_run = true` (or a `dryRun` message) after adoption and before any un-pause.

**Residual spend after a trip (documented estimate, not measured; check it against the billing report after the first full month).** Cloud SQL `db-f1-micro` about $11.7, SQL storage and backups about $2, the two 10 GiB `pd-standard` disks about $0.8, snapshots (7 daily, incremental) about $0.1–0.5, Artifact Registry and Secret Manager about $0.5–1. That is about $15–17, i.e. about £12–13 a month (roughly £0.40 a day). The VM, its ephemeral IP, MCP and the housekeeping jobs stop billing. Budget data lags by hours, so a month can end a little over £35. Before the cap trips the expected run rate is lower than £20; the rest is headroom.

1. Keep `manage_alerts = true` (default) so the uptime-absence alert (free metric `compute.googleapis.com/instance/uptime`, 10 minutes, CRITICAL) and the firewall / `accessConfig` alerts (ERROR) email the iCloud channel `alert_email_critical`. The memory alert is WARNING and record-only (console and `gcloud`). See RUNBOOK, "Alert routing (BUI-24)".
2. Adoption of the live budget and function happens in the same apply as everything else: `manage_billing_cap` defaults to true and `billing_cap_action` defaults to `stop_spend`, and `deploy.sh` and `deploy.yml` default `MANAGE_BILLING_CAP=true`, `BILLING_CAP_ACTION=stop_spend`. It is one way. **Before the apply** remove the hand-granted `roles/billing.projectManager` from `billing-cap@` (command in `docs/runbooks/billing-disabled.md`, step 2). Terraform zips `infra/billingcap` and uploads it to the managed source bucket; a missing zip fails at plan. Follow the runbook.
3. After a trip, the deploy workflow stops until you dispatch it with `override_spend_cap=true`. Recovery steps are in the runbook.

## Notes indexer (VL-02)

The always-on worker can run a `notes-sync` task that indexes `<your-github-user>/ai-context` into `note_files` / `note_chunks`. It is off until `NOTES_ENABLED=true`. Leave it false until the first end-to-end deploy (step 10): this change does not apply Terraform, create the `github-context-read-token` secret, or call Vertex.

New environment variables: `NOTES_ENABLED` (default false; on the VM this is metadata `context-notes-enabled`, not a unit env), `NOTES_POLL_SECONDS` (default 120), `NOTES_EMBEDDER` (default `hash`; on the VM this is metadata `context-notes-embedder`, and MCP gets the same value as env; `vertex` uses `gemini-embedding-001` in `NOTES_VERTEX_LOCATION` default `europe-west2`, only through `LedgerEmbedder`), `NOTES_REPO` (default `<your-github-user>/ai-context`), `NOTES_REF` (default `main`), `NOTES_EMBEDDING_DISABLED` (infra kill path), and `NOTES_GITHUB_TOKEN` / `_FILE` / `_SECRET` for local use. On the VM, `WORKER_SECRETS=secretmanager` reads `github-context-read-token` (Secret Manager resource only; no value in Terraform; VM SA only). `NOTES_LLM_MONTHLY_GBP_CAP` may only lower the coded £10 cutoff; `BILLING_CAP_HARD_STOP_GBP` may only lower the coded £35 hard stop. Vertex budget alerts and the notes-embed kill function are created only with `manage_notes_vertex_budget=true` at step 10 (billing-account permission). Do not apply Terraform from the coding session; local validate/tftest only.

The notes pool uses `database-url-notes` as `context_notes` and is already in the connection budget (`NotesPoolMaxConns=2`). Heartbeat lines gain `notes_lag_s`, `notes_pending`, `notes_pending_chunks`, and `notes_embed_usd_mtd` when the task is running.

**MS-02 (optional, nothing sends):** set the Terraform variable `send_from_address` to the address email drafts show as From (not a secret). Left empty, `draft_email` refuses. Class A stays closed until the owner opens it (docs/RUNBOOK.md "Owner approval"); migration 028 needs no extra grant.
