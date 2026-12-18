# Alerts that go with the public-IP default (use_cloud_nat = false).
# Admin Activity audit logs are always on, so these need no extra audit config.
# The log metrics exist even with manage_alerts = false. Routing is BUI-24
# (SA-RPT-111): severity on every policy, the critical channel or record-only.

# FILTER RULE (SA-440): these are Logging query language regexes inside a
# Terraform heredoc. A heredoc does NOT unescape, so "\\." is stored as two
# backslashes, which Logging reads as a literal backslash followed by any
# character: the filter then never matches. Write a literal dot as [.] and use
# no backslash at all. internal/fit checks this.
locals {
  firewall_change_filter = <<-EOT
    resource.type="gce_firewall_rule"
    protoPayload.methodName=~"compute[.]firewalls[.](insert|patch|update|delete)$"
  EOT

  # The VPC or its subnet being changed: a peering added or removed, a mode switch.
  # (There is no networks.update or subnetworks.update in the Compute API.)
  network_change_filter = <<-EOT
    (resource.type="gce_network" OR resource.type="gce_subnetwork")
    protoPayload.methodName=~"compute[.](networks|subnetworks)[.](insert|patch|delete|addPeering|removePeering|updatePeering|switchToCustomMode|expandIpCidrRange)$"
  EOT

  # Any control-plane change to the bridge VM: replacement (insert/delete, which
  # is how its public IP changes with use_cloud_nat = false), start/stop, public
  # IP or NIC edits, metadata (including the release pointer), network tags
  # (the egress deny-all is selected by tag, SA-441), service account, disks,
  # instance IAM, shielded VM, machine type and scheduling. The compute audit
  # log method name is "<version>.compute.instances.<method>" with version
  # v1, beta or alpha (https://cloud.google.com/compute/docs/audit-logging).
  bridge_vm_change_filter = <<-EOT
    resource.type="gce_instance"
    protoPayload.methodName=~"^(v1|beta|alpha)[.]compute[.]instances[.](insert|delete|start|stop|reset|addAccessConfig|deleteAccessConfig|updateNetworkInterface|setMetadata|setTags|setServiceAccount|attachDisk|detachDisk|setIamPolicy|updateShieldedInstanceConfig|setMachineType|setScheduling)$"
    protoPayload.resourceName=~"/instances/${google_compute_instance.bridge.name}$"
  EOT

  # c-18 split (Security Reviewer 14.22 / 14.23): the email policy skips setMetadata
  # calls that only modify context-release or context-processor-rate (release
  # and rate notices, record-only in
  # google_monitoring_alert_policy.bridge_release_notice). Any added or
  # removed key, or a modified key on the deny-list (startup-script, OS Login
  # or SSH keys, release-repo, the other context-* gating keys
  # context-dav-enabled, context-worker-enabled, context-notes-enabled,
  # context-reconcile-enabled, context-notes-embedder, context-imap-mailboxes, context-mail-dispatch-enabled, context-whatsapp-dispatch-enabled, context-send-from-address, context-attachments-enabled, context-attach-staging-bucket, user-data, or
  # container-image), still emails. A setMetadata that combines
  # context-release or context-processor-rate with any of those keys emails.
  # The log metric above keeps counting all of them.
  bridge_vm_notice_clause = <<-EOT
    (protoPayload.methodName=~"^(v1|beta|alpha)[.]compute[.]instances[.]setMetadata$"
     AND (protoPayload.metadata.instanceMetadataDelta.modifiedMetadataKeys="context-release" OR protoPayload.metadata.instanceMetadataDelta.modifiedMetadataKeys="context-processor-rate")
     AND NOT protoPayload.metadata.instanceMetadataDelta.addedMetadataKeys:*
     AND NOT protoPayload.metadata.instanceMetadataDelta.removedMetadataKeys:*
     AND NOT protoPayload.metadata.instanceMetadataDelta.modifiedMetadataKeys=("startup-script" OR "startup-script-url" OR "shutdown-script" OR "enable-oslogin" OR "enable-oslogin-2fa" OR "block-project-ssh-keys" OR "ssh-keys" OR "sshKeys" OR "release-repo" OR "context-dav-enabled" OR "context-worker-enabled" OR "context-notes-enabled" OR "context-reconcile-enabled" OR "context-notes-embedder" OR "context-imap-mailboxes" OR "context-mail-dispatch-enabled" OR "context-whatsapp-dispatch-enabled" OR "context-send-from-address" OR "context-attachments-enabled" OR "context-attach-staging-bucket" OR "user-data" OR "container-image"))
  EOT

  # Named exception (SA-RPT-66): a first add of context-imap-mailboxes on
  # context-bridge by the Terraform apply path. Used only to skip the
  # control-plane email; not folded into the release/rate notice (adding a
  # mailbox pin is not a release). Keep AND NOT addedMetadataKeys:* on the
  # notice clause above. A later modify of the pin, an add of any other key,
  # or an add of this key by any other principal (including the box user)
  # still emails.
  bridge_vm_pin_add_clause = <<-EOT
    (protoPayload.methodName=~"^(v1|beta|alpha)[.]compute[.]instances[.]setMetadata$"
     AND protoPayload.resourceName=~"/instances/${google_compute_instance.bridge.name}$"
     AND protoPayload.authenticationInfo.principalEmail="context-deployer@${var.project_id}.iam.gserviceaccount.com"
     AND protoPayload.metadata.instanceMetadataDelta.addedMetadataKeys="context-imap-mailboxes"
     AND NOT protoPayload.metadata.instanceMetadataDelta.addedMetadataKeys!="context-imap-mailboxes"
     AND NOT protoPayload.metadata.instanceMetadataDelta.addedMetadataKeys=("startup-script" OR "startup-script-url" OR "shutdown-script" OR "enable-oslogin" OR "enable-oslogin-2fa" OR "block-project-ssh-keys" OR "ssh-keys" OR "sshKeys" OR "release-repo" OR "context-dav-enabled" OR "context-worker-enabled" OR "context-notes-enabled" OR "context-reconcile-enabled" OR "context-notes-embedder" OR "context-attachments-enabled" OR "context-attach-staging-bucket" OR "user-data" OR "container-image" OR "context-release" OR "context-processor-rate")
     AND NOT protoPayload.metadata.instanceMetadataDelta.removedMetadataKeys:*
     AND NOT protoPayload.metadata.instanceMetadataDelta.modifiedMetadataKeys:*)
  EOT

  bridge_vm_email_filter = "${local.bridge_vm_change_filter}\nNOT ${local.bridge_vm_notice_clause}\nNOT ${local.bridge_vm_pin_add_clause}"
}

