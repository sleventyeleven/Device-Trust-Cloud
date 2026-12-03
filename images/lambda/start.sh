#!/bin/sh
# Start the webhook, step-ca and nginx inside one Lambda environment, then supervise them.
# Lambda gives a read-only root filesystem, a writable /tmp and an unprivileged user.
#
# Where the configuration comes from:
#   DTW_SSM_PREFIX set   `dtw bootstrap` reads the certificates and keys from Parameter Store and, unless the devices are in the
#                        datastore (DTW_DEVICES_FROM_STORE), the device list from
#                        Secrets Manager, puts the decrypter into $CA_JSON, and writes /tmp/cfg (this is what Lambda uses)
#   otherwise            the files in the directory DTW_CFG_SRC (default /cfgsrc) are copied to /tmp/cfg. This is for local
#                        tests with a mounted directory
set -eu
umask 077
log() { printf '%s dtw-start: %s\n' "$(date -u +%H:%M:%S.%3N 2>/dev/null || date -u +%H:%M:%S)" "$*" >&2; }

CFG=/tmp/cfg
mkdir -p "$CFG" /tmp/dtw-conf
if [ -n "${DTW_SSM_PREFIX:-}" ]; then
  dtw bootstrap -out "$CFG"
else
  cp "${DTW_CFG_SRC:-/cfgsrc}"/* "$CFG"/
fi
log "configuration ready ($(ls "$CFG" | wc -l) files)"

envsubst '${DTW_SCEP_PROVISIONER}' < /etc/nginx/templates/default.conf.template > /tmp/dtw-conf/default.conf

# A static ca.json cannot hold a webhook signing secret, so step-ca signs with an empty key and the webhook accepts it.
# The webhook listens on loopback inside this environment only.
#
# The device list is the file bootstrap wrote or, with DTW_DEVICES_FROM_STORE set (no file is written), the datastore;
# serve reads that variable and DTW_DEVICE_CACHE, DTW_LEDGER_RETENTION and DTW_CERT_LIFETIME from the environment itself.
# With both a file and the variable it refuses to start, and so it does with neither, so a mistake cannot serve a
# different list than intended.
if [ -f "$CFG/devices.csv" ]; then set -- -devices "$CFG/devices.csv"; else set --; fi
dtw serve -listen 127.0.0.1:8081 \
  -tls-cert "$CFG/webhook-chain.crt" -tls-key "$CFG/webhook.key" "$@" \
  -enroll-provisioner "$DTW_SCEP_PROVISIONER" -renew-provisioner "$DTW_RENEW_PROVISIONER" -no-signing-secret &
WH=$!
step-ca "$CFG/ca.json" --password-file /dev/null &
SC=$!
nginx -g 'daemon off;' &
NG=$!
log "started webhook=$WH step-ca=$SC nginx=$NG"

# If any of the three dies, stop the others and exit non-zero, so Lambda discards this environment.
while :; do
  for p in $WH $SC $NG; do
    kill -0 "$p" 2>/dev/null || { log "process $p exited"; kill $WH $SC $NG 2>/dev/null || true; exit 1; }
  done
  sleep 1
done
