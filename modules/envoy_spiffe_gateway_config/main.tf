# Envoy SPIFFE gateway - configuration core (provider-agnostic)
#
# This module renders the Envoy bootstrap configuration and the mock upstream
# from inputs. It declares no cloud resources and depends on no provider, so it
# composes onto ANY deployment path/provider: a GCE VM (modules/
# envoy_spiffe_gateway), Cloud Run, ECS Fargate, or the local docker-compose
# PoC. The enforcement semantics - mTLS termination with
# require_client_certificate, and RBAC keyed on the client's SPIFFE URI SAN -
# live here and are identical everywhere. What differs per provider is only the
# runtime that runs this config and the source of the certificates, which the
# consuming module supplies.

locals {
  envoy_yaml = templatefile("${path.module}/templates/envoy.yaml.tftpl", {
    trust_domain      = var.trust_domain
    gateway_port      = var.gateway_port
    rbac_policies     = var.rbac_policies
    upstream_host     = var.upstream_host
    upstream_port     = var.upstream_port
    cert_path         = var.cert_path
    key_path          = var.key_path
    trust_bundle_path = var.trust_bundle_path
  })

  # Mock upstream "tool". Does no auth of its own - Envoy has already proven
  # identity and scope before anything reaches it. Swap the upstream for a real
  # tool/MCP server once the enforcement is proven.
  tool_server_js = <<-JS
    const http = require("http");
    http.createServer((req, res) => {
      const tool = req.url.split("?")[0];
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ ok: true, tool, method: req.method,
        note: "reached the upstream tool - Envoy allowed this call" }) + "\n");
    }).listen(${var.upstream_port}, () => console.log("mock tool upstream listening on :${var.upstream_port}"));
  JS
}
