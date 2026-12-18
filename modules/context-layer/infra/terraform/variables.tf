variable "project_id" {
  type = string
}

variable "region" {
  type    = string
  default = "europe-west2"
}

variable "zone" {
  type    = string
  default = "europe-west2-a"
}

variable "container_image" {
  type        = string
  description = "Image to run, including the tag. Required; an empty value is not allowed."
  validation {
    condition     = length(var.container_image) > 0
    error_message = "container_image is required and must not be empty."
  }
}

variable "worker_enabled" {
  type        = bool
  description = "SA-421: written to VM metadata context-worker-enabled. The context-worker unit starts only when this is true (ExecCondition). A release can be installed while the unit stays inactive."
  default     = false
}

variable "dav_enabled" {
  type        = bool
  description = "SA-14.11 (e): written to VM metadata context-dav-enabled. The worker starts the CalDAV and CardDAV pollers only when this is true, read once at start: flip it, apply (in-place metadata update), then systemctl restart context-worker."
  default     = false
}

variable "notes_enabled" {
  type        = bool
  description = "Step 10: written to VM metadata context-notes-enabled. The worker registers notes-sync only when this is true, read once at start: flip it, apply (in-place metadata update), then systemctl restart context-worker. Turn on only after the notes Vertex kill switch (manage_notes_vertex_budget) is live."
  default     = false
}

variable "reconcile_enabled" {
  type        = bool
  description = "VL-05/step 11: written to VM metadata context-reconcile-enabled. The weekly tidy-up judge runs inside notes-sync only when this is true (and notes_enabled is true), read once at start: flip it, apply (in-place metadata update), then systemctl restart context-worker. Judge calls also need notes_vertex_enabled (VM SA contextVertexPredict). Default false; enablement is step 11 (T-2026-11-24-enable-auto-tidy-up)."
  default     = false
}

variable "processor_rate_per_minute" {
  type        = number
  description = "c-13: written to VM metadata context-processor-rate. The worker processor handles at most this many items a minute, read once at start: change it, apply (in-place metadata update), then systemctl restart context-worker. 1 to 300; the worker ignores anything else and falls back to 20. See docs/RUNBOOK.md, Processor rate."
  default     = 120

  validation {
    condition     = var.processor_rate_per_minute == floor(var.processor_rate_per_minute) && var.processor_rate_per_minute >= 1 && var.processor_rate_per_minute <= 300
    error_message = "processor_rate_per_minute must be a whole number from 1 to 300 (ingest.MaxRatePerMinute)."
  }
}

variable "sql_tier" {
  type        = string
  description = "Cloud SQL machine tier. db-f1-micro is the smallest. Use db-g1-small if the region rejects it."
  default     = "db-f1-micro"
}

variable "bridge_machine_type" {
  type        = string
  description = "Always-on worker VM (ADR-0005). e2-micro runs one Go binary under systemd; there is no Docker and no Cloud SQL proxy. 1 GiB of RAM is tight: watch memory."
  default     = "e2-micro"
}

variable "use_cloud_nat" {
  type        = bool
  description = "false (default): the worker VM has an ephemeral public IPv4 and no Cloud NAT is created. Ingress stays denied except IAP SSH, and Cloud SQL stays private-IP only. true: no VM public IP and egress through Cloud NAT (the PR #2 posture, about 1 GBP a month more)."
  default     = false
}

variable "embedder" {
  type        = string
  description = "hash (default, no model calls), vertex, or openai."
  default     = "hash"
}

variable "owner_emails" {
  type    = string
  default = "owner@example.com"
}

variable "send_from_address" {
  type        = string
  description = "MS-02: the fixed From address on email drafts (Cloud Run MCP) and worker VM metadata context-send-from-address. Empty disables draft_email and leaves the worker From unset. Not a secret. When set it must be a single bare lower-case email address. Sending stays disabled by the outbox.control row until separately enabled."
  default     = ""

  validation {
    condition     = var.send_from_address == "" || can(regex("^[a-z0-9._%+-]+@[a-z0-9.-]+\\.[a-z]{2,}$", var.send_from_address))
    error_message = "send_from_address must be empty or a single bare lower-case email address."
  }
}

variable "app_image" {
  type        = string
  description = "Image for every workload except the migrate job. Empty uses container_image. The upgrade deploy pins the image that is already serving for the first apply."
  default     = ""
}

