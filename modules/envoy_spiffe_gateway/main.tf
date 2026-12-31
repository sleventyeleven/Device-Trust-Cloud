# Envoy SPIFFE gateway - GCE runtime
#
# An enforcement point for SPIFFE-identified AI agents / non-human workloads.
# Envoy terminates mTLS, validates each agent's X.509-SVID against the client-CA
# trust bundle, and authorizes every tool route against the agent's SPIFFE URI
# SAN with the RBAC filter.
#
# The enforcement config itself is provider-agnostic and comes from
# modules/envoy_spiffe_gateway_config; this module is one *runtime* for it - a
# container on a small VM, mirroring modules/mtls_test_gateway's operational
# model (metadata-delivered config, key material via Secret Manager). The trust
# material is supplied by whichever deployment path enables the gateway, via
# var.trust_source, so the module does not hard-depend on the root PKI:
#   - "cas":    self-issue the server cert off a Cloud CAS intermediate.
#   - "secret": fetch cert/key/bundle from Secret Manager (e.g. a step-ca path).
#
# Optional and off by default - each deployment path wires it behind its own
# enable flag.

locals {
  is_cas    = var.trust_source == "cas"
  is_secret = var.trust_source == "secret"
}

# Provider-agnostic enforcement configuration (mTLS + SPIFFE RBAC).
module "config" {
  source = "../envoy_spiffe_gateway_config"

  trust_domain  = var.trust_domain
  rbac_policies = var.rbac_policies
  gateway_port  = var.gateway_port
  upstream_host = var.upstream_host
  upstream_port = var.upstream_port
}

resource "google_service_account" "sa_gateway" {
  project      = var.project_id
  account_id   = "${var.gateway_name}-sa"
  display_name = "Envoy SPIFFE Gateway"
}

# ---------------------------------------------------------------------------
# trust_source = "cas": self-issue the server cert off the intermediate CA
# (same pattern as the mTLS test gateway and step-ca's own listener cert). The
# cert carries a SPIFFE URI SAN for the gateway itself so SPIFFE-aware clients
# can verify the server identity too.
# ---------------------------------------------------------------------------
resource "tls_private_key" "server" {
  count     = local.is_cas ? 1 : 0
  algorithm = "RSA"
  rsa_bits  = 2048
}

resource "tls_cert_request" "server" {
  count           = local.is_cas ? 1 : 0
  private_key_pem = tls_private_key.server[0].private_key_pem

  subject {
    common_name = var.gateway_name
  }

  uris = ["spiffe://${var.trust_domain}/gateway"]
}

# google_privateca_certificate resources are permanent audit records in CAS -
# suffix the name with an ID tied to the CSR so regenerating it doesn't 409 on
# a name collision (same pattern used across this repo's CAS certificates).
resource "random_id" "server_cert_suffix" {
  count       = local.is_cas ? 1 : 0
  byte_length = 4
  keepers = {
    csr = tls_cert_request.server[0].cert_request_pem
  }
}

resource "google_privateca_certificate" "server" {
  count    = local.is_cas ? 1 : 0
  project  = var.project_id
  pool     = var.ca_pool_name
  location = var.location
  name     = "${var.gateway_name}-tls-${random_id.server_cert_suffix[0].hex}"
  # 90 days: short-lived by design, comfortably inside the intermediate CA's
  # remaining validity (see modules/stepca_container/main.tf note).
  lifetime              = "7776000s"
  pem_csr               = tls_cert_request.server[0].cert_request_pem
  certificate_authority = var.intermediate_ca_name
}

# The generated key is the only genuinely sensitive artifact - delivered via
# Secret Manager, same mechanism step-ca's ca.json uses.
resource "google_secret_manager_secret" "server_key" {
  count     = local.is_cas ? 1 : 0
  project   = var.project_id
  secret_id = "${var.gateway_name}-server-key"

  replication {
    auto {}
  }
}

resource "google_secret_manager_secret_version" "server_key" {
  count       = local.is_cas ? 1 : 0
  secret      = google_secret_manager_secret.server_key[0].id
  secret_data = tls_private_key.server[0].private_key_pem
}

