# One role, the function's execution role. It can sign with the INTERMEDIATE key and nothing else in KMS (there is no
# permission on the root key), read and write the state table, read its own configuration, and write its own logs.

data "aws_iam_policy_document" "lambda_assume" {
  statement {
    actions = ["sts:AssumeRole"]

    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }

    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = [local.account_id]
    }
  }
}

resource "aws_iam_role" "function" {
  name                 = "${var.name}-fn"
  assume_role_policy   = data.aws_iam_policy_document.lambda_assume.json
  permissions_boundary = var.permissions_boundary_arn != "" ? var.permissions_boundary_arn : null
}

data "aws_iam_policy_document" "function" {
  statement {
    sid       = "SignWithIntermediate"
    actions   = ["kms:Sign", "kms:GetPublicKey", "kms:DescribeKey"]
    resources = [aws_kms_key.intermediate.arn]
  }

  # What the running function does to the table: read pins, phrases, devices and ledger rows by key (GetItem), list the
  # phrase partition and the first device at start (Query), and write a use record, a pin and a ledger row (PutItem,
  # alone or inside a transaction, which IAM authorises through the item actions it contains). Creating phrases, devices
  # and pins, deleting them, scanning for the admin listings and TTL are the operator's (dtw ... from a laptop) or
  # DynamoDB's own (it deletes expired items without any permission), so the function has none of those: a
  # compromised function cannot delete rows or read the whole table (PutItem can still overwrite a row it knows the key of).
  # DescribeTable is the webhook's check that its table exists when it opens it.
  statement {
    sid = "WebhookState"
    actions = [
      "dynamodb:GetItem", "dynamodb:PutItem", "dynamodb:Query", "dynamodb:DescribeTable",
    ]
    resources = [aws_dynamodb_table.state.arn]
  }

  statement {
    sid       = "PkiParameters"
    actions   = ["ssm:GetParameters"]
    resources = ["${local.param_arn}/*"]
  }

  # Only when the device list is a secret (devices_source = "file"). In store mode the function has no Secrets Manager
  # permission at all.
  dynamic "statement" {
    for_each = local.devices_from_file ? [1] : []

    content {
      sid       = "DeviceList"
      actions   = ["secretsmanager:GetSecretValue"]
      resources = [aws_secretsmanager_secret.devices[0].arn]
    }
  }

  statement {
    sid       = "Logs"
    actions   = ["logs:CreateLogStream", "logs:PutLogEvents"]
    resources = ["${aws_cloudwatch_log_group.this.arn}:*"]
  }
}

resource "aws_iam_role_policy" "function" {
  name   = "ca-and-state"
  role   = aws_iam_role.function.id
  policy = data.aws_iam_policy_document.function.json
}