variable "mcp_legacy_token_enabled" {
  type        = bool
  description = "When true, the mcp-auth-token secret exists and Cloud Run accepts it as a bearer token. Default false (RT-07): the secret, its version and its accessor binding are destroyed and the env var is unmounted. The value of that token is also the hash behind the registry entry named primary, so revoke primary with scripts/rotate-mcp-token.sh after adding a replacement; see docs/runbooks/security-retest-fixes.md."
  default     = false
}

variable "alert_email" {
  type        = string
  description = "Legacy (RT-03). Since BUI-24 (SA-RPT-111) it creates no Monitoring channel and gates no alert policy (see manage_alerts and alert_email_critical). Kept only for the disabled S3 OS Login filter and as a legacy default. Do not set it empty."
  default     = "owner-alerts@example.com"
}

variable "manage_alerts" {
  type        = bool
  description = "Create the alert policies and the critical Monitoring email channel (BUI-24, SA-RPT-111). Default true. Policy addresses stay <name>[0]."
  default     = true
}

variable "alert_email_critical" {
  type        = string
  description = "Cloud Monitoring email channel for CRITICAL/ERROR security and data-loss alerts (BUI-24, SA-RPT-111). Must be an address listed in owner_emails."
  default     = "owner@example.com"

  validation {
    condition     = contains([for e in split(",", var.owner_emails) : trimspace(e)], var.alert_email_critical)
    error_message = "alert_email_critical must be an owner address listed in owner_emails (BUI-24, SA-RPT-111)."
  }
}

variable "postgres_password_rotation" {
  type        = string
  description = "Keeper for the postgres password (RT-02). Change the value to rotate it: Terraform generates a new password, updates the Cloud SQL postgres user in place and writes a new database-url version (the old one is destroyed). Adding this keeper replaced the original password once on 2026-11-22."
  default     = "2026-11-22"
}

variable "migrate_bootstrap_enabled" {
  type        = bool
  description = "When true, the migrate job also mounts database-url (the postgres superuser URL) as DATABASE_URL_BOOTSTRAP and the migrator may read it. Needed only for the first run of 002_roles.sql on a database that does not have it yet (a clean install or the PR #2 cutover). Default false (RT-02): after 002 ran, context_migrator owns the tables and can read and write schema_migrations itself."
  default     = false
}

variable "billing_cap_invoker_enabled" {
  type        = bool
  description = "Grant the billing-cap trigger identity roles/run.invoker on an existing billing-cap Cloud Run service (SA-012, PR #13). Without it Pub/Sub push is refused with 403 and the budget notifications never reach the function. Default false for fresh installs (created automatically whenever manage_billing_cap is true). Set true only if the billing-cap function exists outside Terraform."
  default     = false
}

variable "schedulers_paused" {
  type        = bool
  default     = false
  description = "Pause every Cloud Scheduler job. Default false matches the live schedulers (ENABLED), so omitting the var never pauses housekeeping-observe or housekeeping-retain. Pass -var=schedulers_paused=true only as an explicit pause or kill-switch action. scripts/check-scheduler-plan.sh fails a plan that would pause a scheduler unexpectedly."
}

variable "operator_members" {
  type        = list(string)
  description = "IAM members, for example user:you@example.com, who may SSH to the worker VM over IAP with OS Login (roles/compute.osLogin, no sudo). Empty grants nobody."
  default     = []
}

# Egress allow-list for the worker VM (network.tf). Everything not listed is
# denied at priority 65000. These ranges are maintained by hand: see
# docs/RUNBOOK.md "Egress policy" for how to check them.
variable "egress_whatsapp_cidrs" {
  type        = list(string)
  description = "Meta ranges that WhatsApp Web endpoints use, tcp:443. Checked 2026-11-22 against RIPEstat announced-prefixes for AS32934 (the additions are all inside announced prefixes) and against what web/g/mmg/pps/static/v.whatsapp.net and graph.whatsapp.com resolve to (57.144.0.0/14). A wrong list fails closed and the bridge cannot connect; recheck per docs/RUNBOOK.md Egress policy."
  default = [
    "31.13.24.0/21",
    "31.13.64.0/18",
    "45.64.40.0/22",
    "57.144.0.0/14",
    "66.220.144.0/20",
    "69.63.176.0/20",
    "69.171.224.0/19",
    "74.119.76.0/22",
    "102.132.96.0/20",
    "103.4.96.0/22",
    "129.134.0.0/16",
    "157.240.0.0/16",
    "163.70.128.0/17",
    "173.252.64.0/18",
    "179.60.192.0/22",
    "185.60.216.0/22",
    "185.89.216.0/22",
    "204.15.20.0/22",
  ]
}

