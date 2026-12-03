# The two signing keys. Both are non-exportable KMS keys: nothing, including
# this Terraform, can read the private key.
#
# The root key exists only when root_mode is "kms". It is used once, by the
# operator running scripts/pki.sh, to sign the intermediate; the task role has
# no permission on it (see iam.tf), so a compromised task can sign leaf
# certificates but cannot mint a new intermediate.

resource "aws_kms_key" "root" {
  count = var.root_mode == "kms" ? 1 : 0

  description              = "${var.name} root CA signing key (operator use only, disable after signing the intermediate)"
  key_usage                = "SIGN_VERIFY"
  customer_master_key_spec = var.key_spec
  deletion_window_in_days  = var.kms_deletion_window_days
  is_enabled               = var.root_key_enabled
}

resource "aws_kms_alias" "root" {
  count = var.root_mode == "kms" ? 1 : 0

  name          = "alias/${var.name}-root"
  target_key_id = aws_kms_key.root[0].key_id
}

resource "aws_kms_key" "intermediate" {
  description              = "${var.name} intermediate CA signing key (step-ca signs device certificates with it)"
  key_usage                = "SIGN_VERIFY"
  customer_master_key_spec = var.key_spec
  deletion_window_in_days  = var.kms_deletion_window_days
}

resource "aws_kms_alias" "intermediate" {
  name          = "alias/${var.name}-intermediate"
  target_key_id = aws_kms_key.intermediate.key_id
}
