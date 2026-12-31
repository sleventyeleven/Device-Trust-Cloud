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

# --- Trust source --------------------------------------------------------------
# How the gateway gets its server cert/key and the client-CA trust bundle. This
# is the input that decouples the gateway from any one PKI: a full deployment
# can self-issue off its Cloud CAS intermediate; a lighter deployment (e.g.
# step-ca on Cloud Run, where the CA material lives only in Secret Manager and
# never in Terraform state) feeds secret references instead.

variable "trust_source" {
  description = <<-DESC
    Where the gateway's TLS material comes from:
      "cas"    - self-issue the server cert off a Google Cloud CAS intermediate
                 (set ca_pool_name, intermediate_ca_name, trust_bundle_pem). The
                 server key is generated here and stored in Secret Manager.
      "secret" - the server cert, server key and trust bundle are already in
                 Secret Manager (set *_secret_id). Nothing is minted here; the
                 VM fetches all three at boot. Use this for step-ca / BYO-cert
                 paths where key material is kept out of Terraform state.
  DESC
  type        = string
  default     = "cas"
  validation {
    condition     = contains(["cas", "secret"], var.trust_source)
    error_message = "trust_source must be \"cas\" or \"secret\"."
  }
}

# trust_source = "cas"
variable "ca_pool_name" {
  description = "trust_source=cas: short name of the CA pool containing the intermediate CA used to sign the gateway's server certificate"
  type        = string
  default     = ""
}

variable "intermediate_ca_name" {
  description = "trust_source=cas: short certificate_authority_id of the intermediate CA used to sign the gateway's server certificate"
  type        = string
  default     = ""
}

variable "trust_bundle_pem" {
  description = "trust_source=cas: PEM trust bundle (intermediate + root, in that order) Envoy validates agent SVIDs against. Delivered to the VM via instance metadata"
  type        = string
  default     = ""
  sensitive   = true
}

# trust_source = "secret" (secret IDs in the same project; versions resolved as :latest at boot)
variable "server_cert_secret_id" {
  description = "trust_source=secret: Secret Manager secret ID holding the gateway server certificate chain (PEM)"
  type        = string
  default     = ""
}

variable "server_key_secret_id" {
  description = "trust_source=secret: Secret Manager secret ID holding the gateway server private key (PEM)"
  type        = string
  default     = ""
}

variable "trust_bundle_secret_ids" {
  description = "trust_source=secret: ordered list of Secret Manager secret IDs whose PEMs are concatenated into the client-CA trust bundle Envoy validates agent SVIDs against. Put the intermediate first, then the root (e.g. [\"<name>-intermediate-crt\", \"<name>-root-crt\"]). The VM fetches and concatenates them at boot"
  type        = list(string)
  default     = []
}

# --- Upstream + runtime --------------------------------------------------------
variable "upstream_host" {
  description = "Hostname of the upstream tool/MCP server (reachable from the VM's docker network). Defaults to the bundled mock tool container"
  type        = string
  default     = "tool"
}

variable "upstream_port" {
  description = "Port of the upstream tool/MCP server"
  type        = number
  default     = 8080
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

variable "run_mock_upstream" {
  description = "Run the bundled mock tool container on the VM. Set false when upstream_host points at a real external upstream"
  type        = bool
  default     = true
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
  description = "trust_source=cas: Google Cloud location for Private CA operations (e.g., us-central1)"
  type        = string
  default     = "us-central1"
}
