# ---------------------------------------------------------------------------
# General
# ---------------------------------------------------------------------------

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

# ---------------------------------------------------------------------------
# PKI custody
# ---------------------------------------------------------------------------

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

# ---------------------------------------------------------------------------
# Network
# ---------------------------------------------------------------------------

variable "vpc_id" {
  description = "VPC for the load balancer and task. Empty uses the region's default VPC"
  type        = string
  default     = ""
}

variable "subnet_ids" {
  description = "At least two public subnets in different availability zones, for the ALB and the task. Empty uses the first two subnets of the VPC"
  type        = list(string)
  default     = []
}

variable "assign_public_ip" {
  description = "Give the task a public IP so it can reach KMS, DynamoDB, Secrets Manager and ECR without a NAT gateway (about $33/month each). Its security group still accepts traffic only from the load balancer"
  type        = bool
  default     = true
}

variable "ingress_cidrs" {
  description = "Source ranges allowed to reach the load balancer on 443. Devices are anywhere, so the default is the internet; narrow it when your fleet comes from known ranges"
  type        = list(string)
  default     = ["0.0.0.0/0"]
}

# ---------------------------------------------------------------------------
# Load balancer (HTTPS only: there is no port 80 listener)
# ---------------------------------------------------------------------------

variable "alb_certificate_arn" {
  description = <<-EOT
    ACM certificate for the HTTPS listener. Either a public ACM certificate for a domain you own, or the
    certificate that scripts/pki.sh alb-cert imports (signed by the KMS intermediate; devices must trust the root,
    which the install scripts already do). The script writes this into pki.auto.tfvars. The listener, and so the
    service, is not created until this is set.
  EOT
  type        = string
  default     = ""
}

variable "alb_tls_policy" {
  description = "TLS policy of the HTTPS listener"
  type        = string
  default     = "ELBSecurityPolicy-TLS13-1-2-2021-06"
}

variable "alb_deregistration_delay" {
  description = "Seconds the load balancer keeps a draining task registered. SCEP requests are sub-second, and the default of 300 makes every deployment take about three minutes"
  type        = number
  default     = 30
}

variable "alb_deletion_protection" {
  description = "Protect the load balancer from deletion. Turn on for production"
  type        = bool
  default     = false
}

# ---------------------------------------------------------------------------
# Service
# ---------------------------------------------------------------------------

variable "service_enabled" {
  description = "Create the ECS service. Leave false for the first apply, run scripts/pki.sh and scripts/push-images.sh, then set true"
  type        = bool
  default     = false
}

variable "desired_count" {
  description = "Number of tasks. One is enough for SCEP traffic; two removes the gap during a deployment at twice the compute cost"
  type        = number
  default     = 1
}

variable "task_cpu" {
  description = "Task CPU units (256 = 0.25 vCPU)"
  type        = number
  default     = 256
}

variable "task_memory" {
  description = "Task memory in MiB (must be a valid Fargate pairing with task_cpu)"
  type        = number
  default     = 512
}

variable "cpu_architecture" {
  description = "X86_64 or ARM64. ARM64 is cheaper but needs images built for it (scripts/push-images.sh --platform linux/arm64); tested on 2026-12-01"
  type        = string
  default     = "X86_64"

  validation {
    condition     = contains(["X86_64", "ARM64"], var.cpu_architecture)
    error_message = "cpu_architecture must be X86_64 or ARM64."
  }
}

variable "stepca_image" {
  description = "step-ca image, as repository@sha256:digest or repository:tag. scripts/push-images.sh writes it to images.auto.tfvars. Empty falls back to the tag \"stepca\" in the ECR repository created here, which only a MUTABLE repository allows you to maintain"
  type        = string
  default     = ""
}

variable "nginx_image" {
  description = "nginx image that fronts step-ca (see stepca_image). Empty falls back to the tag \"nginx\" in the ECR repository (MUTABLE only)"
  type        = string
  default     = ""
}

variable "webhook_image" {
  description = "device-trust-webhook image (see stepca_image). Empty falls back to the tag \"webhook\" in the ECR repository (MUTABLE only)"
  type        = string
  default     = ""
}

variable "log_retention_days" {
  description = "Retention of the CloudWatch log group"
  type        = number
  default     = 30
}

# ---------------------------------------------------------------------------
# Enrollment policy
# ---------------------------------------------------------------------------

variable "devices_file" {
  description = "Path to the device allowlist CSV (hostname,serial per line), read at plan time. Required when service_enabled and devices_source = \"file\"; leave empty with \"store\". Stored in Secrets Manager, whose 64 KB limit holds roughly 1,000 to 2,850 devices (typically about 1,500, depending on the length of the hostnames, serial numbers and notes); changing it replaces the task"
  type        = string
  default     = ""
}

variable "devices_source" {
  description = <<-EOT
    Where the webhook reads the list of devices that may enroll. "file" (default): the devices_file CSV, kept in a
    Secrets Manager secret and read when the task starts, so changing it replaces the task; it holds up to about
    1,000 to 2,850 devices (typically about 1,500). "store": the devices live in the state table (the DynamoDB table
    Terraform makes), are looked up by key on every request and are managed with `dtw devices import/add/remove`
    from a laptop, so a change takes effect at once with no redeploy and there is no practical limit (10,000
    devices occupy about 3 MB, under a cent a month). With "store" no secret is created, devices_file must be empty, and the
    list starts empty: nothing can enroll until you run `dtw devices import`. See aws-lite/README.md.
  EOT
  type        = string
  default     = "file"

  validation {
    condition     = contains(["file", "store"], var.devices_source)
    error_message = "devices_source must be \"file\" or \"store\"."
  }
}

variable "device_cache" {
  description = "With devices_source = \"store\": remember a device for this long (a Go duration such as 30s; at most 10m) instead of reading it from the table on every request. Empty (default) reads every time. A device removed from the list stays allowed for up to this long. Ignored with \"file\""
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

# ---------------------------------------------------------------------------
# Images
# ---------------------------------------------------------------------------

variable "ecr_tag_mutability" {
  description = <<-EOT
    IMMUTABLE (default) or MUTABLE. With IMMUTABLE a tag, once pushed, can never point at different bytes, and
    scripts/push-images.sh writes the images' digests to images.auto.tfvars for the task definition to use, so
    what runs is exactly what was pushed. MUTABLE lets you re-push a tag (the older flow: tags "stepca", "nginx"
    and "webhook", and a forced deployment to pick them up); it is for a repository you already run that way.
  EOT
  type        = string
  default     = "IMMUTABLE"

  validation {
    condition     = contains(["MUTABLE", "IMMUTABLE"], var.ecr_tag_mutability)
    error_message = "ecr_tag_mutability must be MUTABLE or IMMUTABLE."
  }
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

variable "task_egress_cidrs" {
  description = <<-EOT
    Where the task may open HTTPS (443) connections. The default is anywhere, because the task has no VPC
    endpoints: KMS, Secrets Manager, Parameter Store, ECR, CloudWatch Logs and DynamoDB are reached at their
    public addresses, which AWS does not publish as one range (only S3 and DynamoDB have managed prefix lists)
    and which change. Each interface endpoint costs about $7 a month, which is more than this design saves
    anywhere else. If you add VPC endpoints (and a gateway endpoint for S3, which ECR image layers need), narrow
    this to the VPC's CIDR
  EOT
  type        = list(string)
  default     = ["0.0.0.0/0"]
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
