variable "intermediate_key_uri" {
  description = "step-ca key URI of the KMS intermediate, for example \"awskms:key-id=alias/dtw-lite-intermediate;region=us-east-1\" or a cloudkms:projects/... key version"
  type        = string
}

variable "kms" {
  description = "step-ca \"kms\" block for the intermediate's key: { type = \"awskms\", region = \"us-east-1\" } or { type = \"cloudkms\" }"
  type = object({
    type   = string
    region = optional(string)
  })
}

variable "config_dir" {
  description = "Directory inside the container where the init step writes root.crt and intermediate.crt (and the file this config becomes)"
  type        = string
  default     = "/cfg"
}

variable "port" {
  description = "Port step-ca listens on, inside the task or instance"
  type        = number
  default     = 9000
}

variable "webhook_base_url" {
  description = "Base URL of the device-trust-webhook as step-ca reaches it. step-ca only calls https URLs"
  type        = string
  default     = "https://localhost:8081"
}

variable "enroll_provisioner" {
  description = "SCEP provisioner for enrollment (per-device challenge)"
  type        = string
  default     = "device-trust-scep"
}

variable "renew_provisioner" {
  description = "SCEP provisioner for renewal (no phrase, the existing certificate authenticates)"
  type        = string
  default     = "device-trust-scep-renew"
}

variable "cert_lifetime" {
  description = "Lifetime of issued device certificates as a Go duration. Short lifetimes are what replace revocation in this design"
  type        = string
  default     = "720h"
}

variable "log_format" {
  description = "step-ca log format"
  type        = string
  default     = "text"
}
