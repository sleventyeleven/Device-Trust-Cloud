# Standalone Envoy SPIFFE gateway on AWS: a Fargate task (Envoy + a mock
# upstream) behind a network load balancer doing TCP passthrough, so Envoy - not
# the LB - terminates and verifies the agent's client-cert mTLS. It is its own
# root: it creates its own cluster, roles, log group, NLB and task, and reads the
# trust material (root + intermediate + the gateway's own cert/key) from an
# existing deployment's SSM parameters under /dtw/<pki_name>/. The enforcement
# config is the provider-agnostic core (modules/envoy_spiffe_gateway_config).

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

  subnet_ids = length(var.subnet_ids) > 0 ? var.subnet_ids : slice(sort(data.aws_subnets.all.ids), 0, min(2, length(data.aws_subnets.all.ids)))

  # The trust material belongs to the feeding deployment (pki_name), written by
  # its scripts/pki.sh (init + gateway-cert).
  param_prefix = "/dtw/${var.pki_name}"
  param_arn    = "arn:${local.partition}:ssm:${var.region}:${local.account_id}:parameter${local.param_prefix}"

  # Envoy listens high (no NET_BIND_SERVICE); the NLB maps the public port to it.
  container_port = 10000
  upstream_port  = 8080
  cfg_dir        = "/cfg"
  envoy_uid      = 101  # envoyproxy/envoy distroless
  tool_uid       = 1000 # node:alpine "node"

  # Fargate can only drop capabilities. init keeps CHOWN (hand files to the users
  # that read them); everything else drops all.
  default_capabilities = [
    "AUDIT_WRITE", "CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "MKNOD",
    "NET_BIND_SERVICE", "NET_RAW", "SETFCAP", "SETGID", "SETPCAP", "SETUID", "SYS_CHROOT",
  ]
  drop_all_capabilities = { capabilities = { add = [], drop = ["ALL"] } }
  init_capabilities     = { capabilities = { add = [], drop = [for c in local.default_capabilities : c if c != "CHOWN"] } }

  log_options = {
    "awslogs-group"  = aws_cloudwatch_log_group.this.name
    "awslogs-region" = var.region
  }

  init_script = <<-EOT
    set -eu
    umask 077
    clean() { printf '%s\n' "$(printf '%s' "$1")"; }
    clean "$INTERMEDIATE_CRT" > ${local.cfg_dir}/intermediate.crt
    clean "$ROOT_CRT"         > ${local.cfg_dir}/root.crt
    cat ${local.cfg_dir}/intermediate.crt ${local.cfg_dir}/root.crt > ${local.cfg_dir}/trust-bundle.crt
    clean "$GATEWAY_CRT" > ${local.cfg_dir}/gateway.crt
    clean "$GATEWAY_KEY" > ${local.cfg_dir}/gateway.key
    printf '%s' "$ENVOY_YAML" > ${local.cfg_dir}/envoy.yaml
    printf '%s' "$TOOL_JS"    > ${local.cfg_dir}/tool-server.js
    cd ${local.cfg_dir}
    rm -f intermediate.crt root.crt
    chmod 444 trust-bundle.crt gateway.crt envoy.yaml tool-server.js
    chmod 400 gateway.key
    chown ${local.envoy_uid}:${local.envoy_uid} trust-bundle.crt gateway.crt gateway.key envoy.yaml
    chmod 700 /gwtmp
    chown ${local.envoy_uid}:${local.envoy_uid} /gwtmp
    echo "gateway configuration written"
  EOT

  container_definitions = [
    {
      name                   = "init"
      image                  = var.tool_image
      essential              = false
      user                   = "0"
      readonlyRootFilesystem = true
      linuxParameters        = local.init_capabilities
      entryPoint             = ["sh", "-c"]
      command                = [local.init_script]
      environment = [
        { name = "ENVOY_YAML", value = module.config.envoy_yaml },
        { name = "TOOL_JS", value = module.config.tool_server_js },
      ]
      secrets = [
        { name = "ROOT_CRT", valueFrom = "${local.param_arn}/root-crt" },
        { name = "INTERMEDIATE_CRT", valueFrom = "${local.param_arn}/intermediate-crt" },
        { name = "GATEWAY_CRT", valueFrom = "${local.param_arn}/gateway-crt" },
        { name = "GATEWAY_KEY", valueFrom = "${local.param_arn}/gateway-key" },
      ]
      mountPoints = [
        { sourceVolume = "cfg", containerPath = local.cfg_dir },
        { sourceVolume = "gwtmp", containerPath = "/gwtmp" },
      ]
      logConfiguration = { logDriver = "awslogs", options = merge(local.log_options, { "awslogs-stream-prefix" = "init" }) }
    },
    {
      name                   = "envoy"
      image                  = var.envoy_image
      essential              = true
      user                   = tostring(local.envoy_uid)
      readonlyRootFilesystem = true
      linuxParameters        = local.drop_all_capabilities
      entryPoint             = ["envoy"]
      command                = ["-c", "${local.cfg_dir}/envoy.yaml", "--log-level", "info"]
      portMappings           = [{ containerPort = local.container_port, hostPort = local.container_port, protocol = "tcp" }]
      dependsOn              = [{ containerName = "init", condition = "SUCCESS" }]
      mountPoints = [
        { sourceVolume = "cfg", containerPath = local.cfg_dir, readOnly = true },
        { sourceVolume = "gwtmp", containerPath = "/tmp" },
      ]
      logConfiguration = { logDriver = "awslogs", options = merge(local.log_options, { "awslogs-stream-prefix" = "envoy" }) }
    },
  ]

  tool_definition = {
    name                   = "tool"
    image                  = var.tool_image
    essential              = true
    user                   = tostring(local.tool_uid)
    readonlyRootFilesystem = true
    linuxParameters        = local.drop_all_capabilities
    entryPoint             = ["node"]
    command                = ["${local.cfg_dir}/tool-server.js"]
    dependsOn              = [{ containerName = "init", condition = "SUCCESS" }]
    mountPoints            = [{ sourceVolume = "cfg", containerPath = local.cfg_dir, readOnly = true }]
    logConfiguration       = { logDriver = "awslogs", options = merge(local.log_options, { "awslogs-stream-prefix" = "tool" }) }
  }

  all_containers = concat(
    local.container_definitions,
    [for t in [local.tool_definition] : t if var.run_mock_upstream],
  )
}

