# Tools for the one-off PKI steps (scripts/pki.sh): the Smallstep CLI with the
# KMS plugin, so nothing has to be installed on the operator's machine. Not
# part of the running service.
FROM debian:bookworm-slim
ARG TARGETARCH=amd64
ARG STEP_VERSION=0.31.0
ARG KMS_PLUGIN_VERSION=0.17.0
RUN apt-get update \
 && apt-get install -y --no-install-recommends curl ca-certificates openssl libpcsclite1 \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /tmp/dl
# Both archives are checked against the checksums.txt each release publishes.
RUN set -e; \
    f=step_linux_${STEP_VERSION}_${TARGETARCH}.tar.gz; \
    curl -fsSL -O https://github.com/smallstep/cli/releases/download/v${STEP_VERSION}/$f; \
    curl -fsSL -O https://github.com/smallstep/cli/releases/download/v${STEP_VERSION}/checksums.txt; \
    grep " $f\$" checksums.txt | sha256sum -c -; \
    tar -xzf $f; cp step_${STEP_VERSION}/bin/step /usr/local/bin/step; \
    rm -rf /tmp/dl/*; \
    f=step-kms-plugin_${KMS_PLUGIN_VERSION}_linux_${TARGETARCH}.tar.gz; \
    curl -fsSL -O https://github.com/smallstep/step-kms-plugin/releases/download/v${KMS_PLUGIN_VERSION}/$f; \
    curl -fsSL -O https://github.com/smallstep/step-kms-plugin/releases/download/v${KMS_PLUGIN_VERSION}/checksums.txt; \
    grep " $f\$" checksums.txt | sha256sum -c -; \
    tar -xzf $f; cp step-kms-plugin_${KMS_PLUGIN_VERSION}/step-kms-plugin /usr/local/bin/step-kms-plugin; \
    rm -rf /tmp/dl/*
WORKDIR /work