resource "google_secret_manager_secret_iam_member" "server_key_accessor" {
  count     = local.is_cas ? 1 : 0
  secret_id = google_secret_manager_secret.server_key[0].id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.sa_gateway.email}"
}

# ---------------------------------------------------------------------------
# trust_source = "secret": grant the VM read access to the provided secrets.
# Cert, key and bundle all come from Secret Manager; nothing is minted here.
# ---------------------------------------------------------------------------
resource "google_secret_manager_secret_iam_member" "provided_accessor" {
  for_each = local.is_secret ? toset(concat([
    var.server_cert_secret_id,
    var.server_key_secret_id,
  ], var.trust_bundle_secret_ids)) : toset([])

  project   = var.project_id
  secret_id = "projects/${var.project_id}/secrets/${each.value}"
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.sa_gateway.email}"
}

locals {
  # Secret *version* access paths used by the boot script. In "cas" mode the key
  # is the module-created version (pinned); the cert and bundle are delivered as
  # metadata literals. In "secret" mode all three resolve the :latest version at
  # boot, so a rotated secret is picked up on the next restart.
  server_key_version = local.is_cas ? google_secret_manager_secret_version.server_key[0].name : "projects/${var.project_id}/secrets/${var.server_key_secret_id}/versions/latest"
  server_cert_secret = local.is_secret ? "projects/${var.project_id}/secrets/${var.server_cert_secret_id}/versions/latest" : ""
  # Space-separated version paths; the boot script fetches each and concatenates
  # them (in order) into the trust bundle. Empty in cas mode (literal is used).
  trust_bundle_secrets = local.is_secret ? join(" ", [for id in var.trust_bundle_secret_ids : "projects/${var.project_id}/secrets/${id}/versions/latest"]) : ""

  # Literals (cas mode only); empty in secret mode, where the boot script fetches
  # from Secret Manager instead.
  server_cert_literal  = local.is_cas ? google_privateca_certificate.server[0].pem_certificate : ""
  trust_bundle_literal = local.is_cas ? var.trust_bundle_pem : ""
}

resource "google_compute_firewall" "gateway_ingress" {
  project = var.project_id
  name    = "${var.gateway_name}-ingress-allow"
  network = var.network_name

  allow {
    protocol = "tcp"
    ports    = [tostring(var.gateway_port)]
  }

  # The gateway port is the mTLS authentication boundary. Tighten
  # allowed_source_ranges to your agent networks where you can.
  source_ranges = var.allowed_source_ranges
  target_tags   = [var.gateway_name]
}

resource "google_compute_firewall" "gateway_iap_ssh" {
  project = var.project_id
  name    = "${var.gateway_name}-iap-ssh"
  network = var.network_name

  allow {
    protocol = "tcp"
    ports    = ["22"]
  }

  # Google IAP range only - no public SSH.
  source_ranges = ["35.235.240.0/20"]
  target_tags   = [var.gateway_name]
}

