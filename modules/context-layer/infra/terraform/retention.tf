# Retention and purge run as their own database role, context_retention, with
# their own secret. Only the housekeeping job's service account (housekeeping.tf)
# can read it, and only its retention mode uses it. The worker VM never
# receives this secret.

resource "random_password" "retention_db" {
  length  = 32
  special = false
}

resource "google_sql_user" "retention" {
  name     = "context_retention"
  instance = google_sql_database_instance.main.name
  password = random_password.retention_db.result
}

locals {
  retention_url = "postgres://context_retention:${random_password.retention_db.result}@${local.sql_private_host}:5432/context?sslmode=require"
}

resource "google_secret_manager_secret" "database_url_retention" {
  secret_id = "database-url-retention"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

resource "google_secret_manager_secret_version" "database_url_retention" {
  secret      = google_secret_manager_secret.database_url_retention.id
  secret_data = local.retention_url
}
