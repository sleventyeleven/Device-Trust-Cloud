output "gateway_ip" {
  description = "Public IP address of the Envoy SPIFFE gateway"
  value       = google_compute_instance.gateway.network_interface[0].access_config[0].nat_ip
}

output "gateway_url" {
  description = "Convenience URL of the Envoy SPIFFE gateway (agents present an SVID over mTLS)"
  value       = "https://${google_compute_instance.gateway.network_interface[0].access_config[0].nat_ip}:${var.gateway_port}/"
}

output "trust_domain" {
  description = "SPIFFE trust domain the gateway authorizes agent SVIDs in"
  value       = var.trust_domain
}

output "service_account_email" {
  description = "Service account the gateway VM runs as"
  value       = google_service_account.sa_gateway.email
}
