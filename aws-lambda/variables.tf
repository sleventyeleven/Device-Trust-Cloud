# Variables shared with aws-lite are copied from it unchanged; the Lambda-specific ones follow.

variable "region" {
  description = "AWS region for everything in this root"
  type        = string
  default     = "us-east-1"
}

variable "aws_profile" {
  description = "Optional AWS CLI profile for the provider. Leave empty to use the default credential chain"
  type        = string
  default     = ""
}

variable "name" {
  description = "Name prefix for every resource, and the path segment of the SSM parameters (/dtw/<name>/...)"
  type        = string
  default     = "dtw-lite"

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{2,28}$", var.name))
    error_message = "name must be 3-29 characters: lowercase letters, digits and hyphens, starting with a letter."
  }
}

variable "tags" {
  description = "Tags applied to every resource through the provider's default_tags"
  type        = map(string)
  default     = { project = "dtw" }
}

variable "permissions_boundary_arn" {
  description = "Permissions boundary to attach to the IAM roles this root creates. Required when the deploying identity may only create roles with a boundary"
  type        = string
  default     = ""
}

variable "root_mode" {
  description = <<-EOT
    Where the root key lives.
      kms      - a non-exportable KMS key in this account signs the intermediate once (scripts/pki.sh init).
                 Disable it afterwards with root_key_enabled = false.
      external - no root key here. You hold the root elsewhere (offline, an HSM, another account, a managed CA)
                 and sign the intermediate's CSR yourself; scripts/pki.sh init walks through it.
  EOT
  type        = string
  default     = "kms"

  validation {
    condition     = contains(["kms", "external"], var.root_mode)
    error_message = "root_mode must be \"kms\" or \"external\"."
  }
}

variable "root_key_enabled" {
  description = "Whether the root KMS key can sign. Set to false after the intermediate is signed, and back to true only to sign the next intermediate. Ignored when root_mode is external"
  type        = bool
  default     = true
}

variable "key_spec" {
  description = "KMS key spec of the root and intermediate keys"
  type        = string
  default     = "RSA_3072"

  validation {
    condition     = contains(["RSA_2048", "RSA_3072", "RSA_4096"], var.key_spec)
    error_message = "key_spec must be RSA_2048, RSA_3072 or RSA_4096 (step-ca signs SCEP certificates with RSA)."
  }
}

variable "kms_deletion_window_days" {
  description = "Days a KMS key waits after deletion is requested (7-30). A pending-deletion key is not billed on AWS"
  type        = number
  default     = 30

  validation {
    condition     = var.kms_deletion_window_days >= 7 && var.kms_deletion_window_days <= 30
    error_message = "kms_deletion_window_days must be between 7 and 30."
  }
}

variable "root_common_name" {
  description = "Subject common name of the root certificate (used by scripts/pki.sh)"
  type        = string
  default     = "Device Trust Root CA"
}

variable "intermediate_common_name" {
  description = "Subject common name of the intermediate certificate (used by scripts/pki.sh)"
  type        = string
  default     = "Device Trust Intermediate CA"
}

variable "service_enabled" {
  description = "Create the ECS service. Leave false for the first apply, run scripts/pki.sh and scripts/push-images.sh, then set true"
  type        = bool
  default     = false
}

variable "log_retention_days" {
  description = "Retention of the CloudWatch log group"
  type        = number
  default     = 30
}

variable "devices_file" {
  description = "Path to the device allowlist CSV (hostname,serial per line), read at plan time. Only for devices_source = \"file\" (then required when service_enabled); leave empty with the default \"store\". Stored in Secrets Manager, whose 64 KB limit holds roughly 1,000 to 2,850 devices (typically about 1,500, depending on the length of the hostnames, serial numbers and notes); changing it starts new execution environments"
  type        = string
  default     = ""
}

variable "enroll_provisioner" {
  description = "SCEP provisioner name for enrollment"
  type        = string
  default     = "device-trust-scep"
}

variable "renew_provisioner" {
  description = "SCEP provisioner name for renewal"
  type        = string
  default     = "device-trust-scep-renew"
}

variable "cert_lifetime" {
  description = "Lifetime of issued device certificates as a Go duration. With no revocation endpoint in this design, keep it short"
  type        = string
  default     = "720h"
}

variable "state_point_in_time_recovery" {
  description = "Enable point-in-time recovery on the DynamoDB table (about $0.20/GB-month, so cents: the table holds phrases, pins and the ledger and is tiny). On by default because the pins are the only record of which key each device enrolled with: without a restore point, losing the table makes every device enroll again"
  type        = bool
  default     = true
}

variable "state_deletion_protection" {
  description = "Protect the DynamoDB table from deletion. Turn on for production"
  type        = bool
  default     = false
}

