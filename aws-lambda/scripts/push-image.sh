#!/usr/bin/env bash
# Build the one Lambda image (nginx, step-ca, the webhook and the Lambda Web Adapter, see ../images/lambda), push it
# to the ECR repository Terraform created under a tag derived from its content (lambda-<id>), and write
# images.auto.tfvars, which makes the function run that exact image by digest. Run it after the first
# `terraform apply` and `scripts/pki.sh init`, and again whenever the image changes; then `terraform apply`
# updates the function.
#
# Lambda runs a single-architecture image: no image index and no attestation manifests, so this builds with
# --provenance=false --sbom=false and checks what the registry holds. The base images, including step-ca, are
# pinned by digest in the Dockerfile (refresh them with ../images/pin-base-images.sh).
#
# Needs: docker with buildx, the AWS CLI (credentials for the account), terraform (to read the repository URL).
#
#   scripts/push-image.sh [--platform linux/arm64|linux/amd64]     (default linux/arm64, which the function's
#                                                                    `architecture` variable defaults to)

set -euo pipefail

PLATFORM=linux/arm64
while [ $# -gt 0 ]; do
  case "$1" in
    --platform) PLATFORM=$2; shift 2 ;;
    -h|--help) sed -n '2,17p' "$0"; exit 0 ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done
case "$PLATFORM" in
  linux/arm64) ARCH=arm64 ;;
  linux/amd64) ARCH=x86_64 ;;
  *) echo "--platform must be linux/arm64 or linux/amd64" >&2; exit 2 ;;
esac

cd "$(dirname "$0")/.."
ROOT=$(cd .. && pwd)

for tool in docker aws terraform; do
  command -v "$tool" >/dev/null || { echo "$tool is required" >&2; exit 1; }
done

URL=$(terraform output -raw ecr_repository_url)
REGION=$(terraform output -raw pki_region)
REGISTRY=${URL%%/*}

# Paths handed to Docker under Git Bash on Windows need their Windows form.
export MSYS_NO_PATHCONV=1
if command -v cygpath >/dev/null; then native() { cygpath -m "$1"; }; else native() { printf '%s' "$1"; }; fi

echo "Repository: $URL ($PLATFORM)"
aws ecr get-login-password --region "$REGION" | docker login --username AWS --password-stdin "$REGISTRY" >/dev/null

echo "== build"
IID=$(mktemp)
trap 'rm -f "$IID"' EXIT
docker buildx build --platform "$PLATFORM" --provenance=false --sbom=false --load --quiet \
  --build-context "webhook=$(native "$ROOT/webhook")" --build-context "nginxfiles=$(native "$ROOT/images/nginx")" \
  --iidfile "$(native "$IID")" -t "$URL:lambda-build" "$(native "$ROOT/images/lambda")" >/dev/null
id=$(cat "$IID")
TAG="lambda-$(printf '%s' "${id#sha256:}" | cut -c1-12)"
docker tag "$URL:lambda-build" "$URL:$TAG"

# The digest of a tag in the repository, or nothing when the tag is not there.
digest_of() { docker buildx imagetools inspect "$1" 2>/dev/null | awk '/^Digest:/{print $2; exit}' || true; }

echo "== push $TAG"
have=$(digest_of "$URL:$TAG")
if [ -n "$have" ]; then
  echo "   $TAG is already in the repository"
else
  docker push --quiet "$URL:$TAG" >/dev/null
  have=$(digest_of "$URL:$TAG")
fi
[ -n "$have" ] || { echo "could not read the digest of $URL:$TAG after pushing it" >&2; exit 1; }

# Lambda refuses an image index. If the registry holds one (a single-platform index is possible with some Docker
# image stores), copy the platform's own manifest to a new tag and use that.
if docker buildx imagetools inspect "$URL:$TAG" 2>/dev/null | grep -q "MediaType:.*\(manifest.list\|image.index\)"; then
  echo "   the registry holds an image index; copying the $PLATFORM manifest to its own tag"
  pm=$(docker buildx imagetools inspect "$URL:$TAG" | awk -v p="$PLATFORM" '/^ *Name:/{name=$2} /^ *Platform:/{if ($2==p) {print name; exit}}')
  [ -n "$pm" ] || { echo "no $PLATFORM manifest in the index" >&2; exit 1; }
  docker buildx imagetools create --tag "$URL:$TAG-single" "$pm" >/dev/null
  TAG="$TAG-single"; have=$(digest_of "$URL:$TAG")
  docker buildx imagetools inspect "$URL:$TAG" | grep -q "MediaType:.*\(manifest.list\|image.index\)" && { echo "still an index" >&2; exit 1; }
fi
REF="$URL@$have"

cat > images.auto.tfvars <<EOF
# Written by scripts/push-image.sh on $(date -u +%Y-%m-%dT%H:%M:%SZ). The function runs this image by digest.
# Terraform reads *.auto.tfvars after terraform.tfvars, so these take precedence.
lambda_image = "$REF"
architecture = "$ARCH"
EOF

echo
echo "Pushed $URL:$TAG"
echo "Wrote images.auto.tfvars. Run 'terraform apply' to point the function at it."
