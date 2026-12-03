# Troubleshooting and Known Limitations

Problems seen while building and testing this stack, with the fix for each, and the limits that are
deliberate or not worth fixing. The main [Readme](Readme.md) has the deployment and enrollment steps;
[`gcp-lite`](gcp-lite/README.md), [`aws-lite`](aws-lite/README.md) and [`webhook`](webhook/README.md)
list their own verified and unverified items.

## Known Limitations

- **CA lifetimes are shorter than their variable comments claim.**
  `root_ca_lifetime` (`31536000s`) is commented "10 years" but is actually
  **1 year**; `intermediate_ca_lifetime` (`15768000s`) is commented "5
  years" but is actually **~6 months**. This wasn't fixed because `lifetime`
  is immutable on `google_privateca_certificate_authority` - correcting it
  would force-recreate both CAs (a full PKI reset). Decide deliberately
  whether to reset the hierarchy now or live with the shorter real
  lifetimes and plan a rotation.
- **The certificate_template module is provisioned but not consumed** by the
  actual SCEP issuance path - step-ca's cloudCAS RA config signs directly
  against the intermediate CA and doesn't reference a GCP CertificateTemplate
  per-request. It's harmless sitting there and can be wired in later if a
  per-request policy hook is confirmed to exist, but currently does nothing.
- **Install scripts are best-effort** - see [Certificate Enrollment](Readme.md#certificate-enrollment).
- **macOS keychain installation requires interactive authentication (password
  or Touch ID) - there is no fully unattended path.** Both trusting the root
  CA and importing the device certificate/key modify a keychain, and macOS
  requires interactive auth for that regardless of running as the correct
  user (not root) or passing any combination of `security` flags intended to
  suppress it. The only documented way around this is distributing the
  certificate via an MDM `.mobileconfig` profile - but enrolling a device
  into MDM management is itself an interactive, user-consented step, so it
  doesn't actually eliminate the requirement, just moves it earlier.
  `install-macos.sh` still automates everything else (download, SCEP
  enrollment, chain derivation); be at the keyboard to approve the
  prompt(s) when it runs.
- **Stale local state from before a full CA destroy/rebuild breaks the next
  run - clean it up first.** Both `install-macos.sh` and `install-windows.ps1`
  treat an existing private key/cert (`~/.device-trust/client.key` on macOS
  and the key file on Windows, both only with `RestrictPermissions`; a
  certificate in `Cert:\CurrentUser\My` on Windows) as "renew this," and `scepclient` reuses that key/cert to make the
  renewal request. That's correct for renewing against the *same* CA, but if
  the whole PKI hierarchy was destroyed and recreated in between (as when
  doing a `terraform destroy`/`apply` cycle for testing, not a normal
  production event), the old cert was issued by a root/intermediate CA that
  no longer exists - the new step-ca instance has no way to validate a
  "renewal" against a CA it's never heard of, and `scepclient` fails.
  This is expected given a full CA rebuild, not a script bug: before
  re-testing against rebuilt infrastructure, remove the old state first -
  delete `~/.device-trust/` on macOS (and remove the stale identity via
  `security delete-certificate`/Keychain Access if it was already imported),
  or delete `C:\Program Files\scepclient\certs` and any matching
  `Cert:\CurrentUser\My` entry on Windows - so the script performs a genuine
  first-time enrollment against the new hierarchy instead of attempting a
  renewal.

## Troubleshooting

### `terraform apply` fails with "Failed to retrieve project, pid: , err: project: required field is not set"

`project_id` (`variables.tf`) defaults to `null`, relying on the `google`
provider falling back to `gcloud`'s Application Default Credentials for the
active project. That fallback resolves fine for the provider's own
`ConfigureProvider` step and for resources being *refreshed* from existing
state, but was observed to fail specifically for **brand-new** resource
creation in some sessions - the exact trigger wasn't pinned down, but setting
`project_id` explicitly sidesteps it entirely. Create a `terraform.tfvars`
(already gitignored) with:

```hcl
project_id = "<your-project-id>"
```

### IAM / permission denied errors

- `roles/privateca.certificateRequester` and `roles/privateca.viewer` are
  granted on the **intermediate CA's pool** (not on the CA itself - Private
  CA has no per-CertificateAuthority IAM resource, and not on the root pool,
  which intentionally has no standing access).
- If you see `GetCertificateAuthority` permission errors from step-ca's own
  logs (`gcloud compute ssh step-ca --tunnel-through-iap --command="sudo
  docker logs step-ca"`), check that the `privateca.viewer` binding exists
  on the CA pool.

