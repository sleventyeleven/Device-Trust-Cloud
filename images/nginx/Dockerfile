# nginx in front of step-ca: passes /scep/* and nothing else. Pinned by digest
# (the tag is for the reader; see ../README.md for how to refresh it).
FROM nginx:1.30.8-alpine3.24-slim@sha256:e9eaa7298465eab06d618c51556fdcf3fb5061f9ff40bd28ee898fbd7ee7f900

# The official image renders /etc/nginx/templates/*.template at start,
# replacing only the variables named by the filter. Everything else ($host and
# the rest) is left for nginx. The output goes under /tmp so that nothing else
# needs to be writable.
ENV NGINX_ENVSUBST_FILTER=^DTW_ \
    NGINX_ENVSUBST_OUTPUT_DIR=/tmp/dtw-conf \
    DTW_SCEP_PROVISIONER=device-trust-scep
COPY nginx.conf /etc/nginx/nginx.conf
COPY default.conf.template /etc/nginx/templates/default.conf.template
COPY --chmod=755 05-dtw-prepare.sh /docker-entrypoint.d/05-dtw-prepare.sh
# The stock server block listens on port 80, which an unprivileged user cannot bind.
# The sed strips carriage returns from the script, in case a Windows checkout
# converted its line endings ("#!/bin/sh" followed by CR is not an interpreter).
RUN rm -f /etc/nginx/conf.d/default.conf \
 && sed -i 's/\r$//' /docker-entrypoint.d/05-dtw-prepare.sh

# Not root. The only port is 8080 (no EXPOSE line: with it, this BuildKit gives the
# same content a different digest on every build), so no capability is needed.
USER 101:101
