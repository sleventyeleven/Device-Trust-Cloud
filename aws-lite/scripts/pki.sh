#!/usr/bin/env bash
# PKI bootstrap for aws-lite: the parts Terraform cannot do because they need
# the KMS keys to sign. Everything it creates that is secret goes straight to
# Parameter Store and never into Terraform state.
#
#   scripts/pki.sh init [--force] [--root-crt FILE] [--intermediate-crt FILE]
#       Root (root_mode = kms) and intermediate ceremony, then the two
#       software-key leaves the task needs (SCEP decrypter, webhook TLS), all
#       uploaded to Parameter Store. With root_mode = external it writes the
#       intermediate's CSR to pki-out/ and stops; sign it with your root, then
#       run again with --root-crt and --intermediate-crt.
#   scripts/pki.sh alb-cert [--domain NAME]
#       Issue the load balancer's certificate from the intermediate, import it
#       into ACM (re-importing in place when it already exists, so the ARN and
#       the listener never change) and write pki.auto.tfvars. NAME defaults to
#       the load balancer's DNS name; use your own domain if devices will call
#       that instead.
#   scripts/pki.sh renew-leaves
#       Re-issue the decrypter and webhook certificates from the current
#       intermediate and upload them. Then replace the task.
#   scripts/pki.sh gateway-cert [--trust-domain DOMAIN]
#       Mint the standalone Envoy SPIFFE gateway's server certificate off the
#       current intermediate (spiffe://DOMAIN/gateway URI SAN) and write it to
#       the /dtw/<name>/gateway-crt and gateway-key parameters. Then deploy
#       ../gateway-aws with pki_name set to this deployment to stand it up.
#
# Needs: terraform (to read this root's outputs), the AWS CLI, docker (the Smallstep
# CLI and KMS plugin run in a container, so nothing is installed locally).
# Public results land in aws-lite/pki-out/ (root.crt is what devices must trust).

set -euo pipefail
cd "$(dirname "$0")/.."

ROOT_LIFETIME=${ROOT_LIFETIME:-87600h}          # 10 years
INTERMEDIATE_LIFETIME=${INTERMEDIATE_LIFETIME:-26280h}   # 3 years
LEAF_LIFETIME=${LEAF_LIFETIME:-8760h}           # 1 year: decrypter and webhook
ALB_LIFETIME=${ALB_LIFETIME:-4380h}             # 6 months
TOOLS_IMAGE=dtw-lite-tools:2

die() { echo "error: $*" >&2; exit 1; }
for tool in terraform aws docker; do command -v "$tool" >/dev/null || die "$tool is required"; done

out() { terraform output -raw "$1" 2>/dev/null || die "terraform output $1 failed: run terraform apply first"; }

NAME=$(out pki_name)
REGION=$(out pki_region)
ROOT_MODE=$(out pki_root_mode)
PREFIX=$(out pki_ssm_prefix)
INTERMEDIATE_KEY=$(out pki_intermediate_key_uri)
ROOT_KEY=$(terraform output -raw pki_root_key_uri 2>/dev/null || true)
ROOT_CN=$(out pki_root_common_name)
INTERMEDIATE_CN=$(out pki_intermediate_common_name)
TAGS=$(terraform output -raw pki_tags_cli 2>/dev/null || true)

OUT_DIR=$PWD/pki-out
mkdir -p "$OUT_DIR"

WORK=$(mktemp -d)
chmod 700 "$WORK"
trap 'rm -rf "$WORK"' EXIT

# Paths handed to Docker and the Windows aws.exe need the Windows form under Git Bash.
if command -v cygpath >/dev/null; then
  native() { cygpath -m "$1"; }
else
  native() { printf '%s' "$1"; }
fi
export MSYS_NO_PATHCONV=1

# Credentials for the container come from the same place the AWS CLI uses.
if creds=$(aws configure export-credentials --format env 2>/dev/null); then eval "$creds"; fi
[ -n "${AWS_ACCESS_KEY_ID:-}" ] || die "no AWS credentials (set AWS_PROFILE or log in)"

docker image inspect "$TOOLS_IMAGE" >/dev/null 2>&1 || {
  echo "Building the tools image (Smallstep CLI and KMS plugin)..."
  docker build --quiet -t "$TOOLS_IMAGE" ../images/tools >/dev/null
}

