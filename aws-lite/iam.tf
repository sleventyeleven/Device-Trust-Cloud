# Two roles, both minimal.
#
# execution role - used by ECS itself to start the task: pull the images, read
#                  the parameters and the device list, write logs.
# task role      - used by the containers: sign with the INTERMEDIATE key and
#                  read and write the state table. Nothing else. In particular
#                  there is no permission on the root key.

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

# ---------------------------------------------------------------------------
# Execution role
# ---------------------------------------------------------------------------

resource "aws_iam_role" "execution" {
  name                 = "${var.name}-exec"
  assume_role_policy   = data.aws_iam_policy_document.ecs_tasks_assume.json
  permissions_boundary = var.permissions_boundary_arn != "" ? var.permissions_boundary_arn : null
}

data "aws_iam_policy_document" "execution" {
  statement {
    sid       = "EcrToken"
    actions   = ["ecr:GetAuthorizationToken"]
    resources = ["*"]
  }

  statement {
    sid       = "EcrPull"
    actions   = ["ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer", "ecr:BatchCheckLayerAvailability"]
    resources = [aws_ecr_repository.this.arn]
  }

  statement {
    sid       = "Logs"
    actions   = ["logs:CreateLogStream", "logs:PutLogEvents"]
    resources = ["${aws_cloudwatch_log_group.this.arn}:*"]
  }

  statement {
    sid       = "PkiParameters"
    actions   = ["ssm:GetParameters"]
    resources = ["${local.param_arn}/*"]
  }

  # Only when the device list is a secret (devices_source = "file"). In store mode
  # the list is read by the task role from the state table, below.
  dynamic "statement" {
    for_each = local.devices_from_file ? [1] : []

    content {
      sid       = "DeviceList"
      actions   = ["secretsmanager:GetSecretValue"]
      resources = [aws_secretsmanager_secret.devices[0].arn]
    }
  }
}

resource "aws_iam_role_policy" "execution" {
  name   = "start-task"
  role   = aws_iam_role.execution.id
  policy = data.aws_iam_policy_document.execution.json
}

# ---------------------------------------------------------------------------
# Task role
# ---------------------------------------------------------------------------

resource "aws_iam_role" "task" {
  name                 = "${var.name}-task"
  assume_role_policy   = data.aws_iam_policy_document.ecs_tasks_assume.json
  permissions_boundary = var.permissions_boundary_arn != "" ? var.permissions_boundary_arn : null
}

data "aws_iam_policy_document" "task" {
  statement {
    sid       = "SignWithIntermediate"
    actions   = ["kms:Sign", "kms:GetPublicKey", "kms:DescribeKey"]
    resources = [aws_kms_key.intermediate.arn]
  }

  statement {
    # Also covers the device list in devices_source = "store", which needs nothing
    # more: the lookup is GetItem (a strongly consistent read by key); a device or
    # its serial number is written and removed with TransactWriteItems, which IAM
    # authorises through the item actions it contains (PutItem, DeleteItem); and
    # listing for the admin commands is Query. See webhook/README.md.
    sid = "WebhookState"
    actions = [
      "dynamodb:GetItem",
      "dynamodb:PutItem",
      "dynamodb:UpdateItem",
      "dynamodb:DeleteItem",
      "dynamodb:Query",
      "dynamodb:Scan",
      "dynamodb:DescribeTable",
    ]
    resources = [aws_dynamodb_table.state.arn]
  }
}

resource "aws_iam_role_policy" "task" {
  name   = "ca-and-state"
  role   = aws_iam_role.task.id
  policy = data.aws_iam_policy_document.task.json
}
