#!/usr/bin/env bash
# PKI bootstrap for gcp-lite: the parts Terraform cannot do because they need the
# Cloud KMS keys to sign. Everything it creates that is secret goes straight to
# Secret Manager and never into Terraform state.
#
#   scripts/pki.sh init [--force] [--root-crt FILE] [--intermediate-crt FILE]
#       Root (root_mode = kms) and intermediate ceremony, then the two
#       software-key leaves the service needs (SCEP decrypter, webhook TLS), all
#       uploaded to Secret Manager. With root_mode = external it writes the
#       intermediate's CSR to pki-out/ and stops; sign it with your root, then
#       run again with --root-crt and --intermediate-crt.
#   scripts/pki.sh renew-leaves
#       Re-issue the decrypter and webhook certificates from the current
#       intermediate and upload them. Then start a new revision (roll in
#       terraform.tfvars).
#   scripts/pki.sh gateway-cert [--trust-domain DOMAIN]
#       Mint the standalone Envoy SPIFFE gateway's server certificate off the
#       current intermediate (spiffe://DOMAIN/gateway URI SAN) and upload it to
#       the <name>-gateway-crt / <name>-gateway-key secrets (created here if they
#       do not exist). Then deploy ../gateway-gcp with trust_source = "secret"
#       pointed at this deployment's secrets to stand the gateway up.
#
# Needs: terraform (to read this root's outputs), the gcloud CLI logged in with
# application default credentials (gcloud auth application-default login), and
# docker (the Smallstep CLI and KMS plugin run in a container, so nothing is
# installed locally). The identity must be in ceremony_members, and it needs
# Secret Manager write access (Project Owner has it).
# Public results land in gcp-lite/pki-out/ (root.crt is what devices must trust).

set -euo pipefail
cd "$(dirname "$0")/.."

ROOT_LIFETIME=${ROOT_LIFETIME:-87600h}                    # 10 years
INTERMEDIATE_LIFETIME=${INTERMEDIATE_LIFETIME:-26280h}    # 3 years
LEAF_LIFETIME=${LEAF_LIFETIME:-8760h}                     # 1 year: decrypter and webhook
TOOLS_IMAGE=dtw-lite-tools:2

die() { echo "error: $*" >&2; exit 1; }
for tool in terraform gcloud docker; do command -v "$tool" >/dev/null || die "$tool is required"; done

out() { terraform output -raw "$1" 2>/dev/null || die "terraform output $1 failed: run terraform apply first"; }

NAME=$(out pki_name)
PROJECT=$(out pki_project)
REGION=$(out pki_region)
ROOT_MODE=$(out pki_root_mode)
INTERMEDIATE_KEY=$(out pki_intermediate_key_uri)
ROOT_KEY=$(terraform output -raw pki_root_key_uri 2>/dev/null || true)
ROOT_CN=$(out pki_root_common_name)
INTERMEDIATE_CN=$(out pki_intermediate_common_name)

OUT_DIR=$PWD/pki-out
mkdir -p "$OUT_DIR"

WORK=$(mktemp -d)
chmod 700 "$WORK"
trap 'rm -rf "$WORK"' EXIT

# Paths handed to Docker and the Windows gcloud need the Windows form under Git Bash.
if command -v cygpath >/dev/null; then
  native() { cygpath -m "$1"; }
else
  native() { printf '%s' "$1"; }
fi
export MSYS_NO_PATHCONV=1

# gcloud's Windows wrapper breaks when path conversion is switched off.
gc() { ( unset MSYS_NO_PATHCONV; gcloud --project "$PROJECT" "$@" ); }

# The container signs with your application default credentials. They are copied
# into the temporary work directory (mode 600) and removed when the script exits.
adc_dir=$( unset MSYS_NO_PATHCONV; gcloud info --format='value(config.paths.global_config_dir)' | tr -d '\r' )
command -v cygpath >/dev/null && adc_dir=$(cygpath -u "$adc_dir")
[ -f "$adc_dir/application_default_credentials.json" ] \
  || die "no application default credentials: run  gcloud auth application-default login"
cp "$adc_dir/application_default_credentials.json" "$WORK/adc.json"
chmod 600 "$WORK/adc.json"

docker image inspect "$TOOLS_IMAGE" >/dev/null 2>&1 || {
  echo "Building the tools image (Smallstep CLI and KMS plugin)..."
  docker build --quiet -t "$TOOLS_IMAGE" ../images/tools >/dev/null
}