step() {
  docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp \
    -e AWS_ACCESS_KEY_ID -e AWS_SECRET_ACCESS_KEY -e AWS_SESSION_TOKEN -e AWS_REGION="$REGION" \
    -v "$(native "$WORK"):/work" -w /work "$TOOLS_IMAGE" step "$@"
}

param_exists() { aws ssm get-parameter --region "$REGION" --name "$PREFIX/$1" >/dev/null 2>&1; }

put_param() { # name type file
  aws ssm put-parameter --region "$REGION" --name "$PREFIX/$1" --type "$2" --overwrite \
    --tier Intelligent-Tiering --value "file://$(native "$3")" >/dev/null
  echo "  wrote $PREFIX/$1"
}

get_param() { # name file
  aws ssm get-parameter --region "$REGION" --name "$PREFIX/$1" --with-decryption \
    --query Parameter.Value --output text > "$2"
}

# Leaves whose keys live in software, signed by the KMS intermediate:
#   decrypter  the SCEP envelope key. Stable on purpose: devices fetch it from GetCACert
#   webhook    TLS for step-ca -> webhook, over loopback inside the task
issue_leaves() {
  echo "Issuing the SCEP decrypter and webhook certificates from the KMS intermediate..."
  step certificate create "$NAME-scep-decrypter" dec.crt dec.key --profile leaf \
    --ca intermediate.crt --ca-kms awskms: --ca-key "$INTERMEDIATE_KEY" \
    --no-password --insecure --kty RSA --size 2048 --not-after "$LEAF_LIFETIME" --force >/dev/null
  step certificate create "$NAME-webhook" wh.crt wh.key --profile leaf \
    --ca intermediate.crt --ca-kms awskms: --ca-key "$INTERMEDIATE_KEY" \
    --san localhost --no-password --insecure --not-after "$LEAF_LIFETIME" --force >/dev/null
  cat "$WORK/wh.crt" "$WORK/intermediate.crt" > "$WORK/wh-chain.crt"
  put_param decrypter-crt String "$WORK/dec.crt"
  put_param decrypter-key SecureString "$WORK/dec.key"
  put_param webhook-chain String "$WORK/wh-chain.crt"
  put_param webhook-key SecureString "$WORK/wh.key"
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

  if [ "$force" = 0 ] && param_exists intermediate-crt; then
    die "already initialised ($PREFIX/intermediate-crt exists). Use renew-leaves, or --force to start over."
  fi

  if [ "$ROOT_MODE" = kms ]; then
    echo "Root ($ROOT_CN): creating the certificate with the KMS root key..."
    step certificate create --profile root-ca --kms awskms: --key "$ROOT_KEY" \
      "$ROOT_CN" root.crt --not-after "$ROOT_LIFETIME" --force >/dev/null
  else
    [ -n "$root_in" ] || { [ -f "$OUT_DIR/root.crt" ] && root_in=$OUT_DIR/root.crt; } \
      || die "root_mode is external: pass --root-crt FILE (the public root certificate)"
    cp "$root_in" "$WORK/root.crt"
  fi

  echo "Intermediate ($INTERMEDIATE_CN): creating the CSR with the KMS intermediate key..."
  step certificate create --csr --kms awskms: --key "$INTERMEDIATE_KEY" \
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
    step certificate sign --kms awskms: --template /work/intermediate.tpl \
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

  echo "Uploading to Parameter Store under $PREFIX ..."
  put_param root-crt String "$WORK/root.crt"
  put_param intermediate-crt String "$WORK/intermediate.crt"
  issue_leaves

  cp "$WORK/root.crt" "$WORK/intermediate.crt" "$OUT_DIR/"
  echo
  echo "Root certificate for devices:  $OUT_DIR/root.crt"
  echo "SHA-256 fingerprint:           $(step certificate fingerprint root.crt 2>/dev/null || true)"
  if [ "$ROOT_MODE" = kms ]; then
    cat <<MSG

The root key has done its one job. Set  root_key_enabled = false  and run
terraform apply so it cannot sign again. Set it back to true only to sign the
next intermediate (before $(printf '%s' "$INTERMEDIATE_LIFETIME") are up).
MSG
  fi
  echo
  echo "Next: scripts/push-images.sh, then scripts/pki.sh alb-cert."
}

