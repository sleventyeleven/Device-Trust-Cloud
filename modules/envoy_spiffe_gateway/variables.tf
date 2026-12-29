variable "project_id" {
  description = "GCP project ID - set explicitly on each resource in this module since provider-level default project inheritance was observed to fail for modules in this environment (see modules/mtls_test_gateway)"
  type        = string
}

variable "gateway_name" {
  description = "Base name for the Envoy SPIFFE gateway VM and related resources"
  type        = string
  default     = "envoy-spiffe-gateway"
}

variable "trust_domain" {
  description = "SPIFFE trust domain for agent identities (the host part of spiffe://<trust_domain>/agent/<name>). Keep it distinct from device identities"
  type        = string
  default     = "agents.device-trust.example"
}

variable "ca_pool_name" {
  description = "Short name of the CA pool containing the intermediate CA, used to sign the gateway's server certificate (same pool device certs are issued from)"
  type        = string
}

variable "intermediate_ca_name" {
  description = "Short certificate_authority_id of the intermediate CA, used to sign the gateway's server certificate"
  type        = string
}

variable "root_ca_pem_certificate" {
  description = "PEM-encoded root CA certificate, bundled into the client CA trust file Envoy validates agent SVIDs against"
  type        = string
  sensitive   = true
}

variable "intermediate_ca_pem_certificate" {
  description = "PEM-encoded intermediate CA certificate, bundled into the client CA trust file Envoy validates agent SVIDs against"
  type        = string
  sensitive   = true
}

variable "rbac_policies" {
  description = <<-DESC
    Declarative per-identity tool scope, compiled into Envoy's RBAC filter.
    Each policy allows the listed agents (SPIFFE path, appended to the trust
    domain) to call the listed tool paths. A request that matches no policy is
    denied with 403. The default mirrors the local PoC (reader/writer).
  DESC
  type = list(object({
    name       = string
    tool_paths = list(string)
    agents     = list(string)
  }))
  default = [
    {
      name       = "read-tool"
      tool_paths = ["/read_file"]
      agents     = ["agent/reader", "agent/writer"]
    },
    {
      name       = "write-tool"
      tool_paths = ["/write_file"]
      agents     = ["agent/writer"]
    },
  ]
}

variable "gateway_port" {
  description = "Port Envoy listens on for the mTLS agent gateway"
  type        = number
  default     = 443
}

variable "allowed_source_ranges" {
  description = "CIDR ranges allowed to reach the gateway port. Default is open because the gateway itself is the authentication boundary (mTLS), but tighten this to the networks your agents run in where you can"
  type        = list(string)
  default     = ["0.0.0.0/0"]
}

variable "envoy_image" {
  description = "Envoy container image, pinned by digest (repo convention). Refresh the same way the other images are refreshed - see images/README.md"
  type        = string
  default     = "envoyproxy/envoy:distroless-v1.35.0@sha256:da99c47f08546492d19973920dc76334c592f59ad5b732a514320d959db9fa40"
}

variable "tool_image" {
  description = "Mock upstream tool image, pinned by digest. Stands in for a real tool/MCP server; swap for your own upstream once proven"
  type        = string
  default     = "node:22-alpine@sha256:83d923b3c7447fd998cbada9d918d67f64efc7375a104f4ce681f0e8cd496400"
}

variable "machine_type" {
  description = "Machine type for the gateway VM"
  type        = string
  default     = "e2-small"
}

variable "zone" {
  description = "Zone for the gateway VM"
  type        = string
  default     = "us-central1-a"
}

variable "network_name" {
  description = "Name of the VPC network the gateway VM attaches to"
  type        = string
}

variable "subnet_name" {
  description = "Name of the subnet the gateway VM attaches to"
  type        = string
}

variable "location" {
  description = "Google Cloud location for Private CA operations (e.g., us-central1)"
  type        = string
  default     = "us-central1"
}