module "config" {
  source = "../modules/envoy_spiffe_gateway_config"

  trust_domain      = var.trust_domain
  rbac_policies     = var.rbac_policies
  gateway_port      = local.container_port
  upstream_host     = "127.0.0.1"
  upstream_port     = local.upstream_port
  cert_path         = "${local.cfg_dir}/gateway.crt"
  key_path          = "${local.cfg_dir}/gateway.key"
  trust_bundle_path = "${local.cfg_dir}/trust-bundle.crt"
}

# --- IAM -----------------------------------------------------------------------
data "aws_iam_policy_document" "ecs_tasks_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["ecs-tasks.amazonaws.com"]
    }
    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = [local.account_id]
    }
  }
}

resource "aws_iam_role" "execution" {
  name                 = "${var.name}-exec"
  assume_role_policy   = data.aws_iam_policy_document.ecs_tasks_assume.json
  permissions_boundary = var.permissions_boundary_arn != "" ? var.permissions_boundary_arn : null
}

data "aws_iam_policy_document" "execution" {
  statement {
    sid       = "Logs"
    actions   = ["logs:CreateLogStream", "logs:PutLogEvents"]
    resources = ["${aws_cloudwatch_log_group.this.arn}:*"]
  }
  statement {
    sid       = "TrustParameters"
    actions   = ["ssm:GetParameters"]
    resources = ["${local.param_arn}/*"]
  }
}

