# aws-lite: low-cost device-trust PKI on AWS, now one Lambda container behind a function URL

A SCEP certificate authority for device trust that costs roughly **$3 a month** (modelled; see "Cost") instead of the roughly
$800 a month of two AWS Private CA subordinate CAs, plus about $0.75 per certificate. It replaces the earlier Fargate design of
this name (an always-on task, a load balancer and public addresses, $35 to $45 a month): the same KMS-held intermediate and the
same webhook, run as one Lambda function behind a **function URL**. (This directory is `aws-lambda/` only while the Fargate
`aws-lite/` still exists; when that is removed it is renamed to `aws-lite/`.) Nothing is billed
while it is idle, there is no load balancer, and the HTTPS address carries an Amazon-issued, publicly trusted certificate, so
there is no certificate for you to rotate and devices need no extra trust to call it. It gives up a managed CA's revocation
endpoints and telemetry for short-lived certificates, an issuance ledger and CloudTrail.

> **Status: tested locally under the Lambda Runtime Interface Emulator, and applied, tested and destroyed on a real
> account (2026-12-02, and twice more on 2026-12-03 following this README step by step), with `terraform destroy` and an audit
> afterwards.** See "Live results" and "What is and is not verified".

## What it builds

```
 device ──HTTPS──▶ Lambda function URL (https://<id>.lambda-url.<region>.on.aws, Amazon certificate)
                    └─ one function, one container image (arm64 by default, 512 MB)
                         ├─ Lambda Web Adapter  turns each request into an HTTP call to nginx; the environment is not
                         │                      ready until nginx answers /healthz, which asks step-ca for SCEP capabilities
                         ├─ nginx     only /scep/* gets through; everything else is a 404
                         ├─ step-ca   signs with the KMS intermediate, no database
                         └─ webhook   per-device challenges, single-use phrases, ledger ──▶ DynamoDB
 KMS: root key (optional) and intermediate key, both non-exportable
 Parameter Store: certificates and the two software keys (never in Terraform state)
 Device allowlist: the DynamoDB table (default, devices_source = "store") or a Secrets Manager secret (devices_source = "file", see below)
```

- **Intermediate key**: a non-exportable KMS key. step-ca never holds it; the function's execution role can call `kms:Sign` on it
  and nothing else. It has **no permission on the root key**, so a compromised function can sign device certificates but cannot
  create a new intermediate.
- **Root key** (`root_mode = "kms"`): a second KMS key, used once by you to sign the intermediate, then disabled
  (`root_key_enabled = false`). Or `root_mode = "external"`: you keep the root offline or in a managed CA and sign the
  intermediate's CSR yourself. Both work as in aws-lite, with the same `scripts/pki.sh`.
- **Configuration at start-up**: Lambda gives a function a writable `/tmp` and 4 KB of environment variables, so the image runs
  `dtw bootstrap` first. It reads the certificates and the two software keys from Parameter Store and, with `devices_source = "file"`,
  the device list from Secrets Manager (in the default store mode it reads no secret and writes no `devices.csv`), puts the
  SCEP decrypter into step-ca's `ca.json`, and writes everything to `/tmp/cfg` with mode 0600. Only `ca.json` without the
  secrets (about 1.4 KB) is an environment variable; with every optional setting on, all the variables together are about
  1.7 KB of Lambda's 4 KB (Terraform checks the total).
- **State** is one on-demand DynamoDB table behind the webhook's `Store` interface, as in aws-lite. Execution environments come
  and go; the single-use phrases and the pins live in the table.
- **Public**, because devices have no AWS identity: the function URL's auth type is `NONE`. Only `/scep/*` answers; nginx
  returns 404 for everything else. `/healthz` also answers (it only repeats the public GetCACaps).

## Cost (estimates)

| Item | Per month |
| --- | --- |
| KMS: two keys ($1 each; one if `root_mode = "external"`) | $2.00 |
| Secrets Manager (none with the default `devices_source = "store"`; the device list with `"file"`), Parameter Store advanced parameters (6 x $0.05), image storage, other | about $0.45 ($0.85 with the list in a secret) |
| Lambda (requests, GB-seconds including billed start-up) | $0.00 up to 100,000 certificates a month: inside the always-free 1 million requests and 400,000 GB-seconds |
| KMS signing ($0.15 per 10,000 requests, one per certificate plus a few per new environment) | $0.19 at 10,000 certificates, $1.54 at 100,000 |
| DynamoDB on demand, CloudWatch Logs (about 2 KB per request) | cents |

