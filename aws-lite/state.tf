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
}
