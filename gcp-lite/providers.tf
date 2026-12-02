provider "google" {
  project = var.project_id
  region  = var.region

  # Optional: impersonate a service account instead of using your own credentials.
  impersonate_service_account = var.impersonate_service_account != "" ? var.impersonate_service_account : null
}
