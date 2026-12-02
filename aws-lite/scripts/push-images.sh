#!/usr/bin/env bash
# Build the nginx and webhook images, mirror the pinned step-ca image, and push
# all three to the ECR repository Terraform created (tags: stepca, nginx,
# webhook). Run it after the first `terraform apply`, and again whenever the
# webhook changes; then replace the running task with
#   aws ecs update-service --cluster <name> --service <name> --force-new-deployment
#
# Needs: docker, the AWS CLI (credentials for the account), terraform (to read
# the repository URL from this root's state).
#
#   scripts/push-images.sh [--platform linux/amd64|linux/arm64] [--stepca-version 0.30.2]

set -euo pipefail

PLATFORM=linux/amd64
STEPCA_VERSION=0.30.2

while [ $# -gt 0 ]; do
  case "$1" in
    --platform) PLATFORM=$2; shift 2 ;;
    --stepca-version) STEPCA_VERSION=$2; shift 2 ;;
    -h|--help) sed -n '2,12p' "$0"; exit 0 ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done

cd "$(dirname "$0")/.."
ROOT=$(cd .. && pwd)

for tool in docker aws terraform; do
  command -v "$tool" >/dev/null || { echo "$tool is required" >&2; exit 1; }
done

URL=$(terraform output -raw ecr_repository_url)
REGION=$(terraform output -raw pki_region)
REGISTRY=${URL%%/*}
TARGETARCH=${PLATFORM#linux/}

echo "Repository: $URL ($PLATFORM)"
aws ecr get-login-password --region "$REGION" | docker login --username AWS --password-stdin "$REGISTRY" >/dev/null

echo "== step-ca $STEPCA_VERSION (mirrored from Docker Hub)"
# Copy the whole multi-platform image index registry to registry. A local pull plus tag is not
# used: with the containerd image store a tag can hold several platforms and push the wrong one
# (an amd64 step-ca reached an ARM64 task and died with "exec format error").
docker buildx imagetools create --tag "$URL:stepca" "smallstep/step-ca:$STEPCA_VERSION" >/dev/null

echo "== nginx"
docker build --quiet --platform "$PLATFORM" -t "$URL:nginx" ../images/nginx >/dev/null
docker push --quiet "$URL:nginx"

echo "== webhook (built from $ROOT/webhook)"
docker build --quiet --platform "$PLATFORM" --build-arg "TARGETARCH=$TARGETARCH" \
  -f ../images/webhook/Dockerfile -t "$URL:webhook" "$ROOT/webhook" >/dev/null
docker push --quiet "$URL:webhook"

echo
echo "Pushed $URL:stepca, :nginx, :webhook"
