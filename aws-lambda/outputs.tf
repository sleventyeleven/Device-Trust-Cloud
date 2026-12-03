locals {
  function_url = var.service_enabled ? trimsuffix(aws_lambda_function_url.this[0].function_url, "/") : ""
}

output "scep_url_base" {
  description = "Base URL for the MDM profiles and install scripts. Append /scep/<provisioner>. It has a publicly trusted certificate, so devices need no extra trust to call it"
  value       = local.function_url
}

output "enroll_url" {
  description = "SCEP URL used for enrollment"
  value       = var.service_enabled ? "${local.function_url}/scep/${var.enroll_provisioner}" : ""
}

output "renew_url" {
  description = "SCEP URL used for renewal"
  value       = var.service_enabled ? "${local.function_url}/scep/${var.renew_provisioner}" : ""
}

output "webhook_db" {
  description = "Value for DTW_DB when running the dtw admin commands against this deployment"
  value       = "dynamodb://${aws_dynamodb_table.state.name}?region=${var.region}"
}

output "ecr_repository_url" {
  value = aws_ecr_repository.this.repository_url
}

output "intermediate_key_arn" {
  value = aws_kms_key.intermediate.arn
}

output "root_key_arn" {
  description = "KMS root signing key (empty when root_mode is external)"
  value       = var.root_mode == "kms" ? aws_kms_key.root[0].arn : ""
}

output "function_name" {
  value = var.service_enabled ? aws_lambda_function.this[0].function_name : ""
}

output "log_group" {
  value = aws_cloudwatch_log_group.this.name
}

# Read by scripts/pki.sh (shared with aws-lite).
output "pki_name" {
  value = var.name
}

output "pki_region" {
  value = var.region
}

output "pki_root_mode" {
  value = var.root_mode
}

output "pki_ssm_prefix" {
  value = local.param_prefix
}

output "pki_root_key_uri" {
  value = var.root_mode == "kms" ? local.root_key_uri : ""
}

output "pki_intermediate_key_uri" {
  value = local.intermediate_key_uri
}

output "pki_root_common_name" {
  value = var.root_common_name
}

output "pki_intermediate_common_name" {
  value = var.intermediate_common_name
}

output "pki_tags_cli" {
  value = join(" ", [for k, v in var.tags : "Key=${k},Value=${v}"])
}

output "admin_image" {
  description = "The image the function runs, by digest once scripts/push-image.sh has run. It also holds the dtw admin commands: docker run --entrypoint dtw <this> phrase new ..."
  value       = var.lambda_image
}
