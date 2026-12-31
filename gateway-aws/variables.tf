# Standalone Envoy SPIFFE gateway on AWS (ECS Fargate behind a network load
# balancer). Its own Terraform root: it deploys ONLY the gateway and reads its
# trust material from an existing deployment's SSM parameters. It creates no PKI.

variable "region" {
  description = "AWS region (same region as the deployment whose trust it reads)"
  type        = string
  default     = "us-east-1"
}

variable "aws_profile" {
  description = "Optional AWS CLI profile. Empty uses the default credential chain"
  type        = string
  default     = ""
}

variable "tags" {
  description = "Tags applied to every resource via default_tags"
  type        = map(string)
  default     = { project = "dtw" }
}

variable "name" {
  description = "Name prefix for the gateway's own resources (cluster, roles, NLB, task)"
  type        = string
  default     = "dtw-agent-gw"

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{2,28}$", var.name))
    error_message = "name must be 3-29 characters: lowercase letters, digits and hyphens, starting with a letter."
  }
}

variable "pki_name" {
  description = "Name of the deployment whose trust material the gateway reads: its SSM parameters live under /dtw/<pki_name>/ (root-crt, intermediate-crt, gateway-crt, gateway-key). Mint the gateway cert there with scripts/pki.sh gateway-cert"
  type        = string
  default     = "dtw-lite"
}

variable "permissions_boundary_arn" {
  description = "Permissions boundary for the IAM roles this root creates (if your account requires one)"
  type        = string
  default     = ""
}

# --- Network -------------------------------------------------------------------
variable "vpc_id" {
  description = "VPC for the load balancer and task. Empty uses the region's default VPC"
  type        = string
  default     = ""
}

variable "subnet_ids" {
  description = "At least two public subnets in different AZs. Empty uses the first two of the VPC"
  type        = list(string)
  default     = []
}

variable "assign_public_ip" {
  description = "Give the task a public IP so it can reach AWS APIs (SSM, logs) without a NAT gateway"
  type        = bool
  default     = true
}

variable "ingress_cidrs" {
  description = "Source ranges allowed to reach the gateway on the listener port (agents). mTLS is the real boundary"
  type        = list(string)
  default     = ["0.0.0.0/0"]
}

variable "task_egress_cidrs" {
  description = "Where the task may open HTTPS (443): AWS service APIs. Narrow to the VPC CIDR if you add VPC endpoints"
  type        = list(string)
  default     = ["0.0.0.0/0"]
}

# --- Enforcement ---------------------------------------------------------------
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

variable "listener_port" {
  description = "Port the network load balancer listens on for agent mTLS"
  type        = number
  default     = 443
}

# --- Runtime -------------------------------------------------------------------
variable "envoy_image" {
  description = "Envoy container image, pinned by digest"
  type        = string
  default     = "envoyproxy/envoy:distroless-v1.35.0@sha256:da99c47f08546492d19973920dc76334c592f59ad5b732a514320d959db9fa40"
}

variable "tool_image" {
  description = "Image for the init container and the bundled mock upstream, pinned by digest (needs a shell)"
  type        = string
  default     = "node:22-alpine@sha256:83d923b3c7447fd998cbada9d918d67f64efc7375a104f4ce681f0e8cd496400"
}

variable "run_mock_upstream" {
  description = "Run the bundled mock tool container. Set false to point at a real upstream"
  type        = bool
  default     = true
}

variable "task_cpu" {
  description = "Task CPU units (256 = 0.25 vCPU)"
  type        = number
  default     = 256
}

variable "task_memory" {
  description = "Task memory in MiB (a valid Fargate pairing with task_cpu)"
  type        = number
  default     = 512
}

variable "cpu_architecture" {
  description = "X86_64 or ARM64"
  type        = string
  default     = "X86_64"

  validation {
    condition     = contains(["X86_64", "ARM64"], var.cpu_architecture)
    error_message = "cpu_architecture must be X86_64 or ARM64."
  }
}

variable "desired_count" {
  description = "Number of gateway tasks"
  type        = number
  default     = 1
}

variable "log_retention_days" {
  description = "Retention of the CloudWatch log group"
  type        = number
  default     = 30
}
