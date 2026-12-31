# Standalone Envoy SPIFFE gateway on GCP (a GCE VM). This root deploys ONLY the
# gateway and points it at an existing CA / trust source via trust_source - it
# does not create or depend on any PKI of its own. Deploying this root is the
# opt-in; nothing here runs unless you apply it.

variable "project_id" {
  description = "GCP project the gateway VM runs in (and, in secret mode, where the trust secrets live)"
  type        = string
}

variable "region" {
  description = "Region for the gateway VM"
  type        = string
  default     = "us-central1"
}

variable "zone" {
  description = "Zone for the gateway VM"
  type        = string
  default     = "us-central1-a"
}

variable "gateway_name" {
  description = "Base name for the gateway VM and its resources"
  type        = string
  default     = "envoy-spiffe-gateway"
}

variable "trust_domain" {
  description = "SPIFFE trust domain for agent identities authorized at the gateway"
  type        = string
  default     = "agents.device-trust.example"
}

variable "rbac_policies" {
  description = "Declarative per-identity tool scope for the RBAC filter. Default mirrors the PoC (reader/writer)"
  type = list(object({
    name       = string
    tool_paths = list(string)
    agents     = list(string)
  }))
  default = [
    { name = "read-tool", tool_paths = ["/read_file"], agents = ["agent/reader", "agent/writer"] },
    { name = "write-tool", tool_paths = ["/write_file"], agents = ["agent/writer"] },
  ]
}

# --- Trust source: point at whatever CA you have -------------------------------
variable "trust_source" {
  description = "\"cas\" (self-issue the server cert off a Cloud CAS intermediate) or \"secret\" (fetch cert/key/bundle from Secret Manager; for step-ca / any BYO-cert path)"
  type        = string
  default     = "secret"

  validation {
    condition     = contains(["cas", "secret"], var.trust_source)
    error_message = "trust_source must be \"cas\" or \"secret\"."
  }
}

# trust_source = "cas"
variable "ca_pool_name" {
  description = "cas: CA pool holding the intermediate that signs the gateway's server cert"
  type        = string
  default     = ""
}

variable "intermediate_ca_name" {
  description = "cas: certificate_authority_id of that intermediate"
  type        = string
  default     = ""
}

variable "trust_bundle_pem" {
  description = "cas: PEM trust bundle (intermediate + root) Envoy validates agent SVIDs against"
  type        = string
  default     = ""
  sensitive   = true
}

variable "location" {
  description = "cas: Google Cloud location for Private CA operations"
  type        = string
  default     = "us-central1"
}

# trust_source = "secret" (secret IDs in var.project_id)
variable "server_cert_secret_id" {
  description = "secret: Secret Manager secret ID holding the gateway server certificate chain"
  type        = string
  default     = ""
}

variable "server_key_secret_id" {
  description = "secret: Secret Manager secret ID holding the gateway server private key"
  type        = string
  default     = ""
}

variable "trust_bundle_secret_ids" {
  description = "secret: ordered secret IDs (intermediate first, then root) concatenated into the client-CA trust bundle, e.g. [\"dtw-lite-intermediate-crt\", \"dtw-lite-root-crt\"]"
  type        = list(string)
  default     = []
}

# --- Runtime -------------------------------------------------------------------
variable "network_name" {
  description = "VPC network the gateway VM attaches to"
  type        = string
  default     = "default"
}

variable "subnet_name" {
  description = "Subnet the gateway VM attaches to (in var.region)"
  type        = string
  default     = "default"
}

variable "machine_type" {
  description = "Machine type for the gateway VM"
  type        = string
  default     = "e2-small"
}

variable "gateway_port" {
  description = "Port Envoy listens on for agent mTLS"
  type        = number
  default     = 443
}

variable "allowed_source_ranges" {
  description = "CIDR ranges allowed to reach the gateway port (mTLS is the real boundary; tighten where you can)"
  type        = list(string)
  default     = ["0.0.0.0/0"]
}