resource "google_compute_instance" "gateway" {
  project      = var.project_id
  name         = var.gateway_name
  zone         = var.zone
  machine_type = var.machine_type
  tags         = [var.gateway_name]

  lifecycle {
    precondition {
      condition = local.is_cas ? (
        var.ca_pool_name != "" && var.intermediate_ca_name != "" && var.trust_bundle_pem != ""
        ) : (
        var.server_cert_secret_id != "" && var.server_key_secret_id != "" && length(var.trust_bundle_secret_ids) > 0
      )
      error_message = "trust_source=\"cas\" needs ca_pool_name, intermediate_ca_name and trust_bundle_pem; trust_source=\"secret\" needs server_cert_secret_id, server_key_secret_id and trust_bundle_secret_ids."
    }
  }

  boot_disk {
    initialize_params {
      image = "ubuntu-os-cloud/ubuntu-2204-lts"
    }
  }

  network_interface {
    network    = var.network_name
    subnetwork = var.subnet_name
    access_config {
      # Ephemeral external IP - agents reach the gateway here.
    }
  }

  service_account {
    email  = google_service_account.sa_gateway.email
    scopes = ["https://www.googleapis.com/auth/cloud-platform"]
  }

  metadata = {
    # Trust material. Each pair is "literal" (used if non-empty) else a Secret
    # Manager version path the boot script fetches. The key is always a secret.
    ca-bundle                 = local.trust_bundle_literal
    ca-bundle-secrets         = local.trust_bundle_secrets
    server-cert               = local.server_cert_literal
    server-cert-secret        = local.server_cert_secret
    server-key-secret-version = local.server_key_version

    envoy-conf        = module.config.envoy_yaml
    tool-server-js    = module.config.tool_server_js
    envoy-image       = var.envoy_image
    tool-image        = var.tool_image
    gateway-port      = tostring(var.gateway_port)
    run-mock-upstream = tostring(var.run_mock_upstream)

    # HCL keeps carriage returns, so a CRLF checkout (git autocrlf on Windows)
    # would leave "#!/bin/bash\r" and the script would not run. Strip them.
    startup-script = replace(<<-EOT
      #!/bin/bash
      set -e

      apt-get update
      apt-get install -y docker.io jq

      mkdir -p /etc/envoy/certs /srv/tool

      meta() { curl -s -H "Metadata-Flavor: Google" "http://metadata.google.internal/computeMetadata/v1/instance/attributes/$1"; }

      TOKEN=$(curl -s -H "Metadata-Flavor: Google" \
        "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token" \
        | jq -r .access_token)
      access_secret() { curl -s -H "Authorization: Bearer $TOKEN" \
        "https://secretmanager.googleapis.com/v1/$1:access" | jq -r .payload.data | base64 -d; }

      # Use the metadata literal when present, otherwise fetch the named secret.
      get() {
        local v; v=$(meta "$1")
        if [ -n "$v" ]; then printf '%s' "$v" > "$3"; else access_secret "$(meta "$2")" > "$3"; fi
      }

      # Trust bundle: a literal (cas mode) or a space-separated list of secret
      # version paths (secret mode) fetched and concatenated in order.
      BUNDLE_LITERAL=$(meta ca-bundle)
      if [ -n "$BUNDLE_LITERAL" ]; then
        printf '%s' "$BUNDLE_LITERAL" > /etc/envoy/certs/trust-bundle.crt
      else
        : > /etc/envoy/certs/trust-bundle.crt
        for s in $(meta ca-bundle-secrets); do
          access_secret "$s" >> /etc/envoy/certs/trust-bundle.crt
          echo >> /etc/envoy/certs/trust-bundle.crt
        done
      fi

      get server-cert server-cert-secret /etc/envoy/certs/gateway.crt
      access_secret "$(meta server-key-secret-version)" > /etc/envoy/certs/gateway.key
      chmod 640 /etc/envoy/certs/gateway.key

      meta envoy-conf     > /etc/envoy/envoy.yaml
      meta tool-server-js > /srv/tool/tool-server.js
      ENVOY_IMAGE=$(meta envoy-image)
      TOOL_IMAGE=$(meta tool-image)
      GATEWAY_PORT=$(meta gateway-port)
      RUN_MOCK=$(meta run-mock-upstream)

      docker network create agentnet || true

      # Mock upstream tool (swap for your real upstream; omit with run_mock_upstream=false).
      if [ "$RUN_MOCK" = "true" ]; then
        docker run -d --name tool --restart unless-stopped --network agentnet \
          --read-only --cap-drop ALL --security-opt no-new-privileges \
          -v /srv/tool/tool-server.js:/srv/tool-server.js:ro \
          "$TOOL_IMAGE" node /srv/tool-server.js
      fi

      # Envoy SPIFFE gateway.
      docker run -d --name gateway --restart unless-stopped --network agentnet \
        --read-only --cap-drop ALL --security-opt no-new-privileges --tmpfs /tmp \
        -p $${GATEWAY_PORT}:$${GATEWAY_PORT} \
        -v /etc/envoy/envoy.yaml:/etc/envoy/envoy.yaml:ro \
        -v /etc/envoy/certs:/etc/envoy/certs:ro \
        "$ENVOY_IMAGE" -c /etc/envoy/envoy.yaml --log-level info
    EOT
    , "\r", "")
  }

  depends_on = [
    google_secret_manager_secret_iam_member.server_key_accessor,
    google_secret_manager_secret_version.server_key,
    google_secret_manager_secret_iam_member.provided_accessor,
  ]
}
