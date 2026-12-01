# aws-lite: low-cost device-trust PKI on AWS

A SCEP certificate authority for device trust that costs roughly **$35 a month**
instead of the roughly $800 a month of two AWS Private CA subordinate CAs, plus
about $0.60 per certificate. It trades away a managed CA's revocation endpoints and
telemetry for short-lived certificates, an issuance ledger and CloudTrail.

> **Status: applied, tested and destroyed on a real account (2026-11-30).** The full
> flow below ran end to end: three applies, the real-KMS ceremony, images, an
> HTTPS-only ALB, enrollment, replay and unknown-host refusal, renewal, the issuance
> ledger, a device-list change, a 600-request load check, and `terraform destroy`.
> See "What is and is not verified" for what that did and did not cover.

## What it builds

```
 device ──HTTPS 443──▶ ALB ──HTTP 8080──▶ Fargate task (one)
                       (no port 80)        ├─ nginx     only /scep/* gets through; health check asks for SCEP
                                           ├─ step-ca   signs with the KMS intermediate, no database
                                           └─ webhook   per-device challenges, ledger ──▶ DynamoDB
 KMS: root key (optional) and intermediate key, both non-exportable
 Parameter Store: certificates and the two software keys (never in Terraform state)
 Secrets Manager: the device allowlist
```

- **Intermediate key**: a non-exportable KMS key. step-ca never holds it; the task
  role can call `kms:Sign` on it and nothing else. There is **no permission on the
  root key**, so a compromised task can sign device certificates but cannot create a
  new intermediate.
- **Root key** (`root_mode = "kms"`): a second KMS key, used once by you to sign the
  intermediate, then disabled (`root_key_enabled = false`). Or `root_mode =
  "external"`: you keep the root offline, in an HSM or in another account, and sign
  the intermediate's CSR yourself.
- **HTTPS only.** There is no port 80 listener and no port 80 rule. The listener
  certificate is either a public ACM certificate for your domain, or one issued by
  your intermediate and imported to ACM (`scripts/pki.sh alb-cert`); devices already
  trust your root before they call SCEP.
- **State** is one on-demand DynamoDB table, behind the webhook's `Store` interface.
  There is nothing to back up or patch.

## Cost (estimates)

| Item | Per month |
| --- | --- |
| Fargate, 0.25 vCPU / 0.5 GB, one task | about $9 (x86) |
| Application Load Balancer | about $17 to $20 |
| Public IPv4 addresses (two for the ALB, one for the task) | about $11 |
| KMS: two keys | $2 |
| Secrets Manager (one secret), DynamoDB, ECR, logs, Parameter Store | under $2 |
| Signing requests (about $0.03 per 10,000) | cents |

About **$35 to $45**. Compare two Private CA subordinates at $800 plus per-certificate
fees. The load balancer is the largest line; there is no scale to zero behind it.
Devices that call SCEP once a month are well inside the free tiers of everything
that bills per request.

## Deploy

You need Terraform 1.5+, the AWS CLI, Docker, and credentials that can create the
resources in this root. A guardrailed deployer should pass its permissions boundary
(`permissions_boundary_arn`), and the IAM roles here are created with it.

```bash
cd aws-lite
cp terraform.tfvars.example terraform.tfvars      # edit

# 1. Foundation: keys, table, repository, roles, load balancer (no service yet)
terraform init
terraform apply

# 2. PKI ceremony: root and intermediate in KMS, then the leaves the task needs
scripts/pki.sh init
#    Distribute pki-out/root.crt to devices through your MDM (the install scripts do
#    this). Then set root_key_enabled = false in terraform.tfvars and apply.

# 3. Images: mirrors step-ca, builds nginx and the webhook, pushes to ECR
scripts/push-images.sh

# 4. The load balancer certificate (or set alb_certificate_arn to a public ACM cert)
scripts/pki.sh alb-cert

# 5. The service. Put hostname,serial lines in devices.csv first
#    service_enabled = true
#    devices_file    = "devices.csv"
terraform apply
terraform output enroll_url
```

Point the SCEP profile at `enroll_url`, with the provisioner names as in
`variables.tf`. Enrollment phrases are created with the `dtw` admin commands, with
`DTW_DB` set to `terraform output -raw webhook_db` (see `webhook/README.md`).

`scripts/pki.sh` needs nothing installed beyond Docker: the Smallstep CLI and the KMS
plugin run in a container built from `../images/tools`.

## Day-two operations

| Task | How |
| --- | --- |
| Add or remove devices | edit `devices.csv`, `terraform apply` once. The service redeploys on the file's hash (the list is read when the task starts); the new task is serving in about 70 seconds and the old one is gone after about 2 minutes. Removing a host stops its renewals; its certificate ends at its expiry |
| Roll the task (new image, new leaves) | `aws ecs update-service --cluster <name> --service <name> --force-new-deployment`. A mutable image tag needs this too |
| Change the task role's permissions | IAM can take a few minutes to take effect for a running task (one change took over two minutes), so replace the task as above to get it at once |
| Load balancer certificate | expires after 6 months. Run `scripts/pki.sh alb-cert` again: it re-imports in place, the ARN and listener do not change. Calendar it; this is the one certificate nothing renews for you |
| SCEP decrypter and webhook certificates | expire after 1 year. `scripts/pki.sh renew-leaves`, then replace the task |
| Intermediate | valid 3 years. Re-enable the root key (`root_key_enabled = true`), sign a new one, disable it again; or sign externally |
| Who signed what | CloudTrail records every `kms:Sign` with the task role session. The webhook's ledger (`dtw issued list`) records each issuance with host, serial and provisioner. They agree to the second |

