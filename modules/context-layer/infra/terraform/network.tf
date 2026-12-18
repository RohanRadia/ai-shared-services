resource "google_project_service" "services" {
  for_each = toset([
    "servicenetworking.googleapis.com",
    "compute.googleapis.com",
    "storage.googleapis.com",
    "iap.googleapis.com",
    "oslogin.googleapis.com",
  ])
  service            = each.value
  disable_on_destroy = false
}

resource "google_compute_network" "main" {
  name                    = "context-layer"
  auto_create_subnetworks = false
  # Explicit so a manual GLOBAL toggle shows up as drift. Private services
  # access does not need GLOBAL routing; see docs/runbooks/cloud-sql-private-ip-return-route.md.
  routing_mode = "REGIONAL"
  depends_on   = [google_project_service.services]
}

resource "google_compute_subnetwork" "main" {
  name                     = "context-layer"
  ip_cidr_range            = "10.8.0.0/20"
  region                   = var.region
  network                  = google_compute_network.main.id
  private_ip_google_access = true
}

# Private Service Access for Cloud SQL. /16 is the range Google peers.
resource "google_compute_global_address" "psa" {
  name          = "context-layer-psa"
  purpose       = "VPC_PEERING"
  address_type  = "INTERNAL"
  prefix_length = 16
  address       = "10.90.0.0"
  network       = google_compute_network.main.id
}

resource "google_service_networking_connection" "private" {
  network                 = google_compute_network.main.id
  service                 = "servicenetworking.googleapis.com"
  reserved_peering_ranges = [google_compute_global_address.psa.name]

  depends_on = [google_project_service.services]
}

# Export routes to the Service Networking producer so Cloud SQL can send
# return traffic to this VPC. Without this, Connectivity Tests report
# NO_VALID_ROUTE_FROM_GOOGLE_MANAGED_NETWORK_TO_DESTINATION (forward
# path is fine; SYN-ACKs never come back).
resource "google_compute_network_peering_routes_config" "psa" {
  peering = google_service_networking_connection.private.peering
  network = google_compute_network.main.name

  import_custom_routes = true
  export_custom_routes = true
}

# Two mutually exclusive NATs cover the context-layer subnet (never both):
#
# - google_compute_router_nat.nat exists only when use_cloud_nat = true (the
#   worker VM has no public IP and egresses through it).
# - google_compute_router_nat.direct_vpc exists in the default (use_cloud_nat =
#   false, the worker keeps its ephemeral public IPv4, which GCE uses instead of
#   NAT). Cloud Run workloads on Direct VPC egress with ALL_TRAFFIC (the approval
#   service and the context-ops-notice-selftest job, tag context-approval) have
#   no external IP, so without a NAT their public destinations (Apple SMTP 587)
#   are blackholed. Services and jobs on PRIVATE_RANGES_ONLY send public traffic
#   on Cloud Run's own path and do not use either NAT.
#
# The firewall is still the egress control: NAT only translates the source of
# packets the firewall already allowed (tcp/587 to 17.0.0.0/8 for tag
# context-approval; the deny-all at 65000 drops every other port and range).
# NAT does not widen that.
resource "google_compute_router" "nat" {
  count   = var.use_cloud_nat ? 1 : 0
  name    = "context-layer"
  region  = var.region
  network = google_compute_network.main.id
}

resource "google_compute_router_nat" "nat" {
  count                              = var.use_cloud_nat ? 1 : 0
  name                               = "context-layer"
  router                             = google_compute_router.nat[0].name
  region                             = var.region
  nat_ip_allocate_option             = "AUTO_ONLY"
  source_subnetwork_ip_ranges_to_nat = "LIST_OF_SUBNETWORKS"

  subnetwork {
    name                    = google_compute_subnetwork.main.id
    source_ip_ranges_to_nat = ["ALL_IP_RANGES"]
  }

  log_config {
    enable = true
    filter = "ERRORS_ONLY"
  }
}

# Direct VPC NAT for the default layout (see above). count is the inverse of
# use_cloud_nat so it never overlaps the NAT above on the same subnet.
resource "google_compute_router" "direct_vpc" {
  count   = var.use_cloud_nat ? 0 : 1
  name    = "context-layer-direct-vpc"
  region  = var.region
  network = google_compute_network.main.id
}

