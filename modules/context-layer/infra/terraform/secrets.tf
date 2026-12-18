resource "google_secret_manager_secret" "database_url" {
  secret_id = "database-url"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

resource "google_secret_manager_secret" "database_url_tcp" {
  secret_id = "database-url-tcp"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

resource "google_secret_manager_secret" "mcp_token" {
  count     = var.mcp_legacy_token_enabled ? 1 : 0
  secret_id = "mcp-auth-token"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

resource "google_secret_manager_secret" "icloud_username" {
  secret_id = "icloud-username"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

resource "google_secret_manager_secret" "icloud_app_password" {
  secret_id = "icloud-app-password"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

# MS-03 (C-06, AC5): the dedicated app-specific password for SMTP submission. It is
# NOT the IMAP password. There is deliberately no google_secret_manager_secret_version
# for it: Terraform never holds the value, and until the owner adds a version by hand
# the mail dispatcher is inert (it treats a missing version as not configured).
# Only the bridge VM service account may read it (one process, one account: there
# is no separate dispatcher account, F04 / D9, residual R-VM). Secret Manager data
# access logging (audit.tf) covers it: reads, writes and admin reads.
resource "google_secret_manager_secret" "icloud_smtp_app_password" {
  secret_id = "icloud-smtp-app-password"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

resource "google_secret_manager_secret" "plaud_token" {
  secret_id = "plaud-access-token"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

resource "google_secret_manager_secret_version" "database_url" {
  secret      = google_secret_manager_secret.database_url.id
  secret_data = local.database_url
}

resource "google_secret_manager_secret_version" "database_url_tcp" {
  secret = google_secret_manager_secret.database_url_tcp.id
  # Legacy: this was the Auth Proxy (127.0.0.1) URL for the Docker bridge.
  # Option C's worker reads database-url-writer instead and nobody is granted
  # this secret any more. It is kept so the secret and its versions are not
  # destroyed by this change; remove it in a later cleanup PR.
  secret_data = local.writer_url_tcp
}

resource "google_secret_manager_secret_version" "mcp_token" {
  count       = var.mcp_legacy_token_enabled ? 1 : 0
  secret      = google_secret_manager_secret.mcp_token[0].id
  secret_data = random_password.mcp.result
  lifecycle {
    ignore_changes = [secret_data]
  }
}

resource "google_secret_manager_secret" "mcp_tokens" {
  secret_id = "mcp-auth-tokens"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

resource "google_secret_manager_secret" "database_url_migrator" {
  secret_id = "database-url-migrator"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

resource "google_secret_manager_secret" "database_url_writer" {
  secret_id = "database-url-writer"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

resource "google_secret_manager_secret" "database_url_processor" {
  secret_id = "database-url-processor"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

# VL-01 created the secret resource; step 11 adds its version below
# (local.notes_url, like the other database-url-* versions).
resource "google_secret_manager_secret" "database_url_notes" {
  secret_id = "database-url-notes"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

# VL-04: read PAT for <your-github-user>/ai-context (Contents:R). No
# google_secret_manager_secret_version: the value is never in Terraform.
# Access is logged by the existing Secret Manager DATA_READ audit config.
resource "google_secret_manager_secret" "github_context_read_token" {
  secret_id = "github-context-read-token"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

# VL-04: kill-switch flag for NOTES embedding. No version in TF; missing
# means "not disabled". The notes-embed-cap function (step 10) adds a
# "true" version at the Vertex £10 cap. The VM may read it; only the
# function SA may add versions.
resource "google_secret_manager_secret" "notes_embedding_disabled" {
  secret_id = "notes-embedding-disabled"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

resource "google_secret_manager_secret" "database_url_mcp" {
  secret_id = "database-url-mcp"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

resource "google_secret_manager_secret_version" "mcp_tokens" {
  secret = google_secret_manager_secret.mcp_tokens.id
  secret_data = jsonencode({
    tokens = [{
      name       = "primary"
      hash       = sha256(random_password.mcp.result)
      created_at = "2026-01-01T00:00:00Z"
    }]
  })
  # Seed v1 enabled so Cloud Run `latest` mounts and rotate-mcp-token.sh work on
  # a fresh project. Once you add your real token via scripts/rotate-mcp-token.sh,
  # revoke `primary`; the script disables older versions and ignore_changes keeps
  # Terraform from re-enabling them.
  enabled = true
  lifecycle {
    # The rotation script adds versions and disables older versions. A later
    # apply must not clobber them or turn revoked versions back on.
    ignore_changes = [secret_data, enabled]
  }
}

resource "google_secret_manager_secret_version" "database_url_migrator" {
  secret      = google_secret_manager_secret.database_url_migrator.id
  secret_data = local.migrator_url
}

resource "google_secret_manager_secret_version" "database_url_writer" {
  secret      = google_secret_manager_secret.database_url_writer.id
  secret_data = local.writer_url
}

resource "google_secret_manager_secret_version" "database_url_processor" {
  secret      = google_secret_manager_secret.database_url_processor.id
  secret_data = local.processor_url
}

resource "google_secret_manager_secret_version" "database_url_notes" {
  secret      = google_secret_manager_secret.database_url_notes.id
  secret_data = local.notes_url
}

resource "google_secret_manager_secret_version" "database_url_mcp" {
  secret      = google_secret_manager_secret.database_url_mcp.id
  secret_data = local.mcp_db_url
}

# Placeholders so the first deploy can create Cloud Run jobs before the owner
# has loaded a real password. ignore_changes keeps a later version, added with
# gcloud, from being overwritten. REPLACE_ME and unused are treated as
# "not configured" by the connectors.
resource "google_secret_manager_secret_version" "icloud_username" {
  secret      = google_secret_manager_secret.icloud_username.id
  secret_data = "REPLACE_ME"
  lifecycle {
    ignore_changes = [secret_data]
  }
}

resource "google_secret_manager_secret_version" "icloud_app_password" {
  secret      = google_secret_manager_secret.icloud_app_password.id
  secret_data = "REPLACE_ME"
  # Seed v1 enabled so Cloud Run / worker latest-version lookups succeed on a
  # fresh project before real credentials are loaded. ignore_changes ensures
  # later out-of-band rotations and disabling of v1 are not reverted by apply.
  enabled = true
  lifecycle {
    ignore_changes = [secret_data, enabled]
  }
}

resource "google_secret_manager_secret_version" "plaud_token" {
  secret      = google_secret_manager_secret.plaud_token.id
  secret_data = "unused"
  lifecycle {
    ignore_changes = [secret_data]
  }
}

locals {
  # SA-RPT-36: the secret accessors the migrate job needs live in their own
  # resource (migrate_accessor), so the migrate job can depend on just these
  # and a -target=google_cloud_run_v2_job.migrate plan cannot pull in
  # unrelated secret IAM from the big accessor for_each below.
  migrate_accessors = merge({
    migrator_db = {
      secret = google_secret_manager_secret.database_url_migrator.id
      member = "serviceAccount:${google_service_account.migrator.email}"
    }
    }, var.migrate_bootstrap_enabled ? {
    migrator_bootstrap = {
      secret = google_secret_manager_secret.database_url.id
      member = "serviceAccount:${google_service_account.migrator.email}"
    }
  } : {})

  secret_accessors = merge({
    mcp_db = {
      secret = google_secret_manager_secret.database_url_mcp.id
      member = "serviceAccount:${google_service_account.mcp.email}"
    }
    # The housekeeping job: observe mode reads the read-only MCP database
    # URL, retention mode reads the retention URL (retention.tf). It has no
    # iCloud, Plaud, writer or processor secret.
    housekeeping_observe_db = {
      secret = google_secret_manager_secret.database_url_mcp.id
      member = "serviceAccount:${google_service_account.housekeeping.email}"
    }
    housekeeping_retention_db = {
      secret = google_secret_manager_secret.database_url_retention.id
      member = "serviceAccount:${google_service_account.housekeeping.email}"
    }
    mcp_tokens = {
      secret = google_secret_manager_secret.mcp_tokens.id
      member = "serviceAccount:${google_service_account.mcp.email}"
    }
    # The worker VM reads these at process start, into memory. It never
    # receives the postgres, migrator, or database-url-tcp secrets. It reads
    # database-url-processor for the processor task (brief 03). One service account serves
    # both units, so this is the union; the units separate by process, not by
    # identity (docs/RUNBOOK.md "Limits").
    bridge_db = {
      secret = google_secret_manager_secret.database_url_writer.id
      member = "serviceAccount:${google_service_account.bridge.email}"
    }
    # SA-402: the VM processor task (brief 03) reads database-url-processor
    # and keeps context_processor as its own role; nothing falls back to the
    # writer URL.
    bridge_processor = {
      secret = google_secret_manager_secret.database_url_processor.id
      member = "serviceAccount:${google_service_account.bridge.email}"
    }
    # VL-01: the VM notes-sync task (VL-02) reads database-url-notes and holds
    # context_notes as its own role. Its version holds local.notes_url (step 11).
    bridge_notes = {
      secret = google_secret_manager_secret.database_url_notes.id
      member = "serviceAccount:${google_service_account.bridge.email}"
    }
    bridge_github_context_read_token = {
      secret = google_secret_manager_secret.github_context_read_token.id
      member = "serviceAccount:${google_service_account.bridge.email}"
    }
    bridge_notes_embedding_disabled = {
      secret = google_secret_manager_secret.notes_embedding_disabled.id
      member = "serviceAccount:${google_service_account.bridge.email}"
    }
    bridge_icloud_user = {
      secret = google_secret_manager_secret.icloud_username.id
      member = "serviceAccount:${google_service_account.bridge.email}"
    }
    bridge_icloud_pass = {
      secret = google_secret_manager_secret.icloud_app_password.id
      member = "serviceAccount:${google_service_account.bridge.email}"
    }
    bridge_icloud_smtp_pass = {
      secret = google_secret_manager_secret.icloud_smtp_app_password.id
      member = "serviceAccount:${google_service_account.bridge.email}"
    }
    }, var.mcp_legacy_token_enabled ? {
    mcp_token = {
      secret = google_secret_manager_secret.mcp_token[0].id
      member = "serviceAccount:${google_service_account.mcp.email}"
    }
  } : {})
}

resource "google_secret_manager_secret_iam_member" "accessor" {
  for_each  = local.secret_accessors
  secret_id = each.value.secret
  role      = "roles/secretmanager.secretAccessor"
  member    = each.value.member
}

# The migrate job's own accessors (SA-RPT-36). Same role and members as before;
# moved.tf carries the existing bindings over, so nothing is destroyed.
resource "google_secret_manager_secret_iam_member" "migrate_accessor" {
  for_each  = local.migrate_accessors
  secret_id = each.value.secret
  role      = "roles/secretmanager.secretAccessor"
  member    = each.value.member
}

# MS-10: the approval service's only secret binding (count-gated with the service in approval.tf, default
# off). Its own database URL (context_approval) and nothing else: no SMTP, IMAP, dispatcher, iCloud or
# other database secret, no project-level role. The secret itself has no version in Terraform.
resource "google_secret_manager_secret_iam_member" "approval_db_url" {
  count     = local.approval_on ? 1 : 0
  secret_id = google_secret_manager_secret.database_url_approval[0].id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.approval[0].email}"
}

# MS-10c (Security Reviewer 70-r1, R-70-2): the R post-send notice mailer's own SMTP password. A container
# only: Terraform has no version and no secret_data for it, so it never holds the value. the owner adds
# a version by hand (a dedicated app-specific password, never the shared icloud-smtp-app-password;
# docs/RUNBOOK.md) before the approval service or R is enabled. The container is not count-gated
# so the version can exist first (Cloud Run refuses a revision whose secret_key_ref has no version).
# The accessor below is count-gated on approval_on.
resource "google_secret_manager_secret" "approval_notice" {
  secret_id = "approval-notice-smtp-password"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

# The approval service account is the only accessor, at the secret level (no project role). The
# bridge and every other account stay off it; the approval account stays off icloud-smtp-app-password.
resource "google_secret_manager_secret_iam_member" "approval_notice" {
  count     = local.approval_on ? 1 : 0
  secret_id = google_secret_manager_secret.approval_notice.id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.approval[0].email}"
}

# ADR-0016: the one-shot notice self-test job's account reads the same dedicated notice
# password and nothing else (no database URL, no owner secret). Count-gated on ops_jobs_enabled.
resource "google_secret_manager_secret_iam_member" "ops_notice_selftest" {
  count     = local.ops_on ? 1 : 0
  secret_id = google_secret_manager_secret.approval_notice.id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.ops_notice_selftest[0].email}"
}

# Round 84 / t422u: the context_dispatcher database URL secret, ready for a later targeted plan.
#
# A container only, like icloud-smtp-app-password and database-url-owner:
#   - there is NO google_secret_manager_secret_version: Terraform never holds the DSN. The version
#     is added by hand in a later, separately reviewed step (r59 style).
#   - there is NO google_sql_user and NO random_password for context_dispatcher: a provider
#     generated or supplied password would sit in Terraform state. The role is created by the
#     migrations (025); its login password is set by hand with the version.
#   - the only accessor is the bridge VM service account (the worker is one process with one
#     identity, F04 / D9, residual R-VM), at the secret level, in its own resource so a targeted
#     plan on this secret and accessor pulls in no unrelated IAM. No project role, no other account.
# Until a version exists the dispatchers stay inert (the worker cannot open the dispatcher pools).

resource "google_secret_manager_secret" "database_url_dispatcher" {
  secret_id = "database-url-dispatcher"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

resource "google_secret_manager_secret_iam_member" "dispatcher_db_url" {
  secret_id = google_secret_manager_secret.database_url_dispatcher.id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.bridge.email}"
}
