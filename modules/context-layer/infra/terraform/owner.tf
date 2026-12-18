# The owner role, context_owner (SA-RPT-26 C5 / 50-r1 F04).
#
# people-confirm, people-unmerge and people-list-unconfirmed run as this role.
# It is the only role that can write identities.owner_confirmed_at, which class
# A (MS-02) trusts, so its credential must be one that no automated identity
# can read. Therefore, deliberately:
#
#   - there is NO google_sql_user here (50-r2 R2-F1: the provider requires a
#     password for a built-in PostgreSQL user, and a Terraform-generated one
#     would sit in state, which the deployer can read). the owner creates the user
#     once by hand (docs/RUNBOOK.md "Owner credential"). No random_password.
#   - the secret has NO version: the owner writes it by hand.
#   - there is NO IAM binding on the secret for any service account. the owner reads
#     it as project owner. Terraform must not add one (internal/fit
#     TestC5OwnerSecretHasNoAccessorAndNoVersion).
#
# migrations/023_owner_role.sql creates the role if absent and the grants.

resource "google_secret_manager_secret" "database_url_owner" {
  secret_id = "database-url-owner"
  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}
