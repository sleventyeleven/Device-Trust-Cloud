data "aws_caller_identity" "current" {}
data "aws_partition" "current" {}

locals {
  account_id = data.aws_caller_identity.current.account_id
  partition  = data.aws_partition.current.partition

  # Same layout as aws-lite, so scripts/pki.sh (which reads the pki_* outputs) works unchanged.
  param_prefix = "/dtw/${var.name}"
  param_arn    = "arn:${local.partition}:ssm:${var.region}:${local.account_id}:parameter${local.param_prefix}"

  intermediate_key_uri = "awskms:key-id=alias/${var.name}-intermediate;region=${var.region}"
  root_key_uri         = "awskms:key-id=alias/${var.name}-root;region=${var.region}"

  webhook_port = 8081
  stepca_port  = 9000
  config_dir   = "/tmp/cfg" # Lambda's only writable path
}

# step-ca's configuration, with the two decrypter placeholders the start-up step fills in.
module "stepca_config" {
  source = "../modules/stepca_kms_config"

  intermediate_key_uri = local.intermediate_key_uri
  kms                  = { type = "awskms", region = var.region }
  config_dir           = local.config_dir
  port                 = local.stepca_port
  webhook_base_url     = "https://localhost:${local.webhook_port}"
  enroll_provisioner   = var.enroll_provisioner
  renew_provisioner    = var.renew_provisioner
  cert_lifetime        = var.cert_lifetime
}

locals {
  # Where the device list lives: a file in a Secrets Manager secret (the default) or the state table (devices_source =
  # "store"). The settings that differ are built here so that with the default the function's configuration is what it
  # always was.
  devices_from_file      = var.devices_source == "file"
  ledger_retention_hours = var.ledger_retention_days * 24
}