variable "egress_google_api_cidrs" {
  type        = list(string)
  description = "Google API and package-repo front-end ranges, tcp:443: Secret Manager, Artifact Registry (including its generic-file download used by context-update), OS Login, Cloud Logging and Monitoring, Cloud Storage (storage.googleapis.com), packages.cloud.google.com and dl.google.com (Ops Agent). 192.178.0.0/15 is the range Google now answers most of these names from (checked 2026-11-22 against goog.json and live DNS). 34.128.0.0/10, 104.154.0.0/15 and 34.3.0.0/23 are the official goog.json prefixes that cover the storage.googleapis.com front ends the worker was denied to at 13:35 GMT on 2026-12-02 (34.144.x, 34.153.x, 104.154.124/125, 34.3.0/1); not a catch-all 34.0.0.0/8, which includes customer GCE. Private Google Access was considered and not used: it does not cover packages.cloud.google.com or dl.google.com, and needs two private DNS zones and the DNS API. Google rotates ranges; the deny-all rule is logged so a miss is visible."
  default = [
    "64.233.160.0/19",
    "74.125.0.0/16",
    "108.177.0.0/17",
    "142.250.0.0/15",
    "172.217.0.0/16",
    "172.253.0.0/16",
    "173.194.0.0/16",
    "209.85.128.0/17",
    "216.58.192.0/19",
    "192.178.0.0/15",
    "216.239.32.0/19",
    "34.128.0.0/10",
    "104.154.0.0/15",
    "34.3.0.0/23",
  ]
}

variable "egress_os_update_cidrs" {
  type        = list(string)
  description = "Debian mirror and security CDN ranges, tcp:80 and tcp:443, for unattended-upgrades and the Ops Agent install. Fastly 151.101.0.0/16 and 146.75.0.0/16 (deb.debian.org answers from both), and 199.232.0.0/16. An empty list stops OS updates."
  default = [
    "146.75.0.0/16",
    "151.101.0.0/16",
    "199.232.0.0/16",
  ]
}

variable "retention_days" {
  type        = map(number)
  description = "Days to keep raw items per source (keys: email, whatsapp, plaud, calendar, contacts). Becomes RETENTION_DAYS_<SOURCE> on the housekeeping-retain job. Empty keeps everything. Read docs/PRIVACY.md first."
  default     = {}
  validation {
    condition     = alltrue([for k, v in var.retention_days : contains(["email", "whatsapp", "plaud", "calendar", "contacts"], k) && v >= 1 && v == floor(v)])
    error_message = "retention_days keys must be email, whatsapp, plaud, calendar or contacts, with whole numbers of days of at least 1."
  }
}

variable "manage_billing_cap" {
  type        = bool
  description = "Create and manage the Cloud Billing budget, Pub/Sub topic billing-cap, billing-cap service account and soft-stop function. Default false for fresh installs; opt in with manage_billing_cap=true and a real billing_account_id once ready. Once enabled it is one way: every later apply must keep passing true (deploy.sh reads MANAGE_BILLING_CAP), because false would plan to destroy them and prevent_destroy blocks that. See docs/runbooks/billing-disabled.md."
  default     = false
}

variable "billing_account_id" {
  type        = string
  description = "Billing account that holds the live budget. Used only when manage_billing_cap is true."
  default     = "000000-000000-000000"
}

variable "billing_budget_id" {
  type        = string
  description = "Live Cloud Billing budget id to import. Used only when manage_billing_cap is true."
  default     = "00000000-0000-0000-0000-000000000000"
}

variable "billing_cap_hard_stop_gbp" {
  type        = number
  description = "Hard-stop amount in whole GBP of actual monthly spend, net of credits. The budget amount; the kill switch acts only at or above it. The live budget is 35. GBP 20 is guidance and only alerts."
  default     = 35
  validation {
    condition     = var.billing_cap_hard_stop_gbp >= 21 && var.billing_cap_hard_stop_gbp <= 35 && floor(var.billing_cap_hard_stop_gbp) == var.billing_cap_hard_stop_gbp
    error_message = "billing_cap_hard_stop_gbp must be a whole number from 21 to the coded £35 hard stop (it can only be lowered)."
  }
}

