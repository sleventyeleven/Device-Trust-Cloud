output "service_url" {
  description = "The service's HTTPS address (a Google-managed certificate, so devices need no extra trust to call it). Empty until service_enabled"
  value       = var.service_enabled ? google_cloud_run_v2_service.this[0].uri : ""
}

output "scep_url_base" {
  description = "SCEP base URL; append a provisioner name"
  value       = var.service_enabled ? "${google_cloud_run_v2_service.this[0].uri}/scep" : ""
}

output "enroll_url" {
  description = "SCEP URL for enrollment (point the SCEP profile here)"
  value       = var.service_enabled ? "${google_cloud_run_v2_service.this[0].uri}/scep/${var.enroll_provisioner}" : ""
}

output "renew_url" {
  description = "SCEP URL for renewal"
  value       = var.service_enabled ? "${google_cloud_run_v2_service.this[0].uri}/scep/${var.renew_provisioner}" : ""
}

output "webhook_db" {
  description = "Value for DTW_DB when running the dtw admin commands against this deployment's state"
  value       = "firestore://${var.project_id}/${google_firestore_database.state.name}"
}

output "artifact_registry" {
  description = "Repository the images are pushed to"
  value       = local.registry
}

output "runtime_service_account" {
  value = google_service_account.runtime.email
}

output "intermediate_key_version" {
  value = google_kms_crypto_key_version.intermediate.name
}

output "root_key_version" {
  value = local.root_in_kms ? google_kms_crypto_key_version.root[0].name : ""
}

# Read by scripts/pki.sh.
output "pki_name" {
  value = var.name
}

output "pki_project" {
  value = var.project_id
}

output "pki_region" {
  value = var.region
}

output "pki_root_mode" {
  value = var.root_mode
}

output "pki_intermediate_key_uri" {
  value = "cloudkms:${google_kms_crypto_key_version.intermediate.name}"
}

output "pki_root_key_uri" {
  value = local.root_in_kms ? "cloudkms:${google_kms_crypto_key_version.root[0].name}" : ""
}

output "pki_root_common_name" {
  value = var.root_common_name
}

output "pki_intermediate_common_name" {
  value = var.intermediate_common_name
}

output "webhook_image" {
  description = "The webhook image the service runs, by digest once scripts/push-images.sh has run. It also holds the dtw admin commands"
  value       = local.webhook_image
}
