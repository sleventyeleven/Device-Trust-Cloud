# Device Trust PKI Infrastructure

This repository contains a Terraform configuration for deploying a PKI
infrastructure using Google Cloud Private CA (CAS) and step-ca for device
trust certificate enrollment over SCEP.

## Architecture Overview

1. **Network Module** - VPC, subnet, and a Cloud NAT gateway (outbound
   internet for VMs with no external IP)
2. **CA Pool Module** - Shared Enterprise-tier CA pools for the root and
   intermediate CAs, plus their IAM bindings (granted at the pool level -
   Private CA has no per-CertificateAuthority IAM resource)
3. **Root CA Module** - A self-signed root CA (offline in spirit: nothing is
   granted standing access to it)
4. **Intermediate CA Module** - A subordinate CA signed by the root
5. **Certificate Template Module** - A GCP CertificateTemplate resource
   (currently provisioned but not consumed by the SCEP issuance path - see
   [Known Limitations](TROUBLESHOOTING.md#known-limitations))
6. **step-ca Container Module** - step-ca running as a Docker container on a
   Compute Engine VM (no external IP), configured as a Registration Authority
   (`authority.type = cloudCAS`) that delegates all signing to the
   intermediate CA above. step-ca terminates its own TLS, which is why it
   runs on a VM rather than Cloud Run (Cloud Run always terminates TLS at its
   edge and forwards plaintext HTTP internally - incompatible with step-ca,
   which has no way to disable its own TLS termination)
7. **SCEP Gateway Module** - An external HTTPS load balancer in front of the
   step-ca VM, restricted by URL map path rule so only `/scep/*` is publicly
   reachable; every other path (step-ca's admin/API surface) 403s via a
   deny-by-default empty-bucket backend. The client-facing TLS certificate is
   self-issued off the intermediate CA (no public domain required); the
   backend hop to the VM is re-encrypted HTTPS that GCP does not validate the
   certificate chain for
8. **mTLS Test Gateway Module** - A small public nginx VM requiring TLS
   client certificate authentication (`ssl_verify_client on`), used to prove
   an enrolled device certificate actually works for ClientAuth and not just
   that it was issued. Gated behind `enable_mtls_test_gateway` (default
   `true`) - see the "mTLS Test Gateway" section below
9. **Main Configuration** - Orchestrates all modules, enables required GCP
   APIs, and manages cross-module IAM
10. **Per-device challenge webhook (optional)** - `webhook/`, a small Go
   service that runs next to step-ca and replaces the single shared SCEP
   challenge with one challenge per device, plus key-pinned renewals. Off by
   default (`enable_webhook`); see "Per-Device SCEP Challenges" below

## Features

- **Enterprise-grade PKI**: Google Cloud Private CA root + intermediate CA
- **SCEP enrollment**: step-ca as a cloudCAS Registration Authority in front
  of the intermediate CA
- **Path-restricted public access**: only the SCEP endpoint is exposed
  through the load balancer, not step-ca's full API
- **Least privilege**: the root CA pool has no standing IAM access by
  default; the step-ca service account only holds what it actually uses
- **ACME DNS validation**: optional, for Let's Encrypt-style domain
  validation flows unrelated to the SCEP path
- **Per-device SCEP challenges (optional)**: a short-lived phrase combined
  with each device's serial number instead of one shared, long-lived
  challenge, with renewals that need no secret at all

## Low-cost variants

The deployment below uses two managed CAs (Google CA Service Enterprise: about $400 a
month plus $0.50 per certificate). Three alternatives keep the same SCEP enrollment and the
same install scripts, hold the intermediate key in a non-exportable cloud KMS key, and run
step-ca (no database) with the webhook on a container that costs very little:

| Directory | Cloud | Runtime | Rough cost | When to pick it |
| --- | --- | --- | --- | --- |
| [`gcp-lite/`](gcp-lite/README.md) | Google Cloud | Cloud Run, Cloud KMS HSM, Firestore | about $5 a month | **Recommended on Google Cloud** |
| [`aws-lambda/`](aws-lambda/README.md) | AWS | one Lambda function (container image) behind a function URL, KMS, DynamoDB | about $3 a month | **Recommended on AWS** |
| [`aws-lite/`](aws-lite/README.md) | AWS | one Fargate task behind an HTTPS ALB, KMS, DynamoDB | about $35 to $45 a month | The always-on alternative on AWS: a custom domain, or a policy that forbids public function URLs |

**Recommended path: `gcp-lite/` or `aws-lambda/`, with the device list in the datastore.** Both
default to `devices_source = "store"`: the allowed devices live in the Firestore database or the
DynamoDB table that the deployment already has, are loaded and changed from a laptop with
`dtw devices import/add/remove` (no redeploy, no secret, no limit on the number), and optionally
expire old ledger rows with `ledger_retention_days`. Keeping the list in a CSV file held in a secret
(`devices_source = "file"`, with `devices_file = "devices.csv"`) still works and is documented in each
README as the alternative. `aws-lite/` keeps `"file"` as its default for now; set
`devices_source = "store"` there to use the table.

They give up OCSP/CRL, a CA console and per-certificate telemetry, and replace them with
short-lived certificates, an issuance ledger, cloud audit logs and an optional
[`/validate`](webhook/README.md) endpoint for a gateway. Each README has its own cost
table, deploy steps, teardown and a list of what was and was not verified. The per-device
challenge webhook is part of all three. The AWS Private CA variant (the AWS counterpart of this
deployment) is a beta on the `aws-support` branch.

## Prerequisites

- A Google Cloud project and an authenticated `gcloud` session
- Terraform >= 1.0
- `gcloud` CLI (also used for `gcloud compute ssh --tunnel-through-iap` if
  you need to inspect the step-ca VM directly)

## Quick Start

```bash
terraform init
terraform plan -var="project_id=<your-project-id>"
terraform apply -var="project_id=<your-project-id>"
```

Or set `project_id` (and anything else you want to override) in a
`terraform.tfvars` file instead of passing `-var` every time. See
`variables.tf` for the full list of configurable inputs and their defaults.

In a project where this stack has ever been destroyed, also pass new values for
`ca_pool_name`, `root_ca_pool_name` and `certificate_template_name`: Google never
lets those names be reused (see [Troubleshooting](TROUBLESHOOTING.md#terraform-apply-fails-with-previously-used-capoolcertificatetemplate-ids-may-not-be-reused)).

## Certificate Enrollment

After `apply`, pull the values you need:

```bash
terraform output -raw scep_endpoint_url          # https://<gateway-ip>/scep/device-trust-scep
terraform output -raw scep_challenge_password     # SCEP shared secret
terraform output -raw root_ca_certificate > root-ca.crt
```

**`install-windows.ps1` and `install-macos.sh` derive the intermediate CA
automatically** - it's not published anywhere by default, but the SCEP
server's own `GetCACert` response (the same operation `scepclient` itself
calls first, and already public - no additional trust needed to fetch it)
contains the full chain, so both scripts parse the intermediate cert out of
that PKCS#7 response themselves when `-IntermediateCaFile`/`-IntermediateCaUrl`
(or `INTERMEDIATE_CA_FILE_SRC`/`INTERMEDIATE_CA_URL`) aren't given. Only
fall back to
`terraform output -raw intermediate_ca_certificate > intermediate-ca.crt`
plus that flag/variable if you're pointing a script at a different SCEP
server that doesn't return the same thing (not yet implemented for
`install-windows.bat`, which still requires it to be supplied explicitly if
you want the full chain bundled).

### Using the install scripts

`install-windows.ps1` / `install-windows.bat` / `install-macos.sh` download
`micromdm/scep`'s `scepclient`, install the root CA into the OS trust store,
and request a device certificate over SCEP. They take the SCEP server URL,
provisioner name, challenge, and root CA (as a URL or a local file) as
environment variables or (PowerShell only) named parameters - see
`config.sh` for the full variable list and where each value comes from.

All three scripts take the same four optional settings for the
[per-device challenge webhook](#per-device-scep-challenges-optional). Every
one is opt-in: with them unset the scripts request and install the
certificate exactly as they did before the webhook existed.

| Setting | Meaning |
|---|---|
| `SCEP_PHRASE` / `-ScepPhrase` | The current enrollment phrase. The script reads the device's serial number and computes the challenge itself (`DEVICE_SERIAL` overrides the lookup for virtual machines) |
| `SCEP_RENEW_PROVISIONER` / `-RenewProvisioner` | The renewal provisioner (`device-trust-scep-renew`). Used instead of enrolling when the key from the last run is still on disk, so renewal needs no phrase |
| `KEY_PROTECTION` / `-KeyProtection` | `Delete` or `RestrictPermissions`. On Windows the default is `Delete`, as before. On macOS it is unset by default, which leaves the files as the script always has; set it to opt in (see the sections below) |
| `SCEP_ATTEMPTS` / `-ScepAttempts` | Tries per `scepclient` call, default 3 (it occasionally fails on its own signature) |

`CERT_COUNTRY`, `CERT_ORGANIZATION` and `CERT_OU` default to `US`, `DeviceTrust` and `DeviceTrust` on all three scripts. (The Windows scripts used to have no defaults, and Windows PowerShell 5.1 then passed `scepclient` an empty `-ou`, which it rejects.) The server URL, provisioner name and root CA file are still required.

If a renewal is refused and a phrase is set, the script falls back to
enrolling with a new key. The challenge is never printed. Each run ends with a
"What happened" block so you can check it without reading server logs: the
action and provisioner, which kind of challenge was used (and the serial number
it was built from), whether the webhook path was used, the certificate's serial
number and validity, whether the public key is the same as the certificate it
replaced, where the private key lives, and what the next run will do.

**These scripts should be treated as a best-effort starting point, not a
fully tested, hardened deliverable.** `install-windows.ps1` and
`install-windows.bat` have each been run end-to-end against a real
deployment (cert issuance, cert-store install, and the mTLS gateway test all
verified live); the macOS variant has had several rounds of real-machine
feedback fixed (broken/outdated `scepclient` download URLs, a missing
`-certificate` flag, an amd64/arm64 CPU-architecture bug, `sh`-vs-`bash`
output glitches, moving both the root CA trust setting and the device
certificate/key from loose files into the invoking user's own login
keychain, and automatic intermediate CA derivation). **Real-machine testing
confirmed that step requires interactive authentication (password or Touch
ID)** - see [Known Limitations](TROUBLESHOOTING.md#known-limitations), this isn't a bug to fix, just something
to expect.

**The root CA file/URL is not optional.** `scepclient` verifies the SCEP
server's own TLS certificate before it will enroll at all, and each script's
first real step is installing that same root CA into the OS trust store -
without it, enrollment fails at the very first request, before any
certificate-specific logic even runs. Always pass it, either as a local file
(`root-ca.crt`, exported via `terraform output -raw root_ca_certificate >
root-ca.crt` as shown above) or a URL if you're hosting the PEM somewhere.

Example (Windows PowerShell - run elevated, `-RootCaFile` is bound to env var
`ROOT_CA_FILE`, **not** `ROOT_CA_FILE_SRC`). If PowerShell refuses with "running
scripts is disabled on this system", allow scripts for that window only with
`Set-ExecutionPolicy -Scope Process -ExecutionPolicy Bypass -Force` (it reverts
when the window closes), or start the script with
`powershell -NoProfile -ExecutionPolicy Bypass -File .\install-windows.ps1 ...`:

```powershell
.\install-windows.ps1 `
  -ScepServerUrl "https://$(terraform output -raw scep_gateway_ip)" `
  -Provisioner "device-trust-scep" `
  -Challenge "$(terraform output -raw scep_challenge_password)" `
  -RootCaFile ".\root-ca.crt" `
  -MtlsGatewayUrl "$(terraform output -raw mtls_gateway_url)"
```

Example (Windows Batch - run from an elevated `cmd.exe`; env-var only, no
named parameters; uses `ROOT_CA_FILE_SRC` like macOS, not `ROOT_CA_FILE`):

```bat
set SCEP_SERVER_URL=https://<scep-gateway-ip>
set SCEP_PROVISIONER=device-trust-scep
set SCEP_CHALLENGE=<scep-challenge-password>
set ROOT_CA_FILE_SRC=.\root-ca.crt
set MTLS_GATEWAY_URL=<mtls-gateway-url>
install-windows.bat
```

Example (macOS):

```bash
export SCEP_SERVER_URL="https://$(terraform output -raw scep_gateway_ip)"
export SCEP_PROVISIONER="device-trust-scep"
export SCEP_CHALLENGE="$(terraform output -raw scep_challenge_password)"
export ROOT_CA_FILE_SRC="./root-ca.crt"
export MTLS_GATEWAY_URL="$(terraform output -raw mtls_gateway_url)"  # optional
chmod +x install-macos.sh
sudo -E ./install-macos.sh
```

The certificate and its private key end up in **your own login keychain**
(not the System keychain, and not loose files) - that's what Safari/Chrome
consult when a gateway responds with a TLS ClientAuth challenge. The root
*and* intermediate CA are both explicitly trusted there too (not just
bundled into the device cert's PKCS#12), for a cleaner trust indicator in
Keychain Access and browsers - each is only trusted (and only prompts for
your password/Touch ID) if it isn't already, so a renewal run doesn't
re-trigger those prompts for CAs that haven't changed. Run
`security find-identity -v -p ssl-client` to confirm the device cert is
there and usable.

The import itself uses `security import ... -T /usr/bin/security -x` -
`-T` grants only the `security` tool itself no-prompt access (needed for
the import to complete), and `-x` marks the private key genuinely
non-exportable at the keychain level. Earlier versions of this script also
passed `-A` ("allow any application to access this item without warning"
- Apple's own documented definition of an insecure access control setting)
without `-x`, which meant the key could still be exported, passphrase-free,
via Keychain Access's own "Export" menu item, regardless of any other
setting. If you're on an older copy of this script, re-download it.

On a renewal, any *previous* device certificate(s) are removed from the
keychain (matched by common name, which is always the hostname): every
matching certificate's SHA-256 hash is captured *before* the new one is
imported, then each of those exact hashes is deleted once the new import
succeeds - not before, so a failed renewal doesn't leave the device with no
usable certificate at all. Without this, a renewal would leave two (or
more) near-identical entries side by side - same name, different
expiration - which is confusing when a browser's ClientAuth certificate
picker shows all of them as options.

Getting here took two false starts, both eventually traced to the same
actual cause via a real working command example from live testing: **the
keychain must be passed as a bare trailing argument to
`find-certificate`/`delete-certificate`, not via a `-k <keychain>` flag** -
`-k` is accepted (and works) by `verify-cert` elsewhere in this script, but
appears to be silently rejected or simply wrong for these two specific
subcommands, causing the whole lookup/delete to fail with no visible
error. That single fix resolved both earlier symptoms:

- The first attempt (hash-capture via `-Z`, delete by exact hash after
  import) looked correct but never actually found or removed anything -
  attributed at the time to `-a` only returning the first match.
- A loop-based `delete-certificate -c` (deleting by name repeatedly until
  no matches remained) was tried next, on the theory that both
  `find-certificate -a` and `delete-certificate -c` only ever act on the
  first match - it didn't work either, for the same underlying `-k` reason.

Confirmed directly: `security find-certificate -a -Z -c "<hostname>" -p
<keychain>` (no `-k`) does return *every* matching certificate, and
`security delete-certificate -Z <hash> <keychain>` (again, no `-k`)
correctly removes exactly the one with that hash. The script now uses the
SHA-256 hash specifically (not SHA-1) to match that confirmed-working
example exactly. Because the capture step correctly finds *every* match,
one corrected run also sweeps up any duplicates left over from earlier,
non-working versions of this script - not just future ones.

**A cosmetic macOS quirk to expect after cleanup:** the superseded
certificate can still show up in Keychain Access afterward, "ghosted"
(grayed out, no private key alongside it), rather than disappearing
outright. This is harmless and doesn't affect anything: with
`KEY_PROTECTION=RestrictPermissions`, `scepclient` reuses the same private
key across every renewal, so there's only ever one actual private key
object in the keychain - Keychain Access pairs it with whichever
certificate is current, and the old certificate we just deleted is left
displayed as a bare certificate with no matching key. Without a private
key, it isn't a usable identity, so it's **not** offered as a ClientAuth
option in the browser's certificate picker either - the ghosting is purely
a Keychain Access display artifact. If it bothers you, it can be removed
manually from Keychain Access, but there's no functional reason to.

With `KEY_PROTECTION=Delete` every run makes a new key, and the
script removes the superseded *certificate* but not its private key, which
stays in the keychain unused. It isn't offered for ClientAuth (there is no
certificate to go with it), and it is non-exportable, but over many cycles
those keys accumulate; remove them in Keychain Access if that matters to
you. (This was not exercised on a real Mac; see below.)

`sudo -E` (not plain `sudo`) is required - the script needs root to write to
`/usr/local/bin`, but plain `sudo` resets the environment by default,
silently dropping every `SCEP_*`/`ROOT_CA_*` variable exported above and
falling back to the script's placeholder defaults (`step-ca.example.com`,
`poc_devicetrust`, etc.) without any error. Everything keychain- and
certificate-related runs as *your* user, not root, via `$SUDO_USER` -
including `scepclient` itself, since its own TLS verification of the
gateway's certificate consults whichever keychain belongs to the calling
process's user, and root has no login keychain of its own. Certificate
working files live in `~/.device-trust` (not `/etc`) for the same reason -
that process needs to write there without being root.

### macOS: the `KEY_PROTECTION` trade-off

The macOS script has the same two modes as Windows, but they are opt-in:
with `KEY_PROTECTION` unset the script behaves as it always has and leaves the
key and certificate in `~/.device-trust` with their default permissions.

| Mode | Behavior | Trade-off |
|---|---|---|
| `Delete` | After the mTLS test, removes `client.key`, `client.crt`, `csr.pem` and `self.pem` from `~/.device-trust`; the identity lives only in the login keychain, imported with `-x` | The next run has no key to reuse, so it is a new enrollment with a new key and needs a phrase (with the webhook) |
| `RestrictPermissions` | Keeps `client.key` in `~/.device-trust` (directory mode 700, key mode 600) | Same-key renewal with no phrase. **The key stays readable by the logged-in user**, because the script and `scepclient` run as that user, so unlike Windows this does not protect against the user themselves, only against other accounts |

The loose files are deleted after the mTLS test, which uses them, so a
`Delete` run still proves ClientAuth works before the key goes. The
keychain import, `-x` flag and superseded-certificate removal are the
unchanged parts of the script, the key-deletion step is new, and none of
this has been run on a real Mac for this change (see
[Per-Device SCEP Challenges](#per-device-scep-challenges-optional)).

### Windows: certificate store install and the `-KeyProtection` trade-off

On Windows, the issued device certificate is packaged into a PFX (via
smallstep's own `step` CLI, fetched alongside `scepclient`) and imported into
`Cert:\CurrentUser\My` with `certutil -importpfx ... NoExport` - "user space",
per the intended use case (TLS ClientAuth for conditional-access policies and
gateways, as described in
[Identity Provider Empowered Device Trust](https://hackersvanguard.com/identity-provider-empowered-device-trust/)
and
[Creating a Simple Device Trust Gateway](https://hackersvanguard.com/creating-a-simple-device-trust-gateway-using-device-certificates/)).

**What "non-exportable" does and doesn't mean here:** `NoExport` blocks casual
re-export via Windows' own certificate UI/cmdlets. It is *not* the same
guarantee as a hardware/CNG-backed non-exportable key (which would require
generating the key inside Windows' own crypto store from the start).
`scepclient` generates the key in software and writes it to a plain file
before it's imported - by the time `NoExport` is applied, the raw key
material has already existed outside Windows' control, if only briefly.

After import, the script has to decide what to do with that loose key file
(`certs\client.key`) - this is the `-KeyProtection` flag
(`KEY_PROTECTION` env var for the `.bat`), default `Delete`:

| Mode | Behavior | Trade-off |
|---|---|---|
| `Delete` (default) | Deletes `client.key`/`client.crt` after import | Matches "non-exportable" most literally, but the next renewal has no key to reuse - `scepclient` generates a **brand new key and requests a brand new certificate** every time, which is a full re-enrollment, not a lightweight renewal |
| `RestrictPermissions` | Keeps `client.key` in place but locks its ACL to `SYSTEM` + `Administrators` (`icacls`), stripping the standard user's own read access | Lets `scepclient` reuse the same key on the next run (true same-key renewal, cheaper) - but an admin-level actor (or this script itself, which already requires admin) can still read the key file, so it's a weaker guarantee than `Delete` |

**What this does and doesn't change for cost:** Google Cloud Private CA
(CAS) bills **per certificate issued** (about $0.50 each on the Enterprise
tier), on top of the pool's monthly base fee. Both modes issue a new
certificate on every renewal: a same-key renewal still produces a new
certificate with a new serial number (confirmed end to end), so
`RestrictPermissions` does not save a signing operation. What it changes is
the key: it stays the same instead of rotating every cycle, and the device
doesn't need a new enrollment secret each time. Pick based on which of those
you are optimizing for - there's no default that's strictly better on both axes.

### mTLS Test Gateway

`modules/mtls_test_gateway` deploys a small public nginx VM
(`enable_mtls_test_gateway`, default `true`) that requires a valid TLS client
certificate chained to the intermediate CA (`ssl_verify_client on`) and
echoes back the verification result and client DN - a minimal version of the
gateway pattern from
[Creating a Simple Device Trust Gateway](https://hackersvanguard.com/creating-a-simple-device-trust-gateway-using-device-certificates/).
It exists purely to prove an enrolled certificate actually works for
ClientAuth, not just that it was issued.

```bash
terraform output -raw mtls_gateway_url   # https://<gateway-ip>/

# No client cert -> rejected
curl -k https://<gateway-ip>/            # 400 No required SSL certificate was sent

# Valid client cert -> accepted
curl -k --cert client.crt --key client.key https://<gateway-ip>/
# mTLS authentication successful.
# Verify: SUCCESS
# Client DN: CN=...
```

`install-windows.ps1` (`-MtlsGatewayUrl`), `install-windows.bat`
(`MTLS_GATEWAY_URL` env var), and `install-macos.sh` (same env var) all run
this exact check automatically after installing the certificate, and print
`PASS`/`FAIL`. On Windows this uses `Invoke-WebRequest -Certificate` against
the cert straight from `Cert:\CurrentUser\My`; on macOS it uses `curl
--cert`/`--key` against the loose PEM files in `~/.device-trust` (the same
cert/key content that's also in the keychain - `curl`'s `--cert`/`--key`
flags work with plain files regardless of TLS backend, which is simpler
than referencing the keychain identity directly). Note: on Windows
PowerShell 5.1, bypassing validation of the gateway's own (self-issued)
server certificate requires a compiled `Add-Type` delegate for
`ServerCertificateValidationCallback` - a plain scriptblock (`{ $true }`)
fails with "no Runspace available" because .NET invokes it on the TLS
handshake thread, which has no PowerShell runspace.

Set `enable_mtls_test_gateway = false` to skip deploying it (saves one
small VM) once you've verified enrollment works and don't need the ongoing
test target.

### Manually, with scepclient directly

```
SCEP Server: https://<scep-gateway-ip>/scep/device-trust-scep
Challenge:   terraform output -raw scep_challenge_password
CA cert:     terraform output -raw root_ca_certificate
```

## Per-Device SCEP Challenges (optional)

By default every device presents the same static SCEP challenge, so anyone
who can read the install script on one endpoint can enroll any device. The
optional webhook in [`webhook/`](webhook/README.md) replaces that:

- **Enrollment** uses a short-lived phrase combined with the device's own
  serial number (`base64(HMAC-SHA256(phrase, serial))`), only for hosts on an
  allowlist, once per phrase per host. The same script runs on every endpoint;
  only the phrase is passed in.
- **Renewal** needs no secret: it is allowed only with the key the host
  enrolled with, so a stolen phrase buys nothing.
- You choose per device group whether the key stays on the device in a
  locked-down directory (renewable, no monthly phrase) or is deleted after
  import (a new key and phrase every cycle). `webhook/README.md` compares
  them; the install scripts for macOS and Windows take `SCEP_PHRASE`,
  `SCEP_RENEW_PROVISIONER` and `KEY_PROTECTION` to use either.

Enable it in `terraform.tfvars`:

```hcl
enable_webhook      = true
webhook_binary_path = "webhook/device-trust-webhook"   # CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build in webhook/
scep_cert_lifetime  = "1080h"                           # 45 days; step-ca's default is 24 hours
webhook_devices     = <<-EOT
  # hostname,serial,note
  ALICE-MBP,C02ABC123XYZ,Alice's MacBook
EOT
```

This turns `device-trust-scep` into the enrollment provisioner, adds
`device-trust-scep-renew`, and stops using the static challenge. Install
scripts that still send it will be refused until they are updated, so roll it
out deliberately. With `enable_webhook = false` (the default) nothing changes.

If you turn it on for a deployment that already exists, run
`gcloud compute instances reset step-ca --zone <zone>` once after the apply:
Terraform updates the VM in place, but its startup script (which installs the
webhook and recreates the step-ca container with the new configuration) only
runs at boot. See `webhook/README.md` for details.

## Security Considerations

- **Deletion protection** on both CAs
- **Least-privilege IAM**: the root CA pool has no standing bindings; the
  step-ca service account only holds `roles/privateca.certificateRequester`
  + `roles/privateca.viewer` on the intermediate's pool (the latter because
  step-ca's cloudCAS client calls `GetCertificateAuthority`, which
  `certificateRequester` alone doesn't cover), plus Secret Manager accessor
  on its own two secrets
- **No external IP** on the step-ca VM; reachable only via the gateway LB
  (over the internal VPC) and via IAP-tunneled SSH for operators
- **Path-restricted public surface**: only `/scep/*` is reachable from the
  internet
- **mTLS test gateway is intentionally public** (its whole purpose is to be
  reachable from wherever an enrolled device is) but only accepts requests
  presenting a certificate chained to the intermediate CA; anything else gets
  a 400 before the request is ever processed. Disable it via
  `enable_mtls_test_gateway = false` when you don't need an ongoing test
  target

## Troubleshooting and Known Limitations

Both moved to [TROUBLESHOOTING.md](TROUBLESHOOTING.md). The ones people hit first:

- [`terraform apply` fails because CA pool or template names were used before](TROUBLESHOOTING.md#terraform-apply-fails-with-previously-used-capoolcertificatetemplate-ids-may-not-be-reused)
- [A new load balancer returns TLS errors for a few minutes](TROUBLESHOOTING.md#new-external-https-load-balancer-returns-tls-handshake-errors-for-a-few-minutes-after-apply)
- [Device certificates expire after 24 hours](TROUBLESHOOTING.md#device-certificates-expire-after-24-hours)
- [Known Limitations](TROUBLESHOOTING.md#known-limitations), including the macOS interactive-prompt requirement and stale local state after a rebuild

## Cleanup

Both CAs have `deletion_protection = true` by default, and CAS refuses to
delete a CA that still has unexpired certificates, so a plain `terraform
destroy` stops at them. To tear down a **test** environment, switch the
protection off first and then destroy, passing the same values both times:

```bash
FLAGS="-var ca_deletion_protection=false -var ca_skip_grace_period=true -var ca_ignore_active_certificates_on_deletion=true"
terraform apply   $FLAGS     # updates the CAs in place; nothing is replaced
terraform destroy $FLAGS
```

`skip_grace_period` deletes the CAs immediately instead of keeping them in a
DELETED state for 30 days (a deleted CA isn't billed during the grace period,
but it can't be reused either way). Leave all three at their defaults for
anything real: they are a genuine safety net.

**Note:** This deletes all CA certificates and their associated data.
Exercise caution. Pool, template and CA names can never be reused after
deletion (see the [Troubleshooting entry](TROUBLESHOOTING.md#terraform-apply-fails-with-previously-used-capoolcertificatetemplate-ids-may-not-be-reused)), so a rebuild needs new
`ca_pool_name`, `root_ca_pool_name` and `certificate_template_name` values.
Destroy does not disable the GCP APIs the stack enabled (that is free and
harmless), and removes everything else, including the webhook's bucket,
secrets and persistent disk when `enable_webhook` was on.

## Support

- [Google Cloud Private CA Documentation](https://cloud.google.com/private-ca/docs/overview)
- [step-ca Documentation](https://smallstep.com/docs/step-ca/)
- [step-ca Registration Authority mode](https://smallstep.com/docs/step-ca/registration-authority-ra-mode/)
- [step-ca webhooks](https://smallstep.com/docs/step-ca/webhooks/) and the
  [SCEP provisioner](https://smallstep.com/docs/step-ca/provisioners/) (the `SCEPCHALLENGE` webhook
  that the optional `webhook/` service implements)
- [RFC 8894, Simple Certificate Enrolment Protocol](https://www.rfc-editor.org/rfc/rfc8894.html)
- [Per-device challenge webhook](webhook/README.md) in this repository

## License

This configuration is provided as-is for educational and commercial use.
