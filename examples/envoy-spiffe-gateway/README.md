# Envoy SPIFFE gateway - local PoC

A runnable, self-contained proof of the optional **Envoy SPIFFE gateway**
feature (`enable_envoy_spiffe_gateway`, off by default). It shows the same
trust fabric this project already uses for device certificates issuing
**scoped X.509-SVIDs for AI agents / non-human workloads**, with an Envoy
gateway that:

1. terminates **mTLS** and rejects any client that does not present a valid
   certificate chaining to the project trust anchor (root + intermediate CA), and
2. authorizes each request with Envoy's **RBAC filter keyed on the client
   certificate's SPIFFE URI SAN** (`authenticated.principal_name`), so every
   agent identity gets only the tool routes it is scoped for.

Everything here runs locally with Docker + OpenSSL. No cloud account, no
billing, nothing to tear down in a provider.

## What is proven vs. conceptual

| | |
| --- | --- |
| **Proven here (real, captured)** | Downstream mTLS with `require_client_certificate`; chain validation against a root+intermediate bundle; RBAC authorization keyed on the SPIFFE URI SAN; the full A–E deny/allow matrix; the containment property of expired certs. See `SAMPLE-OUTPUT.txt`. |
| **Mirrored, not identical** | Certs are minted with **OpenSSL** so the PoC runs anywhere. In the cloud they are issued by **step-ca / Google Cloud CAS** off the *same* intermediate (`variables.tf`: `root_ca_key_algorithm`, `intermediate_ca_key_algorithm`). The resulting X.509-SVID is identical in shape. |
| **Conceptual (documented, not run here)** | Certificate *rotation* via Envoy **SDS** / SPIRE Agent; a real agent fetching its SVID from a workload API. The PoC loads certs from files; production delivers them over SDS so Envoy hot-reloads rotated SVIDs without a restart. |

## Run it

```bash
cd examples/envoy-spiffe-gateway
./run-demo.sh              # generates the PKI, starts the stack, runs A-E, tears down
KEEP_UP=1 ./run-demo.sh    # same, but leave Envoy running to poke at
```

Requires `docker` (with the compose plugin) and `openssl` 3.x. The client is
`openssl s_client`, chosen over `curl` because it presents PEM client certs
reliably on every platform (notably, Git-Bash's Schannel-backed curl will not)
and its handshake errors are exactly the X.509 failure reasons.

## The pieces

| File | What it is |
| --- | --- |
| `gen-certs.sh` | Builds root -> intermediate -> gateway + agent SVIDs with OpenSSL, mirroring the project's RSA hierarchy. Agent leaves follow the SPIFFE X.509-SVID shape (CA:FALSE, `digitalSignature`, EKU client+serverAuth, exactly one URI SAN). Also mints a **rogue** cert (forged SPIFFE ID, untrusted CA) and an **expired** cert. |
| `envoy.yaml` | Static Envoy bootstrap: a TLS listener with `require_client_certificate` + the trust bundle, and the HTTP **RBAC** filter whose policies key on `authenticated.principal_name` == the agent's SPIFFE ID. |
| `tool-server.js` | Mock upstream "tool" (Node built-in `http`, zero deps). Does no auth of its own - Envoy has already proven identity and scope before anything reaches it. |
| `docker-compose.yml` | Runs Envoy + the mock tool. Images pinned by digest (repo convention, see `../../images/README.md`). |
| `run-demo.sh` | Drives the A–E matrix and prints a labelled report. |
| `SAMPLE-OUTPUT.txt` | A captured run. |

## The authorization policy

Scope lives in the RBAC filter in `envoy.yaml`. In plain terms:

| Agent SPIFFE ID | `/read_file` | `/write_file` |
| --- | --- | --- |
| `spiffe://agents.device-trust.example/agent/reader` | allow | **deny (403)** |
| `spiffe://agents.device-trust.example/agent/writer` | allow | allow |
| anything else (incl. forged / expired / no cert) | rejected at TLS | rejected at TLS |

`action: ALLOW` means a request must match a policy (principal **and**
permission) or Envoy denies it with 403. The reader is a trusted, authenticated
agent - it is denied `/write_file` solely because its SPIFFE ID is not a
principal in the `write-tool` policy. That is the case that matters: least
privilege for a workload that has already proven who it is.

## How this maps to the cloud deployment

The enforcement config in this PoC is the provider-agnostic core,
`modules/envoy_spiffe_gateway_config` (the `envoy.yaml` here is a static mirror of
what that module renders). Any runtime consumes that core and only supplies a
trust source and a place to run Envoy:

- **GCE VM** - `modules/envoy_spiffe_gateway`, enabled per deployment path behind
  its own flag (root: `enable_envoy_spiffe_gateway`). It takes its trust via
  `trust_source = "cas"` (self-issue off Cloud CAS) **or** `"secret"` (fetch
  cert/key/bundle from Secret Manager, for step-ca / lighter paths), so it is not
  tied to the root PKI.
- **Cloud Run / HTTPS LB** - cannot host it: they terminate TLS and do not forward
  the client cert. Client-cert mTLS needs TCP **passthrough** so Envoy sees the
  cert (a VM, or an NLB in front of ECS on AWS).

The gated Terraform stands this same gateway up next to a real CA, and changes
only two things from this PoC:

- **Issuance.** The gateway's server cert is signed off the project
  **intermediate CA** in Google Cloud CAS (the exact pattern
  `modules/mtls_test_gateway` already uses for its nginx server cert), and the
  trust bundle is `intermediate + root` from the existing `root_ca` /
  `intermediate_ca` modules. Agent SVIDs are issued by **step-ca** off the same
  intermediate. One trust fabric; device certs and agent SVIDs share an anchor.
- **Delivery / rotation.** In production the server cert and key are delivered to
  Envoy over **SDS** (Secret Discovery Service) so rotated SVIDs load without a
  restart; with SPIRE, the SPIFFE Workload API feeds Envoy's SDS directly. The
  RBAC filter - the part that enforces per-identity tool scope - is **byte-for-byte
  the same** as in this PoC.

See `modules/envoy_spiffe_gateway/README.md` for the Terraform, the one-command
deploy + teardown, and the cost note.

## References (primary sources)

- Envoy **RBAC filter** - `Principal.Authenticated.principal_name` matches if any
  URI SAN, any DNS SAN, or the subject of the peer cert matches (all are checked).
  Our agent SVIDs carry exactly one URI SAN (the SPIFFE ID) and a non-matching CN,
  so an exact match on `spiffe://...` can only hit the URI SAN:
  https://www.envoyproxy.io/docs/envoy/latest/api-v3/config/rbac/v3/rbac.proto
- Envoy RBAC filter config / `action: ALLOW` semantics:
  https://www.envoyproxy.io/docs/envoy/latest/configuration/http/http_filters/rbac_filter
- Envoy **SDS** (certificate rotation without restart):
  https://www.envoyproxy.io/docs/envoy/latest/configuration/security/secret
- SPIFFE **"Using Envoy with SPIRE"**:
  https://spiffe.io/docs/latest/microservices/envoy/
- SPIFFE **X.509-SVID** specification (leaf cert constraints):
  https://github.com/spiffe/spiffe/blob/main/standards/X509-SVID.md
- **RFC 5280** (X.509 path validation, notAfter, basicConstraints):
  https://www.rfc-editor.org/rfc/rfc5280
- step-ca provisioners / issuance:
  https://smallstep.com/docs/step-ca/provisioners/
