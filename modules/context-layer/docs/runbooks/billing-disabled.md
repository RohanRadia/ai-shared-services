# Budget, kill switch, and billing disabled

## The money rules (owner decision, 2026-11-22)

- **GBP 20 a month is guidance, not a hard cap.** The budget emails at **GBP 10, 15, 18 and 20**. Nothing stops at those.
- **GBP 35 a month of actual spend, net of credits, is the hard stop.** It is the budget amount (the 100% notification). The threshold is configurable (`billing_cap_hard_stop_gbp`, default **35**).
- **The GBP 35 cap is real, not alert-only** (owner decision 22 Nov 2026, restated in writing at **15:00 GMT, Europe/London**: use the Go stop-spend switch). The mechanism is one Terraform variable, `billing_cap_action`, default **`stop_spend`**: at GBP 35 the function stops the VM, takes MCP offline and pauses the housekeeping schedulers, and **keeps billing linked**. `unlink` also unlinks billing (owner-only). `alert_only` logs and changes nothing. Changing the mechanism is that one default.
- With `billing_cap_dry_run = true`, or a Pub/Sub message with `dryRun` / `dry_run` true, the function logs each step it would take and changes nothing. Rehearse this **after adoption and before any un-pause**: publish a notification with `dryRun: true` and `costAmount` at or above 35; expect a Cloud Logging WARNING line `Budget decision … dry_run=true action=stop_spend` (structured JSON on stdout) and three `billing-cap step` lines with `result=dry_run` for `stop_vm`, `mcp_offline` and `pause_schedulers`. The live Python function's rehearsal does not transfer.
- **Cloud SQL, disks, snapshots and Artifact Registry keep billing after a trip.** Estimated residual about £12–13 a month (roughly £0.40 a day): SQL about $11.7 plus storage and backups about $2, two 10 GiB `pd-standard` disks about $0.8, snapshots about $0.1–0.5, Artifact Registry and Secret Manager about $0.5–1 (about $15–17 in all). This is an estimate, not a measurement. Budget data lags by hours, so the month can end slightly over GBP 35. There is no 1-year committed-use discount.

## The live budget and how Terraform represents it

Budget `00000000-0000-0000-0000-000000000000` on billing account `000000-000000-000000`: **35 GBP**, `INCLUDE_ALL_CREDITS`, calendar month, thresholds **10/35, 15/35, 18/35, 20/35 and 1.0** (current spend), notifying Pub/Sub topic `billing-cap`. `google_billing_budget.cap` in `infra/terraform/billing.tf` states exactly that (the thresholds are computed from `billing_cap_hard_stop_gbp`; the display name is ignored). A plan after adoption must show no change to the budget; if it shows any, stop and compare with the console before applying. `manage_billing_cap` defaults to **true**: the default apply imports the budget, topic, `billing-cap@` service account and function (the import blocks use budget id `00000000-0000-0000-0000-000000000000`, topic `billing-cap`) in the same apply as the rest of Option C.

The Cloud Function `billing-cap` (gen2, `europe-west2`) is the subscriber. It acts only when `costAmount >= budgetAmount`. The 10/15/18/20 notifications are below the budget amount and do nothing.

This file is the operator runbook. Nothing here has been applied by the change that added it.

## What the function does

The decision and the steps are in `infra/billingcap` (a separate Go module: run `go test ./...` inside that directory).

| Notification | Action |
| --- | --- |
| `costAmount` below `budgetAmount` (the 10/15/18/20 alerts) | None. |
| At or over `budgetAmount`, `billing_cap_action` = `stop_spend` (**default**) | Run the three steps below, in order, each independently. |
| At or over, `billing_cap_action` = `alert_only` | Log `alert_only`. Nothing is stopped. |
| Same, and `billing_cap_action` = `unlink` | The three steps, then unlink billing. |

The steps, in order:

1. **Stop the VM `context-bridge`.** This is the spend that matters. The session disk stays attached and billing stays linked.
2. **Take MCP offline** by removing `allUsers` (and `allAuthenticatedUsers`) from the `roles/run.invoker` binding on `context-mcp`. This edits the service's IAM policy, so there is no new revision and `iam.serviceAccounts.actAs` is not needed. The function never sets `maxInstanceCount: 0`: in Cloud Run that means the default of 100, not off. (If a later change uses scaling instead, it must use manual scaling 0 with update mask `scaling.manualInstanceCount`, and grant `roles/iam.serviceAccountUser` on the MCP runtime account only.)
3. **Pause the two housekeeping scheduler jobs** (`housekeeping-observe`, `housekeeping-retain`).

