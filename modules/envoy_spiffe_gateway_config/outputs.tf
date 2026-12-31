output "envoy_yaml" {
  description = "Rendered Envoy bootstrap configuration (mTLS termination + SPIFFE RBAC). The consuming runtime writes this to disk and runs Envoy against it"
  value       = local.envoy_yaml
}

output "tool_server_js" {
  description = "Rendered mock upstream tool (zero-dependency Node http server). Swap for a real upstream in production"
  value       = local.tool_server_js
}

output "trust_domain" {
  description = "SPIFFE trust domain the gateway authorizes agent SVIDs in"
  value       = var.trust_domain
}