### SCEP enrollment failures

- Confirm the gateway backend is healthy:
  `gcloud compute backend-services get-health scep-gateway-backend --global`
- Check step-ca's own logs over SSH (above) - a 502 from the gateway means
  the backend health check is failing, not necessarily that step-ca itself
  is broken.
- Non-SCEP paths (e.g. `/`) are expected to return 403 from the gateway -
  that's the deny-by-default routing working as intended, not a bug.

### Windows: `CertUtil: -importPFX command FAILED: 0x80070056 (ERROR_INVALID_PASSWORD)` on the PFX import

PowerShell has a real quirk: an empty string (`""`) passed directly as an
argument to a native executable can get silently dropped rather than passed
through as a zero-length argument, shifting every argument after it over by
one position. With `certutil -importpfx -p "" My <pfx> "NoRoot,..."`, that
meant certutil actually received `-p My <pfx> ...` and tried to use the
literal word `My` (meant to be the store name) as the password -
`ERROR_INVALID_PASSWORD`. Fixed by giving the PFX a real (random, throwaway)
password via `step certificate p12 --password-file`, passed identically to
`certutil -importpfx -p`. The password has no security significance - the
PFX is shredded immediately after import either way - it only needs to be
non-empty so PowerShell doesn't drop it. If you still hit this, you're on
an older copy of `install-windows.ps1` - re-download it. `install-windows.bat`
never needed this fix - plain `cmd.exe` passes empty-string arguments to
native executables correctly; the bug is PowerShell-specific. (This is a
different situation from macOS, where an empty PKCS#12 password is
actually the *right* choice - see the "browser asks for 'the temporary
password'" entry below - because bash doesn't have this argument-dropping
behavior at all.)

### macOS: `install-macos.sh: line 168: /usr/local/bin/scepclient: Bad CPU type in executable`

`scepclient`'s GitHub releases ship separate `darwin-amd64` and
`darwin-arm64` binaries. The script detects your CPU via `uname -m` and
downloads the matching one, defaulting to `arm64` for anything that isn't
explicitly `x86_64` (Apple Silicon is the forward-looking default, and
Rosetta 2 - needed to run an amd64 binary on Apple Silicon - isn't installed
by default on new Macs). If you still hit this, you're likely running an
older copy of the script from before this was fixed - re-download it.

### macOS: `SecTrustSettingsSetTrustSettings: The authorization was denied since no user interaction was possible`

This specific error means the script tried to trust a certificate
system-wide (the System keychain), which requires an interactive
authorization prompt that a script running under `sudo`/SSH has no GUI
session to display at all - a hard, headless failure. The script instead
trusts the root CA - and imports the device certificate/key - in the
**invoking user's own login keychain** (via `$SUDO_USER`, which is why
`sudo -E`, not plain `sudo`, is required). If you still hit this exact
System-keychain error, you're on an older copy of the script - re-download
it.

Note this is different from - and doesn't eliminate - the interactive
password/Touch ID prompt(s) you'll still see for the login-keychain
operations themselves. That prompt is expected (see Known Limitations
above) and needs a human present to approve it; it just isn't the same
"headless dead end" as the System-keychain error above, which cannot be
approved by anyone, ever, in a non-interactive session.

### macOS: `tls: failed to verify certificate: x509: certificate signed by unknown authority` from `scepclient`, even though the root CA install reported success

`scepclient`'s own TLS verification of the gateway's certificate consults
whichever keychain belongs to the *process's own user* - if `scepclient`
runs as root (which it would if simply invoked from within a `sudo -E`
script without stepping back down), it checks root's own trust settings,
not the ones just installed in your login keychain, and root has no login
keychain of its own to speak of. The script now runs `scepclient` itself as
`$SUDO_USER` (via `sudo -u`) rather than as root, specifically so this
lookup lands in the right keychain. If you still hit this, you're on an
older copy of the script - re-download it. This is also why certificate
working files live under `~/.device-trust` rather than `/etc/device-trust`:
that process needs to write there as your own user, not as root.

### macOS: `security: Error reading infile ...device-trust-cert.XXXXXX.p12...: Permission denied` during the final import

