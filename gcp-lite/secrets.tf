# One Secret Manager secret per file. scripts/pki.sh adds the versions for the
# certificates and the two software keys (so they never enter Terraform state);
# the device allowlist is the one value Terraform manages.

resource "google_secret_manager_secret" "pki" {
  for_each = toset(local.pki_secrets)

  secret_id = "${var.name}-${each.key}"
  labels    = var.labels

  replication {
    auto {}
  }

  depends_on = [google_project_service.apis]
}

resource "google_secret_manager_secret" "devices" {
  secret_id = "${var.name}-devices"
  labels    = var.labels

  replication {
    auto {}
  }

  depends_on = [google_project_service.apis]
}

resource "google_secret_manager_secret_version" "devices" {
  count = var.devices_file != "" ? 1 : 0

  secret      = google_secret_manager_secret.devices.id
  secret_data = replace(file(var.devices_file), "\r\n", "\n")
}