variable "billing_cap_action" {
  type        = string
  description = "Kill-switch mechanism at the GBP 35 hard cap. Owner decision, 22 Nov 2026 15:00 GMT (Europe/London): default stop_spend — stop the VM, take MCP offline, pause the housekeeping schedulers, and keep billing linked. unlink also unlinks billing (destructive, owner-only). alert_only logs and changes nothing. Changing the mechanism is this one default."
  default     = "stop_spend"
  validation {
    condition     = contains(["stop_spend", "unlink", "alert_only"], var.billing_cap_action)
    error_message = "billing_cap_action must be stop_spend, unlink, or alert_only."
  }
}

variable "billing_cap_dry_run" {
  type        = bool
  description = "When true the function logs each step it would take and changes nothing, even if billing_cap_action is stop_spend or unlink. Rehearse after adoption and before any un-pause."
  default     = false
}

variable "billing_cap_source_bucket" {
  type        = string
  description = "Bucket that holds the function source zip, managed by Terraform. Empty means PROJECT_ID-billing-cap-src."
  default     = ""
}

variable "billing_cap_source_object" {
  type        = string
  description = "Object name of the uploaded zip of infra/billingcap (see the runbook). Used only when manage_billing_cap is true."
  default     = "billing-cap-source.zip"
}

variable "c18_oslogin_audit" {
  description = "Enable OS Login Data Access audit logs and the S3 alert (Security Reviewer 14.22 c-18). Default false: needs a Security Reviewer decision."
  type        = bool
  default     = false
}

variable "egress_github_cidrs" {
  type        = list(string)
  description = "IPv4 ranges for api.github.com, tcp:443. Snapshot of the GitHub meta `api` key (https://api.github.com/meta) taken 2026-11-23, IPv4 only, minus 185.199.108.0/22 (Pages). Refresh from the `api` key before apply (see docs/RUNBOOK.md). IPv6 is omitted: the VM uses IPv4 egress."
  default = [
    "192.30.252.0/22",
    "140.82.112.0/20",
    "143.55.64.0/20",
    "20.205.243.168/32",
    "20.87.245.6/32",
    "4.237.22.34/32",
    "4.228.31.149/32",
    "20.207.73.85/32",
    "20.27.177.116/32",
    "20.200.245.245/32",
    "20.175.192.149/32",
    "20.233.83.146/32",
    "20.29.134.17/32",
    "20.199.39.228/32",
    "20.217.135.0/32",
    "4.225.11.201/32",
    "20.250.119.72/32",
    "4.208.26.200/32",
    "20.26.156.210/32",
    "172.182.252.137/32",
    "4.249.131.166/32",
    "48.202.248.39/32",
    "48.204.201.2/32",
  ]
}

variable "manage_notes_vertex_budget" {
  type        = bool
  description = "STEP 10: create the Vertex-filtered Cloud Billing budgets at £3 (alert) and £10 (notes-embed kill) plus the kill-switch function. Requires billing.budgets.* on the billing account, which the deployer may lack today. Default false so a default apply does not need that permission. When true, notes_vertex_billing_service must be non-empty so the budgets are not project-wide. No payment-method or trial changes. See infra/terraform/notes_vertex_budget.tf."
  default     = false
}

variable "notes_vertex_billing_service" {
  type        = string
  description = "Cloud Billing service ID used to filter the Vertex £3/£10 budgets, for example services/SERVICE_ID. Required when manage_notes_vertex_budget is true (empty would make the budgets project-wide and fire on the ~£20 baseline)."
  default     = ""

  validation {
    condition     = !var.manage_notes_vertex_budget || length(trimspace(var.notes_vertex_billing_service)) > 0
    error_message = "manage_notes_vertex_budget=true requires a non-empty notes_vertex_billing_service so the £3/£10 budgets are not project-wide."
  }
}

variable "notes_vertex_enabled" {
  type        = bool
  description = "Grant contextVertexPredict to the worker (bridge) VM SA so it can call Vertex for notes embeddings. Default false: the MCP SA still has the role, but the more-exposed bridge VM does not until NOTES embedding is turned on."
  default     = false
}

