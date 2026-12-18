# Security Reviewer re-test must-fixes (RT-02, RT-03, RT-04, RT-07, SA-012)

Source: Security Reviewer post-apply re-test, report section 10 (2026-11-22). The
Terraform and scripts for these items are in this branch. What Terraform cannot
express is listed per item, with the exact commands.

## SA-012: billing-cap kill switch had no invoker

The budget publishes to Pub/Sub topic `billing-cap`. The push subscription
(`eventarc-europe-west2-billing-cap-*`) mints an OIDC token as
`billing-cap@PROJECT.iam.gserviceaccount.com`. The Cloud Run service behind
the function had an empty IAM policy, so every push was refused (403).

Fix (Terraform, `billing_cap_invoker.tf`, `billing_cap_invoker_enabled`,
default true): `roles/run.invoker` on Cloud Run service `billing-cap` for that
service account. PR #5 declares the same binding for the function it adopts
(`manage_billing_cap`); remove this file and variable when PR #5 lands.

The live function is the hand-written Python `stop_billing`. It would
unlink the project from billing when `costAmount >= budgetAmount` (35 GBP)
if dry-run were off. the owner decided in writing on 2026-11-22 at 15:30 GMT
that, until the Option C Go stop-spend switch is adopted, this function
must be alerts-only, with billing kept connected. `BILLING_CAP_DRY_RUN`
defaults to `true` in `scripts/deploy-billing-cap.sh` so a redeploy stays
alerts-only. See `docs/runbooks/billing-disabled.md` in PR #5 for the
risks of a hard unlink.

Source lives in `infra/billingcap-python`. Every decision is logged at
WARNING and includes `cost`, `threshold` and `action`.

```bash
# Below-budget (billing stays enabled):
gcloud pubsub topics publish billing-cap --project=$PROJECT \
  --message='{"budgetDisplayName":"dry-run","costAmount":1,"budgetAmount":35,"currencyCode":"GBP"}'

# Over-budget rehearsal (env dry-run is on, so this will not unlink):
gcloud pubsub topics publish billing-cap --project=$PROJECT \
  --message='{"budgetDisplayName":"dry-run-over-budget","costAmount":36,"budgetAmount":35,"currencyCode":"GBP"}'

gcloud logging read 'resource.type="cloud_run_revision" resource.labels.service_name="billing-cap" severity>=WARNING' \
  --project=$PROJECT --freshness=10m --limit=20 --format='value(timestamp,textPayload,jsonPayload.message)'
```

Expected WARNING lines (cost, threshold, action):

- below budget: `Budget decision name=dry-run cost=1.0 threshold=35.0 currency=GBP dry_run=true action=leave_enabled`
- over-budget: `Budget decision name=dry-run-over-budget cost=36.0 threshold=35.0 currency=GBP dry_run=true action=would_unlink`

A 403 in the Cloud Run request log means the binding is missing. The
function is not in this branch's Terraform (PR #5 / Option C SA-408 will
adopt it); do not add a second invoker binding when that lands.

## RT-03: alerts

`manage_alerts` (default true) creates four policies here: any non-runtime
read of a secret (`secret_access_unexpected_principal`, threshold 0 over 60 s,
CRITICAL), more than 20 rejected MCP tokens in 10 minutes (`mcp_auth_failed`,
ERROR), any failed Cloud Run job execution (`job_failed`, ERROR) and Cloud SQL
`up` below 1 for 5 minutes (CRITICAL). Since BUI-24 (SA-RPT-111) there is one
iCloud channel, `alert_email_critical`, for CRITICAL and ERROR security and
data-loss policies; `job_failed` and the other operational policies are
record-only (console and `gcloud`). Every policy has a severity. `alert_email`
no longer creates a channel.

Test with a throwaway secret, never a real one:

```bash
echo -n test | gcloud secrets create alert-test --data-file=- --replication-policy=user-managed --locations=$REGION
gcloud secrets versions access latest --secret=alert-test      # raises the alert
gcloud secrets delete alert-test --quiet
```

An email arrives within a few minutes. The first email also asks the recipient
to verify the channel if Google requires it.

## RT-07: legacy MCP token

`mcp_legacy_token_enabled` now defaults to false. Terraform destroys the
`mcp-auth-token` secret, its version and the accessor binding, and unmounts
`MCP_AUTH_TOKEN` from Cloud Run. The registry entry named `primary` was seeded
from the same random value (`sha256(random_password.mcp.result)`), and the
registry secret has `ignore_changes` on its data, so Terraform cannot revoke it.
Do it with the rotation script after adding a replacement:

```bash
export GCP_PROJECT_ID=$PROJECT
bash scripts/rotate-mcp-token.sh add owner --token-file ~/.mcp-token-owner --tools search   # token goes to the file (mode 0600), never printed
bash scripts/rotate-mcp-token.sh revoke primary --force
```

Test: a request with the old token returns 401 and logs `mcp.auth_failed`.
On a new project with the default, `primary` is seeded from a value nobody has
seen, so it cannot be used; add a named token the same way.

RT-07b: older registry versions stay ENABLED and v1 still contains `primary`
as an active entry (hashes, not plaintext). After `owner` works, disable them:

