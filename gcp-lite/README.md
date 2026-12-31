# gcp-lite: low-cost device-trust PKI on Google Cloud

A SCEP certificate authority for device trust that costs roughly **$5 a month with
HSM-backed keys (about $0.50 with software keys)** instead of the roughly $400 a month
of two Certificate Authority Service Enterprise CAs, plus $0.50 per certificate. It
trades away a managed CA's revocation endpoints and console for short-lived
certificates, an issuance ledger and Cloud Audit Logs.

> **Status: applied, tested and destroyed on a real project (2026-12-01, twice: once while building it,
> once more following this README alone; and twice more on 2026-12-03, again from this README).** It is the
> Cloud Run counterpart of [aws-lite](../aws-lite/README.md). The full flow below ran end
> to end: three applies, the ceremony on HSM keys, images, enrollment, replay and
> unknown-host refusal, renewal, the ledger, a device-list change, leaf renewal, a bad
> certificate rejected at deploy time, the audit trail, and `terraform destroy`. See
> "What is and is not verified".

## What it builds

```
 device ──HTTPS──▶ Cloud Run (https://<service>-<hash>.run.app, Google-managed certificate)
                    ├─ nginx     the only port Cloud Run routes to; only /scep/* gets through,
                    │            and its startup probe asks step-ca for the SCEP capabilities
                    ├─ step-ca   signs with the KMS intermediate, no database
                    └─ webhook   per-device challenges, single-use phrases, ledger ──▶ Firestore
 Cloud KMS: root key (optional) and intermediate key, both non-exportable
 Secret Manager: certificates and the two software keys (and the device allowlist only with devices_source = "file")
```

- **Intermediate key**: a non-exportable Cloud KMS key. step-ca never holds it; the
  runtime service account can call `AsymmetricSign` on it and nothing else. It has **no
  permission on the root key**, so a compromised instance can sign device certificates but
  cannot create a new intermediate.
- **Root key** (`root_mode = "kms"`): a second KMS key, used once by you to sign the
  intermediate, then disabled (`root_key_enabled = false`). Or `root_mode = "external"`:
  you keep the root offline, in an HSM or in a managed CA, and sign the intermediate's CSR
  yourself.
- **HTTPS with nothing to configure.** Cloud Run serves a Google-managed certificate on
  its `run.app` address, so devices need no extra trust to call it (unlike the private-CA
  certificate aws-lite has to manage). Devices still need your **root** certificate, as
  they do for the certificates this CA issues. No load balancer is involved.
- **State** is one Firestore (native mode) database behind the webhook's `Store`
  interface. Nothing to patch. The pins in it are the only record of which key each device enrolled with, so
  consider Firestore's own backups or point-in-time recovery for a deployment you keep: losing the database
  makes every device enroll again.
- **No key file anywhere.** The service runs as its own service account.
- **Containers run as non-root users**, taken from their images (Cloud Run has no user, read-only-root or
  capability setting): step-ca as its `step` user, the webhook as distroless `nonroot`, nginx as `nginx` on 8080.
  See "Hardening and supply chain".

## Cost (estimates)

| Item | Per month |
| --- | --- |
| Cloud KMS, two HSM key versions | about $5 (about $0.12 with `kms_protection_level = "SOFTWARE"`) |
| Cloud Run, scale to zero | $0 at device-fleet volumes (inside the free tier) |
| Firestore, Secret Manager (7 versions), Artifact Registry, logs | under $1, mostly free tiers |
| Signing requests | cents |