# Step 11: hash (default) or vertex. Written to VM metadata context-notes-embedder
# and to the MCP service env NOTES_EMBEDDER. Default hash is safe for a fresh
# project; Deploy pins vertex to turn it on. Never openai (no production path).
# Flip, apply (in-place metadata / Cloud Run env), then restart the worker.
variable "notes_embedder" {
  type        = string
  description = "Notes embedder: hash (local, no bill) or vertex (gemini-embedding-001 in var.region, LedgerEmbedder only). Written to VM metadata context-notes-embedder and MCP env NOTES_EMBEDDER. Default hash; enablement is a Deploy pin."
  default     = "hash"

  validation {
    condition     = contains(["hash", "vertex"], var.notes_embedder)
    error_message = "notes_embedder must be hash or vertex."
  }
}


# SA-RPT-35 C-1 / SA-RPT-36 (c), widened in BUI-31 / Security Reviewer 31-r0: the default
# stays INBOX; setting INBOX,Sent enables the bounded 45-day iCloud Sent folder
# ingest (resolved only via the server's \Sent special-use flag). Written to VM
# metadata context-imap-mailboxes and read once at worker start (restart to
# apply). Any wider list still needs a reviewed PR that changes this validation.
variable "imap_mailboxes" {
  type        = string
  description = "IMAP mailboxes the worker reads, written to VM metadata context-imap-mailboxes. Must be INBOX (default) or INBOX,Sent (BUI-31 / Security Reviewer 31-r0, bounded 45-day \\Sent ingest); any other value is refused."
  default     = "INBOX"

  validation {
    condition     = contains(["INBOX", "INBOX,Sent"], var.imap_mailboxes)
    error_message = "imap_mailboxes must be exactly INBOX or INBOX,Sent (BUI-31 / Security Reviewer 31-r0)."
  }
}

# Round 84 / t422u. Each is off by default; a later reviewed targeted plan sets it and a cleanup plan
# unsets it. Nothing here sends, enables a channel or adds a secret version.

variable "mail_smtp_egress_enabled" {
  type        = bool
  description = "Enable the worker's tcp/587 egress rule to Apple (context-bridge-egress-apple-smtp: 17.0.0.0/8, tag context-bridge). Default false: the rule exists, logged and disabled. Turning it on is a reviewed targeted plan the owner reviews; it does not by itself send anything (the email control row, MAIL_DISPATCH_ENABLED, the SMTP secret version and the dispatcher database secret stay separate gates)."
  default     = false
}

variable "class_a_allowlist_open" {
  type        = bool
  description = "When true, the migrate job gets CLASS_A_ALLOWLIST_OPEN=true and CLASS_A_ALLOWLIST_OPEN_VERIFIED_BY, and one migrate run opens the class A gate for the test-window allowlist through outbox_class_a_gate_open_allowlist (migration 046, context_migrator only; already open is a no-op). Default false: neither variable is set and a normal migrate never opens the gate. Set it in one reviewed targeted plan, run migrate once, then unset it in a cleanup plan."
  default     = false
}

variable "class_a_allowlist_open_verified_by" {
  type        = string
  description = "The owner's words that authorise the class A allowlist open (the t422u fixture is \"Engineering Lead chat t422u, 1 Dec 2026 10:21 Europe/London\"). Used only when class_a_allowlist_open is true; 3 to 200 characters, no line break. Default empty."
  default     = ""
  validation {
    condition     = var.class_a_allowlist_open_verified_by == "" || (length(trimspace(var.class_a_allowlist_open_verified_by)) >= 3 && length(var.class_a_allowlist_open_verified_by) <= 200 && !can(regex("[\r\n]", var.class_a_allowlist_open_verified_by)))
    error_message = "class_a_allowlist_open_verified_by must be 3 to 200 characters with no line break."
  }
}

variable "channel_enable_allowlist" {
  type        = bool
  description = "When true, the migrate job gets CHANNEL_ENABLE_ALLOWLIST=true and CHANNEL_ENABLE_ALLOWLIST_VERIFIED_BY, and one migrate run enables the email and whatsapp send channels for the test window through outbox_control_enable_allowlist (migration 047, context_migrator only; only while the test-window allowlist is enforced and not empty; both already on is a no-op). Default false: neither variable is set and a normal migrate never enables a channel. Set it in one reviewed targeted plan, run migrate once, then unset it in a cleanup plan."
  default     = false
}

variable "channel_enable_allowlist_verified_by" {
  type        = string
  description = "The owner's words that authorise the test-window channel enable (the t422u fixture is \"Engineering Lead chat t422u, 1 Dec 2026 10:21 Europe/London\"). Used only when channel_enable_allowlist is true; 3 to 200 characters, no line break. Default empty."
  default     = ""
  validation {
    condition     = var.channel_enable_allowlist_verified_by == "" || (length(trimspace(var.channel_enable_allowlist_verified_by)) >= 3 && length(var.channel_enable_allowlist_verified_by) <= 200 && !can(regex("[\r\n]", var.channel_enable_allowlist_verified_by)))
    error_message = "channel_enable_allowlist_verified_by must be 3 to 200 characters with no line break."
  }
}