The device cert's PKCS#12 bundle used to be built in the default temp
directory (`mktemp -t`), which under `sudo -E` resolves to the invoking
user's own per-user `/var/folders/.../T/` path - root writing there and
`$TARGET_USER` (via `sudo -u`) reading it back don't reliably work across
that root/user boundary, even after `chmod 644`. Moving the file to
`~/.device-trust` also surfaced a second bug worth calling out separately
(see below): macOS's BSD `mktemp` doesn't reliably substitute the `X`s in a
positional template when they're followed by a literal suffix like `.p12`
(confirmed live - `step`'s own "saved as" message showed the literal,
un-substituted `XXXXXX` in the path), silently reusing the same fixed
filename across runs. Fixed by switching to `mktemp -d` (a directory
template, which doesn't have this suffix ambiguity and is already used
successfully elsewhere in the script) plus fixed filenames underneath it,
applied to every `mktemp` call in the script with that same
"prefix.XXXXXX.suffix" shape, not just this one. If you still hit this,
you're on an older copy - re-download it.

### macOS: `security: SecKeychainItemImport: MAC verification failed during PKCS12 import (wrong password?)`, even with a fresh, correct password

A separate bug from the one above (the `mktemp` fix alone doesn't resolve
this one) - `step`'s *default* PKCS#12 encoding uses modern OpenSSL 3.x
algorithms (a newer MAC, AES encryption) that macOS's own Security
framework importer doesn't support, so it fails claiming the password is
wrong when it's actually an algorithm mismatch. Confirmed directly:
`openssl pkcs12 -info` on the resulting file shows `MAC: sha1` is what's
expected, but the *default* output uses something newer. Fixed by adding
`--legacy` to the script's `step certificate p12` call, which switches to
the traditional `PBE+SHA1+RC2`/`PBE+SHA1+3DES` encoding macOS's importer
actually understands (verified the resulting file's algorithms and that it
decodes correctly with `openssl pkcs12 -legacy`). If you still hit this,
you're on an older copy - re-download it. This hasn't come up on Windows -
`certutil` there handles the modern encoding fine - so `--legacy` is
macOS-only.

### macOS: browser asks for your login password/Touch ID when using the device certificate (expected behavior, not a bug)

