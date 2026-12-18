# Always-on worker VM (Option C, ADR-0005). One e2-micro runs `context worker`
# under systemd. There is no Docker and no Cloud SQL Auth Proxy: the worker
# dials Cloud SQL's private IP with sslmode=require, like Cloud Run.
# There is no instance schedule and the VM is never stopped to save money: the
# WhatsApp linked device must stay connected. desired_status is deliberately
# not set and is ignored (see lifecycle below), so an apply never restarts a VM
# that the spend-cap kill switch (brief 07) has stopped.
#
# One systemd unit, context-worker (`context worker`, user context-worker),
# runs the binary. context-update installs releases from Artifact Registry
# after verifying their SHA-256. The unit files are infra/vm/*.service;
# startup.sh.tftpl writes them to the VM. The Ops Agent runs metrics-only
# (infra/vm/ops-agent-config.yaml): logging receivers are off.

resource "google_compute_disk" "bridge_session" {
  name = "context-bridge-session"
  type = "pd-standard"
  zone = var.zone
  size = 10

  lifecycle {
    prevent_destroy = true
    # `type` forces replacement on a google_compute_disk. A deployment created
    # on pd-balanced (v0, PR #2) keeps its disk and its WhatsApp session: the
    # session disk is never replaced to change the disk type. New projects get
    # pd-standard from the value above. Snapshots are attached in snapshots.tf,
    # never through a resource_policies argument here.
    ignore_changes = [type]
  }
}

resource "google_compute_instance" "bridge" {
  name         = "context-bridge"
  machine_type = var.bridge_machine_type
  zone         = var.zone
  tags         = ["context-bridge"]

  boot_disk {
    initialize_params {
      image = "debian-cloud/debian-12"
      size  = 10
      type  = "pd-standard"
    }
  }

  attached_disk {
    source      = google_compute_disk.bridge_session.id
    device_name = "context-bridge-session"
  }

  # The only network interface. There is no default-network NIC.
  network_interface {
    network    = google_compute_network.main.id
    subnetwork = google_compute_subnetwork.main.id

    # Default (use_cloud_nat = false): one ephemeral public IPv4 for egress.
    # No static address is reserved. Ingress is still denied except IAP SSH,
    # and egress is limited to an allow-list (network.tf). With
    # use_cloud_nat = true there is no access_config and egress is Cloud NAT.
    dynamic "access_config" {
      for_each = var.use_cloud_nat ? [] : [1]
      content {}
    }
  }

  shielded_instance_config {
    enable_secure_boot          = true
    enable_vtpm                 = true
    enable_integrity_monitoring = true
  }

  service_account {
    email = google_service_account.bridge.email
    # Secret Manager has no narrower OAuth scope than cloud-platform.
    # Least privilege is the IAM on this account (iam.tf, secrets.tf):
    # logging.logWriter, monitoring.metricWriter, read on the release
    # repository, and accessor on four named secrets. Nothing else.
    scopes = ["https://www.googleapis.com/auth/cloud-platform"]
  }

  # Nothing here is a credential.
  metadata = {
    enable-oslogin         = "TRUE"
    block-project-ssh-keys = "TRUE"
    release-repo           = local.release_repo
    # Written by the release job (gcloud compute instances add-metadata) as
    # "version=<V> sha256=<hex>". Terraform only seeds it and then ignores it.
    # Rollback is changing this value to an earlier version.
    context-release = "none"
    # The unit's ExecCondition reads this. Not in ignore_changes: Terraform owns it.
    context-worker-enabled = tostring(var.worker_enabled)
    # SA-14.11 (e): the worker reads this at start (worker.DAVGate) and starts
    # the CalDAV/CardDAV pollers only when it is "true". In-place metadata
    # update; takes effect on `systemctl restart context-worker`. Not in
    # ignore_changes, and never in the startup script (ForceNew).
    context-dav-enabled = tostring(var.dav_enabled)
    # c-13: the processor's items-per-minute cap, read once at start by
    # worker.RateGate. Same rules as the DAV key: in-place metadata update,
    # not in ignore_changes, never in the startup script (ForceNew), applied
    # by `systemctl restart context-worker`.
    context-processor-rate = tostring(var.processor_rate_per_minute)
    # Step 10: notes-sync registers only when this is "true", read once at
    # start by worker.NotesGate. Same rules as the DAV key: in-place, not in
    # ignore_changes, never in the startup script or unit (ForceNew). On the
    # bridge_vm_notice_clause deny-list, so a flip always emails.
    context-notes-enabled = tostring(var.notes_enabled)
    # VL-05: the tidy-up judge runs only when this is "true", read once at
    # start by worker.ReconcileGate. Same rules as the notes key: in-place,
    # not in ignore_changes, never in the startup script or unit (ForceNew),
    # on the bridge_vm_notice_clause deny-list.
    context-reconcile-enabled = tostring(var.reconcile_enabled)
    # Step 11: notes embedder (hash|vertex), read once at start by
    # worker.NotesEmbedderGate. Same rules as the notes key: in-place, not in
    # ignore_changes, never in the startup script or unit (ForceNew), on the
    # bridge_vm_notice_clause deny-list.
    context-notes-embedder = var.notes_embedder
    # SA-RPT-35 C-1 / SA-RPT-36 (c): the IMAP mailbox list, read once at start
    # by worker.IMAPMailboxesGate (fails closed to INBOX). Same rules as the
    # notes key: in-place, not in ignore_changes, never in the startup script
    # or unit (ForceNew), on the bridge_vm_notice_clause deny-list.
    context-imap-mailboxes = var.imap_mailboxes
    # Round 85 / t422u: mail and WhatsApp dispatch switches, and the iCloud
    # From, read once at start by worker.MailDispatchGate,
    # worker.WhatsAppDispatchGate and worker.SendFromGate. Same rules as the
    # notes key: in-place, not in ignore_changes, never in the startup script
    # or unit (ForceNew), on the bridge_vm_notice_clause deny-list. Default
    # off / empty; a reviewed targeted plan turns them on. ICLOUD_APPEND_SENT
    # stays the binary default (true) and is not a metadata key.
    context-mail-dispatch-enabled     = tostring(var.mail_dispatch_enabled)
    context-whatsapp-dispatch-enabled = tostring(var.whatsapp_dispatch_enabled)
    context-send-from-address         = var.send_from_address
    # Round 106 / MS-08c: attachments emergency off-switch (default true per
    # the owner override t312u) and staging bucket name, read once at start by
    # worker.AttachmentsGate and worker.AttachBucketGate. In-place metadata
    # keys, never in ignore_changes or the startup script, and both are on the
    # bridge_vm_notice_clause and bridge_vm_pin_add_clause deny-lists.
    context-attachments-enabled   = tostring(var.attachments_enabled)
    context-attach-staging-bucket = var.attachments_enabled ? google_storage_bucket.attach_staging[0].name : ""
  }

  metadata_startup_script = templatefile("${path.module}/../vm/startup.sh.tftpl", {
    update_script       = file("${path.module}/../vm/context-update.sh")
    unit_worker         = file("${path.module}/../vm/context-worker.service")
    ops_agent_config    = file("${path.module}/../vm/ops-agent-config.yaml")
    unit_update_service = file("${path.module}/../vm/context-update.service")
    unit_update_timer   = file("${path.module}/../vm/context-update.timer")
  })

  scheduling {
    automatic_restart   = true
    on_host_maintenance = "MIGRATE"
  }

  allow_stopping_for_update = true

  lifecycle {
    # A stopped VM stays stopped after a kill-switch trip until a human starts
    # it. desired_status is never set to RUNNING in this module. The release
    # job owns the context-release metadata value.
    ignore_changes = [desired_status, metadata["context-release"]]
  }

  depends_on = [
    google_secret_manager_secret_version.database_url_writer,
    google_compute_router_nat.nat,
    google_sql_database_instance.main,
  ]
}