step() {
  docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp \
    -e GOOGLE_APPLICATION_CREDENTIALS=/work/adc.json -e GOOGLE_CLOUD_QUOTA_PROJECT="$PROJECT" \
    -v "$(native "$WORK"):/work" -w /work "$TOOLS_IMAGE" step "$@"
}

secret_has_version() {
  [ -n "$(gc secrets versions list "$NAME-$1" --filter=state=enabled --limit=1 --format='value(name)' 2>/dev/null | tr -d '\r')" ]
}

put_secret() { # name file
  gc secrets versions add "$NAME-$1" --data-file="$(native "$2")" >/dev/null
  echo "  wrote secret $NAME-$1"
}

get_secret() { # name file
  gc secrets versions access latest --secret="$NAME-$1" > "$2"
}

# Leaves whose keys live in software, signed by the KMS intermediate:
#   decrypter  the SCEP envelope key. Stable on purpose: devices fetch it from GetCACert
#   webhook    TLS for step-ca -> webhook, over loopback inside the instance
issue_leaves() {
  echo "Issuing the SCEP decrypter and webhook certificates from the KMS intermediate..."
  step certificate create "$NAME-scep-decrypter" dec.crt dec.key --profile leaf \
    --ca intermediate.crt --ca-kms cloudkms: --ca-key "$INTERMEDIATE_KEY" \
    --no-password --insecure --kty RSA --size 2048 --not-after "$LEAF_LIFETIME" --force >/dev/null
  step certificate create "$NAME-webhook" wh.crt wh.key --profile leaf \
    --ca intermediate.crt --ca-kms cloudkms: --ca-key "$INTERMEDIATE_KEY" \
    --san localhost --no-password --insecure --not-after "$LEAF_LIFETIME" --force >/dev/null
  cat "$WORK/wh.crt" "$WORK/intermediate.crt" > "$WORK/wh-chain.crt"
  put_secret decrypter-crt "$WORK/dec.crt"
  put_secret decrypter-key "$WORK/dec.key"
  put_secret webhook-chain "$WORK/wh-chain.crt"
  put_secret webhook-key "$WORK/wh.key"
}

cmd_init() {
  local force=0 root_in="" int_in=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --force) force=1; shift ;;
      --root-crt) root_in=$2; shift 2 ;;
      --intermediate-crt) int_in=$2; shift 2 ;;
      *) die "unknown option: $1" ;;
    esac
  done

  if [ "$force" = 0 ] && secret_has_version intermediate-crt; then
    die "already initialised (secret $NAME-intermediate-crt has a version). Use renew-leaves, or --force to start over."
  fi

  if [ "$ROOT_MODE" = kms ]; then
    echo "Root ($ROOT_CN): creating the certificate with the KMS root key..."
    step certificate create --profile root-ca --kms cloudkms: --key "$ROOT_KEY" \
      "$ROOT_CN" root.crt --not-after "$ROOT_LIFETIME" --force >/dev/null
  else
    [ -n "$root_in" ] || { [ -f "$OUT_DIR/root.crt" ] && root_in=$OUT_DIR/root.crt; } \
      || die "root_mode is external: pass --root-crt FILE (the public root certificate)"
    cp "$root_in" "$WORK/root.crt"
  fi

  echo "Intermediate ($INTERMEDIATE_CN): creating the CSR with the KMS intermediate key..."
  step certificate create --csr --kms cloudkms: --key "$INTERMEDIATE_KEY" \
    "$INTERMEDIATE_CN" int.csr --force >/dev/null

  if [ "$ROOT_MODE" = kms ]; then
    cat > "$WORK/intermediate.tpl" <<'TPL'
{
  "subject": {{ toJson .Subject }},
  "keyUsage": ["certSign", "crlSign"],
  "basicConstraints": { "isCA": true, "maxPathLen": 0 }
}
TPL
    echo "Signing the intermediate with the root (CA, pathlen 0, $INTERMEDIATE_LIFETIME)..."
    step certificate sign --kms cloudkms: --template /work/intermediate.tpl \
      --not-after "$INTERMEDIATE_LIFETIME" int.csr root.crt "$ROOT_KEY" > "$WORK/intermediate.crt"
  else
    cp "$WORK/int.csr" "$OUT_DIR/intermediate.csr"
    cp "$WORK/root.crt" "$OUT_DIR/root.crt"
    if [ -z "$int_in" ]; then
      cat <<MSG

root_mode is external. Sign this CSR with your root as a CA certificate
(basicConstraints CA:TRUE, pathlen 0, keyUsage certSign and crlSign, a lifetime
you choose, and no longer than the root):

  $OUT_DIR/intermediate.csr