**Confirmed working as intended.** After running the script, quit and
restart your browser, then visit a ClientAuth-protected URL (e.g. the mTLS
test gateway): a certificate picker appears, you choose the device trust
identity, and the browser then asks for **your own macOS login
password or Touch ID** (via a standard "keychain wants to use your
confidential information" prompt) before it will actually use the private
key. This isn't the throwaway PKCS#12 password from installation leaking
through - it's the keychain's own per-use access control, and it's a
*good* thing: it means a browser (or anything else) can't silently use the
private key for a ClientAuth handshake without your consent each time,
which is exactly the point of a device-bound credential. It only prompts
once the browser process picks it up fresh, which is why a restart is
needed after (re)installing.

The PKCS#12 bundle itself is still built with a random, throwaway password
(matching Windows) purely to get it into the keychain in the first place -
that password has no bearing on the per-use prompt above, and two attempts
to give it a fixed or empty password instead were tried and abandoned along
the way, each for its own unrelated reason:

- **A truly empty password** (`step ... --no-password --insecure`, then
  `security import -P ""`) - `security import` doesn't treat an
  explicitly-empty `-P` value as "no password" the way other PKCS#12 tools
  do; the import itself fails outright.
- **A single space character** (as a middle ground) - fails even earlier:
  `step` trims/rejects a whitespace-only password-file as effectively empty
  and falls back to an interactive password prompt, regardless of
  `--insecure`.

This is macOS-only either way - `install-windows.ps1` uses a random
password for an unrelated, already-confirmed reason: there, `-p ""`
genuinely gets dropped as an argument by a PowerShell quirk (see the
`ERROR_INVALID_PASSWORD` entry above), not anything to do with per-use
prompting; `install-windows.bat` (plain `cmd.exe`) doesn't have that bug
either, but wasn't changed since it isn't broken.

### macOS: multiple back-to-back keychain password/Touch ID prompts, each just saying "security" wants access

Installing the root CA, the intermediate CA, and the device certificate are
three separate keychain-modifying operations, and macOS prompts for
authentication on each one individually - there's no way to bundle them into
a single prompt. The script checks first whether each CA is *already*
trusted (`security verify-cert`) and skips straight past it if so - so a
renewal run, which doesn't need to touch CA trust again, no longer
re-triggers those two prompts at all, only the one for the device
certificate itself. For whichever prompts do still happen, it prints a
short warning with a 2-second pause before each one (`macOS will now ask
for your password or Touch ID to trust the ROOT CA...` / `...INTERMEDIATE
CA...` / `...import the device certificate...`) specifically so it's clear
which of the three you're
approving and that more are coming, rather than three unlabeled system
dialogs firing in a row.

### macOS: configuration shows placeholder values (`step-ca.example.com`, `poc_devicetrust`, ...) even though you exported real ones

You ran the script with plain `sudo` instead of `sudo -E`. `sudo` resets the
environment by default, so every `export SCEP_*`/`ROOT_CA_*` variable you
set beforehand is invisible to the script once it's running as root - it
silently falls back to its own placeholder defaults instead of erroring.
Use `sudo -E ./install-macos.sh` (see [Certificate Enrollment](Readme.md#certificate-enrollment)).
Separately: always invoke it as `./install-macos.sh` (after `chmod +x`) or
`bash install-macos.sh`, matching its `#!/bin/bash` shebang, not
`sh install-macos.sh` - macOS's `sh` is bash running in POSIX mode, which
handles some things (color output included) differently than the script
expects.

### The VM never started step-ca: `bad interpreter: /bin/bash^M`

On a Windows checkout with `core.autocrlf=true` every file is checked out
with CRLF line endings, and Terraform keeps the carriage returns inside
heredocs and `templatefile()` output, so the VM's startup script begins with
`#!/bin/bash\r`. The modules now strip them. If you see this on an older
copy, run `sed -i 's/\r$//'` over the `.tf` files or check out with LF.

The same happens in `aws-lite/` and `gcp-lite/`, whose init and start scripts are heredocs in `ecs.tf` and `run.tf`: the
`init` container of the Fargate task stops with `set: -: invalid option` and `umask: 077: octal number out of range` in
its log (`/ecs/<name>`, stream `init/...`), the task never starts and the load balancer answers 503. The repository's
`.gitattributes` keeps `*.sh`, `*.tf` and Dockerfiles at LF; on a checkout made before that, convert the files
(`sed -i 's/\r$//'`) and apply again.

### `scripts/pki.sh` or `alb-cert` fails with "certificate is not yet valid" or ACM says "valid in the future"

A certificate starts at the clock of the machine (or the Docker VM) that issued it. If that clock is a few seconds ahead of
the cloud's (seen on a Windows laptop, 4 to 5 seconds), the next step refuses it: `openssl verify` inside `pki.sh init`
("error 9 ... certificate is not yet valid"), or `acm import-certificate` in `aws-lite`'s `alb-cert`. Run the step again
(`scripts/pki.sh init` can be repeated; `alb-cert` now backdates its certificate by five minutes), and resynchronise the
clock (`w32tm /resync` on Windows, with Docker Desktop restarted afterwards if its VM clock is the one that drifted).

### `terraform apply` fails with `404 Requested entity was not found` on every `google_privateca_certificate`

Seen on the first `apply` of a fresh environment, right after the
intermediate CA was created: the CA is not usable for issuance for a few
seconds. A 60 second `time_sleep` now sits between the CA hierarchy and
everything that issues from it; on an older copy, just run `apply` again.

### Device certificates expire after 24 hours

That is step-ca's default for SCEP provisioners. Set `scep_cert_lifetime`
(for example `"1080h"` for 45 days) when you want something longer.

### VM startup / Docker issues

- The step-ca VM has no external IP; if `docker` isn't installed or the
  container never started, check the startup script's own log:
  `sudo journalctl -u google-startup-scripts.service --no-pager`. A common
  cause is the Cloud NAT gateway being missing or misconfigured, since the
  VM has no other path to the internet for package/image installs.
- On a freshly created VM, package installs (`apt-get update`/`install`) can
  take several minutes before `docker ps` shows the container running - this
  isn't necessarily stuck, just slow.

### `terraform apply` fails with "Previously used CaPool/CertificateTemplate ids may not be reused"

Like individual `google_privateca_certificate` resources (see Known
Limitations below), **CA pools and certificate templates also have their
names permanently reserved by GCP once deleted** - discovered by actually
destroying and recreating this entire stack end-to-end. If you've ever run
`terraform destroy` against this project before, `ca_pool_name`,
`root_ca_pool_name`, and `certificate_template_name` (`variables.tf`) all
need new values before the next `apply` - there's no way to reuse the
originals.

### New external HTTPS load balancer returns TLS handshake errors for a few minutes after `apply`

The SCEP gateway's backend health check passing (`gcloud compute
backend-services get-health scep-gateway-backend --global`) only confirms
the *internal* GFE-to-VM hop is healthy - it says nothing about the
client-facing TLS edge, which is a separate piece of Google's global HTTPS
LB infrastructure that can take several minutes to propagate after the
forwarding rule is first created. A `tls: failed to verify certificate` or
"unexpected eof" error (or a 404 just before the first 200) against a **brand-new**
gateway IP is most likely this, not a real misconfiguration - retry after a few minutes before
digging further.
