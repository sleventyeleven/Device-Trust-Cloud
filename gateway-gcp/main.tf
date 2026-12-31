# The standalone gateway is just the runtime module, wired from this root's
# variables. All trust material comes in through trust_source, so this root is
# decoupled from any particular PKI: point it at a full-PKI Cloud CAS
# intermediate (cas) or at any step-ca / BYO deployment's Secret Manager
# secrets (secret).

module "gateway" {
  source = "../modules/envoy_spiffe_gateway"

  project_id   = var.project_id
  gateway_name = var.gateway_name
  trust_domain = var.trust_domain

  trust_source = var.trust_source

  # cas
  ca_pool_name         = var.ca_pool_name
  intermediate_ca_name = var.intermediate_ca_name
  trust_bundle_pem     = var.trust_bundle_pem
  location             = var.location

  # secret
  server_cert_secret_id   = var.server_cert_secret_id
  server_key_secret_id    = var.server_key_secret_id
  trust_bundle_secret_ids = var.trust_bundle_secret_ids

  rbac_policies         = var.rbac_policies
  gateway_port          = var.gateway_port
  allowed_source_ranges = var.allowed_source_ranges
  machine_type          = var.machine_type
  zone                  = var.zone
  network_name          = var.network_name
  subnet_name           = var.subnet_name
}
