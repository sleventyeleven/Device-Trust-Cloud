variable "project_id" {
  description = "Project that holds everything this root creates"
  type        = string
}

variable "region" {
  description = "Region for Cloud Run, Artifact Registry, Cloud KMS and Firestore. Must offer Cloud KMS HSM if kms_protection_level is HSM"
  type        = string
  default     = "us-central1"
}

variable "impersonate_service_account" {
  description = "Service account to impersonate instead of using your own credentials. Empty uses your credentials"
  type        = string
  default     = ""
}

variable "name" {
  description = "Name prefix for the service, service account, repository and secrets (lowercase letters, digits and hyphens; at most 24 characters)"
  type        = string
  default     = "dtw-lite"

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{1,22}[a-z0-9]$", var.name))
    error_message = "name must be 3 to 24 characters: lowercase letters, digits and hyphens, starting with a letter."
  }
}

variable "labels" {
  description = "Labels on everything that takes labels"
  type        = map(string)
  default     = { project = "dtw" }
}

variable "enable_apis" {
  description = "Enable the Google APIs this root needs. Turn off if the project manages its APIs elsewhere (they are never disabled on destroy)"
  type        = bool
  default     = true
}

# ---- Keys ---------------------------------------------------------------------

variable "kms_key_ring_name" {
  description = "Cloud KMS key ring name. Empty uses var.name. KEY RINGS AND KEYS CAN NEVER BE DELETED and their names can never be reused, so after a destroy a new deployment in the same project needs a new name here"
  type        = string
  default     = ""
}

variable "kms_protection_level" {
  description = "HSM (key material in a hardware module, about $2.50 per key version per month) or SOFTWARE (a few cents per month, same non-exportability and audit trail)"
  type        = string
  default     = "HSM"

  validation {
    condition     = contains(["HSM", "SOFTWARE"], var.kms_protection_level)
    error_message = "kms_protection_level must be HSM or SOFTWARE."
  }
}

variable "key_algorithm" {
  description = "Signing algorithm of the root and intermediate keys"
  type        = string
  default     = "RSA_SIGN_PKCS1_3072_SHA256"
}

variable "kms_destroy_scheduled_duration" {
  description = "How long a destroyed key version stays recoverable AND BILLED. Google's default is 30 days and it can only be set when the key is created. 86400s is the shortest allowed; use it for tests"
  type        = string
  default     = "2592000s"
}

variable "root_mode" {
  description = "kms: a second Cloud KMS key is the root, used once to sign the intermediate. external: you hold the root (offline, an HSM, a managed CA) and sign the intermediate's CSR yourself"
  type        = string
  default     = "kms"

  validation {
    condition     = contains(["kms", "external"], var.root_mode)
    error_message = "root_mode must be kms or external."
  }
}

variable "root_key_enabled" {
  description = "Set false after the intermediate is signed so the root key cannot sign again (root_mode = kms). A disabled key version is still billed; with HSM keys consider root_mode = external"
  type        = bool
  default     = true
}

variable "root_common_name" {
  description = "Common name of the root certificate"
  type        = string
  default     = "Device Trust Lite Root CA"
}

variable "intermediate_common_name" {
  description = "Common name of the intermediate certificate"
  type        = string
  default     = "Device Trust Lite Intermediate CA"
}

variable "enable_kms_audit_logs" {
  description = "Turn on Cloud KMS data-access audit logs for the project (they are off by default). They are the independent record of every signature. This is authoritative for cloudkms.googleapis.com in the project: set false if the project already manages it"
  type        = bool
  default     = true
}

# ---- Service ------------------------------------------------------------------

variable "service_enabled" {
  description = "Create the Cloud Run service. Leave false until the ceremony has run and the images are pushed (see the README)"
  type        = bool
  default     = false
}

variable "public_access" {
  description = "Let anyone call the service (roles/run.invoker for allUsers). Devices have no Google identity, so this is needed; only /scep/* is served. An organisation policy on domain-restricted sharing can forbid it"
  type        = bool
  default     = true
}

variable "min_instances" {
  description = "Minimum Cloud Run instances. 0 costs nothing idle but the first request after idle waits about 13 seconds; 1 keeps one instance warm (a few dollars a month)"
  type        = number
  default     = 0
}