# One reserved regional external IPv4 for that NAT (MANUAL_ONLY). SMTP EHLO is
# the RFC 5321 address literal of this IP, injected as SMTP_EHLO on the
# approval service and the notice self-test job (local.smtp_ehlo). Worker is
# untouched: it keeps its own ephemeral public IP when use_cloud_nat is false.
resource "google_compute_address" "direct_vpc_nat" {
  count        = var.use_cloud_nat ? 0 : 1
  name         = "context-layer-direct-vpc-nat"
  region       = var.region
  address_type = "EXTERNAL"
}

resource "google_compute_router_nat" "direct_vpc" {
  count  = var.use_cloud_nat ? 0 : 1
  name   = "context-layer-direct-vpc"
  router = google_compute_router.direct_vpc[0].name
  region = var.region
  # MANUAL_ONLY with the reserved address above: the EHLO literal must be the
  # NAT source IPv4 actually used, which AUTO_ONLY cannot promise (and may
  # allocate no IP while idle). Switching AUTO_ONLY → MANUAL_ONLY drops
  # in-flight mappings; none are expected (get-nat-ip-info is empty).
  nat_ip_allocate_option             = "MANUAL_ONLY"
  nat_ips                            = [google_compute_address.direct_vpc_nat[0].self_link]
  source_subnetwork_ip_ranges_to_nat = "LIST_OF_SUBNETWORKS"

  # Only the context-layer subnet (10.8.0.0/20), never ALL_SUBNETWORKS_*.
  subnetwork {
    name                    = google_compute_subnetwork.main.id
    source_ip_ranges_to_nat = ["ALL_IP_RANGES"]
  }

  # ERRORS_ONLY is cheap and enough once connectivity works; ALL would mostly
  # add log volume.
  log_config {
    enable = true
    filter = "ERRORS_ONLY"
  }
}

# ---- ingress ---------------------------------------------------------------
# Exactly two ingress rules exist in this module: an explicit deny-all at
# priority 65000 and one allow, tcp:22 from the IAP range to the worker VM.
# internal/fit fails if a third appears or if any allow has another source.
resource "google_compute_firewall" "deny_ingress" {
  name        = "context-layer-deny-ingress"
  network     = google_compute_network.main.id
  description = "Explicit deny for all ingress. The only allow rule is IAP SSH."
  direction   = "INGRESS"
  priority    = 65000

  deny {
    protocol = "all"
  }

  source_ranges = ["0.0.0.0/0"]
}

resource "google_compute_firewall" "iap_ssh" {
  name        = "context-bridge-iap-ssh"
  network     = google_compute_network.main.id
  description = "SSH via Identity-Aware Proxy only. No other ingress is allowed, with or without a VM public IP."
  direction   = "INGRESS"
  priority    = 1000

  allow {
    protocol = "tcp"
    ports    = ["22"]
  }

  source_ranges = ["35.235.240.0/20"]
  target_tags   = ["context-bridge"]
}

# ---- egress ----------------------------------------------------------------
# The worker VM may reach only what it needs; everything else is denied at
# priority 65000. Rules are scoped to the context-bridge tag so Cloud Run's
# Direct VPC egress on the same subnet is unaffected. Firewall rules are
# stateful: replies to IAP SSH and to allowed connections need no rule. The
# metadata server (169.254.169.254) is not subject to VPC firewall rules.
#
# Gaps (docs/RUNBOOK.md): destinations are IP ranges, not hostnames, so the
# Apple, Meta, Google and Debian lists drift; a per-unit egress policy is not
# possible because both units share one network identity.
resource "google_compute_firewall" "egress_apple" {
  name               = "context-bridge-egress-apple"
  network            = google_compute_network.main.id
  description        = "IMAP (993) and CalDAV/CardDAV (443) to Apple, 17.0.0.0/8."
  direction          = "EGRESS"
  priority           = 1000
  destination_ranges = ["17.0.0.0/8"]
  target_tags        = ["context-bridge"]

  allow {
    protocol = "tcp"
    ports    = ["993", "443"]
  }
}