# Round 85 / t422u. Each is off or empty by default; a later reviewed targeted
# plan sets them. Nothing here sends on its own: outbox-control enable, the
# 587 rule, the dispatcher secret version and the class A gate stay separate.
variable "mail_dispatch_enabled" {
  type        = bool
  description = "Enable the worker mail dispatcher (VM metadata context-mail-dispatch-enabled, read once at start by worker.MailDispatchGate). Default false. A flip is a reviewed targeted plan; it does not send until outbox-control enable and the other send gates are already on."
  default     = false
}

variable "whatsapp_dispatch_enabled" {
  type        = bool
  description = "Enable the worker WhatsApp dispatcher (VM metadata context-whatsapp-dispatch-enabled, read once at start by worker.WhatsAppDispatchGate). Default false. A flip is a reviewed targeted plan; it does not send until outbox-control enable and the other send gates are already on."
  default     = false
}

variable "t422u_slot_preapprove" {
  type        = bool
  description = "When true, the migrate job gets T422U_SLOT_PREAPPROVE=true and T422U_SLOT_PREAPPROVE_VERIFIED_BY, and one migrate run pre-approves the three hash-bound t422u test-window slots through outbox_t422u_slot_preapprove (migration 048, context_migrator only; only while the test-window allowlist is enforced, not empty, and the three slots exist; already done is a no-op). Default false: neither variable is set and a normal migrate never pre-approves. Set it in one reviewed targeted plan, run migrate once, then unset it in a cleanup plan. The hook does not send; the 120 s hold, claim, notice and Sent APPEND run afterwards as usual."
  default     = false
}

variable "t422u_slot_preapprove_verified_by" {
  type        = string
  description = "The owner's words that authorise the t422u slot pre-approve (the t422u fixture is \"Engineering Lead chat t422u, 1 Dec 2026 10:21 Europe/London\"). Used only when t422u_slot_preapprove is true; 3 to 200 characters, no line break. Default empty."
  default     = ""
  validation {
    condition     = var.t422u_slot_preapprove_verified_by == "" || (length(trimspace(var.t422u_slot_preapprove_verified_by)) >= 3 && length(var.t422u_slot_preapprove_verified_by) <= 200 && !can(regex("[\r\n]", var.t422u_slot_preapprove_verified_by)))
    error_message = "t422u_slot_preapprove_verified_by must be 3 to 200 characters with no line break."
  }
}

variable "t422u_slot_rearm" {
  type        = bool
  description = "When true, the migrate job gets T422U_SLOT_REARM=true and T422U_SLOT_REARM_VERIFIED_BY, and one migrate run re-arms the three unclaimed hash-bound t422u slots and re-enables only the email and whatsapp channels through outbox_t422u_slot_rearm (migration 049, context_migrator only; only while the test-window allowlist is enforced, not empty, and the three slots exist; already done is a no-op; any claimed slot fails the job and writes nothing). Default false: neither variable is set and a normal migrate never re-arms or enables a channel. Set it in one reviewed targeted plan, run migrate once, then unset it in a cleanup plan. The hook does not send; the 120 s hold, claim, notice and Sent APPEND run afterwards as usual. Channel enable is this hook, not the owner CLI."
  default     = false
}

variable "t422u_slot_rearm_verified_by" {
  type        = string
  description = "The owner's words that authorise the t422u slot re-arm (the t422u fixture is \"Engineering Lead chat t422u, 1 Dec 2026 10:21 Europe/London\"). Used only when t422u_slot_rearm is true; 3 to 200 characters, no line break. Default empty."
  default     = ""
  validation {
    condition     = var.t422u_slot_rearm_verified_by == "" || (length(trimspace(var.t422u_slot_rearm_verified_by)) >= 3 && length(var.t422u_slot_rearm_verified_by) <= 200 && !can(regex("[\r\n]", var.t422u_slot_rearm_verified_by)))
    error_message = "t422u_slot_rearm_verified_by must be 3 to 200 characters with no line break."
  }
}

