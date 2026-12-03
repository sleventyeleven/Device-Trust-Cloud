# The service's identity (no key file anywhere) and what it can do:
#   sign with the intermediate key, and nothing else in Cloud KMS
#   read its own secrets
#   use the one Firestore database

resource "google_service_account" "runtime" {
  account_id   = "${var.name}-run"
  display_name = "${var.name} runtime"

  depends_on = [google_project_service.apis]
}

# The runtime has no permission at all on the root key, so a compromised
# instance can sign device certificates but cannot create a new intermediate.
resource "google_kms_crypto_key_iam_member" "runtime_intermediate" {
  crypto_key_id = google_kms_crypto_key.intermediate.id
  role          = "roles/cloudkms.signerVerifier"
  member        = "serviceAccount:${google_service_account.runtime.email}"
}

resource "google_secret_manager_secret_iam_member" "runtime_pki" {
  for_each = google_secret_manager_secret.pki

  secret_id = each.value.id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.runtime.email}"
}

moved {
  from = google_secret_manager_secret_iam_member.runtime_devices
  to   = google_secret_manager_secret_iam_member.runtime_devices[0]
}

resource "google_secret_manager_secret_iam_member" "runtime_devices" {
  count = local.devices_from_file ? 1 : 0

  secret_id = google_secret_manager_secret.devices[0].id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.runtime.email}"
}

# roles/datastore.user (below) is also all the device list needs in
# devices_source = "store": a document get for each lookup, transactions to add
# and remove devices, a query to list them and a count aggregation. No new role.

# roles/datastore.user is a project-level role, so limit it to this database with
# a condition on resource.name. Firestore enforces it for the API and the client
# libraries.
resource "google_project_iam_member" "runtime_firestore" {
  project = var.project_id
  role    = "roles/datastore.user"
  member  = "serviceAccount:${google_service_account.runtime.email}"

  dynamic "condition" {
    for_each = var.firestore_iam_condition ? [1] : []
    content {
      title       = "${var.name}-database-only"
      description = "Only the ${local.firestore_name} database"
      expression  = "resource.name == \"projects/${var.project_id}/databases/${google_firestore_database.state.name}\""
    }
  }
}

# A fresh project's Cloud Run service agent has no role, and deploying then
# fails with misleading read-image and token errors.
resource "google_project_iam_member" "run_agent" {
  count = var.grant_run_service_agent ? 1 : 0

  project = var.project_id
  role    = "roles/run.serviceAgent"
  member  = local.run_agent

  depends_on = [google_project_service.apis]
}
