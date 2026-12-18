# v0 addresses for project IAM grants that still exist. Without these,
# Terraform destroys the binding and creates it again, and the destroy can
# land last, which drops cloudsql.client from MCP and the bridge mid-apply.
# The jobs_* bindings are not moved: their member, context-jobs, is deleted.

moved {
  from = google_project_iam_member.mcp_sql
  to   = google_project_iam_member.sql_client["mcp"]
}

moved {
  from = google_project_iam_member.mcp_aiplatform
  to   = google_project_iam_member.vertex["mcp"]
}

moved {
  from = google_project_iam_member.mcp_registry
  to   = google_project_iam_member.registry_reader["mcp"]
}

# bridge_sql and bridge_registry are intentionally not moved: Option C removes
# the Auth Proxy and Docker, so the bridge no longer needs those roles.

# RT-07: the legacy MCP token resources became conditional.
moved {
  from = google_secret_manager_secret.mcp_token
  to   = google_secret_manager_secret.mcp_token[0]
}

moved {
  from = google_secret_manager_secret_version.mcp_token
  to   = google_secret_manager_secret_version.mcp_token[0]
}

# SA-408: billing_cap_invoker.tf (PR #13, address billing_cap_trigger[0]) is gone.
# The single run.invoker resource for billing-cap@ is billing_cap_invoker[0] in
# billing.tf. Without this block the live binding would be destroyed.
moved {
  from = google_cloud_run_v2_service_iam_member.billing_cap_trigger[0]
  to   = google_cloud_run_v2_service_iam_member.billing_cap_invoker[0]
}

# SA-RPT-36: the migrate job's secret accessors left the shared accessor
# for_each for migrate_accessor. Same bindings, new address; without these the
# live bindings would be destroyed and created again. migrator_bootstrap exists
# only while migrate_bootstrap_enabled is true; a moved block for an instance
# that is not in state is a no-op.
moved {
  from = google_secret_manager_secret_iam_member.accessor["migrator_db"]
  to   = google_secret_manager_secret_iam_member.migrate_accessor["migrator_db"]
}

moved {
  from = google_secret_manager_secret_iam_member.accessor["migrator_bootstrap"]
  to   = google_secret_manager_secret_iam_member.migrate_accessor["migrator_bootstrap"]
}
