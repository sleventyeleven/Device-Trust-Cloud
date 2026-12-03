# The CA as one Lambda function from a container image: nginx, step-ca and the webhook run inside it, and the AWS Lambda
# Web Adapter (an extension in the image) turns function URL requests into HTTP calls to nginx. The function URL has an
# AWS-managed HTTPS address (https://<id>.lambda-url.<region>.on.aws), so there is no load balancer and no certificate
# to rotate, and the function costs nothing while idle.

resource "aws_cloudwatch_log_group" "this" {
  name              = "/dtw/${var.name}"
  retention_in_days = var.log_retention_days
}

resource "aws_lambda_function" "this" {
  count = var.service_enabled ? 1 : 0

  function_name = var.name
  role          = aws_iam_role.function.arn
  package_type  = "Image"
  image_uri     = var.lambda_image
  architectures = [var.architecture]
  memory_size   = var.memory_mb
  timeout       = var.timeout_seconds

  ephemeral_storage {
    size = 512
  }

  # -1 means "do not reserve". Anything else caps the concurrent environments.
  reserved_concurrent_executions = var.reserved_concurrency

  logging_config {
    log_format = "Text"
    log_group  = aws_cloudwatch_log_group.this.name
  }

  # Lambda's environment variables share a 4 KB limit, so only the step-ca configuration (without the certificates and
  # keys) travels here. The start-up step reads the rest from Parameter Store and, in file mode, Secrets Manager.
  # AWS_REGION is set by Lambda itself. See local.function_environment below.
  environment {
    variables = local.function_environment
  }

  lifecycle {
    precondition {
      condition     = var.lambda_image != ""
      error_message = "service_enabled needs lambda_image: run scripts/push-image.sh, which writes it to images.auto.tfvars."
    }
    precondition {
      condition     = !local.devices_from_file || var.devices_file != ""
      error_message = "devices_source = \"file\" needs devices_file, the allowlist CSV the webhook enforces (or leave devices_source at its default \"store\", with the devices in the state table)."
    }
    precondition {
      condition     = local.devices_from_file || var.devices_file == ""
      error_message = "devices_file is only used with devices_source = \"file\". With the default \"store\" the devices live in the state table (load them with dtw devices import): remove devices_file, or set devices_source = \"file\" to keep the list in a secret."
    }
    precondition {
      condition     = var.device_cache == "" || !local.devices_from_file
      error_message = "device_cache only applies with devices_source = \"store\"."
    }
    precondition {
      condition     = local.function_environment_bytes <= local.environment_limit_bytes
      error_message = "The function's environment variables (the step-ca configuration, the settings in this root and extra_environment) are ${local.function_environment_bytes} bytes; Lambda's limit is 4096 and this root keeps a margin (${local.environment_limit_bytes}). Shorten extra_environment."
    }
  }

  depends_on = [aws_iam_role_policy.function, aws_ecr_repository_policy.lambda_pull, aws_secretsmanager_secret_version.devices]
}

# Public, because devices have no AWS identity. Only /scep/* answers (nginx returns 404 for everything else).
resource "aws_lambda_function_url" "this" {
  count = var.service_enabled ? 1 : 0

  function_name      = aws_lambda_function.this[0].function_name
  authorization_type = "NONE"
  invoke_mode        = "BUFFERED"
}

# Since October 2025 a public function URL needs both permissions on the function's resource policy.
resource "aws_lambda_permission" "url" {
  count = var.service_enabled ? 1 : 0

  statement_id           = "PublicFunctionUrl"
  action                 = "lambda:InvokeFunctionUrl"
  function_name          = aws_lambda_function.this[0].function_name
  principal              = "*"
  function_url_auth_type = "NONE"
}

resource "aws_lambda_permission" "invoke" {
  count = var.service_enabled ? 1 : 0

  statement_id             = "PublicInvokeViaUrl"
  action                   = "lambda:InvokeFunction"
  function_name            = aws_lambda_function.this[0].function_name
  principal                = "*"
  invoked_via_function_url = true
}

locals {
  # Settings the webhook reads from environment variables (extra_environment) go first so that the ones this root needs
  # win if a name appears in both.
  function_environment = merge(
    var.extra_environment,
    {
      CA_JSON               = module.stepca_config.ca_json
      DTW_SSM_PREFIX        = local.param_prefix
      DTW_DB                = "dynamodb://${aws_dynamodb_table.state.name}?region=${var.region}"
      DTW_SCEP_PROVISIONER  = var.enroll_provisioner
      DTW_RENEW_PROVISIONER = var.renew_provisioner
      DTW_ROLL              = var.roll
    },
    local.devices_from_file ? {
      DTW_DEVICES_SECRET = aws_secretsmanager_secret.devices[0].arn
      # A new value starts new environments when the device list changes, so every one re-reads it.
      DTW_DEVICES_SHA = var.devices_file != "" ? substr(sha256(file(var.devices_file)), 0, 16) : "none"
      } : merge(
      { DTW_DEVICES_FROM_STORE = "true" },
      var.device_cache == "" ? {} : { DTW_DEVICE_CACHE = var.device_cache },
    ),
    var.ledger_retention_days == 0 ? {} : {
      DTW_LEDGER_RETENTION = "${local.ledger_retention_hours}h"
      DTW_CERT_LIFETIME    = var.cert_lifetime
    },
  )

  # Lambda counts the names and values of all environment variables against 4 KB. The margin covers the formatting.
  function_environment_bytes = sum([for k, v in local.function_environment : length(k) + length(v)])
  environment_limit_bytes    = 3900
}
