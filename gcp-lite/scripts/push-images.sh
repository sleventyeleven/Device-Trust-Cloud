#!/usr/bin/env bash
# Build the nginx and webhook images, mirror the pinned step-ca image, and push
# all three to the Artifact Registry repository Terraform created, each under a
# tag derived from its content (stepca:<version>-<digest>, nginx:<id>,
# webhook:<id>), so no tag is ever reused and the repository can keep immutable
# tags. Then write images.auto.tfvars, which makes the service run those exact
# images by digest. Run it after the first `terraform apply`, and again whenever
# an image changes; then `terraform apply` starts a new revision on them,
# because its definition changed.
#
# Needs: docker, the gcloud CLI (logged in), terraform (to read the repository
# address from this root's state). Cloud Run runs x86_64 images.
#
#   scripts/push-images.sh [--stepca-version 0.30.2 [--stepca-digest sha256:...]]
#
# step-ca is copied by digest, not by tag. The default is the digest of
# smallstep/step-ca:0.30.2's multi-platform index; to move to another version,
# give its version and the digest you have checked (docs: ../images/README.md).
# A version without a digest looks the digest up now and prints it, which pins
# nothing: it trusts the tag at this moment.

set -euo pipefail

STEPCA_VERSION=0.30.2
# The index digest of smallstep/step-ca:0.30.2 (checked with cosign, see ../images/README.md).
STEPCA_DIGEST=sha256:a2b17872915c193259b75a5474c398326f41bd199f0842093e52cf4182bc8270
PLATFORM=linux/amd64
version_given=0 digest_given=0

while [ $# -gt 0 ]; do
  case "$1" in
    --stepca-version) STEPCA_VERSION=$2; version_given=1; shift 2 ;;
    --stepca-digest) STEPCA_DIGEST=$2; digest_given=1; shift 2 ;;
    -h|--help) sed -n '2,19p' "$0"; exit 0 ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done

cd "$(dirname "$0")/.."
ROOT=$(cd .. && pwd)

for tool in docker gcloud terraform; do
  command -v "$tool" >/dev/null || { echo "$tool is required" >&2; exit 1; }
done

# gcloud's Windows wrapper breaks when path conversion is switched off.
gc() { ( unset MSYS_NO_PATHCONV; gcloud "$@" ); }

URL=$(terraform output -raw artifact_registry)
HOST=${URL%%/*}

if [ "$version_given" = 1 ] && [ "$digest_given" = 0 ]; then
  STEPCA_DIGEST=$(docker buildx imagetools inspect "smallstep/step-ca:$STEPCA_VERSION" | awk '/^Digest:/{print $2; exit}')
  echo "warning: no --stepca-digest given; using what smallstep/step-ca:$STEPCA_VERSION is today: $STEPCA_DIGEST" >&2
  echo "         (check it against the release before you rely on it)" >&2
fi
case "$STEPCA_DIGEST" in sha256:[0-9a-f]*) ;; *) echo "--stepca-digest must look like sha256:<hex>" >&2; exit 2 ;; esac

echo "Repository: $URL ($PLATFORM)"
# A short-lived token, so nothing permanent is added to the Docker configuration.
gc auth print-access-token | tr -d '\r' | docker login -u oauth2accesstoken --password-stdin "$HOST" >/dev/null

# The digest of a tag in the repository, or nothing when the tag is not there.
digest_of() { docker buildx imagetools inspect "$1" 2>/dev/null | awk '/^Digest:/{print $2; exit}' || true; }

# Push $1 (a local image, $URL/<image>:<tag>) unless the tag exists; print the digest the registry holds for it.
push_once() {
  local have; have=$(digest_of "$1")
  if [ -n "$have" ]; then
    echo "   ${1##*/} is already in the repository" >&2
  else
    docker push --quiet "$1" >/dev/null
    have=$(digest_of "$1")
  fi
  [ -n "$have" ] || { echo "could not read the digest of $1 after pushing it" >&2; exit 1; }
  printf '%s' "$have"
}

echo "== step-ca $STEPCA_VERSION @ $STEPCA_DIGEST (mirrored from Docker Hub)"
# Copy the whole multi-platform image index registry to registry, by digest. A local pull plus tag is
# not used: with the containerd image store a tag can hold several platforms and push the wrong one
# (an amd64 step-ca reached an ARM64 task and died with "exec format error").
STEPCA_TAG="$STEPCA_VERSION-$(printf %s "${STEPCA_DIGEST#sha256:}" | cut -c1-12)"
have=$(digest_of "$URL/stepca:$STEPCA_TAG")
if [ -z "$have" ]; then
  docker buildx imagetools create --tag "$URL/stepca:$STEPCA_TAG" "smallstep/step-ca@$STEPCA_DIGEST" >/dev/null
  have=$(digest_of "$URL/stepca:$STEPCA_TAG")
else
  echo "   stepca:$STEPCA_TAG is already in the repository"
fi
[ "$have" = "$STEPCA_DIGEST" ] || { echo "the copy of step-ca has digest '$have', expected $STEPCA_DIGEST" >&2; exit 1; }
STEPCA_REF="$URL/stepca@$have"

# --provenance=false: the attestation BuildKit adds carries a timestamp, which would give every build of
# the same content a new digest, and so a new tag.
echo "== nginx"
id=$(docker build --quiet --provenance=false --platform "$PLATFORM" -t "$URL/nginx:build" ../images/nginx)
NGINX_TAG=$(printf '%s' "${id#sha256:}" | cut -c1-12)
docker tag "$URL/nginx:build" "$URL/nginx:$NGINX_TAG"
NGINX_REF="$URL/nginx@$(push_once "$URL/nginx:$NGINX_TAG")"

echo "== webhook (built from $ROOT/webhook)"
id=$(docker build --quiet --provenance=false --platform "$PLATFORM" --build-arg "TARGETARCH=${PLATFORM#linux/}" \
  -f ../images/webhook/Dockerfile -t "$URL/webhook:build" "$ROOT/webhook")
WEBHOOK_TAG=$(printf '%s' "${id#sha256:}" | cut -c1-12)
docker tag "$URL/webhook:build" "$URL/webhook:$WEBHOOK_TAG"
WEBHOOK_REF="$URL/webhook@$(push_once "$URL/webhook:$WEBHOOK_TAG")"

cat > images.auto.tfvars <<EOT
# Written by scripts/push-images.sh on $(date -u +%Y-%m-%dT%H:%M:%SZ). The service runs these images by digest.
# Terraform reads *.auto.tfvars after terraform.tfvars, so these take precedence over stepca_image,
# nginx_image and webhook_image set there.
stepca_image  = "$STEPCA_REF"
nginx_image   = "$NGINX_REF"
webhook_image = "$WEBHOOK_REF"
EOT

echo
echo "Pushed $URL/stepca:$STEPCA_TAG, /nginx:$NGINX_TAG and /webhook:$WEBHOOK_TAG"
echo "Wrote images.auto.tfvars. Run 'terraform apply' to start a revision on them."