cmd_alb_cert() {
  local domain=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --domain) domain=$2; shift 2 ;;
      *) die "unknown option: $1" ;;
    esac
  done
  [ -n "$domain" ] || domain=$(out alb_dns_name)

  get_param intermediate-crt "$WORK/intermediate.crt"
  # Backdated five minutes: ACM refuses a certificate that is "valid in the future", and a workstation clock a few
  # seconds ahead of AWS's (found on the test machine) makes a certificate that starts now exactly that.
  echo "Issuing the load balancer certificate for $domain from the KMS intermediate..."
  step certificate create "$domain" alb.crt alb.key --profile leaf \
    --ca intermediate.crt --ca-kms awskms: --ca-key "$INTERMEDIATE_KEY" \
    --san "$domain" --no-password --insecure --not-before -5m --not-after "$ALB_LIFETIME" --force >/dev/null

  local arn="" tfvars=$PWD/pki.auto.tfvars
  if [ -f "$tfvars" ]; then
    arn=$(sed -n 's/^alb_certificate_arn *= *"\(.*\)"/\1/p' "$tfvars")
  fi

  if [ -n "$arn" ] && aws acm describe-certificate --region "$REGION" --certificate-arn "$arn" >/dev/null 2>&1; then
    echo "Re-importing into the existing certificate (the ARN and listener stay as they are)..."
    aws acm import-certificate --region "$REGION" --certificate-arn "$arn" \
      --certificate "fileb://$(native "$WORK/alb.crt")" --private-key "fileb://$(native "$WORK/alb.key")" \
      --certificate-chain "fileb://$(native "$WORK/intermediate.crt")" >/dev/null
  else
    echo "Importing into ACM..."
    # shellcheck disable=SC2086
    arn=$(aws acm import-certificate --region "$REGION" \
      --certificate "fileb://$(native "$WORK/alb.crt")" --private-key "fileb://$(native "$WORK/alb.key")" \
      --certificate-chain "fileb://$(native "$WORK/intermediate.crt")" \
      --tags Key=Name,Value="$NAME-alb" $TAGS --query CertificateArn --output text)
  fi

  printf 'alb_certificate_arn = "%s"\n' "$arn" > "$tfvars"
  echo "Certificate: $arn"
  echo "Wrote $tfvars. Run terraform apply to attach it to the listener (first time only)."
  echo "This certificate expires in $ALB_LIFETIME: run alb-cert again before then."
}

cmd_renew_leaves() {
  get_param root-crt "$WORK/root.crt"
  get_param intermediate-crt "$WORK/intermediate.crt"
  issue_leaves
  echo
  echo "Replace the running task so it picks them up:"
  echo "  aws ecs update-service --cluster $NAME --service $NAME --force-new-deployment"
}

cmd_gateway_cert() {
  local trust_domain="agents.device-trust.example"
  while [ $# -gt 0 ]; do
    case "$1" in
      --trust-domain) trust_domain=$2; shift 2 ;;
      *) die "unknown option: $1" ;;
    esac
  done

  param_exists intermediate-crt || die "run init first (no intermediate yet)."
  get_param intermediate-crt "$WORK/intermediate.crt"

  echo "Gateway server certificate (spiffe://$trust_domain/gateway) from the KMS intermediate..."
  step certificate create "$NAME-agent-gw" gw.crt gw.key --profile leaf \
    --ca intermediate.crt --ca-kms awskms: --ca-key "$INTERMEDIATE_KEY" \
    --san "spiffe://$trust_domain/gateway" --no-password --insecure --kty RSA --size 2048 \
    --not-after "$LEAF_LIFETIME" --force >/dev/null
  # Envoy serves the leaf plus the intermediate so agents can build the chain.
  cat "$WORK/gw.crt" "$WORK/intermediate.crt" > "$WORK/gw-chain.crt"
  put_param gateway-crt String "$WORK/gw-chain.crt"
  put_param gateway-key SecureString "$WORK/gw.key"
  echo
  echo "Now deploy ../gateway-aws with  pki_name = \"$NAME\"  to stand up the gateway."
}

case "${1:-}" in
  init) shift; cmd_init "$@" ;;
  alb-cert) shift; cmd_alb_cert "$@" ;;
  renew-leaves) shift; cmd_renew_leaves ;;
  gateway-cert) shift; cmd_gateway_cert "$@" ;;
  -h|--help|"") sed -n '2,31p' "$0" ;;
  *) die "unknown command: $1 (try --help)" ;;
esac
