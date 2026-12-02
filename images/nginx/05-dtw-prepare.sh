#!/bin/sh
# Runs before the image's other entrypoint scripts. The envsubst step renders
# the template into a directory that has to exist already, and this image's
# only writable place is /tmp (a tmpfs, or a volume the platform mounts there).
set -eu
mkdir -p "${NGINX_ENVSUBST_OUTPUT_DIR:-/tmp/dtw-conf}"