About **$3 a month at 10,000 certificates**, and about the same at 100. Compare two Private CA subordinates at $800 plus
per-certificate fees, or aws-lite at $35 to $45. Even with no Lambda free tier at all, compute at 10,000 certificates is about
$0.08: what makes this cheap is that nothing runs, or bills, while idle. These are list-price estimates built from a model; the
live test measured about 0.09 GB-seconds per certificate (the model assumed 0.175).

## Deploy

You need Terraform 1.5+, the AWS CLI, Docker, and credentials that can create the resources in this root. A guardrailed deployer
should pass its permissions boundary (`permissions_boundary_arn`); the execution role is created with it, and the function logs
to `/dtw/<name>` (a log group this root creates), not Lambda's default `/aws/lambda/...` group.

```bash
cd aws-lambda
cp terraform.tfvars.example terraform.tfvars      # edit

# 1. Foundation: keys, table, repository, role (no function yet)
terraform init
terraform apply

# 2. PKI ceremony: root and intermediate in KMS, then the leaves the function needs
export AWS_PROFILE=<your profile>                 # pki.sh reads credentials from the environment, not from tfvars
scripts/pki.sh init
#    Distribute pki-out/root.crt to devices through your MDM (the install scripts do this).
#    Then set root_key_enabled = false in terraform.tfvars and apply.

# 3. The image: builds it (arm64 by default), pushes it to ECR under a tag derived from its content,
#    and writes images.auto.tfvars with the image digest
scripts/push-image.sh

# 4. The function. The device list lives in the DynamoDB table (devices_source = "store", the default: no secret, no
#    limit on the number, no redeploy to change it), so all terraform.tfvars needs is:
#    service_enabled = true
terraform apply
terraform output enroll_url

# 5. Load the devices (hostname,serial per line in devices.csv); nothing can enroll until you do.
#    This uses the dtw helper defined in the next section.
dtw devices import devices.csv -dry-run && dtw devices import devices.csv
```

**Recommended: the device list in the table (the default).** To keep the list in a file in a Secrets Manager secret instead
(about 1,000 to 2,850 devices, changed with `terraform apply`), set `devices_source = "file"` and `devices_file = "devices.csv"` in
step 4 and skip step 5; see "Where the device list lives". `devices_source` is a new variable in this root and defaults to
`"store"`; there are no earlier deployments to migrate.

