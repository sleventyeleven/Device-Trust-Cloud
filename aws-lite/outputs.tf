output "scep_url_base" {
  description = "Base URL for the MDM profiles and install scripts. Append /scep/<provisioner>"
  value       = "https://${aws_lb.this.dns_name}"
}

output "enroll_url" {
  description = "SCEP URL used for enrollment"
  value       = "https://${aws_lb.this.dns_name}/scep/${var.enroll_provisioner}"
}

output "renew_url" {
  description = "SCEP URL used for renewal"
  value       = "https://${aws_lb.this.dns_name}/scep/${var.renew_provisioner}"
}

output "alb_dns_name" {
  description = "DNS name of the load balancer. Point your own domain at it with a CNAME if you use one"
  value       = aws_lb.this.dns_name
}

output "webhook_db" {
  description = "Value for DTW_DB when running the dtw admin commands (phrase, uses, issued) against this deployment"
  value       = "dynamodb://${aws_dynamodb_table.state.name}?region=${var.region}"
}

output "state_table_arn" {
  description = "ARN of the webhook's DynamoDB table, for an operator IAM policy"
  value       = aws_dynamodb_table.state.arn
}

output "ecr_repository_url" {
  description = "Repository scripts/push-images.sh pushes to"
  value       = aws_ecr_repository.this.repository_url
}

output "intermediate_key_arn" {
  description = "KMS intermediate signing key"
  value       = aws_kms_key.intermediate.arn
}

output "root_key_arn" {
  description = "KMS root signing key (empty when root_mode is external)"
  value       = var.root_mode == "kms" ? aws_kms_key.root[0].arn : ""
}

output "cluster_name" {
  value = aws_ecs_cluster.this.name
}

output "service_name" {
  value = var.service_enabled ? aws_ecs_service.this[0].name : ""
}

output "log_group" {
  value = aws_cloudwatch_log_group.this.name
}

# Read by scripts/pki.sh with `terraform output -raw`.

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
  description = "The tags in AWS CLI form, for the certificate scripts/pki.sh imports. Values must not contain spaces"
  value       = join(" ", [for k, v in var.tags : "Key=${k},Value=${v}"])
}

output "webhook_image" {
  description = "The webhook image the task runs, by digest once scripts/push-images.sh has run. It also holds the dtw admin commands"
  value       = local.webhook_image
}
