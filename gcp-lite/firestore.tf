resource "google_firestore_database" "state" {
  name        = local.firestore_name
  location_id = local.firestore_loc
  type        = "FIRESTORE_NATIVE"

  delete_protection_state = var.firestore_delete_protection ? "DELETE_PROTECTION_ENABLED" : "DELETE_PROTECTION_DISABLED"
  deletion_policy         = "DELETE"

  depends_on = [google_project_service.apis]
}

# Optional expiry of ledger and use documents (see ledger_retention_days). The
# webhook writes an "expire_at" timestamp on those documents only when it is
# started with a retention; a TTL policy on that field makes Firestore delete them
# once it has passed. Phrases, pins and devices carry no such field, so never
# expire. Firestore bills TTL deletes as ordinary deletes ($0.02 per 100,000 at
# list prices, and they count against the free daily quota) and typically runs
# them within 24 hours of the time. The collections are named <prefix>_issued and
# <prefix>_uses, with the prefix "dtw" that the webhook uses by default.
# Without Terraform the same is: gcloud firestore fields ttls update expire_at
# --collection-group=dtw_issued --enable-ttl --database=NAME (and dtw_uses).
resource "google_firestore_field" "ttl" {
  for_each = var.ledger_retention_days > 0 ? toset(["issued", "uses"]) : toset([])

  project    = var.project_id
  database   = google_firestore_database.state.name
  collection = "dtw_${each.key}"
  field      = "expire_at"

  # Keep the field's default (automatic) indexing; only add the TTL policy.
  ttl_config {}
}
