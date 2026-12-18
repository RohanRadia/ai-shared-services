resource "random_password" "db" {
  length  = 32
  special = false
  keepers = {
    rotation = var.postgres_password_rotation
  }
}

resource "random_password" "mcp" {
  length  = 48
  special = false
}

resource "random_password" "migrator" {
  length  = 32
  special = false
}

resource "random_password" "writer" {
  length  = 32
  special = false
}

resource "random_password" "processor" {
  length  = 32
  special = false
}

# VL-01: the context_notes login. Step 11: local.notes_url (same shape as the
# processor URL) is written to database-url-notes by Terraform. It is not in
# cloud_run_db_urls: only the VM notes-sync task reads it.
resource "random_password" "notes" {
  length  = 32
  special = false
}

resource "random_password" "mcp_db" {
  length  = 32
  special = false
}

resource "google_sql_database_instance" "main" {
  name                = "context-layer"
  region              = var.region
  database_version    = "POSTGRES_16"
  deletion_protection = true

  settings {
    tier                        = var.sql_tier
    edition                     = "ENTERPRISE"
    availability_type           = "ZONAL"
    deletion_protection_enabled = true
    disk_type                   = "PD_SSD"
    disk_size                   = 10
    disk_autoresize             = true
    disk_autoresize_limit       = 50

    backup_configuration {
      enabled                        = true
      point_in_time_recovery_enabled = true
      start_time                     = "02:00"
      transaction_log_retention_days = 7
      backup_retention_settings {
        retained_backups = 7
        retention_unit   = "COUNT"
      }
    }

    # Private IP is an in-place update. ipv4_enabled = false removes the
    # public address on the existing instance; it does not replace it.
    # The instance restarts once while the address and the log flags change.
    ip_configuration {
      ipv4_enabled                                  = false
      private_network                               = google_compute_network.main.id
      ssl_mode                                      = "ENCRYPTED_ONLY"
      enable_private_path_for_google_cloud_services = true
    }

    # Connection lines only. log_statement=none (not ddl): Cloud SQL's own
    # docs warn that any value other than none can log statements that contain
    # passwords. ddl logged an unmasked ALTER ROLE PASSWORD into postgres.log
    # (SA-RPT-73). pgaudit stays off so INSERT parameters are not written to
    # Cloud Logging. log_min_duration_statement is unset (default -1).
    # Changing log_statement does not require an instance restart (Cloud SQL
    # flag table, "Restart Required? No").
    database_flags {
      name  = "log_connections"
      value = "on"
    }
    database_flags {
      name  = "log_disconnections"
      value = "on"
    }
    database_flags {
      name  = "log_statement"
      value = "none"
    }
    # ADR-0016: IAM database authentication for the two one-shot ops jobs' IAM users (no
    # password in state). Only with var.ops_jobs_enabled, so a default plan is a no-op. The
    # Cloud SQL flag table lists cloudsql.iam_authentication as not requiring a restart;
    # the named plan must still be read for an instance replace or restart before apply.
    dynamic "database_flags" {
      for_each = local.ops_on ? ["on"] : []
      content {
        name  = "cloudsql.iam_authentication"
        value = database_flags.value
      }
    }

    maintenance_window {
      day          = 7
      hour         = 3
      update_track = "stable"
    }

    insights_config {
      query_insights_enabled = false
    }
  }

  lifecycle {
    prevent_destroy = true
  }

  depends_on = [google_service_networking_connection.private]
}

resource "google_sql_database" "context" {
  name     = "context"
  instance = google_sql_database_instance.main.name
}

resource "google_sql_user" "postgres" {
  name     = "postgres"
  instance = google_sql_database_instance.main.name
  password = random_password.db.result
}

resource "google_sql_user" "migrator" {
  name     = "context_migrator"
  instance = google_sql_database_instance.main.name
  password = random_password.migrator.result
}

resource "google_sql_user" "writer" {
  name     = "context_writer"
  instance = google_sql_database_instance.main.name
  password = random_password.writer.result
}

resource "google_sql_user" "processor" {
  name     = "context_processor"
  instance = google_sql_database_instance.main.name
  password = random_password.processor.result
}

resource "google_sql_user" "notes" {
  name     = "context_notes"
  instance = google_sql_database_instance.main.name
  password = random_password.notes.result
}

resource "google_sql_user" "mcp" {
  name     = "context_mcp"
  instance = google_sql_database_instance.main.name
  password = random_password.mcp_db.result
}

locals {
  # Cloud Run dials the private IP. Direct VPC egress routes that address.
  # sslmode=require encrypts the session. ENCRYPTED_ONLY rejects plaintext.
  # verify-ca would also check the instance CA. That cert is not mounted here,
  # and it rotates, so the URL stops at require. The VPC is the network boundary.
  sql_private_host = google_sql_database_instance.main.private_ip_address
  database_url     = "postgres://postgres:${random_password.db.result}@${local.sql_private_host}:5432/context?sslmode=require"
  database_url_tcp = "postgres://postgres:${random_password.db.result}@127.0.0.1:5432/context?sslmode=disable"
  migrator_url     = "postgres://context_migrator:${random_password.migrator.result}@${local.sql_private_host}:5432/context?sslmode=require"
  writer_url       = "postgres://context_writer:${random_password.writer.result}@${local.sql_private_host}:5432/context?sslmode=require"
  writer_url_tcp   = "postgres://context_writer:${random_password.writer.result}@127.0.0.1:5432/context?sslmode=disable"
  processor_url    = "postgres://context_processor:${random_password.processor.result}@${local.sql_private_host}:5432/context?sslmode=require"
  notes_url        = "postgres://context_notes:${random_password.notes.result}@${local.sql_private_host}:5432/context?sslmode=require"
  mcp_db_url       = "postgres://context_mcp:${random_password.mcp_db.result}@${local.sql_private_host}:5432/context?sslmode=require"
  cloud_run_db_urls = [
    local.database_url,
    local.migrator_url,
    local.writer_url,
    local.processor_url,
    local.mcp_db_url,
  ]
}

check "cloud_run_db_urls" {
  assert {
    condition = alltrue([
      for u in local.cloud_run_db_urls :
      !strcontains(u, "/cloudsql") && strcontains(u, ":5432/context?sslmode=require")
    ])
    error_message = "Cloud Run database URLs must dial the private IP with sslmode=require and must not use the /cloudsql socket."
  }
}
