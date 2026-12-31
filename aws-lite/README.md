# aws-lite: low-cost device-trust PKI on AWS

A SCEP certificate authority for device trust that costs roughly **$35 a month**
instead of the roughly $800 a month of two AWS Private CA subordinate CAs, plus
about $0.60 per certificate. It trades away a managed CA's revocation endpoints and
telemetry for short-lived certificates, an issuance ledger and CloudTrail.

> **Which AWS variant?** For most deployments use [aws-lambda](../aws-lambda/README.md) (about $3 a month, device list in
> the table by default). This root, the Fargate one, is the always-on alternative: pick it for a custom domain, or when a policy
> forbids public Lambda function URLs. Its `devices_source` still defaults to `"file"`; `"store"` (below) works the same way as
> on aws-lambda and is recommended here too for a fleet of more than a few hundred devices or to change devices without a deploy.

> **Status: applied, tested and destroyed on a real account (2026-11-30, and again on 2026-12-01
> and twice on 2026-12-03 following this README alone).** The full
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
 Secrets Manager: the device allowlist (devices_source = "file", the default; none with "store")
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
- **State** is one on-demand DynamoDB table, behind the webhook's `Store` interface,
  with point-in-time recovery on (`state_point_in_time_recovery`). The pins in it are the
  only record of which key each device enrolled with, so losing the table makes every
  device enroll again. There is nothing to patch.
- **Containers**: nothing runs as root except a short-lived init container that writes the
  configuration and hands each file to the user that reads it. step-ca, the webhook and
  nginx run as their own non-root users, each with a read-only root filesystem and no
  Linux capabilities (step-ca keeps one, see "Hardening and supply chain").

## Cost (estimates)

| Item | Per month |
| --- | --- |
| Fargate, 0.25 vCPU / 0.5 GB, one task | about $9 (x86) |
| Application Load Balancer | about $17 to $20 |
| Public IPv4 addresses (two for the ALB, one for the task) | about $11 |
| KMS: two keys | $2 |
| Secrets Manager (one secret), DynamoDB, ECR, logs, Parameter Store | under $2 |
| DynamoDB point-in-time recovery (on by default; about $0.20 per GB-month) | cents: the table is kilobytes |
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

# 3. Images: mirrors step-ca (by digest), builds nginx and the webhook, pushes all three
#    to ECR under content-derived tags, and writes images.auto.tfvars with their digests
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
`variables.tf`.