resource "aws_iam_role_policy" "execution" {
  name   = "start-task"
  role   = aws_iam_role.execution.id
  policy = data.aws_iam_policy_document.execution.json
}

# --- Log group + cluster -------------------------------------------------------
resource "aws_cloudwatch_log_group" "this" {
  name              = "/ecs/${var.name}"
  retention_in_days = var.log_retention_days
}

resource "aws_ecs_cluster" "this" {
  name = var.name
}

# --- Network load balancer (TCP passthrough) -----------------------------------
resource "aws_lb" "this" {
  name               = var.name
  load_balancer_type = "network"
  internal           = false
  subnets            = local.subnet_ids
}

resource "aws_lb_target_group" "this" {
  name        = var.name
  vpc_id      = data.aws_vpc.selected.id
  target_type = "ip"
  protocol    = "TCP"
  port        = local.container_port

  health_check {
    protocol            = "TCP"
    interval            = 10
    healthy_threshold   = 2
    unhealthy_threshold = 2
  }
}

resource "aws_lb_listener" "this" {
  load_balancer_arn = aws_lb.this.arn
  protocol          = "TCP"
  port              = var.listener_port

  default_action {
    type             = "forward"
    target_group_arn = aws_lb_target_group.this.arn
  }
}

# --- Security group ------------------------------------------------------------
resource "aws_security_group" "task" {
  name        = "${var.name}-task"
  description = "Envoy SPIFFE gateway task. mTLS is the real boundary; the port is open to agents and in-VPC health checks."
  vpc_id      = data.aws_vpc.selected.id
}

resource "aws_vpc_security_group_ingress_rule" "clients" {
  for_each = toset(var.ingress_cidrs)

  security_group_id = aws_security_group.task.id
  description       = "Agent mTLS"
  ip_protocol       = "tcp"
  from_port         = local.container_port
  to_port           = local.container_port
  cidr_ipv4         = each.value
}

resource "aws_vpc_security_group_ingress_rule" "healthcheck" {
  security_group_id = aws_security_group.task.id
  description       = "NLB health checks from within the VPC"
  ip_protocol       = "tcp"
  from_port         = local.container_port
  to_port           = local.container_port
  cidr_ipv4         = data.aws_vpc.selected.cidr_block
}

resource "aws_vpc_security_group_egress_rule" "to_aws" {
  for_each = toset(var.task_egress_cidrs)

  security_group_id = aws_security_group.task.id
  description       = "AWS service APIs over HTTPS"
  ip_protocol       = "tcp"
  from_port         = 443
  to_port           = 443
  cidr_ipv4         = each.value
}

# --- Task + service ------------------------------------------------------------
resource "aws_ecs_task_definition" "this" {
  family                   = var.name
  requires_compatibilities = ["FARGATE"]
  network_mode             = "awsvpc"
  cpu                      = var.task_cpu
  memory                   = var.task_memory
  execution_role_arn       = aws_iam_role.execution.arn

  runtime_platform {
    cpu_architecture        = var.cpu_architecture
    operating_system_family = "LINUX"
  }

  volume {
    name = "cfg"
  }
  volume {
    name = "gwtmp"
  }

  container_definitions = jsonencode([for c in local.all_containers : merge({ portMappings = [], systemControls = [], volumesFrom = [] }, c)])
}

resource "aws_ecs_service" "this" {
  name            = var.name
  cluster         = aws_ecs_cluster.this.id
  task_definition = aws_ecs_task_definition.this.arn
  desired_count   = var.desired_count
  launch_type     = "FARGATE"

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
    container_name   = "envoy"
    container_port   = local.container_port
  }

  depends_on = [aws_lb_listener.this, aws_iam_role_policy.execution]
}

output "gateway_url" {
  description = "URL agents connect to (presenting an SVID over mTLS)"
  value       = "https://${aws_lb.this.dns_name}:${var.listener_port}/"
}

output "trust_domain" {
  description = "SPIFFE trust domain the gateway authorizes agent SVIDs in"
  value       = module.config.trust_domain
}
