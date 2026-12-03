# One Cloud Run service, three containers sharing localhost:
#
#   nginx    the ingress container (the only port Cloud Run routes to); passes
#            /scep/* to step-ca and nothing else. Its startup probe asks step-ca for
#            the SCEP capabilities, so an instance is not ready until SCEP works
#   stepca   the CA. It writes its configuration from the environment when it
#            starts, then signs with the intermediate key in Cloud KMS; no database
#   webhook  per-device challenges, single-use phrases, issuance ledger (Firestore)
#
# This is the shape verified in the GCP spike (docs/design-low-cost-pki.md).
# Cloud Run has no init containers and secrets cannot be spliced into a mounted
# file, so step-ca's own container does the assembly and then runs step-ca.
#
# Hardening, and what Cloud Run does not let Terraform set. A container here has
# no user, read-only-root or capability setting (google_cloud_run_v2_service
# offers none), so the user is whatever the image declares, and every image
# declares a non-root one:
#   stepca   the "step" user (uid 1000) of the Smallstep image; its configuration
#            goes under /tmp, which any user can write
#   webhook  distroless "nonroot" (65532), set by images/webhook/Dockerfile
#   nginx    "nginx" (101), set by images/nginx/Dockerfile, which listens on 8080
#            and writes only under /tmp
# The root filesystem is an in-memory layer that is writable whatever the image
# says, and the sandbox (gVisor) takes the place of dropped capabilities.

