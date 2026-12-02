# Tools for the one-off PKI steps (scripts/pki.sh): the Smallstep CLI with the
# KMS plugin, so nothing has to be installed on the operator's machine. Not
# part of the running service.
#
# This image runs with the operator's cloud credentials in its environment
# (pki.sh passes them in), so what goes into it is pinned, not looked up at
# build time:
#   - the base image is pinned by digest (the tag is for the reader; see
#     ../README.md for how to refresh it);
#   - each archive is checked against a SHA-256 written down here, not against a
#     checksums.txt fetched next to the archive, which would only prove the
#     download is the file the same release server published.
# Where the digests came from, and what is not covered, is in ../README.md.
FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e
ARG TARGETARCH=amd64
ARG STEP_VERSION=0.31.0
ARG KMS_PLUGIN_VERSION=0.17.0
# Per architecture. Changing a version above means changing these four too: the
# build stops if they do not match.
ARG STEP_SHA256_amd64=a7e13726efa8782f3d5459174dacf602ab3514b9431f2d42a6a75950b7685e5f
ARG STEP_SHA256_arm64=9937964c7d47de47a511cd775bd07101b8ee9854db210abd402c69093f0a6fd4
ARG KMS_PLUGIN_SHA256_amd64=dd4df0ceabeaa59c4375bf11df51b59688635076ae1e5c463618c7d43fcbe7b3
ARG KMS_PLUGIN_SHA256_arm64=d6a6e1b50ce8a569606cd1f33c48c67a13d5dddaddb578989fd70a3540d8ebf0
RUN apt-get update \
 && apt-get install -y --no-install-recommends curl ca-certificates openssl libpcsclite1 \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /tmp/dl
RUN set -e; \
    eval "want=\$STEP_SHA256_${TARGETARCH}"; \
    f=step_linux_${STEP_VERSION}_${TARGETARCH}.tar.gz; \
    curl -fsSL -O https://github.com/smallstep/cli/releases/download/v${STEP_VERSION}/$f; \
    echo "$want  $f" | sha256sum -c -; \
    tar -xzf $f; cp step_${STEP_VERSION}/bin/step /usr/local/bin/step; \
    rm -rf /tmp/dl/*; \
    eval "want=\$KMS_PLUGIN_SHA256_${TARGETARCH}"; \
    f=step-kms-plugin_${KMS_PLUGIN_VERSION}_linux_${TARGETARCH}.tar.gz; \
    curl -fsSL -O https://github.com/smallstep/step-kms-plugin/releases/download/v${KMS_PLUGIN_VERSION}/$f; \
    echo "$want  $f" | sha256sum -c -; \
    tar -xzf $f; cp step-kms-plugin_${KMS_PLUGIN_VERSION}/step-kms-plugin /usr/local/bin/step-kms-plugin; \
    rm -rf /tmp/dl/*
WORKDIR /work
# Not root. pki.sh runs it as the operator's own uid anyway (docker run --user);
# this is for any other way of starting it. HOME is somewhere any uid can write.
ENV HOME=/tmp
USER 65532:65532
