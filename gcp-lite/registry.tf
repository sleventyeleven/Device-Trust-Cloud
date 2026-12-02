resource "google_artifact_registry_repository" "this" {
  repository_id = var.name
  location      = var.region
  format        = "DOCKER"
  description   = "step-ca, nginx and webhook images for ${var.name}"
  labels        = var.labels

  # push-images.sh pushes a content-derived tag per image and the service runs
  # the images by digest, so no tag is ever reused. Tagged images are kept (a
  # few cents a month); the policy below removes only untagged ones.
  docker_config {
    immutable_tags = var.registry_immutable_tags
  }

  cleanup_policy_dry_run = false
  cleanup_policies {
    id     = "expire-untagged"
    action = "DELETE"
    condition {
      tag_state  = "UNTAGGED"
      older_than = "604800s"
    }
  }

  depends_on = [google_project_service.apis]
}

resource "google_artifact_registry_repository_iam_member" "run_agent" {
  count = var.grant_run_service_agent ? 1 : 0

  repository = google_artifact_registry_repository.this.name
  location   = google_artifact_registry_repository.this.location
  role       = "roles/artifactregistry.reader"
  member     = local.run_agent
}