resource "google_logging_metric" "firewall_changes" {
  name        = "context_layer_firewall_rule_changes"
  description = "A VPC firewall rule was created, changed, or deleted."
  filter      = local.firewall_change_filter

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_logging_metric" "network_changes" {
  name        = "context_layer_network_changes"
  description = "A VPC network or subnetwork was created, changed, or deleted."
  filter      = local.network_change_filter

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_logging_metric" "bridge_access_config_changes" {
  name        = "context_layer_bridge_access_config_changes"
  description = "A control-plane change to the bridge VM (replace, start/stop, IP, metadata, tags, service account, disks, IAM, shielded VM, machine type, scheduling)."
  filter      = local.bridge_vm_change_filter

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_monitoring_alert_policy" "firewall_changes" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "VPC firewall rule changed"
  combiner     = "OR"
  severity     = "ERROR"

  conditions {
    display_name = "Firewall rule insert, patch, update, or delete"
    condition_matched_log {
      filter = local.firewall_change_filter
    }
  }

  alert_strategy {
    notification_rate_limit {
      period = "3600s"
    }
    auto_close = "3600s"
  }

  notification_channels = [google_monitoring_notification_channel.critical[0].id]

  documentation {
    content   = "A VPC firewall rule changed. The bridge VM relies on the deny-all ingress rule and an IAP-only SSH allow. Terraform is the only expected source of this change. Check who made it in Logs Explorer (Admin Activity)."
    mime_type = "text/markdown"
  }
}

resource "google_monitoring_alert_policy" "network_changes" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "VPC network changed"
  combiner     = "OR"
  severity     = "WARNING"

  conditions {
    display_name = "Network or subnetwork insert, patch, update, delete, or peering change"
    condition_matched_log {
      filter = local.network_change_filter
    }
  }

  alert_strategy {
    notification_rate_limit {
      period = "300s"
    }
    auto_close = "1800s"
  }

  # Record-only (Security Reviewer 14.20): the incident is still recorded, no email.
  # record-only: incident stays in the console and gcloud; BUI-24
  notification_channels = []

  documentation {
    content   = "The context-layer VPC or its subnet changed. Cloud SQL's private service access and the worker VM's firewall posture depend on it. Terraform is the only expected source. Check Logs Explorer (Admin Activity)."
    mime_type = "text/markdown"
  }
}

