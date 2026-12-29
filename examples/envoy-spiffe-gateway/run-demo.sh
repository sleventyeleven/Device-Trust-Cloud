#!/usr/bin/env bash
# Drive the full A-E test matrix against the Envoy SPIFFE gateway and print a
# labelled report. Brings the stack up, runs the matrix, tears it down.
#
#   ./run-demo.sh                 # full lifecycle, pretty report
#   KEEP_UP=1 ./run-demo.sh       # leave the stack running afterwards
#
# The client is OpenSSL's s_client (not curl): it is cross-platform and
# presents PEM client certs reliably, and its handshake errors are exactly the
# X.509 failure reasons we want to show (verify error 20 = untrusted issuer,
# 10 = expired, and the "no certificate" alert).
#
# Requires: docker (with compose) and openssl.
set -uo pipefail
export MSYS_NO_PATHCONV=1 MSYS2_ARG_CONV_EXCL='*'
cd "$(dirname "$0")"

HOST=localhost
PORT=10000
CA=certs/trust-bundle.crt
DC="docker compose"

hr(){ printf '%s\n' "----------------------------------------------------------------------"; }

# Fire one HTTP GET at the gateway over mTLS with the given client cert (if
# any) and report the outcome: the HTTP status line if the handshake and
# request completed, otherwise the TLS failure reason.
# probe <label> <expect> <path> [cert-prefix]
probe(){
  local label="$1" expect="$2" path="$3" cp="${4:-}"
  local certargs=() resp http
  [ -n "$cp" ] && certargs=(-cert "certs/$cp.crt" -key "certs/$cp.key")
  resp="$(printf 'GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n' "$path" "$HOST" \
    | openssl s_client -connect "$HOST:$PORT" -servername "$HOST" -CAfile "$CA" \
        "${certargs[@]}" -quiet 2>&1)"
  http="$(printf '%s\n' "$resp" | grep -m1 '^HTTP/' | tr -d '\r')"
  printf '%-58s expect: %s\n' "$label" "$expect"
  if [ -n "$http" ]; then
    printf '   -> %s' "$http"
    # Show a snippet of the RBAC denial body so the 403 is unambiguous.
    printf '%s\n' "$resp" | grep -qi 'RBAC: access denied' && printf '   [body: "RBAC: access denied"]'
    printf '\n'
  else
    printf '   -> TLS REJECTED: %s\n' \
      "$(printf '%s\n' "$resp" | grep -iE 'verify error|alert|no (peer )?certificate|sslv3|tlsv1|handshake fail' | head -1 | sed 's/^[[:space:]]*//')"
  fi
  hr
}

echo "== 1. Generate the PKI (root -> intermediate -> gateway + agent SVIDs) =="
./gen-certs.sh
hr

echo "== 2. Start Envoy gateway + mock tool upstream =="
$DC up -d >/dev/null 2>&1
# Wait for the TLS listener to accept connections.
for i in $(seq 1 30); do
  (exec 3<>/dev/tcp/$HOST/$PORT) 2>/dev/null && { exec 3>&- 3<&-; break; }
  sleep 1
done
sleep 1
echo "gateway up on $HOST:$PORT"
hr

echo "== 3. Test matrix =="
hr
probe "A  reader -> /read_file   (in scope)"                   "200 allow"      /read_file  reader
probe "A2 writer -> /write_file  (in scope)"                   "200 allow"      /write_file writer
probe "B  reader -> /write_file  (authenticated, OUT of scope)" "403 RBAC deny"  /write_file reader
probe "C  no client certificate"                               "TLS reject"     /read_file
probe "D  rogue (forged SPIFFE id, untrusted CA)"              "TLS reject"     /read_file  rogue
probe "E  expired SVID (valid chain, past notAfter)"           "TLS reject"     /read_file  expired

echo "== 4. Envoy access log (only requests that passed mTLS appear here) =="
$DC logs gateway 2>&1 | grep -E 'spiffe=' | tail -10
hr

if [ "${KEEP_UP:-0}" = "1" ]; then
  echo "Stack left running (KEEP_UP=1). Stop it with: $DC down"
else
  echo "== 5. Tear down =="
  $DC down >/dev/null 2>&1
  echo "done."
fi