One failing step never skips the next. Each step is logged (`billing-cap step`, with `step` and `result`) and every failure is returned together so Pub/Sub retries the message. Already stopped, already no public invoker, a missing VM, a missing or already paused job are all success. A payload that is not a budget notification is acknowledged and ignored.

The log line carries the action, the reason, the cost, the budget and the currency, never mail, chat or the budget message body.

## What the function is allowed to do

Granted only when `manage_billing_cap` is true, and scoped (SA-315). There is no project-wide `compute.instances.stop` or `run.services.*`:

- Custom role `billingCapStopVm` (`compute.instances.get`, `compute.instances.stop`) bound **on the `context-bridge` instance**.
- Custom role `billingCapMcpOffline` (`run.services.get`, `run.services.getIamPolicy`, `run.services.setIamPolicy`) bound **on the `context-mcp` service**.
- Custom role `billingCapPauseJobs` (`cloudscheduler.jobs.pause`) bound at project level with an IAM condition on the two housekeeping job names (Cloud Scheduler has no per-job IAM).
- `billingCapUnlink` (`billing.resourceAssociations.delete`) **only** when `billing_cap_action` is `unlink`.
- `roles/eventarc.eventReceiver` and `roles/logging.logWriter` on the project; `roles/run.invoker` on the function's own service; token-creator for the Pub/Sub agent and `serviceAccountUser` for the Cloud Functions agent on `billing-cap@` itself.

There is no `allUsers` invoker on the function. Ingress is `ALLOW_INTERNAL_ONLY`.

## Adoption is one way

The live function (entry point `stop_billing`) unlinks billing at the budget. The default apply adopts it and replaces its code with the soft-stop function above. Billing is not unlinked afterwards.

1. Zip `infra/billingcap` and upload it to the source bucket (`<project>-billing-cap-src`, or `billing_cap_source_bucket`) as `billing_cap_source_object`. Terraform does not build or upload it.
2. **Required before the apply: remove the hand-granted `roles/billing.projectManager` from `billing-cap@`.** Terraform never grants it (a fit test enforces that) and cannot import and destroy it in the same apply, so this is an owner step. Unlinking is not enabled, so the function does not need it.

```bash
gcloud projects remove-iam-policy-binding "$PROJECT_ID" \
  --member="serviceAccount:billing-cap@${PROJECT_ID}.iam.gserviceaccount.com" \
  --role="roles/billing.projectManager"
```

   Check afterwards: `gcloud projects get-iam-policy "$PROJECT_ID" --flatten=bindings --filter="bindings.members:billing-cap@" --format="value(bindings.role)"` must not list `roles/billing.projectManager`.
3. From `infra/terraform`, review a plan (do not use `-auto-approve`; delete the plan file afterwards, it is not for git):

```bash
terraform init -backend-config="bucket=${TF_STATE_BUCKET}"
terraform plan -input=false -out=billing-cap.tfplan -var="project_id=${PROJECT_ID}"
terraform show -json billing-cap.tfplan > billing-cap.tfplan.json
../../scripts/check-scheduler-plan.sh billing-cap.tfplan.json
```

   Apply only that saved plan (`terraform apply -input=false billing-cap.tfplan`) once the check passes. (A deliberate un-pause after a trip is the one case for `--allow-pause-change`.)

   The defaults already mean `manage_billing_cap=true` and `billing_cap_action=stop_spend`. It should import `google_service_account.billing_cap[0]`, `google_pubsub_topic.billing_cap[0]`, `google_cloudfunctions2_function.billing_cap[0]` and `google_billing_budget.cap[0]`, update the function in place, add the scoped roles, and **move** `google_cloud_run_v2_service_iam_member.billing_cap_trigger[0]` to `billing_cap_invoker[0]` (no destroy of the invoker binding). Cancel if it replaces `google_sql_database_instance.main` or `google_compute_disk.bridge_session`, creates a second budget, or changes the budget's amount, credit treatment, thresholds or topic. If an import block does not match, import by hand (commands in the header of `billing.tf`) and plan again.
4. After the apply, check: `gcloud functions describe billing-cap --gen2 --region europe-west2` shows `BILLING_CAP_ENABLED=true` and `BILLING_CAP_DISABLE_BILLING=false` (derived from `billing_cap_action=stop_spend`); project IAM has no `billing.projectManager` for `billing-cap@`; exactly one `run.invoker` binding for `billing-cap@` exists on service `billing-cap`.
5. `scripts/deploy.sh` and `deploy.yml` default `MANAGE_BILLING_CAP=true`, `BILLING_CAP_ACTION=stop_spend`, and pass them to every apply. `deploy.sh` **refuses to run** if the budget is in state and `MANAGE_BILLING_CAP` is not `true`.
6. **Do not flip `manage_billing_cap` back to false** to "undo" adoption. That plans a destroy of the budget, topic, service account and function; `prevent_destroy` blocks it, and it must stay. To retire the kill switch, set `billing_cap_action = "alert_only"` (an explicit owner decision, because it turns the cap into alert-only).

