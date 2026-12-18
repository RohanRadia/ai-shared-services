# Daily snapshot of the WhatsApp session disk only. The disk resource in
# vm.tf is not given a resource_policies argument: this attachment calls
# addResourcePolicies and does not replace google_compute_disk.bridge_session.
# The boot disk is not snapshotted.
#
# A snapshot of this disk holds the WhatsApp device keys. APPLY_RETENTION_POLICY
# makes the 7-day retention apply even if the disk is deleted, so the keys do
# not outlive it indefinitely. No role in this module grants compute.snapshots.*
# to anyone day to day; restoring is a break-glass task (docs/RUNBOOK.md).
#
# start_time is UTC. 03:00 UTC is 03:00 Europe/London in winter (GMT) and
# 04:00 in summer (BST). Option C keeps the VM always on, so the snapshot is
# taken while the worker runs. SQLite WAL makes a crash-consistent copy
# recoverable; do not assume the VM is stopped.
resource "google_compute_resource_policy" "session_snapshots" {
  name   = "context-bridge-session-daily"
  region = var.region

  snapshot_schedule_policy {
    schedule {
      daily_schedule {
        days_in_cycle = 1
        start_time    = "03:00"
      }
    }
    retention_policy {
      max_retention_days    = 7
      on_source_disk_delete = "APPLY_RETENTION_POLICY"
    }
    snapshot_properties {
      storage_locations = [var.region]
      guest_flush       = false
      labels = {
        disk    = "context-bridge-session"
        purpose = "whatsapp-session"
      }
    }
  }
}

resource "google_compute_disk_resource_policy_attachment" "session_snapshots" {
  name = google_compute_resource_policy.session_snapshots.name
  disk = google_compute_disk.bridge_session.name
  zone = google_compute_disk.bridge_session.zone
}
