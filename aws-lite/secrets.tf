# The device allowlist (hostname,serial per line). It is operational data, so it
# lives in Secrets Manager rather than in the task definition, and the task
# reads it at start. Everything else the task needs (certificates and the two
# software keys) is written to Parameter Store by scripts/pki.sh and never
# passes through Terraform state.
#
# With devices_source = "store" there is no list here at all: the devices live in
# the state table and are managed with `dtw devices` (see webhook/README.md), so
# no secret is created (saving its $0.40 a month, and $0.06 for the version).

# The secret used to be a single resource; this keeps it where it is.
moved {
  from = aws_secretsmanager_secret.devices
  to   = aws_secretsmanager_secret.devices[0]
}

resource "aws_secretsmanager_secret" "devices" {
  count = local.devices_from_file ? 1 : 0

  name        = "${var.name}/devices"
  description = "Device allowlist for the ${var.name} enrollment webhook"

  # The file this is read from is the source of truth, so allow the name to be
  # reused straight after a destroy.
  recovery_window_in_days = 0
}

resource "aws_secretsmanager_secret_version" "devices" {
  count = local.devices_from_file && var.devices_file != "" ? 1 : 0

  secret_id     = aws_secretsmanager_secret.devices[0].id
  secret_string = sensitive(replace(file(var.devices_file), "\r\n", "\n"))
}