variable "ecr_keep_images" {
  description = "How many tagged images of each component (step-ca, nginx, webhook) the repository keeps; older ones expire. A task keeps running the image it started with, but one that restarts after its image expired cannot start, so keep more than the number of versions you might roll back across"
  type        = number
  default     = 10

  validation {
    condition     = var.ecr_keep_images >= 2
    error_message = "ecr_keep_images must be at least 2: the running image and the one before it."
  }
}


variable "lambda_image" {
  description = "The Lambda container image, as repository@sha256:digest. scripts/push-image.sh writes it to images.auto.tfvars. Lambda needs a single-architecture image manifest (no index, no attestations)"
  type        = string
  default     = ""
}

variable "architecture" {
  description = "arm64 (Graviton, cheaper) or x86_64. Must match the image that was pushed"
  type        = string
  default     = "arm64"

  validation {
    condition     = contains(["arm64", "x86_64"], var.architecture)
    error_message = "architecture must be arm64 or x86_64."
  }
}

variable "memory_mb" {
  description = "Function memory. Lambda gives CPU in proportion (about 0.29 vCPU at 512 MB, 1 vCPU at 1769 MB). The three processes use under 50 MB; 128 MB is too slow (cold start about 1.5 to 2 s, warm requests 100 to 200 ms in local tests)"
  type        = number
  default     = 512
}

variable "timeout_seconds" {
  description = "Function timeout. step-ca gives the webhook 10 s, and nginx waits 30 s for step-ca"
  type        = number
  default     = 30
}

variable "reserved_concurrency" {
  description = "Cap on concurrent environments (and so on cost and on datastore load). -1 leaves it unreserved. A new account's concurrency limit may be too low to reserve any"
  type        = number
  default     = -1
}

variable "roll" {
  description = "Any new value starts new execution environments, so they re-read the certificates and keys. Change it after scripts/pki.sh renew-leaves"
  type        = string
  default     = ""
}

variable "extra_environment" {
  description = "Extra environment variables for the function, for settings the webhook reads from the environment (for example DTW_DEVICES_FROM_STORE for a datastore-backed device list). Not for secrets: environment variables are readable by anyone who can read the function's configuration. All variables together share Lambda's 4 KB limit"
  type        = map(string)
  default     = {}
}

variable "devices_source" {
  description = <<-EOT
    Where the webhook reads the list of devices that may enroll. "store" (default): the devices live in the state table
    (the DynamoDB table Terraform makes), are looked up by key on every request and are managed with
    `dtw devices import/add/remove` from a laptop, so a change takes effect at once with no redeploy and there is no
    practical limit (10,000 devices occupy about 3 MB, under a cent a month). No secret is created, the function has
    no Secrets Manager permission, devices_file must be empty, and the list starts empty: nothing can enroll until you
    run `dtw devices import`. "file": the devices_file CSV, kept in a Secrets Manager secret and read when an
    execution environment starts, so changing it starts new environments; it holds up to about 1,000 to 2,850
    devices (typically about 1,500, a 64 KB secret). See aws-lambda/README.md.
  EOT
  type        = string
  default     = "store"

  validation {
    condition     = contains(["file", "store"], var.devices_source)
    error_message = "devices_source must be \"file\" or \"store\"."
  }
}

variable "device_cache" {
  description = "With devices_source = \"store\": remember a device for this long (a Go duration such as 30s; at most 10m) instead of reading it from the table on every request. Empty (default) reads every time. A device removed from the list stays allowed for up to this long, in each execution environment that has it cached. Not allowed with \"file\""
  type        = string
  default     = ""

  validation {
    condition     = var.device_cache == "" || can(regex("^([0-9]+([.][0-9]+)?(ms|s|m))+$", var.device_cache))
    error_message = "device_cache must be empty or a Go duration in ms, s and m units such as 30s or 2m (at most 10m); the webhook refuses to start with anything else."
  }
}

variable "ledger_retention_days" {
  description = <<-EOT
    0 (default): the issuance ledger and the enrollment use records are kept forever, as always. A number of days:
    DynamoDB TTL is enabled on the state table and the webhook marks each ledger row and use record to expire
    that many days after it is written (but never before its certificate or phrase has expired, plus 7 days).
    Must be at least cert_lifetime plus 7 days, because /validate needs the ledger row of every certificate that
    has not expired. DynamoDB deletes within about 48 hours of the time, at no charge. Records written before this
    was turned on have no expiry: delete them with `dtw prune`.
  EOT
  type        = number
  default     = 0

  validation {
    condition     = var.ledger_retention_days >= 0 && floor(var.ledger_retention_days) == var.ledger_retention_days
    error_message = "ledger_retention_days must be 0 or a whole number of days."
  }
}