```bash
gcloud secrets versions disable 1 --secret=mcp-auth-tokens --project=$PROJECT
gcloud secrets versions disable 2 --secret=mcp-auth-tokens --project=$PROJECT
# confirm v3 is still ENABLED, then:
curl -s -o /dev/null -w '%{http_code}\n' -X POST "$MCP_URL/mcp" \
  -H "Authorization: Bearer $OWNER_TOKEN" -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
```

Expected: versions 1 and 2 DISABLED, 3 ENABLED, and the owner token still
returns 200.

## RT-02: postgres password and the superuser URL

- Rotation: `random_password.db` has a keeper, `postgres_password_rotation`.
  Changing it makes Terraform generate a new password, update the Cloud SQL
  `postgres` user in place (an `UPDATE_USER` operation) and write a new
  `database-url` version (the old version is destroyed). Adding the keeper
  rotated it once on 2026-11-22. To rotate again, change the value (for example
  to a date) and apply from a reviewed plan.
- The superuser URL no longer mounts in the migrate job
  (`migrate_bootstrap_enabled=false`, and the migrator loses access to the
  `database-url` secret). A new migration for `schema_migrations` is not
  needed: `002_roles.sql` already transfers ownership of every public table to
  `context_migrator` and grants it SELECT and INSERT on `schema_migrations`
  (lines 160-195). The failure Security Reviewer saw was the first run, before `002`
  existed. A non-owner `GRANT` in a new migration would only warn or fail.
- Clean install or the PR #2 cutover: run phase 1 with
  `-var=migrate_bootstrap_enabled=true` so `002` can run once as postgres, then
  leave it off.
- RT-02c: `infra/bootstrap/main.tf` and `infra/bootstrap/tfstate-lifecycle.json`
  define a lifecycle rule that deletes objects under `backups/` after 30 days
  and caps noncurrent versions of every object at 5 newer versions. Apply it
  with `gcloud storage buckets update gs://$PROJECT-context-tfstate
  --lifecycle-file=infra/bootstrap/tfstate-lifecycle.json`. Do not run
  `bootstrap.sh` on a project that already exists. Delete any extra
  `backups/` copies that hold a pre-rotation password; keep the newest
  pre-retest-fixes copy. That copy was taken before the 13:50 rotation, so
  it holds the previous postgres password (now rotated) and the still-current
  passwords of the four app roles.

## RT-04: default network

Nothing uses it (no instances, routers, peerings, VPN or reserved ranges). The
network is created by Google, not Terraform, so the repeatable step is
`infra/bootstrap/delete-default-network.sh`, which refuses while anything uses
the network and then deletes its firewall rules and the network:

```bash
GCP_PROJECT_ID=$PROJECT bash infra/bootstrap/delete-default-network.sh
```

Run it live once nothing uses the network. The command is idempotent if the
network is already gone.

## Process cadence

The process scheduler is `*/15 * * * *` (was `*/2`). All scheduler jobs take
`paused = var.schedulers_paused`, which defaults to false (changed 2026-11-24 to
match the live, enabled schedulers) so an apply cannot silently pause them;
`scripts/check-scheduler-plan.sh` checks a plan before apply.

## RT-03: proving the other alerts

The secret-access policy was already confirmed end-to-end. To fire the others
without touching production data:

- MCP bearer token failures: send more than 20 requests to `/mcp` with a
  bogus bearer in a 10-minute window. Record the time (Europe/London).
- Cloud Run job failed: create a throwaway job that exits 1, execute it,
  wait for the incident, then delete the job. Record the time.
- Cloud SQL down: only test if there is a non-disruptive way. Stopping or
  restarting `context-layer` for five minutes is disruptive; a temporary
  instance does not match a useful rehearsal of the production alert.
  Skip and say why if there is no safe test.

## Backup restore test

Restore the latest AUTOMATED backup to a new temporary instance:

- smallest tier (`db-f1-micro`)
- private IP on the `context-layer` network, no public IP
- deletion protection OFF
- no backups on the temp instance

Reset the `postgres` password only on the temporary instance. Compare
`schema_migrations` and exact per-table row counts to the live source, and
confirm the app roles exist. Delete the temporary instance in the same
session. Record the restore and delete operation IDs and the deletion
confirmation. If the free-trial or a quota blocks creation, stop and report.

## Destroying a Cloud Run job

`migrate`, `housekeeping-observe` and `housekeeping-retain` set
`deletion_protection = true` explicitly. (The google provider defaults Cloud
Run v2 jobs to true. That default is what blocked six old jobs in the 22 Nov
2026 apply and forced an out-of-band delete.) The Terraform setting is not an
API-level lock; it only makes `terraform apply` refuse the destroy.

To remove one of these jobs, in two reviewed steps:

1. Set `deletion_protection = false` on the job and apply. This is an
   in-place update with no other change. Check the plan actions list shows
   only that update.
2. Remove the resource block (or set its `count` to 0) and apply. The plan
   should now show only the job destroy, plus whatever depends on it (the
   `run.invoker` binding and any scheduler that targets it).

Never delete one of these jobs with `gcloud` first: Terraform state keeps the
resource, and the next plan tries to recreate it. If a job was already deleted
out-of-band, `terraform state rm` it after a reviewed plan.
