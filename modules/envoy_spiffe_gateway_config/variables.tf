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

variable "gateway_port" {
  description = "Port Envoy listens on for the mTLS agent gateway"
  type        = number
  default     = 443
}

variable "upstream_host" {
  description = "Hostname of the upstream tool/MCP server Envoy forwards allowed calls to (reachable from the Envoy runtime - e.g. a sibling container name or a service DNS name)"
  type        = string
  default     = "tool"
}

variable "upstream_port" {
  description = "Port of the upstream tool/MCP server"
  type        = number
  default     = 8080
}

variable "cert_path" {
  description = "Path, inside the Envoy runtime, to the gateway server certificate chain"
  type        = string
  default     = "/etc/envoy/certs/gateway.crt"
}

variable "key_path" {
  description = "Path, inside the Envoy runtime, to the gateway server private key"
  type        = string
  default     = "/etc/envoy/certs/gateway.key"
}

variable "trust_bundle_path" {
  description = "Path, inside the Envoy runtime, to the client-CA trust bundle Envoy validates agent SVIDs against (root + intermediate)"
  type        = string
  default     = "/etc/envoy/certs/trust-bundle.crt"
}