## What you give up, and how it is covered

| Lost against a managed CA | Replacement |
| --- | --- |
| OCSP and CRL for mid-term revocation | certificates last 30 days by default (`cert_lifetime`); a host removed from the allowlist cannot renew. For faster action, shorten `cert_lifetime` |
| Per-issuance telemetry and a CA console | the webhook ledger, CloudTrail and CloudWatch Logs |
| A cold-start-free service | one always-on task. Replacement during deployments takes about 2 minutes (the new task serves within 70 seconds) |
| Platform-managed ALB certificate renewal (when using the private CA) | `scripts/pki.sh alb-cert`, or use a public ACM certificate |

Also true: a single task is a single point of failure during its
replacement windows (set `desired_count = 2` to avoid it, at twice the compute);
the device list is limited by Secrets Manager's 64 KB (about 1,500 devices);
tasks have public IPs because there is no NAT gateway (their security group still
accepts traffic only from the load balancer); Windows `curl` (schannel) refuses
this CA's certificates because there is no revocation endpoint, so Windows scripts
use the platform SCEP client or `--ssl-no-revoke`.

## Variables worth knowing

`root_mode`, `key_spec` (default `RSA_3072`), `cert_lifetime`, `vpc_id` and
`subnet_ids` (default VPC otherwise), `ingress_cidrs`, `desired_count`,
`task_cpu` and `task_memory` (256 and 512; raise them if the task is OOM-killed),
`cpu_architecture` (ARM64 is cheaper but untested), `alb_deregistration_delay`
(30 s; the AWS default of 300 s makes every deployment take about three minutes),
`alb_deletion_protection` and `state_deletion_protection` (turn on for production).
All of them are documented in `variables.tf`.

## Teardown

```bash
terraform destroy
```

KMS keys are scheduled for deletion after `kms_deletion_window_days` and are not billed
while pending. Parameter Store parameters written by `scripts/pki.sh` live under
`/dtw/<name>/` and are not managed by Terraform; delete them with
`aws ssm delete-parameters`. Imported ACM certificates are not managed either; delete
with `aws acm delete-certificate`.

## What is and is not verified

Run on a real AWS account (us-east-1, 2026-11-30), start to finish, then destroyed:

- The three-step apply (22 resources, then 5, no manual fixes needed in the Terraform
  itself) and `terraform destroy` (27 resources, about 4 minutes, no leftovers).
- `scripts/pki.sh init` against real KMS and Parameter Store with `RSA_3072` keys: a
  root, a pathlen-0 intermediate that verifies against it, the decrypter and webhook
  leaves. Disabling the root key through `root_key_enabled = false` worked and the
  disabled key refuses to sign.
- `scripts/push-images.sh` and `scripts/pki.sh alb-cert` (import into ACM).
- HTTPS only: a plain-HTTP request times out, HTTPS without the root trusted fails
  verification, and with the root trusted the connection is TLS 1.3 and verifies.
- Enrollment, a replayed challenge refused, an unlisted host refused, renewal, the
  ledger recording both issuances, and `/roots.pem`, `/provisioners` and `/` all 404.
- A device-list change deployed by one `terraform apply`; the new task loaded the new list.
- CloudTrail records every `kms:Sign` under the task role session, matching the ledger.
- 600 `GetCACert` requests at 12-way parallelism: all 200, no task restart, no OOM,
  at the default 0.25 vCPU and 0.5 GB. This is a light check, not a capacity test: it
  does not exercise KMS signing or the webhook at volume.
- Timings: the target is healthy about 65 to 70 seconds after the service is created;
  a rolling replacement is fully finished in about 2 minutes (with `alb_deregistration_delay`
  at 30 seconds).

Run locally against this root's rendered output, with an emulated KMS: the init script
and `ca.json` in the real step-ca image, nginx, and the full enrollment flow.

The load balancer's health check asks step-ca for the enrollment provisioner's SCEP
capabilities (not just `/health`), because step-ca stays "healthy" when its SCEP
provisioners fail to load. Checked locally only, against the exact failure the live run
hit: 500 with a broken decrypter certificate while `/health` was 200, 200 when healthy,
and 500 for a provisioner name that does not exist. It has not been re-run on AWS.

Not yet proven: ARM64, the unattended renewal of the load balancer certificate (the
script re-imports in place, but its re-import path was not exercised), `root_mode =
"external"` (it plans, but the signing hand-off was not run), a public ACM certificate
in place of the imported one, multi-task operation (`desired_count = 2`), and enrollment
at fleet volume.

Bugs the live run found, now fixed and worth knowing about if you adapt this: a PEM
stored in Parameter Store keeps its trailing newline and step-ca rejects a blank line
after the END marker (the init script now normalizes every value); the webhook needs
`dynamodb:Scan` as well as the item actions (it pages with a Scan, which a search for
the call name misses).