# Renamed from bridge_access_config_changes ("Bridge VM public IP changed"):
# that policy came up disabled at creation and ignored in-place updates
# (SA-444), so it is replaced by a new policy. create_before_destroy does not
# order a rename (the old address is a plain delete), so the old policy was
# deleted first. SA-444 hypothesis, UNVERIFIED: the update carried a 109-char
# condition display_name (API limit 100); the API answered OK but kept the
# old policy. Monitoring display names must be <= 100 characters.
resource "google_monitoring_alert_policy" "bridge_control_plane_changes" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "Bridge VM control-plane change"
  combiner     = "OR"
  severity     = "ERROR"
  enabled      = true

  conditions {
    display_name = "Control-plane change on context-bridge"
    condition_matched_log {
      filter = local.bridge_vm_email_filter
    }
  }

  alert_strategy {
    notification_rate_limit {
      period = "3600s"
    }
    auto_close = "3600s"
  }

  notification_channels = [google_monitoring_notification_channel.critical[0].id]

  documentation {
    content   = "A control-plane change was made to context-bridge: insert or delete (a replacement gives it a new ephemeral public IP), start, stop, accessConfig or NIC edit, setMetadata (also the release pointer), setTags (the egress deny-all is selected by tag), setServiceAccount, attachDisk, detachDisk, setIamPolicy, shielded VM, machine type or scheduling. Expected during a Terraform apply, a release (setMetadata) or a kill-switch stop. Anything else needs a look in Logs Explorer (Admin Activity)."
    mime_type = "text/markdown"
  }

  lifecycle {
    create_before_destroy = true
  }
}

# ---- Free host metrics (brief 07) -----------------------------------------
# compute.googleapis.com/instance/uptime is a non-chargeable Google Cloud
# metric. The alert fires when it is absent for 10 minutes, so a dead or
# stopped VM (including a kill-switch trip) is reported within minutes.
resource "google_monitoring_alert_policy" "bridge_uptime_absent" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "Worker VM down (no uptime metric)"
  combiner     = "OR"
  severity     = "CRITICAL"

  conditions {
    display_name = "context-bridge uptime absent for 10 minutes"
    condition_absent {
      filter   = "metric.type=\"compute.googleapis.com/instance/uptime\" AND resource.type=\"gce_instance\" AND resource.label.instance_id=\"${google_compute_instance.bridge.instance_id}\""
      duration = "600s"
      aggregations {
        alignment_period   = "60s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  alert_strategy {
    notification_prompts = ["OPENED"]
    auto_close           = "86400s"
  }

  notification_channels = [google_monitoring_notification_channel.critical[0].id]

  documentation {
    content   = "The worker VM context-bridge reports no uptime. It is stopped, crashed or being replaced. If the budget kill switch ran, this is expected: see docs/runbooks/billing-disabled.md before starting it. Otherwise check the instance status and the serial console."
    mime_type = "text/markdown"
  }
}

# Guest memory comes from the metrics-only Ops Agent (infra/vm/ops-agent-config.yaml).
# The e2-micro has 1 GiB and no swap; the unit's MemoryHigh is 550M. The
# percentage is a first guess to tune after the first month of real data.
resource "google_monitoring_alert_policy" "bridge_memory_high" {
  count        = var.manage_alerts ? 1 : 0
  display_name = "Worker VM memory high"
  combiner     = "OR"
  severity     = "WARNING"

  conditions {
    display_name = "context-bridge memory used above 85% for 15 minutes"
    condition_threshold {
      filter          = "metric.type=\"agent.googleapis.com/memory/percent_used\" AND resource.type=\"gce_instance\" AND resource.label.instance_id=\"${google_compute_instance.bridge.instance_id}\" AND metric.label.state=\"used\""
      comparison      = "COMPARISON_GT"
      threshold_value = 85
      duration        = "900s"
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_MEAN"
      }
    }
  }

  alert_strategy {
    auto_close = "86400s"
  }

  # record-only: incident stays in the console and gcloud; BUI-24
  notification_channels = []

  documentation {
    content   = "Guest memory on context-bridge is high. The worker is capped at MemoryHigh=550M / MemoryMax=650M; see the memory budget in docs/RUNBOOK.md and check the worker_heartbeat rss_mib in the journal. If the Ops Agent is down this alert goes silent, which is why the uptime alert also exists."
    mime_type = "text/markdown"
  }
}
