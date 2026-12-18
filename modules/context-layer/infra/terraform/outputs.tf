output "sql_connection_name" {
  value = google_sql_database_instance.main.connection_name
}

output "mcp_url" {
  value = try(google_cloud_run_v2_service.mcp[0].uri, "")
}

output "bridge_instance" {
  value = google_compute_instance.bridge.name
}

output "artifact_registry" {
  value = "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.repo.repository_id}"
}

output "sql_private_ip" {
  value = google_sql_database_instance.main.private_ip_address
}

output "network" {
  value = google_compute_network.main.name
}

output "release_repository" {
  description = "Generic Artifact Registry repository the release job uploads worker binaries to."
  value       = google_artifact_registry_repository.releases.repository_id
}

output "attach_staging_bucket" {
  description = "Private GCS staging bucket for outbound email attachments (MS-08c Route A)."
  value       = try(google_storage_bucket.attach_staging[0].name, "")
}
