# A low-cost SCEP CA on Google Cloud: a Cloud KMS intermediate that step-ca signs
# with but can never read, step-ca without a database, the device-trust webhook and
# nginx as three containers in one Cloud Run service, Firestore for state.
# See README.md. The design and the measurements behind it are in
# docs/design-low-cost-pki.md.

data "google_project" "this" {}

locals {
  key_ring_name  = var.kms_key_ring_name != "" ? var.kms_key_ring_name : var.name
  firestore_name = var.firestore_database_name != "" ? var.firestore_database_name : var.name
  firestore_loc  = var.firestore_location != "" ? var.firestore_location : var.region
  root_in_kms    = var.root_mode == "kms"

  # Where the device list lives: a file in a Secret Manager secret (the default) or
  # the Firestore database (devices_source = "store").
  devices_from_file      = var.devices_source == "file"
  ledger_retention_hours = var.ledger_retention_days * 24

  registry      = "${var.region}-docker.pkg.dev/${var.project_id}/${var.name}"
  stepca_image  = var.stepca_image != "" ? var.stepca_image : "${local.registry}/stepca:latest"
  nginx_image   = var.nginx_image != "" ? var.nginx_image : "${local.registry}/nginx:latest"
  webhook_image = var.webhook_image != "" ? var.webhook_image : "${local.registry}/webhook:latest"

  # Ports inside the instance. Only nginx's is reachable from outside it.
  nginx_port   = 8080
  stepca_port  = 9000
  webhook_port = 8081

  # step-ca assembles its configuration here when it starts (see run.tf).
  config_dir = "/tmp/dtw"

  # Secret Manager secrets that scripts/pki.sh fills in. Terraform creates the
  # containers and the access, never the values, so no key material is in state.
  pki_secrets = ["root-crt", "intermediate-crt", "decrypter-crt", "decrypter-key", "webhook-chain", "webhook-key"]

  run_agent = "serviceAccount:service-${data.google_project.this.number}@serverless-robot-prod.iam.gserviceaccount.com"
}

module "stepca_config" {
  source = "../modules/stepca_kms_config"

  intermediate_key_uri = "cloudkms:${google_kms_crypto_key_version.intermediate.name}"
  kms                  = { type = "cloudkms" }
  config_dir           = local.config_dir
  port                 = local.stepca_port
  webhook_base_url     = "https://localhost:${local.webhook_port}"
  enroll_provisioner   = var.enroll_provisioner
  renew_provisioner    = var.renew_provisioner
  cert_lifetime        = var.cert_lifetime
}