# MS-03 (C-05): SMTP submission to Apple. A separate rule so the Apple rule above
# keeps exactly 993 and 443 (internal/fit pins both). It is created DISABLED and
# logged: nothing can reach port 587 until the owner reviews a plan that flips
# `disabled` and applies it. Disabling it again is the network-level kill switch
# for outgoing mail. Destinations are 17.0.0.0/8 (IPv4 only), the same recorded
# exception as the rule above: Apple's submission addresses are not published as
# a short stable list; the MS-00 DNS findings should replace this with the
# specific CIDRs of smtp.mail.me.com before the rule is enabled (docs/RUNBOOK.md).
resource "google_compute_firewall" "egress_apple_smtp" {
  name               = "context-bridge-egress-apple-smtp"
  network            = google_compute_network.main.id
  description        = "SMTP submission (587, STARTTLS) to Apple for the mail dispatcher. DISABLED until the owner enables it (MS-03)."
  direction          = "EGRESS"
  priority           = 1000
  destination_ranges = ["17.0.0.0/8"]
  target_tags        = ["context-bridge"]
  # Round 84: a variable, default false, so a later reviewed targeted plan can enable this one rule.
  # A default plan keeps it disabled; nothing else about the rule changes.
  disabled = !var.mail_smtp_egress_enabled

  allow {
    protocol = "tcp"
    ports    = ["587"]
  }

  log_config {
    metadata = "INCLUDE_ALL_METADATA"
  }
}

resource "google_compute_firewall" "egress_sql" {
  name               = "context-bridge-egress-sql"
  network            = google_compute_network.main.id
  description        = "Cloud SQL over Private Service Access, port 5432."
  direction          = "EGRESS"
  priority           = 1000
  destination_ranges = [format("%s/%d", google_compute_global_address.psa.address, google_compute_global_address.psa.prefix_length)]
  target_tags        = ["context-bridge"]

  allow {
    protocol = "tcp"
    ports    = ["5432"]
  }
}

resource "google_compute_firewall" "egress_google_apis" {
  name               = "context-bridge-egress-google-apis"
  network            = google_compute_network.main.id
  description        = "Secret Manager, Artifact Registry, OS Login, Logging, Monitoring, and Vertex AI (europe-west2-aiplatform.googleapis.com) over 443."
  direction          = "EGRESS"
  priority           = 1000
  destination_ranges = var.egress_google_api_cidrs
  target_tags        = ["context-bridge"]

  allow {
    protocol = "tcp"
    ports    = ["443"]
  }
}

resource "google_compute_firewall" "egress_whatsapp" {
  name               = "context-bridge-egress-whatsapp"
  network            = google_compute_network.main.id
  description        = "WhatsApp Web endpoints (Meta ranges) over 443."
  direction          = "EGRESS"
  priority           = 1000
  destination_ranges = var.egress_whatsapp_cidrs
  target_tags        = ["context-bridge"]

  allow {
    protocol = "tcp"
    ports    = ["443"]
  }
}

resource "google_compute_firewall" "egress_github" {
  name               = "context-bridge-egress-github"
  network            = google_compute_network.main.id
  description        = "GitHub API (api.github.com) over 443. CIDRs from var.egress_github_cidrs (meta api IPv4 minus 185.199.108.0/22)."
  direction          = "EGRESS"
  priority           = 1000
  destination_ranges = var.egress_github_cidrs
  target_tags        = ["context-bridge"]

  allow {
    protocol = "tcp"
    ports    = ["443"]
  }
}

resource "google_compute_firewall" "egress_os_updates" {
  name               = "context-bridge-egress-os-updates"
  network            = google_compute_network.main.id
  description        = "Debian mirrors and security CDN for unattended-upgrades."
  direction          = "EGRESS"
  priority           = 1000
  destination_ranges = var.egress_os_update_cidrs
  target_tags        = ["context-bridge"]

  allow {
    protocol = "tcp"
    ports    = ["80", "443"]
  }
}

# Name resolution goes to the metadata server, which firewalls do not filter.
# This rule only keeps it working if a resolver is ever set explicitly.
resource "google_compute_firewall" "egress_dns" {
  name               = "context-bridge-egress-dns"
  network            = google_compute_network.main.id
  description        = "DNS to the GCE metadata resolver only."
  direction          = "EGRESS"
  priority           = 1000
  destination_ranges = ["169.254.169.254/32"]
  target_tags        = ["context-bridge"]

  allow {
    protocol = "udp"
    ports    = ["53"]
  }
}