About **$5**, nearly all of it the two HSM keys. A key version bills in every state until
it is **destroyed** (a version scheduled for destruction still bills for the whole wait,
30 days by default), and a disabled root key still bills. Hence: `root_mode = "external"`
removes one key, and for a test use `kms_destroy_scheduled_duration = "86400s"` (set when
the key is created; it cannot be changed later). With `min_instances = 1` the service has
no cold start, at roughly **$13 to $16.50 a month more** (2 vCPU and 0.5 GiB kept allocated across the three containers, at
Cloud Run's list price for an idle minimum instance; the earlier "$5 to $7" was wrong). Measured on the live service: one
instance billable every second (60 s a minute), 0.5 GiB of memory allocated continuously and no CPU allocated while idle; the
report on the bill is what settles the CPU part. Measured again on 2026-12-03 over 18 idle minutes (Cloud Monitoring, no request
in the window): billable instance time 1,082 s, memory allocation 541 GiB-s, CPU allocation 0 vCPU-s. At $0.0000025 per GiB-second
and per vCPU-second (the idle minimum-instance rates as listed; confirm on the pricing page) that is about $0.0045 an hour
(about $3.2 a month) for the memory alone, and about $0.0225 an hour (about $16 a month) if the 2 vCPU are billed at the idle rate
as well. The bill has not been read yet, so the range stands.

## Deploy

You need Terraform 1.5+, the gcloud CLI logged in, **application default credentials**
(`gcloud auth application-default login`), and Docker. Your identity needs to be able to
create the resources in this root (Project Owner can) and to sign with the keys, which is a
separate permission: list yourself in `ceremony_members`.

```bash
cd gcp-lite
cp terraform.tfvars.example terraform.tfvars      # edit: project_id, kms_key_ring_name, ceremony_members

# 1. Foundation: keys, database, repository, secrets, service account (no service yet)
terraform init
terraform apply

# 2. PKI ceremony: root and intermediate in Cloud KMS, then the leaves the service needs
scripts/pki.sh init
#    Distribute pki-out/root.crt to devices through your MDM (the install scripts do
#    this). Then set root_key_enabled = false and empty ceremony_members, and apply.
#    A disabled key version can keep signing for about a minute: see "What you give up".

# 3. Images: mirrors step-ca (by digest), builds nginx and the webhook, pushes all three to
#    Artifact Registry under content-derived tags, and writes images.auto.tfvars with their digests
scripts/push-images.sh

# 4. The service. The device list lives in the Firestore database (devices_source = "store", the default),
#    so there is nothing to put in terraform.tfvars but:
#    service_enabled = true
terraform apply
terraform output enroll_url

# 5. Load the devices (hostname,serial per line in devices.csv); nothing can enroll until you do.
#    This uses the dtw helper defined in the next section.
dtw devices import devices.csv -dry-run && dtw devices import devices.csv
```

**Recommended: the device list in Firestore (the default).** No devices secret is created, there is no limit on the
number of devices, and `dtw devices add/remove/import` changes the list at once with no deploy. If you would rather keep
the list in a file (a Secret Manager secret, about 1,000 to 2,850 devices, changed with `terraform apply`), set
`devices_source = "file"` and `devices_file = "devices.csv"` in step 4 and skip step 5; see "Device list in a file" below.
`devices_source` defaults to `"store"` in this root (it was `"file"` in earlier versions of this README; nothing had been
deployed from them).

`/healthz` is not reachable from outside: Google's front end reserves that path and
answers 404, which is harmless. The startup probe reaches it inside the instance.

Point the SCEP profile at `enroll_url`, with the provisioner names as in `variables.tf`.
Keep your real `devices.csv` out of version control; it holds device serial numbers (this
directory's `.gitignore` already excludes it; after the import the list lives in Firestore). For `ceremony_members`, use the identity
`gcloud config get-value account` prints, as `user:<that address>`.

### Load the devices, create a phrase and try an enrollment

The `dtw` admin commands (`webhook/README.md`) are in the webhook image that
`push-images.sh` built and pushed, so nothing else has to be installed. They reach Firestore
with your application default credentials:

```bash
IMG=$(terraform output -raw webhook_image)
ADC=~/.config/gcloud/application_default_credentials.json   # on Windows: %APPDATA%\gcloud\...
dtw() { docker run --rm -i -w /w -v "$PWD:/w" -v "$ADC:/adc.json:ro" -e GOOGLE_APPLICATION_CREDENTIALS=/adc.json \
        -e DTW_DB="$(terraform output -raw webhook_db)" "$IMG" "$@"; }

dtw devices import devices.csv                                 # step 5 above: your hostname,serial list (add -dry-run first to check it)
dtw devices count
PHRASE=$(dtw phrase new -wordlist words.txt -expires-in 72h)   # words.txt: one word per line, at least 256 words; prints only the phrase
echo "$PHRASE" | dtw challenge -phrase-file - <SERIAL>          # the challenge a device would send
dtw issued list                                                # every certificate step-ca issued
```

(Under Git Bash on Windows use `ADC="$(cygpath -m "$APPDATA/gcloud/application_default_credentials.json")"`, and set
`MSYS_NO_PATHCONV=1` for these `docker run` commands only: `gcloud` and `scripts/push-images.sh` need the path conversion, so
leave the variable unset for them.)

To test without a managed device, use the same client the install scripts download,
[`scepclient` from micromdm/scep](https://github.com/micromdm/scep/releases), pointed at
`enroll_url` with `-cn <hostname>` and `-challenge <the challenge>`. The `run.app` address
already has a publicly trusted certificate, so the client needs no extra trust to call it. A
second use of the same phrase, and a host that is not in the device list, are both refused.
Unlike aws-lite, which has no port 80 at all, the `run.app` address answers a plain-HTTP
request on port 80 with a 302 to the same path on the https address (measured 2026-12-02 and 2026-12-03).

**Key ring names are permanent.** Cloud KMS never deletes a key ring or a key, and a name
once used can never be used again in that project. After a `terraform destroy`, a new
deployment in the same project needs a new `kms_key_ring_name`.

## Option: a managed root (`root_mode = "external"` with CA Service)

If you want Google's service to hold the root, create a root CA in CA Service (Enterprise tier,
about $200 a month while it exists) and have it sign only this one intermediate. Nothing else
changes: set `root_mode = "external"` (no root key is created in Cloud KMS), run
`scripts/pki.sh init --root-crt root.crt`, sign the CSR it writes, then run
`scripts/pki.sh init --root-crt root.crt --intermediate-crt signed.crt` (a file holding the certificate
followed by its issuers is fine; the script keeps the first one).

```bash
gcloud privateca pools create root-pool --location=us-central1 --tier=enterprise
gcloud privateca roots create root-ca --pool=root-pool --location=us-central1   --subject="CN=Device Trust Root, O=<your org>" --key-algorithm=rsa-pkcs1-4096-sha256   --max-chain-length=1 --validity=P5Y --auto-enable
gcloud privateca roots describe root-ca --pool=root-pool --location=us-central1   --format="value(pemCaCertificates)" | sed 's/\n/
/g' > root.crt
```

**Make the pool, not a template, the limit.** A signing identity holding
`roles/privateca.certificateRequester` on the pool can request certificates with or without a
template, and a template only restricts requests that name it. On a test pool such an identity could
issue a certificate from the root with no template at all (a plain end-entity certificate carrying a
SAN built from the CSR's subject), could have a CSR's extended key usage copied into a CA
certificate (until the pool listed no passthrough extensions), and a 10-year request was shortened to
the limit rather than refused. An
issuance policy on the root pool closes all of that, because it applies to every request:

```yaml
# policy.yaml, then: gcloud privateca pools update root-pool --location=us-central1 --issuance-policy=policy.yaml
maximumLifetime: 94608000s            # 3 years
allowedKeyTypes:
- rsa: {minModulusSize: 3072, maxModulusSize: 3072}      # the intermediate's key type
allowedIssuanceModes: {allowCsrBasedIssuance: true, allowConfigBasedIssuance: false}
identityConstraints:
  allowSubjectPassthrough: true
  allowSubjectAltNamesPassthrough: false
  celExpression: {expression: 'subject.common_name == "Device Trust Lite Intermediate CA"'}
baselineValues:
  caOptions: {isCa: true, maxIssuerPathLength: 0}
  keyUsage: {baseKeyUsage: {certSign: true, crlSign: true}}
passthroughExtensions: {knownExtensions: []}
```

With that policy a requester that only has `certificateRequester` on the pool got, for every request,
a CA certificate with pathlen 0 and certSign and crlSign only (a CSR asking for pathlen 5, server and
client auth and a SAN came back with pathlen 0 and none of the others); a different subject name or an
RSA-2048 key was refused; a longer lifetime was shortened to three years. It could not disable the CA or
revoke a certificate. **What it cannot do:** the policy checks the CSR's name and key type, not whose key it
is, so anyone holding that role can have *any* RSA-3072 key they generate certified as a subordinate CA
under your root. Keep the role on one identity, audit it, and treat the root as compromised if it leaks.
Do not attach a certificate template as well: a template that prohibits part of the pool's baseline values
is refused.

## Day-two operations

| Task | How |
| --- | --- |
| Add or remove devices (`devices_source = "store"`, the default) | `dtw devices add HOST SERIAL`, `dtw devices remove HOST`, or `dtw devices import devices.csv` (add `-prune` to remove devices missing from the file). It takes effect on the next request, with no deploy, except for up to `device_cache` on an instance that has the device cached. Removing a host stops its renewals; its certificate ends at its expiry |
| Add or remove devices (`devices_source = "file"`) | edit `devices.csv`, `terraform apply` once. The service gets a new revision when the file's hash changes (the list is read when an instance starts) |
| New image (webhook change, a refreshed base image, a new step-ca) | `scripts/push-images.sh`, then `terraform apply`: the new digests in `images.auto.tfvars` change the revision template, so Cloud Run starts a new revision by itself |
| Roll the service without a new image (new leaves) | change `roll` in `terraform.tfvars` to any new value and apply. Cloud Run reads `latest` secret versions only when a revision starts |
| SCEP decrypter and webhook certificates | expire after 1 year. `scripts/pki.sh renew-leaves`, then roll |
| Intermediate | valid 3 years. Re-enable the root key, add yourself to `ceremony_members`, sign a new one, disable it again; or sign externally |
| Who signed what | with `enable_kms_audit_logs`, Cloud Audit Logs has one `AsymmetricSign` entry per issuance naming the runtime service account and the key (entries appeared within about two minutes, and each issuance matched the ledger to the second). The runtime also signs once or twice when an instance starts, so the log has a few more entries than the ledger has rows. The webhook's ledger (`dtw issued list`) records each issuance with host, serial and provisioner |

## What you give up, and how it is covered

| Lost against a managed CA | Replacement |
| --- | --- |
| OCSP and CRL for mid-term revocation | certificates last 30 days by default (`cert_lifetime`); a host removed from the allowlist cannot renew. For faster action, shorten `cert_lifetime` |
| Per-issuance telemetry and a CA console | the webhook ledger, Cloud Audit Logs and Cloud Logging |
| No cold start | with `min_instances = 0` the first request after idle waits about 5.5 seconds (measured after 16 minutes idle with startup CPU boost on; the spike saw 13 seconds; 3.0 seconds after 17 minutes idle on 2026-12-03). SCEP clients retry and a device calls rarely; set `min_instances = 1` if that matters: the first request after 20.8 idle minutes then took 0.21 s |

A key version's state change is not instant: a disabled root key still signed 27 and 38
seconds after it was disabled and refused 2.5 minutes after, so treat the root as
unusable only once a few minutes have passed. The same eventual consistency applies to IAM
changes.

## Device list in Firestore (the default)

The allowlist lives in the Firestore database Terraform makes, with no size limit and no deploy to change it:

```hcl
devices_source = "store"      # the default; leave devices_file empty
device_cache   = "30s"        # optional; a removed device stays allowed this long (at most 10m). Default: no cache
```

No devices secret (or its IAM binding) is created and the webhook gets `-devices-from-store`. The list starts empty, so load it before devices enroll, from a laptop (`DTW_DB` is the `webhook_db` output):

```bash
export DTW_DB="$(terraform output -raw webhook_db)"
dtw devices import devices.csv -dry-run && dtw devices import devices.csv
```

A lookup is one document get per request, whatever the number of devices; 10,000 devices (two documents each) stay inside Firestore's free quota, which is $0. The runtime's `roles/datastore.user` already covers it; whoever runs `dtw devices` needs the same. To move an existing `devices.csv` and back, and the other commands, see `webhook/README.md` ("The device list").

## Device list in a file (the alternative)

Set `devices_source = "file"` and `devices_file = "devices.csv"` to keep the allowlist in a Secret Manager secret instead: 64 KiB per version holds about 1,000 to 2,850 devices (typically about 1,500, depending on the length of the hostnames, serial numbers and notes), and changing it creates a new revision (edit the file and `terraform apply`; the list is read when an instance starts). Skip step 5 of "Deploy". `device_cache` is not allowed in this mode, and `devices_file` is rejected in store mode (Terraform tells you which). Moving between the two is described in `webhook/README.md` ("The device list"); changing `devices_source` on a running deployment removes or creates the devices secret.

## Expiring the ledger (optional)

`ledger_retention_days = 90` creates a Firestore TTL policy on the `expire_at` field of the `dtw_issued` and `dtw_uses` collections and makes the webhook put that field on each ledger document and enrollment use record. It must be at least `cert_lifetime` plus 7 days (Terraform checks this for a `cert_lifetime` in whole hours), because `/validate` needs the entry of every certificate that has not expired. **Firestore bills TTL deletes as ordinary deletes** (cents at fleet scale), and runs them typically within 24 hours. Phrases, pins and devices never expire. Without Terraform: `gcloud firestore fields ttls update expire_at --collection-group=dtw_issued --enable-ttl --database=NAME`, and the same for `dtw_uses`. Documents written before it was turned on are removed with `dtw prune`. Default `0`: nothing expires.

Also true: `public_access` (the invoker role for `allUsers`) is required because devices
have no Google identity, and an organisation policy on domain-restricted sharing can forbid
it. Only `/scep/*` answers; nginx returns 404 for anything else. The device list in
`devices_source = "file"` (not the default) is limited by Secret Manager's 64 KiB per version (about 1,000 to 2,850 devices, typically about 1,500); the default, `"store"`, has no such limit. Windows `curl` (schannel)
refuses certificates from this CA because there is no revocation endpoint, so Windows
scripts use the platform SCEP client or `--ssl-no-revoke`.

## Variables worth knowing

`kms_key_ring_name`, `kms_protection_level` (`HSM` or `SOFTWARE`), `kms_destroy_scheduled_duration`,
`root_mode`, `cert_lifetime`, `min_instances`, `max_instances`, `public_access`,
`ceremony_members`, `roll`, `registry_immutable_tags` (on), `firestore_delete_protection`, `deletion_protection`. All of them
are documented in `variables.tf`.

## Hardening and supply chain

**Containers.** Cloud Run offers no user, read-only-root or capability setting for a container
(`google_cloud_run_v2_service` has none), so Terraform cannot set what aws-lite sets. What it can rely on is the
user each image declares, and every image declares a non-root one:

| Container | User | Where it writes |
| --- | --- | --- |
| `stepca` | 1000 (`step`, from the Smallstep image) | `/tmp/dtw`, which any user can write; its script writes the configuration there under `umask 077` |
| `webhook` | 65532 (distroless `nonroot`) | nowhere; it reads the secret volumes, which Cloud Run mounts with mode 0444 by default (so a non-root reader should work; not yet tried on Cloud Run) |
| `nginx` | 101 (`nginx`) | `/tmp` |

The root filesystem stays writable (Cloud Run gives every container an in-memory layer) and the gVisor sandbox
takes the place of dropped capabilities. If a deployment rejects a non-root container (for example a secret volume
the webhook cannot read), the failure shows in the revision's startup logs, not as a silent root fallback.

**Images.** `push-images.sh` copies step-ca by digest (the digest of `smallstep/step-ca:0.30.2`, checked with
cosign) and pushes nginx and the webhook under tags derived from their content. The Artifact Registry
repository's tags are **immutable** (`registry_immutable_tags`), and the service names images by
`repository/image@sha256:digest`, from `images.auto.tfvars`, so a re-push cannot change what a new instance runs.
The base images in `../images/*/Dockerfile` are pinned by digest; `../images/pin-base-images.sh` refreshes them and
`../images/README.md` says how each pin was checked. Tagged images are kept (a few cents a month): delete old ones
with `gcloud artifacts docker images delete`, keeping the three in `images.auto.tfvars`. An untagged image is
removed after 7 days.

*Upgrading a deployment from the earlier flow* (the tag `latest`, and `roll`): run `scripts/push-images.sh`
**before** the next `terraform apply`; the service refuses to plan without the image digests (a precondition says
so). Or set `registry_immutable_tags = false` to keep the old behaviour; the script still writes the digests, which
the service then uses.

**The tools image** (`../images/tools`, used by `scripts/pki.sh`) runs on your machine with your application
default credentials mounted into it. It is built from a digest-pinned base, installs the Smallstep CLI and
`step-kms-plugin` from release archives checked against SHA-256 values written in the Dockerfile (the CLI's
`checksums.txt` is signed with sigstore and the values were verified; the plugin's release publishes no
signature), and runs as your own uid. What remains: the plugin's hash is only as trustworthy as GitHub's release
assets were when it was recorded; the Debian packages it installs are whatever `bookworm` holds on the build day;
and anything running on your machine with your credentials can already use them. Run the ceremony on a machine
you trust, and prefer an impersonated, short-lived identity to your own owner credentials.

**nginx logs.** Its access log has the method, path, status, size, `X-Forwarded-For` and time, and no query
string: a GET `PKIOperation` carries the whole encrypted request, challenge included, in `?message=`. nginx's
error log still names the full request line when it cannot reach step-ca, and has no setting to shorten it;
`scepclient` sends that request as a POST, so its URL holds nothing. Treat the logs as sensitive anyway.

## After the ceremony: who can still sign

`ceremony_members` hold `roles/cloudkms.signerVerifier` on the **intermediate** key (and on the root key when
`root_mode = "kms"`) for as long as they are listed. That role is the same power the runtime has: a certificate for
any name under your root. Setting `root_key_enabled = false` disables the root key *version* but leaves the
grant. So, once `scripts/pki.sh init` has finished:

1. set `ceremony_members = []` and `root_key_enabled = false` in `terraform.tfvars` and apply (the step-2 comment
   above says the same). Removal is an IAM change only; it does not touch the keys, the service or the teardown
   commands below. Add yourself back only for the next ceremony (a new intermediate, in about 3 years);
2. know what the defaults allow. A Cloud KMS key has no policy of its own: access is whatever IAM grants on the key,
   its key ring, the project and the organisation. Project Owner and Editor do not include signing, but anyone who
   can change IAM on the key or above it (`resourcemanager.projects.setIamPolicy`, `cloudkms.admin`) can grant
   themselves `signerVerifier`, and a grant made at the project or organisation level covers these keys. Treat
   those identities as able to sign;
3. keep `enable_kms_audit_logs` on (the default) and alert on `AsymmetricSign` by anyone other than the runtime
   service account, and on `SetIamPolicy` for the key ring;
4. the keys have **no `prevent_destroy`**: Terraform cannot make that optional, and it would break the
   `terraform destroy` below. Cloud KMS never deletes a key or key ring, and a destroyed version stays recoverable
   for `kms_destroy_scheduled_duration` (30 days by default; it can only be set when the key is created).

## Optional: Envoy SPIFFE gateway for AI agents

You can put an Envoy enforcement point for SPIFFE-identified AI agents in front of
this deployment's trust fabric, without changing anything here. It is a
**separate, standalone deployment** ([`../gateway-gcp`](../gateway-gcp)), not part
of this root - Envoy terminates agent mTLS and authorizes each tool call by the
client's SPIFFE URI SAN. Prove the behaviour free and locally first with
[`../examples/envoy-spiffe-gateway`](../examples/envoy-spiffe-gateway).

To feed the standalone gateway from this deployment, mint it a server cert off
this step-ca's intermediate (stored next to the other secrets):

```bash
scripts/pki.sh gateway-cert   # --trust-domain to match the gateway's trust_domain
```

Then deploy `../gateway-gcp` with `trust_source = "secret"` pointed at this
deployment's secrets (`<name>-gateway-crt`, `<name>-gateway-key`, and the bundle
`<name>-intermediate-crt`, `<name>-root-crt`); `gateway-cert` prints the exact
values. This deployment is untouched whether or not you run the gateway.

## Teardown

```bash
terraform destroy
```

Key versions are scheduled for destruction and **keep billing until the scheduled time**
(`kms_destroy_scheduled_duration`); the key ring and the keys remain as free names.
Secret Manager secrets (including the versions `pki.sh` wrote), the Firestore database and the
repository are deleted, and the whole destroy took about 30 seconds. The enabled APIs stay
enabled. **Destroy also removes the project-level Cloud KMS audit-log setting and the Cloud Run
service agent role, even if the project had them before this root was applied** (Terraform
adopts an existing identical binding and removes it again). If other work in the project needs
them, set `enable_kms_audit_logs = false` and `grant_run_service_agent = false` before the first
apply, or re-add them afterwards:

```bash
N=$(gcloud projects describe <project> --format='value(projectNumber)')
gcloud projects add-iam-policy-binding <project> --condition=None --role=roles/run.serviceAgent \
  --member="serviceAccount:service-$N@serverless-robot-prod.iam.gserviceaccount.com"
gcloud projects get-iam-policy <project> --format=json > policy.json
# add to policy.json: "auditConfigs": [{"service": "cloudkms.googleapis.com",
#   "auditLogConfigs": [{"logType": "DATA_READ"}, {"logType": "DATA_WRITE"}]}]
gcloud projects set-iam-policy <project> policy.json
```

Then delete the generated local files: `pki-out/`, `images.auto.tfvars` and your `devices.csv`. Remember that the
key ring name is now used up.

## What is and is not verified

Run on a real project (`us-central1`, 2026-12-01), start to finish, then destroyed:

- **Apply**: the foundation (35 resources) took 33 seconds; the service (3 more) 32 seconds,
  on the first try, with no manual fixes in the Terraform. HSM keys, `RSA_SIGN_PKCS1_3072_SHA256`.
- **Ceremony**: `scripts/pki.sh init` on real Cloud KMS in 42 seconds: root, a pathlen-0
  intermediate that verifies against it, the decrypter and webhook leaves, all in Secret
  Manager. `root_key_enabled = false` disabled the root through Terraform (see the
  propagation note above).
- **Enrollment**: enroll, a replayed challenge refused, an unlisted host refused, renewal,
  and the ledger recording both issuances with their provisioner. `GetCACaps` answers in
  about 0.15 s warm; the first request after 16 minutes idle took 5.5 s (a new instance started
  and was ready about 6 s later). `/roots.pem`, `/provisioners` and `/` return 404.
- **Device-list change**: one `terraform apply` made a new revision (about 20 seconds) and
  the new device enrolled on it; single-use state and an enrolled device's renewal carried
  across revisions.
- **Leaf renewal**: `pki.sh renew-leaves`, then `roll`, deployed a revision that served the
  new decrypter certificate (fingerprint matched the secret) and still renewed devices.
- **A bad certificate is rejected at deploy time**: with a corrupt decrypter certificate in
  Secret Manager, step-ca still started but logged `failed to initialize SCEP provisioner ...
  trailing data` for both provisioners. nginx's SCEP startup probe failed, Cloud Run refused
  the revision, traffic stayed on the previous one and the service kept answering. (On AWS the
  same fault went live because the check was step-ca's `/health`.)
- **Least privilege**: from the IAM policies, the runtime account has `signerVerifier` on the
  intermediate only, accessor on its own secrets, and `datastore.user` conditioned on the one
  database; it worked for every Firestore read and write above. Not tried: calls made as the
  runtime account against the root key or another database (impersonating it needs a role
  nobody had granted, and granting one was not part of this test).
- **Audit trail**: Cloud KMS data-access logs showed the runtime account's `AsymmetricSign`
  calls on the intermediate matching the ledger to the second.
- 300 `GetCACaps` requests at 12-way parallelism: all 200. A light check, not a capacity test.
- `terraform plan` after the apply shows no changes.

Bugs the live run found, fixed here: the service's `scaling` block came back from the API as
zeros that nothing sets, so every plan showed a change (now ignored); and `/healthz` is
reserved by Google's front end (documented above). Running `scripts/push-images.sh` while
Terraform was applying collided on the state file's lock on Windows; run them one at a time.

Second live run (2026-12-01), with the other settings, then destroyed (32 resources, plus the CA Service
pool, root CA and signer):

- **`root_mode = "external"` with a CA Service root**: `pki.sh init --root-crt` printed the CSR, a template-free
  request to a root pool carrying the issuance policy above returned a pathlen-0 intermediate, and
  `pki.sh init --root-crt --intermediate-crt` finished the ceremony. The first attempt failed because
  `gcloud` writes the certificate and then its issuers to `--cert-output-file`; `pki.sh` now keeps the first
  certificate only. The checks of what the signing identity can and cannot do are in the section above.
- **`kms_protection_level = "SOFTWARE"`**: the same `cloudkms:` signing worked, enrollment, replay and
  unknown-host refusal, renewal and the ledger as before.
- **`min_instances = 1`**: one revision, always one instance; requests answered in about 0.11 s, including the
  first after several idle minutes. Compared in the second live test below with `min_instances = 0` in the same project.
- **The ledger read on real Firestore** (`GetIssued`, used by `/validate`): the store test suite, including the
  ledger test, passed against the deployment's database using a collection prefix of its own.
- With `enable_kms_audit_logs = false` and `grant_run_service_agent = false` the destroy left the project's
  Cloud KMS audit configuration and the Cloud Run service agent role in place.

### Second live test (2026-12-02): the device list in Firestore, fleet volume, expiry

A new deployment (key ring `dtw-lite-4`, `SOFTWARE` keys, `devices_source = "store"`, `ledger_retention_days = 60`,
`enable_kms_audit_logs = false` and `grant_run_service_agent = false`, so the project's existing audit configuration and
service agent role were not touched), then destroyed.

| Check | Result |
| --- | --- |
| Loading the list | `dtw devices import` of 5,000 devices: 80 s from a laptop (10,000 documents) |
| Single use, replay, unlisted host, removal | 1 of 12 clients racing for one phrase succeeded; the replay and the unlisted host were refused; a removed device's renewal was refused at once |
| Enrollment fleet, 12-way parallel, each device with its own new phrase | 2,000 devices: 99.1 percent on the first try (the failures were the client's own signing-time quirk), all within two tries; 13 to 17 a second |
| PKIOperation, step-ca's request time | p50 192 ms with 500 phrases valid, 225 ms with 1,000 (and 100,000 extra documents), 294 ms (p95 410, p99 577) with 1,000 to 2,000. Renewals: p50 74 ms, p95 112 ms; 1,990 of 1,990 first try at 33 a second |
| What the enrollment check costs on Firestore | it reads every valid phrase, one document read each: 2,783,319 document reads and 123,996 writes for the whole test (5,000 imports, 100,000 seeded documents, 2,000 enrollments, 1,990 renewals), about $0.9 at list price before the free quota. A phrase per device multiplies: give phrases a short life or revoke them once used |
| TTL | both policies (`dtw_issued`, `dtw_uses`, field `expire_at`) `ACTIVE`; a ledger document carried `expire_at` = written + 60 days; a device and a pin carried none. Firestore bills TTL deletes as deletes; none happened in the test |
| Cold start | after 16 minutes idle with `min_instances = 0`: first request 5.8 s, then 0.12 s. With `min_instances = 1`: 0.18 s after 20 idle minutes |
| Audit log against the ledger | 3,999 ledger rows; 4,001 `AsymmetricSign` entries by the runtime service account (the 2 extra are the signature step-ca makes when an instance starts) |
| The public URL | every path except `/scep/<provisioner>` 404; `OPTIONS`, `DELETE`, `PATCH` 403, `PUT` 411, `TRACE` 405; a body over 1 MiB 413 (up to 32 MiB); a 9,000-character URL 414; no step-ca endpoint other than SCEP reachable; plain HTTP on port 80 answers 302 to the https address |
| The logs | 44,456 entries: no phrase, challenge, device serial number, private key or Authorization header. Hostnames appear. step-ca's own request line keeps the query string (for a GET `PKIOperation` the whole encrypted message) |

Not proven: a custom domain, the `allUsers` binding under an organisation policy that forbids it, more than 2,000
devices enrolled in one run, actual TTL deletions, calls made as the runtime account against the root key or another database (impersonating it
needs a role nobody granted, and granting one was refused during the test), and the install scripts against this
endpoint.

### Third and fourth live runs (2026-12-03): this README followed step by step, in file mode (then the default) and with the device list in Firestore

Two deployments from an empty directory (key rings `dtw-lite-5` and `dtw-lite-6`, `SOFTWARE` keys, `kms_destroy_scheduled_duration = "86400s"`,
`enable_kms_audit_logs = false` and `grant_run_service_agent = false`, so the project's own audit configuration and service agent role
were not touched; the project's IAM policy was identical before and after), each destroyed and audited afterwards. The first used
`devices_file` and `min_instances = 0`; the second `devices_source = "store"`, `device_cache = "30s"`, `ledger_retention_days = 60` and
`min_instances = 1`. This was the first time the hardened images (non-root users, Cloud Run's secret volumes read by the `nonroot` webhook,
`/tmp` for a non-root step-ca and nginx) ran on Cloud Run with `terraform apply`, real Cloud KMS and Firestore, and the immutable-tag push: all
of it worked.

| What | Result |
| --- | --- |
| Apply | foundation 32 resources in 1 to 6 minutes (the second took 6), the service (3 or 2 resources) in 22 s; the service answered 0.3 to 0.5 s after the apply |
| `scripts/pki.sh init` | 35 s; once it stopped with `error 9 ... certificate is not yet valid` because the workstation's clock was a few seconds ahead of the verifier's (see TROUBLESHOOTING.md); running it again worked |
| Enrollment, each device with its own phrase, 12-way | 60 of 60 on the first try in both runs (14 a second, p50 0.6 s); renewals 60 of 60 (20 to 23 a second) |
| Replay, an unlisted host, a renewal with another key, 12 clients racing for one phrase | refused, refused, refused, exactly 1 succeeded (both runs) |
| Removing a device | file mode: renewal refused as soon as `terraform apply` returned. Store mode with `device_cache = "30s"`: refused at 14 s (the check went to an instance that had not cached the device; the cache is per instance) |
| TTL policies (retention run) | `expire_at` `ACTIVE` on `dtw_issued` and `dtw_uses`; both kinds of document carried `expire_at` = created + 60 days to within a second; devices, pins and phrases carried none. Without retention there are no TTL policies |
| Audit log against the ledger | file mode: 133 `AsymmetricSign` entries by the runtime service account for 129 ledger rows plus 4 instance starts; store mode: 128 for 127 rows plus 1 (one revision, one instance). The operator's own entries are the ceremony (6 and 10, the second counting a repeated `pki.sh init`) |
| Cold start | `min_instances = 0`: 3.0 s for the first request after 17 idle minutes, then 0.09 s. `min_instances = 1`: 0.21 s after 20.8 idle minutes |
| The public URL | the same as the second test: `/healthz` and every other path 404, `OPTIONS`/`DELETE`/`PATCH` 403, `PUT` 411, `TRACE` 405, bodies over 1 MiB 413, a 9,000-character URL 414; plain HTTP on port 80 answers 302 to the https address |
| The logs | 1,779 and 1,677 entries: no phrase, challenge, serial number, private key or Authorization header. Hostnames appear; `dtw` logs the empty device list at start in store mode |
| Teardown | 33 and 32 resources in 30 s to 6 minutes; the key versions show `DESTROY_SCHEDULED` for a day; nothing else left in the project |

Hardening added after those runs (2026-12-02), **tested locally, then run on Google Cloud on 2026-12-03 (above)**: the real images, with
step-ca running the `stepca_script` taken from `run.tf` and the webhook reading root-owned, mode-0444 secret-style
files, all in one network namespace, with a test CA whose intermediate key is a file instead of Cloud KMS and a
SQLite store instead of Firestore. step-ca, the webhook and nginx each ran as their image's non-root user, a device
enrolled through nginx, and the webhook's ledger recorded it. Not run: Cloud Run itself (its handling of the image
user, of the secret volume's ownership and mode, and of `/tmp` for a non-root user), real Cloud KMS and Firestore
calls from the non-root containers, the immutable-tag push against Artifact Registry (the script was run against a
local registry), and `terraform apply` of any of it. The first deploy of this version is the test of those.

### After the default changed to Firestore (2026-12-03)

`devices_source` now defaults to `"store"`. One more deployment (`name = "dtw-pr5h"`, key ring `dtw-lite-7`, `min_instances = 0`) followed the Deploy section as written,
with `service_enabled = true` and no device setting: no devices secret exists (`terraform state list`), `GetCACaps` answered in 0.21 s with an empty device list,
until `dtw devices import devices.csv` loaded it (60 devices). Then 60 of 60 enrollments on the first try (p50 0.60 s, p95 0.93 s), replay, unlisted host and a
different-key renewal refused, 12 racing clients gave 1 success, 50 of 50 renewals, and a removed device's renewal refused at once. Public URL as before; the logs (1,792 entries)
held no phrase, challenge, serial number, key or Authorization header. Then `devices_source = "file"` with `devices_file` (3 to add, 1 to change: the secret, its version and
the runtime's accessor binding, and a new revision): a removed device was refused, a kept one renewed, replay and the race passed again. Setting only one of the two variables
fails at plan time with a message that says what to change. With the default back in place the plan for that file-mode state destroys those three resources and changes
the revision (the `-devices` argument becomes `-devices-from-store`, the `wh-devices` volume goes) (0 to add, 1 to change, 3 to destroy; not applied). Destroyed afterwards
(33 resources); the key ring name `dtw-lite-7` is used up.