A below-threshold test is an owner action, not CI: publish a message with `costAmount` below `budgetAmount` and expect a 2xx and `action=none`.

## Rehearsal (owner-run, not CI)

The live function has never been driven end to end, so rehearse before relying on it.

**A. Dry run on the live function** (changes nothing). Apply once with `billing_cap_dry_run=true` (`BILLING_CAP_DRY_RUN=true`), publish a synthetic over-budget message, then set it back to false and apply again:

```bash
gcloud pubsub topics publish billing-cap --project "$PROJECT_ID" \
  --message='{"costAmount":35.5,"budgetAmount":35,"currencyCode":"GBP"}'
gcloud functions logs read billing-cap --gen2 --region europe-west2 --project "$PROJECT_ID" --limit 30
```

Expect three `billing-cap step` lines, in this order, each `result=dry_run`: `stop_vm`, `mcp_offline`, `pause_schedulers`, and no `unlink_billing`. The VM is still running, `context-mcp` still answers, and both schedulers are still enabled. (`TestDryRunChangesNothing` in `infra/billingcap` asserts the same order and zero API writes.)

**B. Throwaway service and scheduler** (proves the IAM and the real calls without touching production). Use names with the prefix `rehearsal-`:

1. Create `rehearsal-mcp` (any hello image, `--allow-unauthenticated`), a scheduler job `rehearsal-observe`, and a throwaway VM. Deploy a second copy of the function (or run `infra/billingcap` as the `billing-cap@` identity by impersonation) with `BILLING_CAP_ENABLED=true`, `BILLING_CAP_MCP_SERVICE=rehearsal-mcp`, `BILLING_CAP_SCHEDULER_JOBS=rehearsal-observe` and `BRIDGE_INSTANCE=<throwaway VM>`. It needs the same scoped roles on those names.
2. Publish the synthetic over-budget message. Expect: the throwaway VM `TERMINATED`; `curl` on `rehearsal-mcp` returns **403** (`allUsers` is gone, no new revision is created); the scheduler job `PAUSED`.
3. Restore: `gcloud run services add-iam-policy-binding rehearsal-mcp --member=allUsers --role=roles/run.invoker`, `gcloud scheduler jobs resume rehearsal-observe`, start the VM. Confirm `rehearsal-mcp` serves again.
4. Confirm the `pause_schedulers` IAM condition works: against production the account must be able to pause exactly `housekeeping-observe` and `housekeeping-retain` and nothing else.
5. Delete everything named `rehearsal-*`.

Record the date and result here when done: **not yet rehearsed**.

## The kill switch is on by default

`billing_cap_action = "stop_spend"` is the default, so there is nothing to enable. Expect, at GBP 35: the VM `TERMINATED`, `context-mcp` answering 403 to the public, both housekeeping jobs paused, and the "Worker VM down" alert firing (that is intended). To opt out, set `billing_cap_action = "alert_only"` (repository variable `BILLING_CAP_ACTION=alert_only`) and accept alert-only.

Terraform and CI must not undo a trip quietly: `desired_status` is ignored on the VM (so an apply never restarts it), and the deploy workflow's first step fails when the VM is `STOPPING`/`TERMINATED` **or** `context-mcp` has no public invoker, unless dispatched with `override_spend_cap=true`. An apply that does run (override) re-creates the MCP invoker (`mcp_public` in `run.tf`) but still not the VM's running state.

## Recovery after a trip

1. Decide it is safe to spend again (a new month, or you accept the cost).
2. Start the VM: `gcloud compute instances start context-bridge --zone europe-west2-a --project "$PROJECT_ID"`. It reconnects WhatsApp from the session file on the disk; if the device was logged out meanwhile, re-pair (RUNBOOK.md).
3. Restore the MCP invoker: dispatch the deploy workflow with `override_spend_cap=true` (Terraform re-adds `allUsers` as `roles/run.invoker`), or by hand: `gcloud run services add-iam-policy-binding context-mcp --region europe-west2 --member=allUsers --role=roles/run.invoker`.
4. Resume the schedulers: `gcloud scheduler jobs resume housekeeping-observe --location europe-west2` and the same for `housekeeping-retain`.
5. Raise or reset the spend picture before the next trip: it will fire again on the next 100% notification.

## WhatsApp while the VM is down

