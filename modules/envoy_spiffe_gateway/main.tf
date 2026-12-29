# Envoy SPIFFE gateway module
#
# An enforcement point for SPIFFE-identified AI agents / non-human workloads.
# Envoy terminates mTLS using a server certificate issued off this project's
# intermediate CA (the same CA that signs device certs), validates each agent's
# X.509-SVID against the root+intermediate trust bundle, and authorizes every
# tool route against the agent's SPIFFE URI SAN with the RBAC filter.
#
# Structurally this mirrors modules/mtls_test_gateway (a container on a small
# VM, server cert self-issued off the intermediate CA, trust bundle + config
# delivered via instance metadata, private key via Secret Manager) so it fits
# the same operational model. The difference is the enforcement: nginx only
# proves ClientAuth works; Envoy adds declarative per-identity authorization.
#
# Optional and off by default - wired in the root module behind
# enable_envoy_spiffe_gateway.

resource "google_service_account" "sa_gateway" {
  project      = var.project_id
  account_id   = "${var.gateway_name}-sa"
  display_name = "Envoy SPIFFE Gateway"
}

# Server TLS certificate, self-issued off the already-deployed intermediate CA
# (same pattern as the mTLS test gateway and step-ca's own listener cert). It
# carries a SPIFFE URI SAN for the gateway itself so SPIFFE-aware clients can
# verify the server identity too.
resource "tls_private_key" "server" {
  algorithm = "RSA"
  rsa_bits  = 2048
}

resource "tls_cert_request" "server" {
  private_key_pem = tls_private_key.server.private_key_pem

  subject {
    common_name = var.gateway_name
  }

  uris = ["spiffe://${var.trust_domain}/gateway"]
}

# google_privateca_certificate resources are permanent audit records in CAS -
# suffix the name with an ID tied to the CSR so regenerating it doesn't 409 on
# a name collision (same pattern used across this repo's CAS certificates).
resource "random_id" "server_cert_suffix" {
  byte_length = 4
  keepers = {
    csr = tls_cert_request.server.cert_request_pem
  }
}

resource "google_privateca_certificate" "server" {
  project  = var.project_id
  pool     = var.ca_pool_name
  location = var.location
  name     = "${var.gateway_name}-tls-${random_id.server_cert_suffix.hex}"
  # 90 days: short-lived by design, comfortably inside the intermediate CA's
  # remaining validity (see modules/stepca_container/main.tf note).
  lifetime              = "7776000s"
  pem_csr               = tls_cert_request.server.cert_request_pem
  certificate_authority = var.intermediate_ca_name
}

locals {
  # Agent SVIDs chain leaf -> intermediate -> root, so Envoy's client trust
  # bundle is intermediate + root (same ordering the mTLS gateway uses).
  ca_bundle   = "${var.intermediate_ca_pem_certificate}\n${var.root_ca_pem_certificate}"
  server_cert = google_privateca_certificate.server.pem_certificate

  envoy_conf = templatefile("${path.module}/templates/envoy.yaml.tftpl", {
    trust_domain  = var.trust_domain
    gateway_port  = var.gateway_port
    rbac_policies = var.rbac_policies
    upstream_host = "tool"
    upstream_port = 8080
  })

  # Mock upstream "tool". Does no auth of its own - Envoy has already proven
  # identity and scope before anything reaches it. Swap tool_image + this for a
  # real upstream once the enforcement is proven.
  tool_server_js = <<-JS
    const http = require("http");
    http.createServer((req, res) => {
      const tool = req.url.split("?")[0];
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ ok: true, tool, method: req.method,
        note: "reached the upstream tool - Envoy allowed this call" }) + "\n");
    }).listen(8080, () => console.log("mock tool upstream listening on :8080"));
  JS
}

# The server private key is the only genuinely sensitive artifact - delivered
# via Secret Manager, same mechanism step-ca's ca.json uses.
resource "google_secret_manager_secret" "server_key" {
  project   = var.project_id
  secret_id = "${var.gateway_name}-server-key"

  replication {
    auto {}
  }
}

resource "google_secret_manager_secret_version" "server_key" {
  secret      = google_secret_manager_secret.server_key.id
  secret_data = tls_private_key.server.private_key_pem
}

resource "google_secret_manager_secret_iam_member" "server_key_accessor" {
  secret_id = google_secret_manager_secret.server_key.id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.sa_gateway.email}"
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
    ca-bundle                 = local.ca_bundle
    server-cert               = local.server_cert
    envoy-conf                = local.envoy_conf
    tool-server-js            = local.tool_server_js
    envoy-image               = var.envoy_image
    tool-image                = var.tool_image
    gateway-port              = tostring(var.gateway_port)
    server-key-secret-version = google_secret_manager_secret_version.server_key.name

    # HCL keeps carriage returns, so a CRLF checkout (git autocrlf on Windows)
    # would leave "#!/bin/bash\r" and the script would not run. Strip them.
    startup-script = replace(<<-EOT
      #!/bin/bash
      set -e

      apt-get update
      apt-get install -y docker.io jq

      mkdir -p /etc/envoy/certs /srv/tool

      meta() { curl -s -H "Metadata-Flavor: Google" "http://metadata.google.internal/computeMetadata/v1/instance/attributes/$1"; }

      meta ca-bundle     > /etc/envoy/certs/trust-bundle.crt
      meta server-cert   > /etc/envoy/certs/gateway.crt
      meta envoy-conf    > /etc/envoy/envoy.yaml
      meta tool-server-js > /srv/tool/tool-server.js
      ENVOY_IMAGE=$(meta envoy-image)
      TOOL_IMAGE=$(meta tool-image)
      GATEWAY_PORT=$(meta gateway-port)

      TOKEN=$(curl -s -H "Metadata-Flavor: Google" \
        "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token" \
        | jq -r .access_token)
      SERVER_KEY_SECRET=$(meta server-key-secret-version)
      curl -s -H "Authorization: Bearer $TOKEN" \
        "https://secretmanager.googleapis.com/v1/$${SERVER_KEY_SECRET}:access" \
        | jq -r .payload.data | base64 -d > /etc/envoy/certs/gateway.key
      chmod 640 /etc/envoy/certs/gateway.key

      docker network create agentnet || true

      # Mock upstream tool (swap for your real upstream).
      docker run -d --name tool --restart unless-stopped --network agentnet \
        --read-only --cap-drop ALL --security-opt no-new-privileges \
        -v /srv/tool/tool-server.js:/srv/tool-server.js:ro \
        "$TOOL_IMAGE" node /srv/tool-server.js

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
  ]
}