`scripts/pki.sh` needs nothing installed beyond Docker: the Smallstep CLI and the KMS
plugin run in a container built from `../images/tools`. It and `push-images.sh` read
credentials from the environment, **not** from `aws_profile` in `terraform.tfvars`, so
`export AWS_PROFILE=<profile>` (or log in with SSO) before running them. Keep your
real `devices.csv` out of version control; it holds device serial numbers (this
directory's `.gitignore` already excludes it).

### Create a phrase and try an enrollment

The `dtw` admin commands (`webhook/README.md`) are in the webhook image that
`push-images.sh` built and pushed, so nothing else has to be installed. They take
credentials and the database from the environment:

```bash
export AWS_PROFILE=<profile>
eval "$(aws configure export-credentials --format env)"
IMG=$(terraform output -raw webhook_image)
dtw() { docker run --rm -i -w /w -v "$PWD:/w" -e AWS_ACCESS_KEY_ID -e AWS_SECRET_ACCESS_KEY \
        -e AWS_SESSION_TOKEN -e AWS_REGION=us-east-1 \
        -e DTW_DB="$(terraform output -raw webhook_db)" "$IMG" "$@"; }

PHRASE=$(dtw phrase new -wordlist words.txt -expires-in 72h)   # words.txt: one word per line, at least 256 words; prints only the phrase
echo "$PHRASE" | dtw challenge -phrase-file - <SERIAL>          # the challenge a device would send
dtw issued list                                                # every certificate step-ca issued
```

(Under Git Bash on Windows, set `MSYS_NO_PATHCONV=1` first, or Git Bash rewrites paths such as `/dtw/...` and `/w/...` in the commands;
`scripts/push-images.sh` is the exception: it needs the conversion, so leave the variable unset for that script.)

To test without a managed device, use the same client the install scripts download,
[`scepclient` from micromdm/scep](https://github.com/micromdm/scep/releases), pointed at
`enroll_url` with `-cn <hostname>` and `-challenge <the challenge>`, and trust
`pki-out/root.crt` (`SSL_CERT_FILE=pki-out/root.crt`). A second use of the same phrase, and
a host that is not in `devices.csv`, are both refused. `/healthz` is not reachable from
outside (only `/scep/*` is forwarded; the load balancer checks it inside).

## Day-two operations

| Task | How |
| --- | --- |
| Add or remove devices | edit `devices.csv`, `terraform apply` once. The service redeploys on the file's hash (the list is read when the task starts); the new task is serving in about 70 seconds and the old one is gone after about 2 minutes. Removing a host stops its renewals; its certificate ends at its expiry |
| New image (webhook change, a refreshed base image, a new step-ca) | `scripts/push-images.sh`, then `terraform apply`: the new digests in `images.auto.tfvars` change the task definition, and the service replaces the task by itself |
| Roll the task without a new image (new leaves, a changed task role) | `aws ecs update-service --cluster <name> --service <name> --force-new-deployment` |
| Change the task role's permissions | IAM can take a few minutes to take effect for a running task (one change took over two minutes), so replace the task as above to get it at once |
| Load balancer certificate | expires after 6 months. Run `scripts/pki.sh alb-cert` again: it re-imports in place, the ARN and listener do not change (if your policy refuses the re-import, see "What is and is not verified"). Calendar it; this is the one certificate nothing renews for you |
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

## Device list in the table (optional here; the default on aws-lambda)

By default the allowlist is `devices_file`, kept in a Secrets Manager secret ($0.40 a month plus $0.06 for its version): 64 KB per version holds about 1,000 to 2,850 devices (typically about 1,500, depending on the length of the hostnames, serial numbers and notes), and changing it replaces the task. For a larger fleet, or to change devices without a deploy, keep the list in the DynamoDB state table:

```hcl
devices_source = "store"      # default "file"; leave devices_file empty
device_cache   = "30s"        # optional; a removed device stays allowed this long (at most 10m). Default: no cache
```

No devices secret is created and the webhook gets `-devices-from-store`. The list starts empty, so load it before devices enroll (from a laptop; the table name is the `webhook_db` output):

```bash
export DTW_DB="$(terraform output -raw webhook_db)"
dtw devices import devices.csv -dry-run && dtw devices import devices.csv
```

A lookup is one consistent `GetItem` per request, whatever the number of devices; 10,000 devices occupy about 3 MB (under a cent a month), and the first import costs about $0.05 in write units. The task role's existing DynamoDB permissions already cover it (`GetItem`, `PutItem`, `UpdateItem`, `DeleteItem`, `Query`, `Scan`, `DescribeTable`; IAM authorises the transactions through the item actions they contain); the administrator running `dtw devices` needs the same on the table. To move an existing `devices.csv` and back, and the other commands, see `webhook/README.md` ("The device list").

## Expiring the ledger (optional)

`ledger_retention_days = 90` enables DynamoDB TTL (attribute `ttl`) on the state table and makes the webhook put an expiry on each ledger row and enrollment use record. It must be at least `cert_lifetime` plus 7 days (Terraform checks this for a `cert_lifetime` in whole hours), because `/validate` needs the row of every certificate that has not expired. Deletes are free and typically happen within 48 hours; phrases, pins and devices never expire. Rows written before it was turned on are removed with `dtw prune`. Default `0`: nothing expires.

Also true: a single task is a single point of failure during its
replacement windows (set `desired_count = 2` to avoid it, at twice the compute);
the device list in the default `devices_source = "file"` is limited by Secrets Manager's 64 KB per version (about 1,000 to 2,850 devices, typically about 1,500; see "Device list in the table" below for the larger option);
tasks have public IPs because there is no NAT gateway (their security group still
accepts traffic only from the load balancer); Windows `curl` (schannel) refuses
this CA's certificates because there is no revocation endpoint, so Windows scripts
use the platform SCEP client or `--ssl-no-revoke`.

## Variables worth knowing

`root_mode`, `key_spec` (default `RSA_3072`), `cert_lifetime`, `vpc_id` and
`subnet_ids` (default VPC otherwise), `ingress_cidrs`, `desired_count`,
`task_cpu` and `task_memory` (256 and 512; raise them if the task is OOM-killed),
`cpu_architecture` (ARM64 is cheaper; tested, see below), `alb_deregistration_delay`
(30 s; the AWS default of 300 s makes every deployment take about three minutes),
`alb_deletion_protection` and `state_deletion_protection` (turn on for production),
`state_point_in_time_recovery` (on), `ecr_tag_mutability` (`IMMUTABLE`) and `ecr_keep_images`,
`task_egress_cidrs` (see below).
All of them are documented in `variables.tf`.

## Hardening and supply chain

**Containers.** The task definition runs each container as a fixed non-root user, with a read-only root
filesystem and its Linux capabilities dropped:

| Container | User | Writable | Capabilities kept |
| --- | --- | --- | --- |
| `init` (writes the configuration, exits) | root | `/cfg` (and chowns it) | `CHOWN` only |
| `stepca` | 1000 (`step`) | nothing (`/cfg` is mounted read-only) | `NET_BIND_SERVICE` |
| `webhook` | 65532 (`nonroot`) | nothing (`/cfg` read-only; state is in DynamoDB) | none |
| `nginx` | 101 (`nginx`) | `/tmp` (a volume init has handed to it) | none |

`init` writes the files under `umask 077` and then gives each to the one container that reads it: `ca.json`
(which holds the SCEP decrypter key) and the certificates to step-ca, the webhook's TLS key and the device list
to the webhook, so neither can read the other's. Two things did not work as first written, and are the reason
for the table: step-ca's binary in the upstream image carries a file capability (`NET_BIND_SERVICE`), and a
process whose bounding set lacks it cannot start at all (`exec ... operation not permitted`), so step-ca keeps
that one although it listens on port 9000; and nginx's stock image needs root for its pid file, its cache
directories and port 80, so `images/nginx` is rebuilt to run unprivileged on 8080 with everything under `/tmp`.
Fargate cannot add a capability back (only `SYS_PTRACE`), so a container that keeps one lists the other
thirteen of Docker's default set in `drop`. Not set: `noNewPrivileges` (ECS has no field for it on Fargate).

**Images.** `push-images.sh` copies step-ca by digest (the digest of `smallstep/step-ca:0.30.2`, checked with
cosign) and pushes nginx and the webhook under tags derived from their content. The ECR repository's tags are
**immutable** (`ecr_tag_mutability`), and the task definition names images by `repository@sha256:digest`, from
`images.auto.tfvars`, so a re-push or a retag cannot change what a restarted task runs. The base images in
`../images/*/Dockerfile` are pinned by digest; `../images/pin-base-images.sh` refreshes them and
`../images/README.md` says how each pin was checked. ECR scans on push and keeps the newest
`ecr_keep_images` (10) images of each component.

*Upgrading a deployment from the earlier flow* (mutable tags `stepca`, `nginx`, `webhook`): run
`scripts/push-images.sh` **before** the next `terraform apply`. The apply makes the repository immutable, which
leaves the old tags in place but stops anything re-pushing them, and the service refuses to plan without the image
digests (a precondition says so). Or set `ecr_tag_mutability = "MUTABLE"` to keep the old behaviour; the script
still writes the digests, which the task then uses. The same apply turns point-in-time recovery on.

**The tools image** (`../images/tools`, used by `scripts/pki.sh`) runs on your machine with your AWS
credentials in its environment. It is built from a digest-pinned base, installs the Smallstep CLI and
`step-kms-plugin` from release archives checked against SHA-256 values written in the Dockerfile (the CLI's
`checksums.txt` is signed with sigstore and the values were verified; the plugin's release publishes no
signature), and runs as your own uid. What remains: the plugin's hash is only as trustworthy as GitHub's release
assets were when it was recorded; the Debian packages it installs are whatever `bookworm` holds on the build
day; and anything running on your machine with your credentials can already use them. Run the ceremony on a
machine you trust, with short-lived credentials (SSO or an assumed role) rather than a long-lived key.

**Task egress.** The task's security group allows TCP 443 outbound to anywhere (`task_egress_cidrs`). It cannot
be narrower than that cheaply: the task reaches KMS, Secrets Manager, Parameter Store, ECR, CloudWatch Logs and
DynamoDB at their public addresses (it has no NAT gateway or VPC endpoints), AWS publishes no range for most of
them, and each interface endpoint costs about $7 a month. Inbound is still only the load balancer on 8080. If
you add endpoints, set `task_egress_cidrs` to your VPC's range.

**nginx logs.** Its access log has the method, path, status, size, `X-Forwarded-For` and time, and no query
string: a GET `PKIOperation` carries the whole encrypted request, challenge included, in `?message=`. nginx's
error log still names the full request line when it cannot reach step-ca, and has no setting to shorten it;
`scepclient` sends that request as a POST, so its URL holds nothing. Treat the log group as sensitive anyway
(`log_retention_days`, and who can read it).

## After the ceremony: who can still sign

The root and intermediate keys use the **default KMS key policy**, which hands control of the key to the account's
IAM policies. In practice any identity in the account whose IAM policy allows `kms:Sign` on the key (an
administrator, `kms:*`, an overly broad role) can sign with it, not only the task role. For the intermediate that
means a certificate for any name under your root, and the task role's narrow policy is the intended path, not the
only one. This root has no `ceremony_members` list: the ceremony runs under your own credentials, so there is
nothing to remove afterwards except what you granted yourself outside Terraform.

After `scripts/pki.sh init` has signed the intermediate:

- set `root_key_enabled = false` and apply (the README's step 2). A disabled key cannot sign, but anyone with
  `kms:EnableKey` can enable it again;
- keep `kms:Sign` and `kms:*` on these two key ARNs out of broad roles, and alert on CloudTrail `Sign` events whose
  principal is not the task role (the table above has the CloudTrail pointer);
- the keys have **no `prevent_destroy`**: Terraform cannot make that optional, and it would break the
  `terraform destroy` teardown below. A destroy schedules deletion after `kms_deletion_window_days` (30 by
  default), and `aws kms cancel-key-deletion` undoes it in that time. For a deployment you keep, turn on
  `alb_deletion_protection` and `state_deletion_protection`, and use an SCP or a permissions boundary to stop
  `kms:ScheduleKeyDeletion` on these keys.

## Optional: Envoy SPIFFE gateway for AI agents

You can put an Envoy enforcement point for SPIFFE-identified AI agents in front of
this deployment's trust fabric, without changing anything here. It is a
**separate, standalone deployment** ([`../gateway-aws`](../gateway-aws)), not part
of this root: a Fargate task behind a **network load balancer** (TCP passthrough,
so Envoy - not an ALB - terminates the agent mTLS and verifies the SVID). Prove
the behaviour free and locally first with
[`../examples/envoy-spiffe-gateway`](../examples/envoy-spiffe-gateway).

To feed the standalone gateway from this deployment, mint it a server cert off
this step-ca's intermediate (written to `/dtw/<name>/gateway-crt` and
`/gateway-key`):

```bash
scripts/pki.sh gateway-cert   # --trust-domain to match the gateway's trust_domain
```

Then deploy `../gateway-aws` with `pki_name` set to this deployment's `name`; it
reads the trust from this deployment's SSM parameters. This deployment is
untouched whether or not you run the gateway.

## Teardown

```bash
terraform destroy
```

KMS keys are scheduled for deletion after `kms_deletion_window_days` and are not billed
while pending. Two things are not managed by Terraform and must be removed by hand
(`terraform output pki_ssm_prefix` gives the prefix, `pki.auto.tfvars` the certificate):

```bash
aws ssm delete-parameters --names $(aws ssm get-parameters-by-path --path /dtw/<name> \
    --query 'Parameters[].Name' --output text)
# if your deployer may not call ssm:GetParametersByPath, name the six that pki.sh wrote:
aws ssm delete-parameters --names /dtw/<name>/root-crt /dtw/<name>/intermediate-crt /dtw/<name>/decrypter-crt \
    /dtw/<name>/decrypter-key /dtw/<name>/webhook-chain /dtw/<name>/webhook-key
aws acm delete-certificate --certificate-arn <alb_certificate_arn from pki.auto.tfvars>
```

(`aws acm list-certificates` hides RSA-3072 certificates unless you add
`--includes keyTypes=RSA_3072`.) Then delete the generated local files: `pki-out/`,
`pki.auto.tfvars`, `images.auto.tfvars` and your `devices.csv`.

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
and 500 for a provisioner name that does not exist. On AWS (2026-12-01, a second full run
from this README alone) the target became healthy through this check and enrollment worked.

Second live run (2026-12-01, `us-east-1`), with the less usual settings, then destroyed (25 resources):

- **ARM64** (`cpu_architecture = "ARM64"`, `scripts/push-images.sh --platform linux/arm64`): both
  tasks ran on arm64 and enrollment, replay and unknown-host refusal, renewal and the ledger all
  behaved as on x86. The first attempt failed with `exec format error` because the script pushed an
  amd64 step-ca image (a tag cached for one platform survived a pull for another); the script now copies
  the registry's whole multi-platform image instead, and that fixed it. The task size was not re-measured.
- **Two tasks** (`desired_count = 2`): both healthy behind the load balancer. One task was stopped
  while a request ran every second for two minutes: 120 of 120 answered 200 and the service returned to two.
- **`root_mode = "external"`**: with an offline root made locally, `pki.sh init` printed the CSR, the CSR was
  signed with the documented profile (CA, pathlen 0, certSign and crlSign), and `pki.sh init --root-crt
  --intermediate-crt` finished the ceremony. The chain verified and enrollment worked. No root key exists in KMS.
- **Load balancer certificate rotation**: swapping in a freshly imported certificate (clear `pki.auto.tfvars`,
  `pki.sh alb-cert`, `terraform apply`) changed the served certificate in under 20 seconds with no failed request.
  The documented **in-place re-import was refused** for a deployer whose policy allows `acm:ImportCertificate`
  only with a `project` request tag (a re-import of an existing certificate carries no tags): that policy needs
  an extra statement allowing `acm:ImportCertificate` on certificates tagged `project=dtw`. With such a
  policy, use the swap above, or add the statement.

Not yet proven: the in-place re-import under a policy that allows it, a public ACM certificate in place
of the imported one, and enrollment at fleet volume.

Bugs the live run found, now fixed and worth knowing about if you adapt this: a PEM
stored in Parameter Store keeps its trailing newline and step-ca rejects a blank line
after the END marker (the init script now normalizes every value); the webhook needs
`dynamodb:Scan` as well as the item actions (it pages with a Scan, which a search for
the call name misses).

Hardening added after those runs (2026-12-02), **tested locally, not on AWS**: the real images, the init script
taken from `ecs.tf` and its capability lists, run the way the task does (one network namespace, a shared volume,
read-only root filesystems, the same users and capabilities), with a test CA whose intermediate key is a file
instead of KMS and a SQLite store instead of DynamoDB. step-ca, the webhook and nginx each ran as their
non-root user, a device enrolled through nginx, and the webhook's ledger recorded it. Not run: Fargate (its
handling of `readonlyRootFilesystem`, of `drop` lists without `ALL`, and of ownership on the empty `cfg` and
`tmp` volumes), real KMS and DynamoDB calls from the non-root containers, the immutable-tag push against ECR
(the script was run against a local registry), and `terraform apply` of any of it. The first deploy of this
version is the test of those.

### Third and fourth live runs (2026-12-03): this README followed step by step, in the default file mode and with the device list in the table

Two deployments from an empty directory (`name = "dtw-pr5c"`: defaults; `name = "dtw-pr5d"`: `devices_source = "store"`,
`device_cache = "30s"`, `ledger_retention_days = 60`), each destroyed and audited afterwards. This was the first deploy of the
hardened containers and the immutable-tag push on AWS: Fargate accepted the read-only root filesystems, the capability lists and
the non-root users, and the real KMS and DynamoDB calls worked from them. The steps that failed or needed a change are the
first four rows.

| What | Result |
| --- | --- |
| The init script on a Windows checkout | with `core.autocrlf=true` every file is checked out with CRLF line endings, and the init container stopped with `set: -: invalid option` (the task never started, the load balancer answered 503 for 3 minutes). The repository now has a `.gitattributes` that keeps `*.sh`, `*.tf` and Dockerfiles at LF; with an existing checkout, convert the files and apply again |
| `scripts/pki.sh alb-cert` | ACM refused the certificate ("valid in the future") when the workstation's clock ran a few seconds ahead of AWS's; the script now starts the certificate five minutes in the past |
| `terraform plan` after the apply | was not empty: ECS returns `add: []`, `hostPort`, `systemControls`, `volumesFrom` and `portMappings` that the task definition left unset, so every plan wanted a new task definition and every apply would have replaced the running task. They are named in `ecs.tf` now, and the plan after an apply is empty (checked against the live deployment) |
| Teardown | `ssm get-parameters-by-path` is refused to a deployer without `ssm:GetParametersByPath`, so the six names are listed too |
| Foundation apply (22 or 21 resources, the load balancer included) | 2 minutes 35 seconds and 2 minutes 20 seconds; the service apply (5 or 4 resources) 4 seconds |
| The target healthy | 48 s and 43 s after the service apply returned; a changed `devices.csv` took effect for a renewal 50 s after the apply returned (the old task kept serving until then) |
| Enrollment, each device with its own phrase, 12-way | 60 of 60 on the first try in both runs (p50 0.94 s and 1.16 s, 11 and 9 a second at 0.25 vCPU); renewals 60 of 60 |
| Replay, an unlisted host, a renewal with another key, 12 clients racing for one phrase | refused, refused, refused, exactly 1 succeeded (both runs) |
| Table list with `device_cache = "30s"` | a removed device renewed for 26 s more and was refused from 32 s |
| TTL (with retention) | `ENABLED` on `ttl`; a use record carried `ttl` = used time + 60 days; 191 of 584 items carried it. Without retention the specification is `DISABLED` |
| The task role | still holds `dynamodb:Scan`, `UpdateItem` and `DeleteItem`, which the Lambda variant dropped after finding the running code never uses them (see its README) |
| CloudTrail against the ledger | `kms:Sign` events by the task role: 142 for 140 ledger rows plus the 2 tasks that started (a first task died before step-ca ran), and 130 for 129 rows plus 1 task |
| The public URL | `/healthz` 404 (not forwarded), every other path 404, methods 403 or 405, bodies over 1 MiB 413, a 9,000-character URL 414; plain HTTP on port 80 times out; without the root trusted the TLS handshake fails |
| The logs | 1,377 and 1,225 CloudWatch events: no phrase, challenge, serial number, private key or Authorization header |
| The PR's claim that the defaults are unchanged | the plan for the same `terraform.tfvars` from the code before and after the change (27 resources to add, 29 resource changes in all) is identical in every attribute, including the task definition and every output |