variable "t422u_email_retry" {
  type        = bool
  description = "When true, the migrate job gets T422U_EMAIL_RETRY=true and T422U_EMAIL_RETRY_VERIFIED_BY, and one migrate run retries the two failed t422u test emails once and enables only the email channel through outbox_t422u_email_retry (migration 052, context_migrator only; only while the test-window allowlist is enforced, not empty, and the three slots exist; slot 1 must be sent and slots 2 and 3 failed class_a_not_eligible before any mail was rendered or handed over, else retry_not_eligible; a second retry raises retry_exhausted; already done is a no-op). Default false: neither variable is set and a normal migrate never retries or enables a channel. Set it in one reviewed targeted plan, run migrate once, then unset it in a cleanup plan. The hook does not send; the 120 s hold, claim, notice and Sent APPEND run afterwards as usual. WhatsApp is never touched."
  default     = false
}

variable "t422u_email_retry_verified_by" {
  type        = string
  description = "The owner's words that authorise the t422u email retry. Used only when t422u_email_retry is true; 3 to 200 characters, no line break. Default empty."
  default     = ""
  validation {
    condition     = var.t422u_email_retry_verified_by == "" || (length(trimspace(var.t422u_email_retry_verified_by)) >= 3 && length(var.t422u_email_retry_verified_by) <= 200 && !can(regex("[\r\n]", var.t422u_email_retry_verified_by)))
    error_message = "t422u_email_retry_verified_by must be 3 to 200 characters with no line break."
  }
}

variable "t422u_email_retry2" {
  type        = bool
  description = "When true, the migrate job gets T422U_EMAIL_RETRY2=true and T422U_EMAIL_RETRY2_VERIFIED_BY, and one migrate run makes the second, single-use retry of the two t422u test emails and enables only the email channel through outbox_t422u_email_retry2 (migration 053, context_migrator only; only while the test-window allowlist is enforced, not empty, and the three slots exist; a queued post-send notice is a logged no-op that writes nothing; slot 1 must be sent, slot 2 failed auth_failed before any mail was rendered or handed over, slot 3 never claimed and no longer claimable, and email disabled, else retry_not_eligible; a second run raises retry_exhausted; already done is a no-op). Default false: neither variable is set and a normal migrate never retries or enables a channel. Set it in one reviewed targeted plan, run migrate once, then unset it in a cleanup plan. The hook does not send; the 120 s hold, claim, notice and Sent APPEND run afterwards as usual. WhatsApp is never touched."
  default     = false
}

variable "t422u_email_retry2_verified_by" {
  type        = string
  description = "The owner's fresh words that authorise the second t422u email retry (the first approval was used by migration 052). Used only when t422u_email_retry2 is true; 3 to 200 characters, no line break. Default empty."
  default     = ""
  validation {
    condition     = var.t422u_email_retry2_verified_by == "" || (length(trimspace(var.t422u_email_retry2_verified_by)) >= 3 && length(var.t422u_email_retry2_verified_by) <= 200 && !can(regex("[\r\n]", var.t422u_email_retry2_verified_by)))
    error_message = "t422u_email_retry2_verified_by must be 3 to 200 characters with no line break."
  }
}

variable "t422u_email_test3" {
  type        = bool
  description = "When true, the migrate job gets T422U_EMAIL_TEST3=true and T422U_EMAIL_TEST3_VERIFIED_BY, and one migrate run arms ONE more t422u test email and enables only the email channel through outbox_t422u_email_test3 (migration 054, context_migrator only; only while the test-window allowlist is enforced, not empty, and the three slots exist; a queued post-send notice or a reached R daily cap is a logged no-op that writes nothing; migration 053 must have run, slot 1 must be sent, slots 2 and 3 consumed and sent, nothing else approved or sending on email, and email disabled, else retry_not_eligible; it replaces only the consumed slot 3 with a fresh email_new slot 3; a second run raises retry_exhausted; already done is a no-op). Default false: neither variable is set and a normal migrate never arms a send or enables a channel. Set it in one reviewed targeted plan, run migrate once, then unset it in a cleanup plan. The hook does not send; the 120 s hold, claim, notice and Sent APPEND run afterwards as usual. WhatsApp is never touched."
  default     = false
}

