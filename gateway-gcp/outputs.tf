output "gateway_ip" {
  description = "Public IP of the Envoy SPIFFE gateway"
  value       = module.gateway.gateway_ip
}

output "gateway_url" {
  description = "URL agents connect to (presenting an SVID over mTLS)"
  value       = module.gateway.gateway_url
}

output "trust_domain" {
  description = "SPIFFE trust domain the gateway authorizes agent SVIDs in"
  value       = module.gateway.trust_domain
}

output "service_account_email" {
  description = "Service account the gateway VM runs as (grant it read on the trust secrets in secret mode - the module does this for the secrets you pass)"
  value       = module.gateway.service_account_email
}
