#!/usr/bin/env bash
# Build the nginx and webhook images, mirror the pinned step-ca image, and push
# all three to the Artifact Registry repository Terraform created (images
# stepca, nginx and webhook, tag latest). Run it after the first `terraform apply`,
# and again whenever the webhook changes; then start a new revision by changing
# `roll` in terraform.tfvars and applying.
#
# Needs: docker, the gcloud CLI (logged in), terraform (to read the repository
# address from this root's state). Cloud Run runs x86_64 images.
#
#   scripts/push-images.sh [--stepca-version 0.30.2]

set -euo pipefail

STEPCA_VERSION=0.30.2
PLATFORM=linux/amd64

while [ $# -gt 0 ]; do
  case "$1" in
    --stepca-version) STEPCA_VERSION=$2; shift 2 ;;
    -h|--help) sed -n '2,12p' "$0"; exit 0 ;;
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

echo "Repository: $URL ($PLATFORM)"
# A short-lived token, so nothing permanent is added to the Docker configuration.
gc auth print-access-token | tr -d '\r' | docker login -u oauth2accesstoken --password-stdin "$HOST" >/dev/null

echo "== step-ca $STEPCA_VERSION (mirrored from Docker Hub)"
# Copy the whole multi-platform image index registry to registry. A local pull plus tag is not
# used: with the containerd image store a tag can hold several platforms and push the wrong one
# (an amd64 step-ca reached an ARM64 task and died with "exec format error").
docker buildx imagetools create --tag "$URL/stepca:latest" "smallstep/step-ca:$STEPCA_VERSION" >/dev/null

echo "== nginx"
docker build --quiet --platform "$PLATFORM" -t "$URL/nginx:latest" ../images/nginx >/dev/null
docker push --quiet "$URL/nginx:latest" >/dev/null

echo "== webhook (built from $ROOT/webhook)"
docker build --quiet --platform "$PLATFORM" --build-arg "TARGETARCH=${PLATFORM#linux/}" \
  -f ../images/webhook/Dockerfile -t "$URL/webhook:latest" "$ROOT/webhook" >/dev/null
docker push --quiet "$URL/webhook:latest" >/dev/null

echo
echo "Pushed $URL/stepca, /nginx and /webhook (tag latest)"
