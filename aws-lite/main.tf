# Low-cost device-trust PKI on AWS: a KMS-held intermediate behind step-ca on
# ECS Fargate, no certificate authority service. See ../docs and README.md.
#
# Layout of this root:
#   main.tf      shared lookups and locals (this file)
#   kms.tf       root and intermediate signing keys
#   state.tf     DynamoDB table for the webhook (phrases, pins, issuance ledger)
#   ecr.tf       image repository
#   secrets.tf   the device allowlist
#   iam.tf       task and execution roles
#   network.tf   security groups
#   alb.tf       HTTPS-only load balancer
#   ecs.tf       cluster, task definition, service

data "aws_caller_identity" "current" {}
data "aws_partition" "current" {}

data "aws_vpc" "selected" {
  id      = var.vpc_id != "" ? var.vpc_id : null
  default = var.vpc_id == "" ? true : null
}

data "aws_subnets" "all" {
  filter {
    name   = "vpc-id"
    values = [data.aws_vpc.selected.id]
  }
}

locals {
  account_id = data.aws_caller_identity.current.account_id
  partition  = data.aws_partition.current.partition

  # The ALB needs two availability zones. In the default VPC there is one
  # subnet per zone, so the first two sorted IDs do; with your own VPC, pass
  # subnet_ids. data.aws_subnet.chosen checks the zones differ.
  subnet_ids = length(var.subnet_ids) > 0 ? var.subnet_ids : slice(sort(data.aws_subnets.all.ids), 0, min(2, length(data.aws_subnets.all.ids)))

  # Parameter Store layout written by scripts/pki.sh and read by the task. The
  # /dtw/ prefix is what the deployer's IAM scoping expects.
  param_prefix = "/dtw/${var.name}"
  param_arn    = "arn:${local.partition}:ssm:${var.region}:${local.account_id}:parameter${local.param_prefix}"

  intermediate_key_uri = "awskms:key-id=alias/${var.name}-intermediate;region=${var.region}"
  root_key_uri         = "awskms:key-id=alias/${var.name}-root;region=${var.region}"

  image_default = "${aws_ecr_repository.this.repository_url}:"
  stepca_image  = var.stepca_image != "" ? var.stepca_image : "${local.image_default}stepca"
  nginx_image   = var.nginx_image != "" ? var.nginx_image : "${local.image_default}nginx"
  webhook_image = var.webhook_image != "" ? var.webhook_image : "${local.image_default}webhook"

  # Ports inside the task. Only nginx's is reachable from outside it; step-ca
  # and the webhook are reached over loopback.
  webhook_port = 8081
  stepca_port  = 9000
  nginx_port   = 8080
  config_dir   = "/cfg"

  # Where the device list lives: a file in a Secrets Manager secret (the default) or
  # the state table (devices_source = "store"). The pieces of the init script and
  # of the webhook command that differ are built here, so that with the default
  # they come out byte for byte as they always were.
  devices_from_file      = var.devices_source == "file"
  ledger_retention_hours = var.ledger_retention_days * 24
  devices_write          = local.devices_from_file ? "clean \"$DEVICES\"          > ${local.config_dir}/devices.csv" : "# the device list is in the datastore (devices_source = store): no file is written"
  devices_file_arg       = local.devices_from_file ? " devices.csv" : ""
  devices_args           = local.devices_from_file ? ["-devices", "${local.config_dir}/devices.csv"] : ["-devices-from-store"]
}

data "aws_subnet" "chosen" {
  for_each = toset(local.subnet_ids)
  id       = each.value
}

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
