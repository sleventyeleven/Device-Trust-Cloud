# The webhook's state: single-use enrollment phrases, pinned device keys and the
# issuance ledger (see webhook/README.md, "Where the state lives"). One table
# with string keys pk and sk, on demand, so it costs pennies at fleet scale.

resource "aws_dynamodb_table" "state" {
  name         = "${var.name}-state"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "pk"
  range_key    = "sk"

  attribute {
    name = "pk"
    type = "S"
  }

  attribute {
    name = "sk"
    type = "S"
  }

  point_in_time_recovery {
    enabled = var.state_point_in_time_recovery
  }

  deletion_protection_enabled = var.state_deletion_protection

  # Optional expiry of ledger and use records (see ledger_retention_days). The
  # webhook writes a "ttl" attribute (epoch seconds) on those items only when it is
  # started with a retention; every other item (phrases, pins, devices) has none and
  # so never expires. DynamoDB deletes expired items within about 48 hours, free.
  dynamic "ttl" {
    for_each = var.ledger_retention_days > 0 ? [1] : []

    content {
      attribute_name = "ttl"
      enabled        = true
    }
  }

  lifecycle {
    precondition {
      condition     = var.ledger_retention_days == 0 || (can(regex("^[0-9]+h$", var.cert_lifetime)) && local.ledger_retention_hours >= tonumber(trimsuffix(var.cert_lifetime, "h")) + 168)
      error_message = "ledger_retention_days needs cert_lifetime in whole hours (such as 720h) and must be at least that lifetime plus 7 days: /validate needs the ledger row of every certificate that has not expired."
    }
  }
}