locals {
  release_repo = "projects/${var.project_id}/locations/${var.region}/repositories/${google_artifact_registry_repository.releases.repository_id}"
}

# Release repository (generic). The GitHub release job uploads
# context-<version>-linux-amd64 here and writes the version and SHA-256 to the
# VM's context-release metadata. The VM identity can read this repository and
# nothing else in Artifact Registry. Nothing writes to the VM from a laptop.
resource "google_artifact_registry_repository" "releases" {
  location      = var.region
  repository_id = "context-releases"
  format        = "GENERIC"
  description   = "Worker binaries. The VM installs one only after verifying its SHA-256."
}

resource "google_artifact_registry_repository_iam_member" "bridge_release_reader" {
  location   = google_artifact_registry_repository.releases.location
  repository = google_artifact_registry_repository.releases.name
  role       = "roles/artifactregistry.reader"
  member     = "serviceAccount:${google_service_account.bridge.email}"
}

# The first Option C commit used a release bucket. It is forgotten, not
# destroyed: a bucket that already holds a binary is left alone.
removed {
  from = google_storage_bucket.releases
  lifecycle {
    destroy = false
  }
}

# Operators: SSH over IAP with OS Login, no sudo (roles/compute.osLogin, never
# osAdminLogin). Pairing needs sudo -u context-worker: see docs/RUNBOOK.md
# for the temporary grant, which is made by hand and not here.
resource "google_compute_instance_iam_member" "operator_os_login" {
  for_each      = toset(var.operator_members)
  project       = var.project_id
  zone          = google_compute_instance.bridge.zone
  instance_name = google_compute_instance.bridge.name
  role          = "roles/compute.osLogin"
  member        = each.value

  # SA-430: an instance's IAM policy is deleted with the instance, and these
  # members are keyed by instance name, so Terraform would not re-create them
  # when the VM is replaced. Re-create them whenever the instance is replaced.
  lifecycle {
    replace_triggered_by = [google_compute_instance.bridge.id]
  }
}

resource "google_iap_tunnel_instance_iam_member" "operator_tunnel" {
  for_each = toset(var.operator_members)
  project  = var.project_id
  zone     = google_compute_instance.bridge.zone
  instance = google_compute_instance.bridge.name
  role     = "roles/iap.tunnelResourceAccessor"
  member   = each.value

  # SA-430: an instance's IAM policy is deleted with the instance, and these
  # members are keyed by instance name, so Terraform would not re-create them
  # when the VM is replaced. Re-create them whenever the instance is replaced.
  lifecycle {
    replace_triggered_by = [google_compute_instance.bridge.id]
  }
}

# OS Login on a VM that runs as a service account needs actAs on that account.
resource "google_service_account_iam_member" "operator_act_as_bridge" {
  for_each           = toset(var.operator_members)
  service_account_id = google_service_account.bridge.name
  role               = "roles/iam.serviceAccountUser"
  member             = each.value
}
