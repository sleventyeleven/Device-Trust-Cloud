# gcp-lite: low-cost device-trust PKI on Google Cloud

A SCEP certificate authority for device trust that costs roughly **$5 a month with
HSM-backed keys (about $0.50 with software keys)** instead of the roughly $400 a month
of two Certificate Authority Service Enterprise CAs, plus $0.50 per certificate. It
trades away a managed CA's revocation endpoints and console for short-lived
certificates, an issuance ledger and Cloud Audit Logs.

> **Status: applied, tested and destroyed on a real project (2026-12-01).** It is the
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
 Secret Manager: certificates, the two software keys, the device allowlist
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
  interface. Nothing to back up or patch.
- **No key file anywhere.** The service runs as its own service account.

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
no cold start, at roughly $5 to $7 more (an estimate, not measured).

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

# 3. Images: mirrors step-ca, builds nginx and the webhook, pushes to Artifact Registry
scripts/push-images.sh

# 4. The service. Put hostname,serial lines in devices.csv first
#    service_enabled = true
#    devices_file    = "devices.csv"
terraform apply
terraform output enroll_url
```

`/healthz` is not reachable from outside: Google's front end reserves that path and
answers 404, which is harmless. The startup probe reaches it inside the instance.

Point the SCEP profile at `enroll_url`, with the provisioner names as in `variables.tf`.
Enrollment phrases are created with the `dtw` admin commands, with `DTW_DB` set to
`terraform output -raw webhook_db` (see `webhook/README.md`).

**Key ring names are permanent.** Cloud KMS never deletes a key ring or a key, and a name
once used can never be used again in that project. After a `terraform destroy`, a new
deployment in the same project needs a new `kms_key_ring_name`.

## Day-two operations

| Task | How |
| --- | --- |
| Add or remove devices | edit `devices.csv`, `terraform apply` once. The service gets a new revision when the file's hash changes (the list is read when an instance starts). Removing a host stops its renewals; its certificate ends at its expiry |
| Roll the service (new image, new leaves) | change `roll` in `terraform.tfvars` to any new value and apply. Cloud Run reads image tags and `latest` secret versions only when a revision starts |
| SCEP decrypter and webhook certificates | expire after 1 year. `scripts/pki.sh renew-leaves`, then roll |
| Intermediate | valid 3 years. Re-enable the root key, add yourself to `ceremony_members`, sign a new one, disable it again; or sign externally |
| Who signed what | with `enable_kms_audit_logs`, Cloud Audit Logs has one `AsymmetricSign` entry per issuance naming the runtime service account and the key (entries appeared within about two minutes, and each issuance matched the ledger to the second). The runtime also signs once or twice when an instance starts, so the log has a few more entries than the ledger has rows. The webhook's ledger (`dtw issued list`) records each issuance with host, serial and provisioner |

## What you give up, and how it is covered

| Lost against a managed CA | Replacement |
| --- | --- |
| OCSP and CRL for mid-term revocation | certificates last 30 days by default (`cert_lifetime`); a host removed from the allowlist cannot renew. For faster action, shorten `cert_lifetime` |
| Per-issuance telemetry and a CA console | the webhook ledger, Cloud Audit Logs and Cloud Logging |
| No cold start | with `min_instances = 0` the first request after idle waits about 5.5 seconds (measured after 16 minutes idle with startup CPU boost on; the spike saw 13 seconds). SCEP clients retry and a device calls rarely; set `min_instances = 1` if that matters |

A key version's state change is not instant: a disabled root key still signed 27 and 38
seconds after it was disabled and refused 2.5 minutes after, so treat the root as
unusable only once a few minutes have passed. The same eventual consistency applies to IAM
changes.

Also true: `public_access` (the invoker role for `allUsers`) is required because devices
have no Google identity, and an organisation policy on domain-restricted sharing can forbid
it. Only `/scep/*` answers; nginx returns 404 for anything else. The device list is limited
by Secret Manager's 64 KiB per version (about 1,500 devices). Windows `curl` (schannel)
refuses certificates from this CA because there is no revocation endpoint, so Windows
scripts use the platform SCEP client or `--ssl-no-revoke`.

## Variables worth knowing

`kms_key_ring_name`, `kms_protection_level` (`HSM` or `SOFTWARE`), `kms_destroy_scheduled_duration`,
`root_mode`, `cert_lifetime`, `min_instances`, `max_instances`, `public_access`,
`ceremony_members`, `roll`, `firestore_delete_protection`, `deletion_protection`. All of them
are documented in `variables.tf`.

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
apply, or re-add them afterwards.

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

Not proven: a custom domain, `min_instances = 1`, the `allUsers` binding under an
organisation policy that forbids it, `root_mode = "external"` (it plans, the signing
hand-off was not run), `SOFTWARE` keys, enrollment at fleet volume, and the install scripts
against this endpoint.
