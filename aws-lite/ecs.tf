# One Fargate task, four containers, sharing localhost:
#
#   init     (root, CHOWN only) writes the certificates, keys, device list and ca.json to a shared
#            volume, gives each file to the non-root container that reads it, then exits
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
    ${local.devices_write}
    dc=$(clean "$DECRYPTER_CRT" | base64 | tr -d '\n')
    dk=$(clean "$DECRYPTER_KEY" | base64 | tr -d '\n')
    conf=$CA_JSON
    conf=$${conf//${module.stepca_config.decrypter_cert_placeholder}/$dc}
    conf=$${conf//${module.stepca_config.decrypter_key_placeholder}/$dk}
    clean "$conf" > ${local.config_dir}/ca.json
    # Each file is readable only by the container that needs it: step-ca (which
    # holds the decrypter key, inside ca.json) and the webhook (its TLS key and
    # the device list) run as different users, neither of them root. chmod
    # first: after the chown this process no longer owns the files.
    cd ${local.config_dir}
    chmod 400 root.crt intermediate.crt ca.json webhook-chain.crt webhook.key${local.devices_file_arg}
    chown ${local.stepca_uid}:${local.stepca_uid} root.crt intermediate.crt ca.json
    chown ${local.webhook_uid}:${local.webhook_uid} webhook-chain.crt webhook.key${local.devices_file_arg}
    # nginx's scratch space (see the "tmp" volume): a new volume belongs to root.
    chmod 700 ${local.nginx_tmp_init_dir}
    chown ${local.nginx_uid}:${local.nginx_uid} ${local.nginx_tmp_init_dir}
    echo "configuration written"
  EOT

  # The users the containers run as, none of them root. step-ca and nginx
  # take them from their images (the "step" user of the Smallstep image and the
  # "nginx" user of the nginx image); the webhook image is distroless "nonroot".
  stepca_uid  = 1000
  webhook_uid = 65532
  nginx_uid   = 101

  # Where the init container sees the volume nginx mounts at /tmp.
  nginx_tmp_init_dir = "/nginx-tmp"

  # Linux capabilities. Fargate can only drop capabilities from Docker's
  # default set (it cannot add one back, apart from SYS_PTRACE), so a container
  # that keeps one drops the other thirteen. Everything drops all of them except:
  #   init     CHOWN, to hand the files it writes to the users that read them
  #   stepca   NET_BIND_SERVICE: the binary in the Smallstep image carries it as
  #            a file capability, and a process whose bounding set lacks it
  #            cannot exec the file at all ("operation not permitted"). step-ca
  #            listens on 9000, so it never uses it. Tested: with "ALL" dropped
  #            it does not start
  default_capabilities = [
    "AUDIT_WRITE", "CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "MKNOD",
    "NET_BIND_SERVICE", "NET_RAW", "SETFCAP", "SETGID", "SETPCAP", "SETUID", "SYS_CHROOT",
  ]
  # `add = []` is written out because ECS returns it: left unset, every plan after an apply shows a new task definition.
  drop_all_capabilities = { capabilities = { add = [], drop = ["ALL"] } }
  init_capabilities     = { capabilities = { add = [], drop = [for c in local.default_capabilities : c if c != "CHOWN"] } }
  stepca_capabilities   = { capabilities = { add = [], drop = [for c in local.default_capabilities : c if c != "NET_BIND_SERVICE"] } }

  log_options = {
    "awslogs-group"  = aws_cloudwatch_log_group.this.name
    "awslogs-region" = var.region
  }

  container_definitions = [
    {
      name      = "init"
      image     = local.stepca_image
      essential = false
      # The one container that runs as root: it has to give the files it writes
      # to the users that read them. It has no network use, a read-only root
      # filesystem and one capability (CHOWN), and it exits before the others start.
      user                   = "0"
      readonlyRootFilesystem = true
      linuxParameters        = local.init_capabilities
      entryPoint             = ["bash", "-c"]
      command                = [local.init_script]
      environment = [
        { name = "CA_JSON", value = local.ca_json },
      ]
      secrets = concat([
        { name = "ROOT_CRT", valueFrom = "${local.param_arn}/root-crt" },
        { name = "INTERMEDIATE_CRT", valueFrom = "${local.param_arn}/intermediate-crt" },
        { name = "DECRYPTER_CRT", valueFrom = "${local.param_arn}/decrypter-crt" },
        { name = "DECRYPTER_KEY", valueFrom = "${local.param_arn}/decrypter-key" },
        { name = "WEBHOOK_CHAIN", valueFrom = "${local.param_arn}/webhook-chain" },
        { name = "WEBHOOK_KEY", valueFrom = "${local.param_arn}/webhook-key" },
        ], local.devices_from_file ? [
        { name = "DEVICES", valueFrom = aws_secretsmanager_secret.devices[0].arn },
      ] : [])
      mountPoints = [
        { sourceVolume = "cfg", containerPath = local.config_dir },
        { sourceVolume = "tmp", containerPath = local.nginx_tmp_init_dir },
      ]
      logConfiguration = { logDriver = "awslogs", options = merge(local.log_options, { "awslogs-stream-prefix" = "init" }) }
    },
    {
      name      = "stepca"
      image     = local.stepca_image
      essential = true
      # Non-root, nothing writable, no capabilities but the one its binary needs
      # to start (see stepca_capabilities): step-ca reads its files,
      # keeps no database and logs to stdout. The key is in KMS.
      user                   = tostring(local.stepca_uid)
      readonlyRootFilesystem = true
      linuxParameters        = local.stepca_capabilities
      entryPoint             = ["step-ca"]
      # The password file is demanded by step-ca even though the key it would
      # unlock is in KMS and has no password.
      command          = ["${local.config_dir}/ca.json", "--password-file", "/dev/null"]
      environment      = [{ name = "AWS_REGION", value = var.region }]
      dependsOn        = [{ containerName = "init", condition = "SUCCESS" }]
      mountPoints      = [{ sourceVolume = "cfg", containerPath = local.config_dir, readOnly = true }]
      logConfiguration = { logDriver = "awslogs", options = merge(local.log_options, { "awslogs-stream-prefix" = "stepca" }) }
    },
    {
      name      = "webhook"
      image     = local.webhook_image
      essential = true
      # Non-root, nothing writable, no capabilities: the state is in DynamoDB.
      user                   = tostring(local.webhook_uid)
      readonlyRootFilesystem = true
      linuxParameters        = local.drop_all_capabilities
      command = concat([
        "serve",
        "-listen", "127.0.0.1:${local.webhook_port}",
        "-tls-cert", "${local.config_dir}/webhook-chain.crt",
        "-tls-key", "${local.config_dir}/webhook.key",
        ], local.devices_args, [
        "-enroll-provisioner", var.enroll_provisioner,
        "-renew-provisioner", var.renew_provisioner,
        # A static ca.json cannot hold a webhook signing secret, so step-ca
        # signs with an empty key. The listener is on loopback and the task's
        # security group exposes only nginx, so only this task can call it.
        "-no-signing-secret",
      ])
      environment = concat([
        { name = "DTW_DB", value = "dynamodb://${aws_dynamodb_table.state.name}?region=${var.region}" },
        { name = "AWS_REGION", value = var.region },
        ], local.devices_from_file || var.device_cache == "" ? [] : [
        { name = "DTW_DEVICE_CACHE", value = var.device_cache },
        ], var.ledger_retention_days == 0 ? [] : [
        { name = "DTW_LEDGER_RETENTION", value = "${local.ledger_retention_hours}h" },
        { name = "DTW_CERT_LIFETIME", value = var.cert_lifetime },
      ])
      dependsOn        = [{ containerName = "init", condition = "SUCCESS" }]
      mountPoints      = [{ sourceVolume = "cfg", containerPath = local.config_dir, readOnly = true }]
      logConfiguration = { logDriver = "awslogs", options = merge(local.log_options, { "awslogs-stream-prefix" = "webhook" }) }
    },
    {
      name      = "nginx"
      image     = local.nginx_image
      essential = true
      # Non-root (it binds 8080 only), no capabilities. Its only writable place
      # is /tmp, a volume init has handed to it.
      user                   = tostring(local.nginx_uid)
      readonlyRootFilesystem = true
      linuxParameters        = local.drop_all_capabilities
      portMappings           = [{ containerPort = local.nginx_port, hostPort = local.nginx_port, protocol = "tcp" }]
      environment            = [{ name = "DTW_SCEP_PROVISIONER", value = var.enroll_provisioner }]
      mountPoints            = [{ sourceVolume = "tmp", containerPath = "/tmp" }]
      dependsOn = [
        { containerName = "init", condition = "SUCCESS" },
        { containerName = "stepca", condition = "START" },
      ]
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

  # nginx's /tmp (its configuration is rendered there at start, and its request
  # buffers); everything else in the task has a read-only root filesystem.
  volume {
    name = "tmp"
  }

  # ECS returns these three keys as empty lists when they are unset, so they are named here: without them every plan after an
  # apply wanted to replace the task definition (and with it the running task).
  container_definitions = jsonencode([for c in local.container_definitions : merge({ portMappings = [], systemControls = [], volumesFrom = [] }, c)])

  lifecycle {
    precondition {
      condition     = var.alb_certificate_arn != ""
      error_message = "service_enabled needs alb_certificate_arn: run scripts/pki.sh alb-cert (or pass a public ACM certificate)."
    }
    precondition {
      condition     = var.ecr_tag_mutability == "MUTABLE" || (var.stepca_image != "" && var.nginx_image != "" && var.webhook_image != "")
      error_message = "With ecr_tag_mutability = IMMUTABLE the task runs images by digest: run scripts/push-images.sh, which writes stepca_image, nginx_image and webhook_image to images.auto.tfvars (or set them yourself)."
    }
    precondition {
      condition     = !local.devices_from_file || var.devices_file != ""
      error_message = "service_enabled needs devices_file, the allowlist CSV the webhook enforces (or devices_source = \"store\", with the devices in the state table)."
    }
    precondition {
      condition     = local.devices_from_file || var.devices_file == ""
      error_message = "devices_file is not used with devices_source = \"store\": the devices live in the state table (load them with dtw devices import). Remove devices_file."
    }
    precondition {
      condition     = var.device_cache == "" || !local.devices_from_file
      error_message = "device_cache only applies with devices_source = \"store\"."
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
    devices = local.devices_from_file ? sha256(file(var.devices_file)) : "store"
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
