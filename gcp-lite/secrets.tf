# One Secret Manager secret per file. scripts/pki.sh adds the versions for the
# certificates and the two software keys (so they never enter Terraform state);
# the device allowlist is the one value Terraform manages, and only with
# devices_source = "file". With the default, "store", there is no allowlist secret: the devices live in the
# Firestore database and are managed with `dtw devices` (see webhook/README.md).

resource "google_secret_manager_secret" "pki" {
  for_each = toset(local.pki_secrets)

  secret_id = "${var.name}-${each.key}"
  labels    = var.labels

  replication {
    auto {}
  }

  depends_on = [google_project_service.apis]
}

# The secret used to be a single resource; these keep it where it is.
moved {
  from = google_secret_manager_secret.devices
  to   = google_secret_manager_secret.devices[0]
}

resource "google_secret_manager_secret" "devices" {
  count = local.devices_from_file ? 1 : 0

  secret_id = "${var.name}-devices"
  labels    = var.labels

  replication {
    auto {}
  }

  depends_on = [google_project_service.apis]
}

resource "google_secret_manager_secret_version" "devices" {
  count = local.devices_from_file && var.devices_file != "" ? 1 : 0

  secret      = google_secret_manager_secret.devices[0].id
  secret_data = replace(file(var.devices_file), "\r\n", "\n")
}
