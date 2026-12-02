# Two keys, neither exportable: the root (optional, used once) and the intermediate
# (what step-ca signs every device certificate with). Key versions are created by
# their own resources so that Terraform can disable the root's afterwards.
#
# Key rings and keys can never be deleted in Cloud KMS, and a destroyed version
# keeps billing until its scheduled destruction time. See kms_destroy_scheduled_duration.

resource "google_kms_key_ring" "this" {
  name     = local.key_ring_name
  location = var.region

  depends_on = [google_project_service.apis]
}

resource "google_kms_crypto_key" "intermediate" {
  name     = "${var.name}-intermediate"
  key_ring = google_kms_key_ring.this.id
  purpose  = "ASYMMETRIC_SIGN"
  labels   = var.labels

  skip_initial_version_creation = true
  destroy_scheduled_duration    = var.kms_destroy_scheduled_duration

  version_template {
    algorithm        = var.key_algorithm
    protection_level = var.kms_protection_level
  }
}

resource "google_kms_crypto_key_version" "intermediate" {
  crypto_key = google_kms_crypto_key.intermediate.id
}

resource "google_kms_crypto_key" "root" {
  count = local.root_in_kms ? 1 : 0

  name     = "${var.name}-root"
  key_ring = google_kms_key_ring.this.id
  purpose  = "ASYMMETRIC_SIGN"
  labels   = var.labels

  skip_initial_version_creation = true
  destroy_scheduled_duration    = var.kms_destroy_scheduled_duration

  version_template {
    algorithm        = var.key_algorithm
    protection_level = var.kms_protection_level
  }
}

resource "google_kms_crypto_key_version" "root" {
  count = local.root_in_kms ? 1 : 0

  crypto_key = google_kms_crypto_key.root[0].id
  state      = var.root_key_enabled ? "ENABLED" : "DISABLED"
}

# The ceremony identity signs with both keys while scripts/pki.sh runs.
resource "google_kms_crypto_key_iam_member" "ceremony_intermediate" {
  for_each = toset(var.ceremony_members)

  crypto_key_id = google_kms_crypto_key.intermediate.id
  role          = "roles/cloudkms.signerVerifier"
  member        = each.key
}

resource "google_kms_crypto_key_iam_member" "ceremony_root" {
  for_each = local.root_in_kms ? toset(var.ceremony_members) : toset([])

  crypto_key_id = google_kms_crypto_key.root[0].id
  role          = "roles/cloudkms.signerVerifier"
  member        = each.key
}

# Cloud KMS data-access audit logs are off by default. With them on, each
# issuance is exactly one AsymmetricSign entry naming the runtime service
# account, the key and the time: the record a managed CA would otherwise keep.
resource "google_project_iam_audit_config" "kms" {
  count = var.enable_kms_audit_logs ? 1 : 0

  project = var.project_id
  service = "cloudkms.googleapis.com"

  audit_log_config {
    log_type = "DATA_READ"
  }
  audit_log_config {
    log_type = "DATA_WRITE"
  }

  depends_on = [google_project_service.apis]
}