The bridge defaults to a 10-day offline tolerance (it records `error` itself at 10 days). WhatsApp's own rules are stricter than that and are not ours to extend: linked devices are logged out if the **primary phone** has been offline for about **14 days**, and a linked device that is not used for about **30 days** is disconnected. A trip that lasts longer than those windows needs a re-pair, and messages sent while the bridge was down are caught up only by WhatsApp's redelivery, not by a history sync (history sync is pairing-only).

## Before anyone unlinks billing

Billing unlink is **opt-in, destructive in effect, and an owner action**. Do this before setting `billing_cap_action = "unlink"`, before the Free Trial account can close, and before any other billing disable.

1. Confirm Cloud SQL API deletion protection is on. That flag is `settings.deletion_protection_enabled`. PR #2 sets it. Terraform `deletion_protection` and `prevent_destroy` do not stop a console or API delete. Do not remove either of them, and do not remove `prevent_destroy` on `context-bridge-session`, to make a plan apply.
2. Confirm a session-disk snapshot exists (`gcloud compute snapshots list --project "$PROJECT_ID"`). The schedule is daily. Take one by hand if the schedule has not run yet.
3. Export Cloud SQL to a regional bucket in `europe-west2` (a SQL export, or confirm the latest automated backup and that you know how to restore it). A scheduled export is not in this repo yet.
4. Know which secrets you would need again. Secret Manager data usually survives a short disable. Do not treat that as a promise.

## Upgrade before trial day 90

The project is on the Google Cloud Free Trial. The credit is about $300 for 90 days. Unused credit expires. The card is not charged unless the account is upgraded. If the account is not upgraded, Google can close the trial billing account and stop the project even when credit remains. Upgrade before day 90 if the project should keep running. Treat a trial close like a billing disable and follow the restore steps below.

## If billing was disabled

Official docs, not the old function comment:

1. Re-link the billing account in the billing console, or with `gcloud billing projects link`.
2. Wait. Some services resume on their own. Google says this can take up to 24 hours. Some services stay stopped until you start them.
3. Check Cloud SQL: `gcloud sql instances describe context-layer --project "$PROJECT_ID"`. If it is `RUNNABLE`, connect and run a trivial query. If the instance is gone, restore from the export or from a retained backup onto a new instance. Point-in-time recovery only exists if the instance and its backups still exist. Automated backups that were stored only on a deleted instance are gone.
4. Check the session disk: `gcloud compute disks describe context-bridge-session --zone europe-west2-a --project "$PROJECT_ID"`. If it is `READY`, leave it. If it is gone, create a disk from the latest snapshot. Do not format it. The startup script runs `mkfs` only when `blkid` finds no filesystem.
5. Attach that disk to `context-bridge` as device `context-bridge-session` if it is not already attached. Do not delete the boot disk to do this.
6. Start the VM (`gcloud compute instances start context-bridge ...`). Under Option C it is meant to be always on.
7. Resume the two housekeeping scheduler jobs. Ingest, process and health are no longer Cloud Run jobs; the worker does that work.
8. Restore the public invoker on `context-mcp` (see Recovery after a trip).
9. Rotate credentials if the project was open to people who should not have them. The database passwords and the MCP tokens are in Secret Manager.

## Session disk restore drill

Practice this once, on a scratch disk, not on `context-bridge-session`.

```bash
gcloud compute snapshots list --project "$PROJECT_ID" \
  --filter="sourceDisk~context-bridge-session"
SNAP=SNAPSHOT_NAME
gcloud compute disks create context-bridge-session-scratch \
  --source-snapshot="$SNAP" \
  --zone=europe-west2-a \
  --type=pd-balanced \
  --project="$PROJECT_ID"
```

Stop `context-bridge` if you need to attach the scratch disk to it. Attach read-only or to a stopped VM, then confirm the file is there without formatting:

```bash
gcloud compute instances attach-disk context-bridge \
  --disk=context-bridge-session-scratch \
  --device-name=session-scratch \
  --mode=ro \
  --zone=europe-west2-a \
  --project="$PROJECT_ID"
gcloud compute ssh context-bridge --zone=europe-west2-a --tunnel-through-iap --project="$PROJECT_ID" \
  --command='sudo mkdir -p /mnt/session-scratch && sudo mount -o ro /dev/disk/by-id/google-session-scratch /mnt/session-scratch && sudo ls -l /mnt/session-scratch/whatsapp/session.db && sudo umount /mnt/session-scratch'
```

`session.db` should be listed. Then detach and delete only the scratch disk:

```bash
gcloud compute instances detach-disk context-bridge \
  --disk=context-bridge-session-scratch \
  --zone=europe-west2-a \
  --project="$PROJECT_ID"
gcloud compute disks delete context-bridge-session-scratch \
  --zone=europe-west2-a \
  --project="$PROJECT_ID"
```

Do not delete `context-bridge-session`. Do not run `mkfs` on either disk.