Point the SCEP profile at `enroll_url`, with the provisioner names as in `variables.tf`. Keep your real `devices.csv` out of
version control (this directory's `.gitignore` excludes it). The function URL has an Amazon certificate, so the install scripts
need nothing extra to call it. They still install the root so that the certificates this CA issues are trusted.

**The first request after a deployment is slow** (measured 1 s to 8.5 s of start-up, and once 14.6 s because the initialisation passed the 10 s limit) because Lambda fetches the image's
files from storage the first time any environment runs them. That is close to Lambda's 10-second limit on initialisation; if it
is exceeded, Lambda retries the initialisation when the first request arrives, with the function's own timeout, so the request
is slow, not lost. After `terraform apply` or `push-image.sh`, make one request to warm the image. Every later new environment
initialised in 0.3 to 0.7 s, and the first request to one took 0.8 to 1.5 s from outside, so provisioned concurrency is not needed
(see "Live results").

### Load the devices, create a phrase and try an enrollment

The `dtw` admin commands are in the same image. They reach DynamoDB with your own AWS credentials:

```bash
IMG=$(terraform output -raw admin_image)           # an arm64 image: on an x86 machine build with --platform linux/amd64 (see below)
eval "$(aws configure export-credentials --format env)"
dtw() { docker run --rm -i -w /w -v "$PWD:/w" -e AWS_ACCESS_KEY_ID -e AWS_SECRET_ACCESS_KEY -e AWS_SESSION_TOKEN -e AWS_REGION=us-east-1 \
        -e DTW_DB="$(terraform output -raw webhook_db)" --entrypoint dtw "$IMG" "$@"; }

dtw devices import devices.csv                                 # step 5 above: your hostname,serial list (add -dry-run first to check it)
dtw devices count
PHRASE=$(dtw phrase new -wordlist words.txt -expires-in 72h)   # words.txt: one word per line, at least 256 words; prints only the phrase
echo "$PHRASE" | dtw challenge -phrase-file - <SERIAL>          # the challenge a device would send
dtw issued list                                                # every certificate step-ca issued
```

(Under Git Bash on Windows, set `MSYS_NO_PATHCONV=1` first, or Git Bash rewrites paths such as `/dtw/...` and `/w/...` in the commands.)

To test without a managed device, use the same client the install scripts download,
[`scepclient` from micromdm/scep](https://github.com/micromdm/scep/releases), pointed at `enroll_url` with `-cn <hostname>` and
`-challenge <the challenge>`. A second use of the same phrase, and a host that is not in the device list, are both refused. The
`dtw` binary in the arm64 image does not run on an x86 machine; run `scripts/push-image.sh --platform linux/amd64` (and set
`architecture = "x86_64"`, which the script writes) if your workstation is x86 and you want to run the admin commands from that
image, or build the webhook image on your machine and use it for the commands (tested on x86; its entrypoint is `dtw`
itself, so drop `--entrypoint dtw` from the function above):

```bash
docker build -f ../images/webhook/Dockerfile -t dtw-admin ../webhook
IMG=dtw-admin
```

## Operating it

| Task | How |
| --- | --- |
| Add or remove a device (`devices_source = "store"`, the default) | `dtw devices add HOST SERIAL`, `dtw devices remove HOST`, or `dtw devices import devices.csv` (add `-prune` to remove devices missing from the file). It takes effect on the next request, with no deploy, except for up to `device_cache` in an environment that has the device cached |
| Add or remove a device (`devices_source = "file"`) | edit `devices.csv` and `terraform apply`. The environment variable `DTW_DEVICES_SHA` changes with the file, so new environments start and read the new list; existing ones are replaced by Lambda as they idle out. Removing a device stops its renewals as soon as an environment with the new list serves the request |
| New image (webhook, nginx, step-ca) | `scripts/push-image.sh`, then `terraform apply` |
| SCEP decrypter and webhook certificates | expire after 1 year. `scripts/pki.sh renew-leaves`, then set `roll` to a new value in `terraform.tfvars` and apply, so new environments read them |
| Intermediate | valid 3 years. Re-enable the root key, sign a new one, disable it again; or sign externally |
| Who signed what | CloudTrail has one `kms:Sign` event per issuance naming the function's role session and the key. Each new environment also signs once when step-ca starts, so there are slightly more events than ledger rows. `dtw issued list` is the ledger |
| Cap the load | `reserved_concurrency` limits concurrent environments (and so datastore load and signing calls). A new account's limit can be too low to reserve any |

## What you give up, and how it is covered

The same as aws-lite: no OCSP or CRL (certificates last 30 days by default; a host removed from the allowlist cannot renew; the
optional `/validate` endpoint is not exposed), no CA console (the ledger and CloudTrail instead). What is specific to Lambda:

- **No custom domain.** A function URL cannot carry your own domain. If you need one, put CloudFront in front, which is a
  different design.
- **Environments come and go.** Each runs step-ca and the webhook; nothing is kept in them, so state must be in DynamoDB, and is.
  Many environments can serve at once (the single-use rule is enforced by DynamoDB, not by any one of them).
- **A bad configuration fails loudly, not silently.** If step-ca starts with no SCEP provisioners (for example a corrupt
  decrypter certificate), the environment never becomes ready, and requests fail (a 502 or a timeout) instead of being answered
  wrongly. Lambda has no revision rollback for `$LATEST`: fix the configuration and apply again.
- **A 6 MB request and response limit**, and a 4 KB limit on all environment variables. SCEP messages are a few kilobytes.
- **Public access.** `NONE` auth needs a resource policy that allows everyone to invoke the URL. An organisation policy or
  Lambda's block-public-access setting can forbid it, as `allUsers` can on Cloud Run.
- **The webhook is protected by the network, not by a signature**, as in the other lite deployments: step-ca's static
  configuration cannot hold a webhook signing secret, and the webhook listens on loopback inside the environment.

## What is and is not verified

Local, under the Lambda Runtime Interface Emulator with a real `scepclient` (micromdm), a throwaway CA with file keys and DynamoDB
Local (the device list in the table as well as in the default file mode): GetCACaps and GetCACert; enrollment as POST and as GET `?message=`; a replayed phrase and an unlisted host refused;
renewal with the same key; content types and binary bodies byte-identical through the function URL translation (107 of 107
cases); 12 clients racing for one phrase across three environments (exactly one succeeds); 59 enrollments and 295 renewals
at 12-way parallelism; a corrupt decrypter never becoming ready; a crashed child process; freezes of 45, 200 and 400 seconds.
Both architectures build (arm64 on an x86 host, with nothing arm64 executed during the build); only amd64 was run locally.

Live (2026-12-02, then `terraform destroy` and an audit): see "Live results".

The second live test ("Second live test" below) added the device list in the table, ledger expiry (DynamoDB TTL), 5,000 devices
enrolled and 4,000 renewed at 12-way parallelism, 100,000 extra ledger and use rows, the corrupt-configuration case, and
the checks against the public URL.

Not verified: a custom domain, a Lambda block-public-access setting that forbids `NONE`, calls made as the execution role against
the root key, actual TTL deletions (DynamoDB deletes within about 48 hours; the test ran for less than an hour), more than 5,000
devices or 10 concurrent environments, and an organisation policy that forbids a public function URL.

## Live results

One deployment in a real account (us-east-1, arm64, 512 MB, reserved concurrency 10), exercised with a real `scepclient` from the
internet, then destroyed.

| Check | Result |
| --- | --- |
| Public HTTPS address | Amazon-issued certificate; a stock client verifies it with no extra trust |
| First request after the deployment | 8.9 s, of which 8.5 s was initialisation (the image was fetched for the first time) |
| New environments after that | initialisation 0.3 to 0.7 s (8 cold starts during the load test, 318 to 570 ms; 2 forced ones 482 and 714 ms); the first request to a fresh one took 0.8 to 1.5 s from outside |
| Warm request from outside | about 130 ms for GetCACaps; 4 to 8 ms inside the function |
| PKIOperation inside the function (577 requests, real KMS signing and DynamoDB) | p50 43 ms, p95 80 ms, p99 136 ms, max 520 ms |
| Enrollment and renewal, 12-way parallel | 59 of 59 devices enrolled (56 first try, 3 after one retry), then 504 of 504 renewals with the same key and no phrase |
| Single use | 12 clients with different keys racing for one phrase: exactly 1 succeeded, 10 refused, 1 hit a client error |
| Environments used | 9 for the load, 5 of them serving nearly all of it; the reserved concurrency of 10 was never reached |
| Memory | peak 120 MB of 512 MB |
| After 5 and 30 idle minutes | first request 0.21 s and 0.92 s (GetCACaps), then renewals succeeded; every invocation was reported warm |
| CloudTrail against the ledger | 568 ledger rows; 565 had a `kms:Sign` event by the function's role within 1 s (the other 3 were the newest rows, not yet in CloudTrail); 14 further function-role events are step-ca's own signature when each new environment starts |
| Usage | 1,733 invocations, about 34 s of billed duration, about 17 GB-seconds: half the 0.175 GB-seconds per certificate the cost model assumed |

The HTTP 500 responses (4 of 71 enrollments) were `scepclient` quirks, rejected by step-ca before the webhook ran, so no phrase
was used and a retry works: three were "signing time is outside of certificate validity" (the client's throwaway certificate
starts a second after its signature), one was an unescaped `+` in a GET `message=`. The install scripts already retry three times.

### Second live test (2026-12-02): the device list in the table, 5,000 devices, ledger expiry

A new deployment (us-east-1, arm64, 512 MB, reserved concurrency 10, `devices_source = "store"`, `ledger_retention_days = 60`), then
destroyed. The function's role had `dynamodb:GetItem`, `PutItem`, `Query` and `DescribeTable` on the table and nothing else on it
(no `Scan`, `UpdateItem` or `DeleteItem`), no Secrets Manager permission, and no secret existed. Every enrollment, replay, renewal
and device lookup of the test worked with that policy.

| Check | Result |
| --- | --- |
| Loading the list | `dtw devices import` of 5,000 devices: 20.6 s from a laptop. A lookup is one `GetItem`: 29 ms median from the laptop |
| Enrollment, every certificate with a new phrase, 12-way parallel | 4,990 devices, each with its own phrase (5,000 phrases valid at the end): 98.4 percent on the first try, all of them within four tries; 24 enrollments a second at best, 19.5 a second over the biggest batch |
| Why the others failed | the client's own signing-time quirk (about 0.6 percent), and HTTP 429 from the reserved concurrency of 10 under 12 clients (see the limitations) |
| PKIOperation inside the function (step-ca's request time, real KMS signing and DynamoDB) | p50 80 ms and p99 138 ms with 500 phrases valid; p50 98 ms with 1,000 (and 100,000 other rows added); p50 242 ms, p95 280 ms, p99 306 ms with 1,000 to 5,000 |
| Renewals, 12-way | 3,996 of 4,000 first try (two were HTTP 429 from the concurrency cap, two were devices whose enrollment was still being retried); 42 a second; step-ca's request time p50 55 ms, p95 76 ms, p99 91 ms; a whole `scepclient` run p50 292 ms |
| The enrollment check against 100,000 other rows | 50,000 ledger rows and 50,000 use records added in 2 minutes 15 seconds. The check reads the phrase partition only, so they cost it nothing: 4,995 valid phrases took a median 193 ms to read from the laptop, while the admin listing `phrase list`, which scans the table to count uses, took 2.96 s over the table's roughly 130,000 items |
| TTL | the table's TTL specification `ENABLED` on `ttl`; a ledger row and a use record carried `ttl` = recorded time + 60 days (epoch seconds, after the certificate's end plus 7 days); a pin, a device and a phrase carried none. No deletions are expected inside 48 hours, and none were looked for |
| Removal | `dtw devices remove`: the next renewal was refused at once. With `device_cache = "30s"` the device kept renewing for at least 18 seconds after removal and was refused by 25 seconds (the cache entry had been made a few seconds before the removal) and from then on |
| Single use | 12 clients with different keys racing for one phrase: exactly 1 succeeded, 11 refused |
| CloudTrail against the ledger | 9,007 ledger rows written by the function; 9,017 `kms:Sign` events by its role; the 10 extra are the one signature step-ca makes when each of the 10 environments starts. 6 more were the operator's own (the ceremony) |
| Usage | 27,260 invocations and 1,469 billed seconds (734 GB-seconds) for about 9,000 certificates, memory peak 158 MB of 512 MB; 10 environments |
| First start after a deployment | four deployments of the image: initialisation 2.95 s (first request 3.6 s), 0.99 s, 0.83 s and, once, the 10 second limit (Status: timeout), after which Lambda initialised again inside the first invocation and that request took 14.6 s. Later new environments initialised in 0.39 to 0.86 s |
| A corrupt decrypter certificate | step-ca logs `failed to initialize SCEP provisioner ... x509: malformed extension` for both provisioners and starts without them; `/healthz` fails, so the adapter never reports ready and the initialisation times out at 10 s; Lambda retries it inside the first invocation, which times out at the function timeout (30 s); every request then fails with HTTP 502 after 30 to 40 s and is billed for the whole 30 s. Nothing was answered wrongly. Restoring the parameter and changing `roll` recovered at once |
| The public URL | every path except `/scep/<provisioner>` and `/healthz` returned 404; `OPTIONS`, `PUT`, `DELETE` and `PATCH` 403, `TRACE` 405; a body over 1 MiB 413 (5 MiB and 7 MiB too); a URL of 9,000 characters 414; no step-ca endpoint other than SCEP was reachable, including with `..` and encoded dots |
| The logs | 154,677 CloudWatch events: none contained a phrase, a challenge, a device serial number, a private key or an Authorization header. Hostnames appear (the webhook's decision lines). Every request's query string appears in step-ca's own request line, which for a GET `PKIOperation` includes the whole encrypted message (see the limitations) |

### Third live test (2026-12-03): this README followed step by step, twice

Two more deployments from an empty directory, each followed by `terraform destroy` and an audit (nothing left but KMS keys pending
deletion): file mode (the default at the time: 60 devices in the secret, `name = "dtw-pr5a"`), and `devices_source = "store"` with
`device_cache = "30s"` and `ledger_retention_days = 60` (100 devices imported; `name = "dtw-pr5b"`).

| Check | Result |
| --- | --- |
| Foundation, ceremony, image, function | 3 applies and `pki.sh init` 22 s; `push-image.sh` (arm64 built on an x86 host) 35 s; the function was answering 1.2 to 1.7 s after the last apply |
| Enrollment, each device with its own phrase, 12-way parallel | 60 of 60 on the first try in both installs (about 15 a second); renewals 60 of 60 (24 a second) |
| Replay, an unlisted host, a renewal with another key, 12 clients racing for one phrase | refused, refused, refused, exactly 1 succeeded (both installs) |
| Removing a device | file mode: after `terraform apply` the next renewal was refused. Store mode with `device_cache = "30s"`: the removed device renewed for 25 s more and was refused from 31 s |
| An empty list in store mode | every request refused, with the log line "the device list in the datastore is empty" |
| TTL (store mode with retention) | the table's TTL specification `ENABLED` on `ttl`; a use record carried `ttl` = used time + 60 days exactly; 192 of 583 items carried it (ledger rows and use records, no phrase, pin or device). Without retention the specification is `DISABLED` |
| The role | file mode: `dynamodb:GetItem`, `PutItem`, `Query`, `DescribeTable`, `ssm:GetParameters`, `secretsmanager:GetSecretValue` on the one secret; store mode: the same without Secrets Manager. No AccessDenied in either log |
| CloudTrail against the ledger | `kms:Sign` events by the function's role: 139 for 125 ledger rows plus 14 environment starts, and 142 for 130 rows plus 12 starts: exact in both |
| The public URL | the same as in the second test (404 for every other path, 403 or 405 for other methods, 413 above 1 MiB, 414 for 9,000 characters); `/scep` itself answers a 301 to `/scep/` |
| The logs | 3,047 and 2,949 CloudWatch events: no phrase, challenge, serial number, private key or Authorization header (hostnames appear) |
| First environment | initialisation 0.4 to 0.5 s (1.3 s for the first); environments started 12 to 14 times for 125 to 130 certificates |

### After the default changed to the table (2026-12-03)

`devices_source` now defaults to `"store"`. One more deployment (`name = "dtw-pr5g"`) followed the Deploy section as written, with no `devices_file`
and no other device setting: no secret was created (`terraform state list` shows none), the function answered `GetCACaps` with an empty device list (`dtw devices count` 0)
until `dtw devices import devices.csv` (60 devices) loaded it. Then 60 of 60 enrollments on the first try (p50 0.53 s, p95 1.25 s), a replay,
an unlisted host and a different-key renewal refused, 12 racing clients gave 1 success, 58 of 58 renewals of devices that kept their key, a removed device's renewal
refused on its next request (no cache), and the public URL and the logs checked as before (no phrase, challenge, serial number, key or Authorization header in
3,755 events). Then `devices_source = "file"` with `devices_file`: `terraform plan` added the secret and its version and changed the role and the function (2 to add,
2 to change), a removed device was refused and a kept one renewed, the race and replay checks passed again. Setting `devices_file` without `devices_source = "file"`,
or `devices_source = "file"` without `devices_file`, fails at plan time with a message that says what to change. With the default back in place the plan for that
file-mode state destroys the secret and its version, drops the `GetSecretValue` statement, and replaces `DTW_DEVICES_SECRET` and `DTW_DEVICES_SHA` with
`DTW_DEVICES_FROM_STORE=true` (0 to add, 2 to change, 2 to destroy; not applied). Destroyed afterwards, nothing left but two KMS keys pending deletion.

### Limitations found

- **The first start after a deployment varies from 1 s to 15 s.** Initialisation took 8.5 s, 2.95 s, 0.99 s, 0.83 s and, once, hit the
  10 s limit, in which case Lambda initialises again inside the first request, which then took 14.6 s. It is the first request after
  `terraform apply` or `push-image.sh`, so make one yourself; later environments initialised in under 1 s.
- **A concurrency limit below the number of clients makes some enrollments fail twice over.** With `reserved_concurrency = 10`, 12
  parallel clients got HTTP 429 on 1.3 percent of requests. A 429 on `GetCACaps` makes `scepclient` fall back to a different cipher
  than the one step-ca uses, so it cannot decrypt the certificate it was issued (the server has already recorded the use and the
  pin; the retry carries the same key and succeeds). Leave `reserved_concurrency` unset (the default) unless you need the cap, and
  set it above the number of devices that may enroll at once.
- **The enrollment check reads every valid phrase.** Its cost is proportional to the number of phrases that are valid at that moment
  (80 ms at 500, 242 ms at 5,000), not to the ledger or the number of devices. Give each phrase a short life, or revoke it once
  its devices have enrolled, if you create one per device.
- **step-ca's own request log keeps the query string.** nginx's access log does not, but step-ca logs `path=` with the query, so a
  client that sends a GET `PKIOperation` has its whole encrypted message in CloudWatch. It is encrypted for the CA's decrypter
  certificate and the challenge is inside it; people who can read the log group can also read the decrypter key's parameter, so
  treat the two with the same access.
- **A bad configuration costs money while it lasts.** Every request to a function with a corrupt decrypter certificate runs for the
  full 30 s before failing (about 15 GB-seconds), and `reserved_concurrency` is what bounds it.
- **No custom domain**, and `NONE` auth needs a public resource policy (not blocked in the test account, but an organisation
  policy could forbid it).
- **State grows unless you expire it.** The ledger and the use records are kept forever by default; `ledger_retention_days` makes
  DynamoDB expire them (see above). The enrollment check no longer reads them either way.
- **step-ca logs about 1.8 KB per request** to CloudWatch.

### Provisioned concurrency: not needed

Provisioned concurrency keeps environments initialised. One 512 MB environment costs $0.0000041667 per GB-second, about **$5.40 a
month on x86** (about $4.30 on arm64 if the usual 20 percent lower Arm rate applies; the pricing page's example is x86), and the
Lambda free tier does not apply to a function that uses it. That would more than double this deployment's roughly $3 to avoid a
first-request delay of 0.8 to 1.5 s that SCEP clients, which retry and call rarely, do not notice. Not measured live; the figure is
from AWS's price list.

## Where the device list lives

By default (`devices_source = "store"`) the allowlist lives in the DynamoDB state table, with no limit on the number of devices and
no deploy to change it. The alternative, `devices_source = "file"` with `devices_file`, keeps it in a Secrets Manager secret
($0.40 a month plus $0.06 for its version) that each new execution environment reads when it starts: a secret holds 64 KB,
so that list is limited to about **1,000 to 2,850 devices** (typically about 1,500, depending on the length of the hostnames,
serial numbers and notes), and changing it starts new environments. The default:

```hcl
devices_source = "store"      # the default; leave devices_file empty
device_cache   = "30s"        # optional; a removed device stays allowed this long (at most 10m). Default: no cache
```

No secret is created, the function's role has **no Secrets Manager permission at all**, and the webhook starts with
`-devices-from-store`. The list starts empty, so load it before any device can enroll (from a laptop; `webhook_db` is the table):

```bash
export DTW_DB="$(terraform output -raw webhook_db)"
dtw devices import devices.csv -dry-run && dtw devices import devices.csv      # -prune also removes devices missing from the file
dtw devices count
```

A lookup is one consistent `GetItem` per request, whatever the number of devices (10,000 devices occupy about 3 MB, under a cent a
month; the first import costs about $0.05 in write units). The function's role already covers it: lookups are `GetItem` and the
list is written only by the administrator running `dtw`. A store the function cannot read refuses every request (it fails closed),
and an empty list refuses every request too, with a warning in the log at start.

**Moving from the file to the table** (only if you chose `"file"`): set `devices_source = "store"` (or remove the line), clear `devices_file`, run `terraform apply` (this deletes the
secret and starts new environments with the store setting), and load the list with `dtw devices import devices.csv`. The table exists
since the first apply and the import does not need the function, so import **first** to avoid a gap: until the list is loaded every
request is refused. **Moving back** is the reverse (`dtw devices export > devices.csv`, then `devices_source = "file"`).

**Removal and the cache.** Without `device_cache` a removed device is refused on its next request. With it, an execution environment
remembers a device for up to that long, so a removed device can still renew for up to `device_cache` in an environment that has it
cached (every environment is its own cache; the only ways to flush them are time passing or a new `roll`). A device that was not
found is never cached.

### Expiring the ledger (optional)

`ledger_retention_days = 90` turns on DynamoDB TTL (attribute `ttl`) on the state table and makes the webhook put an expiry on
each ledger row and enrollment use record. It must be at least `cert_lifetime` plus 7 days (Terraform checks it, for a `cert_lifetime`
in whole hours), because `/validate` needs the row of every certificate that has not expired. Deletes are free and typically happen
within 48 hours of the time. Pins, phrases and devices never expire. Rows written before it was turned on have no expiry:
`dtw prune -older-than 720h` removes what nothing needs any more (add `-dry-run` first). The enrollment check no longer reads the
use records or the ledger either way: it queries the phrase partition only, so its cost does not grow with the ledger.

## Migrating from the Fargate deployment

There is no in-place upgrade: this is a different set of resources. The CA's keys are KMS keys, so the cleanest path is a new
deployment next to the old one:

1. Deploy this root with a new `name` (for example `dtw-lite-fn`) and the same `root_mode`. With `root_mode = "kms"` the ceremony
   makes a new root and intermediate, so devices need the new `pki-out/root.crt`; with `root_mode = "external"` sign the new
   intermediate with your existing root and devices need nothing new.
2. Copy `devices.csv` over (or, with `devices_source = "store"`, `dtw devices export` it from the old table and `dtw devices import` it into the new one). The webhook state (phrases, pins, the ledger) is per deployment: devices enroll again against the new
   one (a new phrase each; delete-after-import devices do that every cycle anyway), or keep both running until the old
   certificates expire (30 days by default).
3. Point the MDM's SCEP profile at `terraform output enroll_url`. There is no load balancer and no ACM certificate to import.
4. Destroy the Fargate root (`terraform destroy`, its Parameter Store values and ECR images as that README says).

What changes in the names: `alb_*`, `desired_count`, `task_*`, `cpu_architecture`, `stepca_image`, `nginx_image` and
`webhook_image` do not exist here; `lambda_image`, `memory_mb`, `timeout_seconds`, `reserved_concurrency` and `architecture` do.
`scripts/push-images.sh` is `scripts/push-image.sh` (one image); `scripts/pki.sh` is the same minus `alb-cert`.

## Settings for the webhook

The webhook's own optional settings have variables of their own (`devices_source`, `device_cache`, `ledger_retention_days`); this root
sets `DTW_DEVICES_FROM_STORE`, `DTW_DEVICE_CACHE`, `DTW_LEDGER_RETENTION` and `DTW_CERT_LIFETIME` from them. Any other setting the
webhook reads from an environment variable goes through the `extra_environment` map (the root's own variables win if a name
appears in both). Environment variables are not for secrets (anyone who can read the function's configuration can read them), and
all of them share Lambda's 4 KB limit; a precondition checks the total (the root keeps it under 3,900 bytes).

## Teardown

```bash
terraform destroy
# Parameter Store values are written by pki.sh, not Terraform (the prefix is `terraform output pki_ssm_prefix`;
# /dtw/dtw-lambda here is for name = "dtw-lambda": use your own name):
aws ssm delete-parameters --region us-east-1 --names \
  /dtw/dtw-lambda/root-crt /dtw/dtw-lambda/intermediate-crt /dtw/dtw-lambda/decrypter-crt \
  /dtw/dtw-lambda/decrypter-key /dtw/dtw-lambda/webhook-chain /dtw/dtw-lambda/webhook-key
rm -rf pki-out images.auto.tfvars devices.csv
```

`terraform destroy` removes the function, its URL, the repository (with `force_delete`), the table, the device secret (only in file mode), the role and the
log group. The two KMS keys go into pending deletion for `kms_deletion_window_days` (7 to 30); AWS does not bill a key that is
pending deletion. A table with point-in-time recovery leaves a system backup for up to 35 days at no charge.

## Variables worth knowing

`name`, `devices_source`, `device_cache`, `ledger_retention_days`, `root_mode`, `root_key_enabled`, `architecture` (`arm64` or `x86_64`, written by `push-image.sh`), `memory_mb` (512 gives about
0.29 vCPU; 128 MB is too slow: cold start 1.5 to 2 s and 100 to 200 ms per warm request in local tests), `timeout_seconds`,
`reserved_concurrency`, `extra_environment`, `cert_lifetime`, `roll`, `service_enabled`, `devices_file`, `permissions_boundary_arn`,
`state_point_in_time_recovery`, `ecr_keep_images`. All of them are in `variables.tf` with descriptions.
