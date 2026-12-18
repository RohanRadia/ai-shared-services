# Cloud SQL private IP: no return route (move-and-back repair)

Status: one-time repair of the live instance during the PR #2 cutover
(2026-11-22). A clean deploy does not need it; see "Why Terraform cannot
express this".

## Symptom

After PR #2 phase 1 switched the existing `context-layer` Cloud SQL instance
from public IP to private IP (`10.90.0.3`) on VPC `context-layer`:

- Cloud Run Direct VPC egress, Cloud Run Jobs (`migrate`) and a throwaway VM
  in `10.8.0.0/20` all time out on `10.90.0.3:5432` (`ping: context deadline
  exceeded`, `/dev/tcp` exit 124).
- Cloud SQL logs show no inbound connection from `10.8.0.0/20`.
- Nothing is wrong on the consumer side: SQL `privateNetwork` is
  `context-layer`, the PSA range `context-layer-psa` (`10.90.0.0/16`) and the
  `servicenetworking-googleapis-com` peering are on the same VPC and ACTIVE,
  the peering exchanges `10.90.0.0/24` (in) and `10.8.0.0/20` (out), there is no
  egress deny, and no firewall policy applies.

## Diagnosis

```bash
gcloud network-management connectivity-tests create context-sql-5432-from-subnet \
  --project=$PROJECT --source-network=projects/$PROJECT/global/networks/context-layer \
  --source-ip=10.8.0.2 --destination-cloud-sql-instance=projects/$PROJECT/instances/context-layer \
  --destination-port=5432 --protocol=TCP --round-trip
gcloud network-management connectivity-tests describe context-sql-5432-from-subnet --project=$PROJECT
```

Forward trace: REACHABLE. Return trace: UNREACHABLE with
`NO_VALID_ROUTE_FROM_GOOGLE_MANAGED_NETWORK_TO_DESTINATION`. The SYN reaches
Cloud SQL; the SYN-ACK has no route back from the Google-managed tenant network.

Things tried that did not fix it (do not repeat): an ingress allow from
`10.8.0.0/20` and `10.90.0.0/16`; VPC routing mode GLOBAL; export/import custom
routes on the peering (now in Terraform, harmless and recommended by Google for
PSA); `gcloud sql instances restart`; `gcloud services vpc-peerings update
--ranges=context-layer-psa`.

## Root cause

Updating a public-IP instance in place to private IP left the tenant network
without a return route to the consumer subnet. The consumer-side config was
correct. Cloud SQL's tenant side must be re-attached.

## Repair (one-time, manual): move the instance to a temporary VPC and back

Source: Google, "Change the private IP address of an existing Cloud SQL
instance" (move to a temporary VPC, then back). The instance is never replaced
and never gets a public IP. Expect two restarts (~15 min each).

```bash
PROJECT=example-gcp-project
gcloud sql backups create --instance=context-layer --project=$PROJECT   # first

gcloud compute networks create context-sql-temp --project=$PROJECT --subnet-mode=custom
gcloud compute addresses create context-sql-temp-psa --global --purpose=VPC_PEERING \
  --addresses=10.91.0.0 --prefix-length=16 --network=context-sql-temp --project=$PROJECT
gcloud services vpc-peerings connect --service=servicenetworking.googleapis.com \
  --ranges=context-sql-temp-psa --network=context-sql-temp --project=$PROJECT

gcloud sql instances patch context-layer --project=$PROJECT --no-assign-ip \
  --network=projects/$PROJECT/global/networks/context-sql-temp
gcloud sql instances patch context-layer --project=$PROJECT --no-assign-ip \
  --network=projects/$PROJECT/global/networks/context-layer
```

Verify TCP from a throwaway VM in the `context-layer` subnet
(`timeout 8 bash -c 'echo >/dev/tcp/<ip>/5432'` must exit 0) and rerun the
connectivity test (return trace must be REACHABLE). Then clean up:

```bash
gcloud services vpc-peerings delete --network=context-sql-temp --service=servicenetworking.googleapis.com --project=$PROJECT
gcloud compute addresses delete context-sql-temp-psa --global --project=$PROJECT
gcloud compute networks delete context-sql-temp --project=$PROJECT
```

If the private IP changed, run `terraform plan`/`apply`. Every database URL
secret reads `google_sql_database_instance.main.private_ip_address`, so the
secret versions are rewired by Terraform with no hand-edited secrets. Apply
with `-target` for the `google_secret_manager_secret_version` resources if the
provider reports "inconsistent values for sensitive attribute" and re-run a
full plan afterwards.

## Why Terraform cannot express this

The move-and-back is an imperative re-attachment of the instance to a network,
not a desired-state change: the end state (`private_network =
google_compute_network.main.id`) is identical before and after. Terraform
already encodes everything else: the PSA range, the service networking
connection, `google_compute_network_peering_routes_config.psa`
(export/import custom routes), `routing_mode = "REGIONAL"`, and the private IP
wiring of the URLs. A clean deploy creates the instance private from the start
and does not hit this state. Do not apply PR #2 by switching an existing public
instance to private in place without checking return reachability
(connectivity test above) before running `migrate`.

## Drift removed after the repair

- `context-layer-allow-internal` ingress rule (manual, not needed: GCP
  firewalls are stateful and Cloud SQL traffic is initiated from the VPC).
- VPC routing mode GLOBAL, reverted to REGIONAL (now explicit in Terraform).

## Result of the repair (2026-11-22)

Instance moved `context-layer` -> `context-sql-temp` (10.91.0.3) -> `context-layer`.
The private IP came back as `10.90.0.3`, so no secret needed rewiring. A
throwaway VM in `10.8.0.0/20` then connected to `10.90.0.3:5432` (exit 0) and
the `migrate` Cloud Run job reached the database. The Connectivity Tests
return trace flapped between REACHABLE and UNREACHABLE afterwards while real
TCP worked; trust a TCP check from a VM over that trace.

## Separate issue found after the repair: migrate on an existing database (fixed)

`migrate` (as `context_migrator`) failed with
`apply 001_init.sql: relation "raw_items" already exists (42P07)`.
`migrations.Up` treated any error from the `schema_migrations` lookup as
"not applied". On a pre-PR #2 database that table is owned by `postgres` and
`context_migrator` has no SELECT yet (the grant is in `002_roles.sql`), so the
lookup returned permission denied (42501), the runner re-ran `001_init.sql`
and hit 42P07, which `cmdMigrate` does not retry. Fixed in `migrations.go`
(`isApplied`): only `pgx.ErrNoRows` means pending; other errors are returned
wrapped, so `IsPrivilege` matches and `cmdMigrate` retries as the bootstrap
role. Expected log on first run against an existing database:
`database role cannot apply DDL; retrying with the bootstrap role`, then
`migrations applied with the bootstrap role`; the next run logs
`migrations applied` with no warning.

## Phase 2 ordering note

Cloud Run jobs that switch to per-role secrets must wait for the new
`secretAccessor` bindings (`google_secret_manager_secret_iam_member.accessor`),
which are replaced in the same plan. The jobs now `depends_on` that resource.
Before this, the first phase 2 apply raced IAM and the job updates failed with
"Permission denied on secret ... database-url-writer/versions/latest"; a second
plan showed the jobs already converged.