locals {
  # step-ca needs the decrypter certificate and key inline in ca.json as base64.
  # Values arrive with whatever trailing newline they were stored with, and step-ca
  # refuses a PEM with a blank line after its END marker ("trailing data", and
  # then it starts with no SCEP provisioners). clean() leaves exactly one newline.
  stepca_script = <<-EOT
    set -eu
    umask 077
    d=${local.config_dir}
    mkdir -p "$d"
    clean() { printf '%s\n' "$(printf '%s' "$1")"; }
    clean "$ROOT_CRT"         > "$d/root.crt"
    clean "$INTERMEDIATE_CRT" > "$d/intermediate.crt"
    dc=$(clean "$DECRYPTER_CRT" | base64 | tr -d '\n')
    dk=$(clean "$DECRYPTER_KEY" | base64 | tr -d '\n')
    conf=$CA_JSON
    conf=$${conf//${module.stepca_config.decrypter_cert_placeholder}/$dc}
    conf=$${conf//${module.stepca_config.decrypter_key_placeholder}/$dk}
    clean "$conf" > "$d/ca.json"
    exec step-ca "$d/ca.json" --password-file /dev/null
  EOT

  # Files the webhook reads. Each is mounted from its own secret.
  webhook_files = merge(
    {
      chain = { secret = google_secret_manager_secret.pki["webhook-chain"].secret_id, file = "chain.crt" }
      key   = { secret = google_secret_manager_secret.pki["webhook-key"].secret_id, file = "key" }
    },
    local.devices_from_file ? {
      devices = { secret = google_secret_manager_secret.devices[0].secret_id, file = "devices.csv" }
    } : {},
  )

  # A new revision (and so a reload of "latest" secrets) when the device list changes.
  devices_sha = !local.devices_from_file ? "store" : var.devices_file != "" ? substr(sha256(file(var.devices_file)), 0, 40) : "none"

  stepca_secret_env = {
    ROOT_CRT         = "root-crt"
    INTERMEDIATE_CRT = "intermediate-crt"
    DECRYPTER_CRT    = "decrypter-crt"
    DECRYPTER_KEY    = "decrypter-key"
  }
}

resource "google_cloud_run_v2_service" "this" {
  count = var.service_enabled ? 1 : 0

  name                = var.name
  location            = var.region
  ingress             = "INGRESS_TRAFFIC_ALL"
  deletion_protection = var.deletion_protection
  labels              = var.labels

  template {
    service_account                  = google_service_account.runtime.email
    timeout                          = var.request_timeout
    max_instance_request_concurrency = var.concurrency
    labels = merge(
      { devices-sha = local.devices_sha },
      var.roll != "" ? { roll = var.roll } : {},
    )

    scaling {
      min_instance_count = var.min_instances
      max_instance_count = var.max_instances
    }

    dynamic "volumes" {
      for_each = local.webhook_files
      content {
        name = "wh-${volumes.key}"
        secret {
          secret = volumes.value.secret
          items {
            version = "latest"
            path    = volumes.value.file
          }
        }
      }
    }

    containers {
      name  = "nginx"
      image = local.nginx_image

      ports {
        container_port = local.nginx_port
      }
      env {
        name  = "DTW_SCEP_PROVISIONER"
        value = var.enroll_provisioner
      }
      resources {
        limits            = { cpu = "0.5", memory = "128Mi" }
        cpu_idle          = true
        startup_cpu_boost = var.startup_cpu_boost
      }
      startup_probe {
        http_get {
          path = "/healthz"
          port = local.nginx_port
        }
        period_seconds    = 2
        timeout_seconds   = 2
        failure_threshold = 60
      }
      depends_on = ["stepca", "webhook"]
    }

    containers {
      name    = "stepca"
      image   = local.stepca_image
      command = ["bash", "-c"]
      args    = [local.stepca_script]

      env {
        name  = "CA_JSON"
        value = module.stepca_config.ca_json
      }
      dynamic "env" {
        for_each = local.stepca_secret_env
        content {
          name = env.key
          value_source {
            secret_key_ref {
              secret  = google_secret_manager_secret.pki[env.value].secret_id
              version = "latest"
            }
          }
        }
      }
      resources {
        limits            = { cpu = "1", memory = "256Mi" }
        cpu_idle          = true
        startup_cpu_boost = var.startup_cpu_boost
      }
      startup_probe {
        tcp_socket {
          port = local.stepca_port
        }
        period_seconds    = 2
        failure_threshold = 30
      }
    }

    containers {
      name  = "webhook"
      image = local.webhook_image
      args = concat([
        "serve",
        # Cloud Run's startup probe reaches the container by its address, not
        # loopback, so this binds all interfaces. Only nginx's port is routed to.
        "-listen", "0.0.0.0:${local.webhook_port}",
        "-tls-cert", "/secrets/wh-chain/chain.crt",
        "-tls-key", "/secrets/wh-key/key",
        ], local.devices_from_file ? ["-devices", "/secrets/wh-devices/devices.csv"] : ["-devices-from-store"], [
        "-enroll-provisioner", var.enroll_provisioner,
        "-renew-provisioner", var.renew_provisioner,
        # A static ca.json cannot hold a webhook signing secret, so step-ca signs
        # with an empty key. Nothing outside the instance can reach this port.
        "-no-signing-secret",
      ])

      env {
        name  = "DTW_DB"
        value = "firestore://${var.project_id}/${google_firestore_database.state.name}"
      }
      dynamic "env" {
        for_each = !local.devices_from_file && var.device_cache != "" ? [var.device_cache] : []
        content {
          name  = "DTW_DEVICE_CACHE"
          value = env.value
        }
      }
      dynamic "env" {
        for_each = var.ledger_retention_days > 0 ? { DTW_LEDGER_RETENTION = "${local.ledger_retention_hours}h", DTW_CERT_LIFETIME = var.cert_lifetime } : {}
        content {
          name  = env.key
          value = env.value
        }
      }
      dynamic "volume_mounts" {
        for_each = local.webhook_files
        content {
          name       = "wh-${volume_mounts.key}"
          mount_path = "/secrets/wh-${volume_mounts.key}"
        }
      }
      resources {
        limits            = { cpu = "0.5", memory = "128Mi" }
        cpu_idle          = true
        startup_cpu_boost = var.startup_cpu_boost
      }
      startup_probe {
        tcp_socket {
          port = local.webhook_port
        }
        period_seconds    = 2
        failure_threshold = 30
      }
    }
  }

  lifecycle {
    # The API fills in a service-level scaling block of zeros that nothing here
    # sets (the instance limits are on the template), which would otherwise
    # show as a change on every plan.
    ignore_changes = [scaling]

    precondition {
      condition     = !var.registry_immutable_tags || (var.stepca_image != "" && var.nginx_image != "" && var.webhook_image != "")
      error_message = "With registry_immutable_tags the service runs images by digest: run scripts/push-images.sh, which writes stepca_image, nginx_image and webhook_image to images.auto.tfvars (or set them yourself)."
    }
    precondition {
      condition     = !local.devices_from_file || var.devices_file != ""
      error_message = "devices_source = \"file\" needs devices_file, the allowlist CSV the webhook enforces (or leave devices_source at its default \"store\", with the devices in the Firestore database)."
    }
    precondition {
      condition     = local.devices_from_file || var.devices_file == ""
      error_message = "devices_file is only used with devices_source = \"file\". With the default \"store\" the devices live in the Firestore database (load them with dtw devices import): remove devices_file, or set devices_source = \"file\" to keep the list in a secret."
    }
    precondition {
      condition     = var.ledger_retention_days == 0 || (can(regex("^[0-9]+h$", var.cert_lifetime)) && local.ledger_retention_hours >= tonumber(trimsuffix(var.cert_lifetime, "h")) + 168)
      error_message = "ledger_retention_days needs cert_lifetime in whole hours (such as 720h) and must be at least that lifetime plus 7 days: /validate needs the ledger row of every certificate that has not expired."
    }
    precondition {
      condition     = var.device_cache == "" || !local.devices_from_file
      error_message = "device_cache only applies with devices_source = \"store\"."
    }
  }

  depends_on = [
    google_secret_manager_secret_version.devices,
    google_secret_manager_secret_iam_member.runtime_pki,
    google_secret_manager_secret_iam_member.runtime_devices,
    google_kms_crypto_key_iam_member.runtime_intermediate,
    google_project_iam_member.runtime_firestore,
    google_project_iam_member.run_agent,
    google_artifact_registry_repository_iam_member.run_agent,
  ]
}

# Devices have no Google identity, so the service has to be callable without one.
# Only /scep/* answers; everything else is a 404 from nginx.
resource "google_cloud_run_v2_service_iam_member" "public" {
  count = var.service_enabled && var.public_access ? 1 : 0

  name     = google_cloud_run_v2_service.this[0].name
  location = google_cloud_run_v2_service.this[0].location
  role     = "roles/run.invoker"
  member   = "allUsers"
}
