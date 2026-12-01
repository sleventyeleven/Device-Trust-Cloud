# One Fargate task, four containers, sharing localhost:
#
#   init     writes the certificates, keys, device list and ca.json to a shared
#            volume, then exits
#   stepca   the CA. Signs with the intermediate key in KMS; no database
#   webhook  per-device challenges, single-use phrases, issuance ledger
#   nginx    the only container with a port the load balancer can reach; passes
#            /scep/* to step-ca and nothing else
#
# This is the shape verified in the AWS spike (docs/design-low-cost-pki.md).

locals {
  ca_json = module.stepca_config.ca_json

  # Runs in the init container. Everything arrives as environment variables
  # from Parameter Store and Secrets Manager (see "secrets" below), is written
  # under umask 077, and the two decrypter placeholders in ca.json are replaced
  # with the base64 of the PEM files, which is the form step-ca wants.
  #
  # Values arrive with whatever trailing newline they were stored with, and
  # step-ca refuses a PEM with a blank line after its END marker ("trailing
  # data"). clean() leaves exactly one newline, whichever way it was stored.
  init_script = <<-EOT
    set -eu
    umask 077
    clean() { printf '%s\n' "$(printf '%s' "$1")"; }
    clean "$ROOT_CRT"         > ${local.config_dir}/root.crt
    clean "$INTERMEDIATE_CRT" > ${local.config_dir}/intermediate.crt
    clean "$WEBHOOK_CHAIN"    > ${local.config_dir}/webhook-chain.crt
    clean "$WEBHOOK_KEY"      > ${local.config_dir}/webhook.key
    clean "$DEVICES"          > ${local.config_dir}/devices.csv
    dc=$(clean "$DECRYPTER_CRT" | base64 | tr -d '\n')
    dk=$(clean "$DECRYPTER_KEY" | base64 | tr -d '\n')
    conf=$CA_JSON
    conf=$${conf//${module.stepca_config.decrypter_cert_placeholder}/$dc}
    conf=$${conf//${module.stepca_config.decrypter_key_placeholder}/$dk}
    clean "$conf" > ${local.config_dir}/ca.json
    echo "configuration written"
  EOT

  log_options = {
    "awslogs-group"  = aws_cloudwatch_log_group.this.name
    "awslogs-region" = var.region
  }

  container_definitions = [
    {
      name       = "init"
      image      = local.stepca_image
      essential  = false
      user       = "0"
      entryPoint = ["bash", "-c"]
      command    = [local.init_script]
      environment = [
        { name = "CA_JSON", value = local.ca_json },
      ]
      secrets = [
        { name = "ROOT_CRT", valueFrom = "${local.param_arn}/root-crt" },
        { name = "INTERMEDIATE_CRT", valueFrom = "${local.param_arn}/intermediate-crt" },
        { name = "DECRYPTER_CRT", valueFrom = "${local.param_arn}/decrypter-crt" },
        { name = "DECRYPTER_KEY", valueFrom = "${local.param_arn}/decrypter-key" },
        { name = "WEBHOOK_CHAIN", valueFrom = "${local.param_arn}/webhook-chain" },
        { name = "WEBHOOK_KEY", valueFrom = "${local.param_arn}/webhook-key" },
        { name = "DEVICES", valueFrom = aws_secretsmanager_secret.devices.arn },
      ]
      mountPoints      = [{ sourceVolume = "cfg", containerPath = local.config_dir }]
      logConfiguration = { logDriver = "awslogs", options = merge(local.log_options, { "awslogs-stream-prefix" = "init" }) }
    },
    {
      name       = "stepca"
      image      = local.stepca_image
      essential  = true
      user       = "0"
      entryPoint = ["step-ca"]
      # The password file is demanded by step-ca even though the key it would
      # unlock is in KMS and has no password.
      command          = ["${local.config_dir}/ca.json", "--password-file", "/dev/null"]
      environment      = [{ name = "AWS_REGION", value = var.region }]
      dependsOn        = [{ containerName = "init", condition = "SUCCESS" }]
      mountPoints      = [{ sourceVolume = "cfg", containerPath = local.config_dir }]
      logConfiguration = { logDriver = "awslogs", options = merge(local.log_options, { "awslogs-stream-prefix" = "stepca" }) }
    },
    {
      name      = "webhook"
      image     = local.webhook_image
      essential = true
      user      = "0"
      command = [
        "serve",
        "-listen", "127.0.0.1:${local.webhook_port}",
        "-tls-cert", "${local.config_dir}/webhook-chain.crt",
        "-tls-key", "${local.config_dir}/webhook.key",
        "-devices", "${local.config_dir}/devices.csv",
        "-enroll-provisioner", var.enroll_provisioner,
        "-renew-provisioner", var.renew_provisioner,
        # A static ca.json cannot hold a webhook signing secret, so step-ca
        # signs with an empty key. The listener is on loopback and the task's
        # security group exposes only nginx, so only this task can call it.
        "-no-signing-secret",
      ]
      environment = [
        { name = "DTW_DB", value = "dynamodb://${aws_dynamodb_table.state.name}?region=${var.region}" },
        { name = "AWS_REGION", value = var.region },
      ]
      dependsOn        = [{ containerName = "init", condition = "SUCCESS" }]
      mountPoints      = [{ sourceVolume = "cfg", containerPath = local.config_dir }]
      logConfiguration = { logDriver = "awslogs", options = merge(local.log_options, { "awslogs-stream-prefix" = "webhook" }) }
    },
    {
      name             = "nginx"
      image            = local.nginx_image
      essential        = true
      portMappings     = [{ containerPort = local.nginx_port, protocol = "tcp" }]
      environment      = [{ name = "DTW_SCEP_PROVISIONER", value = var.enroll_provisioner }]
      dependsOn        = [{ containerName = "stepca", condition = "START" }]
      logConfiguration = { logDriver = "awslogs", options = merge(local.log_options, { "awslogs-stream-prefix" = "nginx" }) }
    },
  ]
}

resource "aws_cloudwatch_log_group" "this" {
  name              = "/ecs/${var.name}"
  retention_in_days = var.log_retention_days
}

resource "aws_ecs_cluster" "this" {
  name = var.name
}

resource "aws_ecs_task_definition" "this" {
  count = var.service_enabled ? 1 : 0

  family                   = var.name
  requires_compatibilities = ["FARGATE"]
  network_mode             = "awsvpc"
  cpu                      = var.task_cpu
  memory                   = var.task_memory
  execution_role_arn       = aws_iam_role.execution.arn
  task_role_arn            = aws_iam_role.task.arn

  runtime_platform {
    cpu_architecture        = var.cpu_architecture
    operating_system_family = "LINUX"
  }

  volume {
    name = "cfg"
  }

  container_definitions = jsonencode(local.container_definitions)

  lifecycle {
    precondition {
      condition     = var.alb_certificate_arn != ""
      error_message = "service_enabled needs alb_certificate_arn: run scripts/pki.sh alb-cert (or pass a public ACM certificate)."
    }
    precondition {
      condition     = var.devices_file != ""
      error_message = "service_enabled needs devices_file, the allowlist CSV the webhook enforces."
    }
  }
}

resource "aws_ecs_service" "this" {
  count = var.service_enabled ? 1 : 0

  name            = var.name
  cluster         = aws_ecs_cluster.this.id
  task_definition = aws_ecs_task_definition.this[0].arn
  desired_count   = var.desired_count
  launch_type     = "FARGATE"

  # The device list is read once, when the task starts, and a new secret
  # version does not change the task definition. Tie a redeployment to the
  # hash of the file (known at plan time, unlike the version ID) so editing
  # devices_file and applying once replaces the task.
  force_new_deployment = true
  triggers = {
    devices = sha256(file(var.devices_file))
  }

  # Start the new task before stopping the old one.
  deployment_minimum_healthy_percent = 100
  deployment_maximum_percent         = 200
  health_check_grace_period_seconds  = 30

  deployment_circuit_breaker {
    enable   = true
    rollback = true
  }

  network_configuration {
    subnets          = local.subnet_ids
    security_groups  = [aws_security_group.task.id]
    assign_public_ip = var.assign_public_ip
  }

  load_balancer {
    target_group_arn = aws_lb_target_group.this.arn
    container_name   = "nginx"
    container_port   = local.nginx_port
  }

  depends_on = [aws_lb_listener_rule.scep, aws_iam_role_policy.execution, aws_iam_role_policy.task, aws_secretsmanager_secret_version.devices]
}