then run:  scripts/pki.sh init --root-crt <root.crt> --intermediate-crt <signed.crt>
MSG
      return 0
    fi
    # An external signer may hand back a chain (gcloud writes the certificate and then its
    # issuers): keep only the first certificate, which is the intermediate.
    awk '/-----BEGIN CERTIFICATE-----/{n++} n==1{print} /-----END CERTIFICATE-----/&&n==1{exit}' "$int_in" > "$WORK/intermediate.crt"
  fi

  step certificate inspect intermediate.crt --short
  docker run --rm --user "$(id -u):$(id -g)" -v "$(native "$WORK"):/work" -w /work "$TOOLS_IMAGE" \
    openssl verify -CAfile root.crt intermediate.crt >/dev/null || die "intermediate does not verify against the root"

  echo "Uploading to Secret Manager (project $PROJECT) ..."
  put_secret root-crt "$WORK/root.crt"
  put_secret intermediate-crt "$WORK/intermediate.crt"
  issue_leaves

  cp "$WORK/root.crt" "$WORK/intermediate.crt" "$OUT_DIR/"
  echo
  echo "Root certificate for devices:  $OUT_DIR/root.crt"
  echo "SHA-256 fingerprint:           $(step certificate fingerprint root.crt 2>/dev/null || true)"
  if [ "$ROOT_MODE" = kms ]; then
    cat <<MSG

The root key has done its one job. Set  root_key_enabled = false  and run
terraform apply so it cannot sign again, and empty ceremony_members. Set the root
back to true only to sign the next intermediate (before $INTERMEDIATE_LIFETIME are up).
A disabled key version is still billed; with HSM keys that is about \$2.50 a month.
MSG
  fi
  echo
  echo "Next: scripts/push-images.sh, then set service_enabled = true (the device list lives in Firestore; devices_source = \"file\" and devices_file keep it in a secret instead, see the README), apply, and load the devices with dtw devices import."
}

cmd_renew_leaves() {
  get_secret root-crt "$WORK/root.crt"
  get_secret intermediate-crt "$WORK/intermediate.crt"
  issue_leaves
  echo
  echo "Start a new revision so the service picks them up: change  roll  in terraform.tfvars"
  echo "(any new value) and run terraform apply."
}

cmd_gateway_cert() {
  local trust_domain="agents.device-trust.example"
  while [ $# -gt 0 ]; do
    case "$1" in
      --trust-domain) trust_domain=$2; shift 2 ;;
      *) die "unknown option: $1" ;;
    esac
  done

  secret_has_version intermediate-crt || die "run init first (no intermediate yet)."
  get_secret intermediate-crt "$WORK/intermediate.crt"

  # Create the secret containers if they do not exist (this path is standalone:
  # ../gateway-gcp reads these secrets, it does not create them).
  for s in gateway-crt gateway-key; do
    gc secrets describe "$NAME-$s" >/dev/null 2>&1 \
      || gc secrets create "$NAME-$s" --replication-policy=automatic >/dev/null
  done

  echo "Gateway server certificate (spiffe://$trust_domain/gateway) from the KMS intermediate..."
  step certificate create "$NAME-agent-gw" gw.crt gw.key --profile leaf \
    --ca intermediate.crt --ca-kms cloudkms: --ca-key "$INTERMEDIATE_KEY" \
    --san "spiffe://$trust_domain/gateway" --no-password --insecure --kty RSA --size 2048 \
    --not-after "$LEAF_LIFETIME" --force >/dev/null
  # Envoy serves the leaf plus the intermediate so agents can build the chain.
  cat "$WORK/gw.crt" "$WORK/intermediate.crt" > "$WORK/gw-chain.crt"
  put_secret gateway-crt "$WORK/gw-chain.crt"
  put_secret gateway-key "$WORK/gw.key"
  echo
  echo "Now deploy ../gateway-gcp (trust_source = \"secret\") pointed at:"
  echo "  server_cert_secret_id   = \"$NAME-gateway-crt\""
  echo "  server_key_secret_id    = \"$NAME-gateway-key\""
  echo "  trust_bundle_secret_ids = [\"$NAME-intermediate-crt\", \"$NAME-root-crt\"]"
}

case "${1:-}" in
  init) shift; cmd_init "$@" ;;
  renew-leaves) shift; cmd_renew_leaves ;;
  gateway-cert) shift; cmd_gateway_cert "$@" ;;
  -h|--help|"") sed -n '2,29p' "$0" ;;
  *) die "unknown command: $1 (try --help)" ;;
esac