resource "google_compute_firewall" "egress_deny_all" {
  name               = "context-bridge-egress-deny-all"
  network            = google_compute_network.main.id
  description        = "Deny all other egress from the worker VM. Replaces the implicit allow-all egress."
  direction          = "EGRESS"
  priority           = 65000
  destination_ranges = ["0.0.0.0/0"]
  target_tags        = ["context-bridge"]

  # Log only what this rule denies, so an allow-list miss is visible. Allow
  # rules are not logged. EXCLUDE_ALL_METADATA keeps the entries small.
  log_config {
    metadata = "EXCLUDE_ALL_METADATA"
  }

  deny {
    protocol = "all"
  }
}

# Approval-notice egress (tag context-approval only). Count-gated with the
# approval service. ALL_TRAFFIC on that service would otherwise inherit the
# VPC implicit allow-all; this is the same allow-list + deny-all pattern as
# the worker, but does not enable context-bridge-egress-apple-smtp.
resource "google_compute_firewall" "egress_approval_apple_587" {
  count              = local.approval_on ? 1 : 0
  name               = "context-approval-egress-apple-587"
  network            = google_compute_network.main.id
  description        = "Apple iCloud Mail submission (tcp/587, STARTTLS) for the approval notice path only."
  direction          = "EGRESS"
  priority           = 1000
  destination_ranges = ["17.0.0.0/8"]
  target_tags        = ["context-approval"]

  allow {
    protocol = "tcp"
    ports    = ["587"]
  }

  log_config {
    metadata = "INCLUDE_ALL_METADATA"
  }
}

resource "google_compute_firewall" "egress_approval_sql" {
  count              = local.approval_on ? 1 : 0
  name               = "context-approval-egress-sql"
  network            = google_compute_network.main.id
  description        = "Cloud SQL over Private Service Access, port 5432."
  direction          = "EGRESS"
  priority           = 1000
  destination_ranges = [format("%s/%d", google_compute_global_address.psa.address, google_compute_global_address.psa.prefix_length)]
  target_tags        = ["context-approval"]

  allow {
    protocol = "tcp"
    ports    = ["5432"]
  }
}

resource "google_compute_firewall" "egress_approval_google_apis" {
  count              = local.approval_on ? 1 : 0
  name               = "context-approval-egress-google-apis"
  network            = google_compute_network.main.id
  description        = "Secret Manager, Artifact Registry, Logging, and Monitoring over 443."
  direction          = "EGRESS"
  priority           = 1000
  destination_ranges = var.egress_google_api_cidrs
  target_tags        = ["context-approval"]

  allow {
    protocol = "tcp"
    ports    = ["443"]
  }
}

# Name resolution goes to the metadata server, which firewalls do not filter.
# This rule only keeps it working if a resolver is ever set explicitly.
resource "google_compute_firewall" "egress_approval_dns" {
  count              = local.approval_on ? 1 : 0
  name               = "context-approval-egress-dns"
  network            = google_compute_network.main.id
  description        = "DNS to the GCE metadata resolver only."
  direction          = "EGRESS"
  priority           = 1000
  destination_ranges = ["169.254.169.254/32"]
  target_tags        = ["context-approval"]

  allow {
    protocol = "udp"
    ports    = ["53"]
  }
}

resource "google_compute_firewall" "egress_approval_deny_all" {
  count              = local.approval_on ? 1 : 0
  name               = "context-approval-egress-deny-all"
  network            = google_compute_network.main.id
  description        = "Deny all other egress from context-approval. Replaces the implicit allow-all egress under ALL_TRAFFIC."
  direction          = "EGRESS"
  priority           = 65000
  destination_ranges = ["0.0.0.0/0"]
  target_tags        = ["context-approval"]

  # Log only what this rule denies, so an allow-list miss is visible. Allow
  # rules are not logged, except the 587 notice rule above.
  log_config {
    metadata = "EXCLUDE_ALL_METADATA"
  }

  deny {
    protocol = "all"
  }
}