variable "t422u_email_test3_verified_by" {
  type        = string
  description = "The owner's words that authorise the third t422u test email. Used only when t422u_email_test3 is true; 3 to 200 characters, no line break. Default empty."
  default     = ""
  validation {
    condition     = var.t422u_email_test3_verified_by == "" || (length(trimspace(var.t422u_email_test3_verified_by)) >= 3 && length(var.t422u_email_test3_verified_by) <= 200 && !can(regex("[\r\n]", var.t422u_email_test3_verified_by)))
    error_message = "t422u_email_test3_verified_by must be 3 to 200 characters with no line break."
  }
}

variable "attachments_enabled" {
  type        = bool
  description = "Round 106 / MS-08c: enables outbound email file attachments and inline CID photos, gates the private attach-staging bucket (attachments.tf) and passes ATTACHMENTS_ENABLED to MCP and context-attachments-enabled / context-attach-staging-bucket to the worker VM. Default true (per-draft Option R approval card stays the gate); set to false as an emergency off-switch so attachment staging, drafting and dispatch fail closed with policy_blocked while plain sends remain unchanged."
  default     = true
}

variable "ms08c_test" {
  type        = bool
  description = "When true, the migrate job gets MS08C_TEST=true, MS08C_TEST_VERIFIED_BY and MS08C_TEST_PARTS, and one migrate run creates and pre-approves one class F email_new test draft (inline JPEG + PDF) retiring consumed+sent slot 3 into test_window_slot_retired and inserting a fresh slot 3, enabling email only through outbox_ms08c_test (migration 055, context_migrator only). Default false: unset on a normal migrate. Never touches slot 1, slot 2, or WhatsApp."
  default     = false
}

variable "ms08c_test_verified_by" {
  type        = string
  description = "The owner's words that authorise the single Round 106 MS-08c attachment + inline live test. Used only when ms08c_test is true; 3 to 200 characters, no line break. Default empty."
  default     = ""
  validation {
    condition     = var.ms08c_test_verified_by == "" || (length(trimspace(var.ms08c_test_verified_by)) >= 3 && length(var.ms08c_test_verified_by) <= 200 && !can(regex("[\r\n]", var.ms08c_test_verified_by)))
    error_message = "ms08c_test_verified_by must be 3 to 200 characters with no line break."
  }
}

variable "ms08c_test_parts" {
  type        = string
  description = "JSON array of exactly two staged Part objects (one inline image/jpeg and one attachment application/pdf, printed by context attach-stage) for the single Round 106 MS-08c live test. Used only when ms08c_test is true; single line, no line break. Default empty."
  default     = ""
  validation {
    condition     = var.ms08c_test_parts == "" || !can(regex("[\r\n]", var.ms08c_test_parts))
    error_message = "ms08c_test_parts must be a single line with no line break."
  }
}

variable "ms08c_cloud_test" {
  type        = bool
  description = "When true, the migrate job gets MS08C_CLOUD_TEST=true, MS08C_CLOUD_TEST_VERIFIED_BY and MS08C_CLOUD_TEST_PARTS, and one migrate run creates and pre-approves one class F email_new test draft (inline JPEG + PDF, subject Cloud test: inline photo and PDF, please ignore) retiring a consumed sent or failed slot 3 into test_window_slot_retired and inserting a fresh slot 3, enabling email only through outbox_ms08c_cloud_test (migration 056, context_migrator only). Default false: unset on a normal migrate. Never touches slot 1, slot 2, or WhatsApp."
  default     = false
}

variable "ms08c_cloud_test_verified_by" {
  type        = string
  description = "The owner's words that authorise the single Round 106 cloud attachment + inline live test. Used only when ms08c_cloud_test is true; 3 to 200 characters, no line break. Default empty."
  default     = ""
  validation {
    condition     = var.ms08c_cloud_test_verified_by == "" || (length(trimspace(var.ms08c_cloud_test_verified_by)) >= 3 && length(var.ms08c_cloud_test_verified_by) <= 200 && !can(regex("[\r\n]", var.ms08c_cloud_test_verified_by)))
    error_message = "ms08c_cloud_test_verified_by must be 3 to 200 characters with no line break."
  }
}

variable "ms08c_cloud_test_parts" {
  type        = string
  description = "JSON array of exactly two staged Part objects (one inline image/jpeg and one attachment application/pdf, printed by context attach-stage) for the single Round 106 cloud live test. Used only when ms08c_cloud_test is true; single line, no line break. Default empty."
  default     = ""
  validation {
    condition     = var.ms08c_cloud_test_parts == "" || !can(regex("[\r\n]", var.ms08c_cloud_test_parts))
    error_message = "ms08c_cloud_test_parts must be a single line with no line break."
  }
}