variable "max_instances" {
  description = "Maximum Cloud Run instances"
  type        = number
  default     = 3
}

variable "concurrency" {
  description = "Concurrent requests per instance"
  type        = number
  default     = 20
}

variable "request_timeout" {
  description = "Request timeout, for example 30s"
  type        = string
  default     = "30s"
}

variable "roll" {
  description = "Change this to any new value to start a new revision (for example after pushing images or running scripts/pki.sh renew-leaves). Cloud Run reads \"latest\" secrets and image tags when a revision starts"
  type        = string
  default     = ""

  validation {
    condition     = can(regex("^[a-z0-9_-]{0,63}$", var.roll))
    error_message = "roll must be lowercase letters, digits, hyphens and underscores (at most 63)."
  }
}

variable "startup_cpu_boost" {
  description = "Give containers extra CPU while they start, which shortens the cold start"
  type        = bool
  default     = true
}

variable "deletion_protection" {
  description = "Cloud Run's own deletion protection on the service (Terraform cannot destroy it while this is on)"
  type        = bool
  default     = false
}

variable "grant_run_service_agent" {
  description = "Grant the Cloud Run service agent the role and the repository read it needs. A fresh project's service agent has neither and deployment fails with misleading errors"
  type        = bool
  default     = true
}

variable "stepca_image" {
  description = "step-ca image, as repository/stepca@sha256:digest or a tag. scripts/push-images.sh writes it to images.auto.tfvars. Empty falls back to stepca:latest in the Artifact Registry repository created here, which an immutable repository (registry_immutable_tags) cannot hold"
  type        = string
  default     = ""
}

variable "nginx_image" {
  description = "nginx image that fronts step-ca (see stepca_image). Empty falls back to nginx:latest in the repository (mutable repository only)"
  type        = string
  default     = ""
}

variable "webhook_image" {
  description = "device-trust-webhook image (see stepca_image). Empty falls back to webhook:latest in the repository (mutable repository only)"
  type        = string
  default     = ""
}

variable "devices_file" {
  description = "CSV of hostname,serial lines the webhook enforces. Required when service_enabled. Stored in Secret Manager; editing it and applying creates a new revision"
  type        = string
  default     = ""
}

variable "enroll_provisioner" {
  description = "SCEP provisioner for enrollment (per-device challenge)"
  type        = string
  default     = "device-trust-scep"
}

variable "renew_provisioner" {
  description = "SCEP provisioner for renewal (the existing certificate authenticates)"
  type        = string
  default     = "device-trust-scep-renew"
}

variable "cert_lifetime" {
  description = "Lifetime of issued device certificates. Short lifetimes are what replace revocation"
  type        = string
  default     = "720h"
}

# ---- State --------------------------------------------------------------------

variable "firestore_database_name" {
  description = "Firestore (native mode) database for phrases, uses, pins and the issuance ledger. Empty uses var.name. A deleted database's name is not reusable for some minutes"
  type        = string
  default     = ""
}

variable "firestore_location" {
  description = "Firestore location. Empty uses var.region"
  type        = string
  default     = ""
}

variable "firestore_delete_protection" {
  description = "Block deletion of the Firestore database (turn on for production; destroy then needs it turned off first)"
  type        = bool
  default     = false
}

variable "firestore_iam_condition" {
  description = "Restrict the runtime service account's roles/datastore.user to this one database with an IAM condition, instead of every Firestore database in the project"
  type        = bool
  default     = true
}

# ---- Who runs the ceremony ------------------------------------------------------

variable "ceremony_members" {
  description = "IAM members (for example \"user:you@example.com\") who may sign with the root and intermediate keys while scripts/pki.sh runs. Project Owner is not enough: using a key to sign is a separate permission. Remove them (and apply) afterwards. They get no access to the runtime's secrets or database"
  type        = list(string)
  default     = []
}

variable "registry_immutable_tags" {
  description = <<-EOT
    Make the Artifact Registry tags immutable (default). A tag, once pushed, can never point at different bytes, and
    scripts/push-images.sh writes the images' digests to images.auto.tfvars for the service to use, so what runs is
    exactly what was pushed. Set false for a repository you already run with the older flow (re-pushing the tag
    "latest" and changing `roll`)
  EOT
  type        = bool
  default     = true
}
