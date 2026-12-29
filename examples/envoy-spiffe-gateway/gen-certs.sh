#!/usr/bin/env bash
# Generate a tiny PKI that MIRRORS this project's real trust hierarchy, so the
# Envoy SPIFFE gateway PoC exercises the same shape of trust chain the cloud
# deployment uses:
#
#   Root CA  (RSA 4096)            <- the trust anchor (in cloud: Google Cloud
#     |                               CAS / step-ca root, variables.tf
#     |                               root_ca_key_algorithm = RSA_PKCS1_4096)
#   Intermediate CA (RSA 2048)     <- the only CA that signs leaves (in cloud:
#     |                               the intermediate step-ca signs against;
#     |                               variables.tf intermediate_ca_key_algorithm
#     |                               = RSA_PKCS1_2048)
#     +-- gateway server cert        spiffe://.../gateway       (serverAuth)
#     +-- agent "reader"  X509-SVID  spiffe://.../agent/reader  (client+serverAuth)
#     +-- agent "writer"  X509-SVID  spiffe://.../agent/writer  (client+serverAuth)
#     +-- EXPIRED agent   X509-SVID  spiffe://.../agent/reader  (already past notAfter)
#
#   Rogue Root/Intermediate        <- an attacker's OWN untrusted CA that
#     +-- rogue agent                forges spiffe://.../agent/writer but does
#                                    NOT chain to our root.
#
# The leaf agent certs follow the SPIFFE X.509-SVID specification:
#   - basicConstraints CA:FALSE
#   - keyUsage: digitalSignature (+keyEncipherment for RSA key exchange),
#     and NOT keyCertSign / cRLSign
#   - extendedKeyUsage: clientAuth AND serverAuth
#   - subjectAltName: exactly one URI = the SPIFFE ID
# See https://github.com/spiffe/spiffe/blob/main/standards/X509-SVID.md
#
# In production you mint these from step-ca / SPIRE off the SAME intermediate;
# OpenSSL is used here only so the PoC runs anywhere with zero extra tooling.
# The resulting X.509-SVID is identical in shape.
set -euo pipefail
# Stop Git-Bash/MSYS from rewriting "/CN=..." and "spiffe://..." into Windows paths.
export MSYS_NO_PATHCONV=1 MSYS2_ARG_CONV_EXCL='*'
cd "$(dirname "$0")"
mkdir -p certs
cd certs

TD="agents.device-trust.example"   # our SPIFFE trust domain

# ---- Root CA -------------------------------------------------------------
openssl req -x509 -newkey rsa:4096 -nodes -keyout root-ca.key -out root-ca.crt \
  -days 3650 -subj "/CN=Device-Trust Root CA ($TD)" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign" >/dev/null 2>&1

# ---- Intermediate CA (signed by root) ------------------------------------
openssl req -newkey rsa:2048 -nodes -keyout int-ca.key -out int-ca.csr \
  -subj "/CN=Device-Trust Intermediate CA" >/dev/null 2>&1
cat > ext-int.cnf <<EOF
basicConstraints=critical,CA:TRUE,pathlen:0
keyUsage=critical,keyCertSign,cRLSign
EOF
openssl x509 -req -in int-ca.csr -CA root-ca.crt -CAkey root-ca.key \
  -CAcreateserial -out int-ca.crt -days 1825 -extfile ext-int.cnf >/dev/null 2>&1

# ---- Rogue Root + Intermediate (attacker-controlled, NOT in our bundle) --
openssl req -x509 -newkey rsa:2048 -nodes -keyout rogue-root.key -out rogue-root.crt \
  -days 3650 -subj "/CN=Rogue Root CA" \
  -addext "basicConstraints=critical,CA:TRUE" >/dev/null 2>&1

# Helper: make a CSR with an EC-free RSA key.
mkcsr() { openssl req -newkey rsa:2048 -nodes -keyout "$1.key" -out "$1.csr" -subj "$2" >/dev/null 2>&1; }

# Helper: sign a leaf off the given CA prefix with an SVID/server ext file.
# sign <name> <ca-prefix> <extfile> [extra x509 args...]
sign() {
  local name="$1" ca="$2" ext="$3"; shift 3
  openssl x509 -req -in "$name.csr" -CA "$ca.crt" -CAkey "$ca.key" \
    -CAcreateserial -out "$name.crt" -extfile "$ext" "$@" >/dev/null 2>&1
  rm -f "$name.csr"
}

# ---- Gateway server cert (off intermediate) ------------------------------
cat > ext-gateway.cnf <<EOF
subjectAltName=URI:spiffe://$TD/gateway,DNS:localhost
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
EOF
mkcsr gateway "/CN=envoy-spiffe-gateway"; sign gateway int-ca ext-gateway.cnf -days 90

# ---- Agent SVID ext files (X509-SVID shape) ------------------------------
svid_ext() { # <file> <spiffe-id>
  cat > "$1" <<EOF
subjectAltName=URI:$2
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=clientAuth,serverAuth
EOF
}

svid_ext ext-reader.cnf "spiffe://$TD/agent/reader"
svid_ext ext-writer.cnf "spiffe://$TD/agent/writer"

# Short-lived by design: 1 day. In production these are minutes-to-an-hour.
mkcsr reader "/CN=agent-reader"; sign reader int-ca ext-reader.cnf -days 1
mkcsr writer "/CN=agent-writer"; sign writer int-ca ext-writer.cnf -days 1

# ---- Rogue agent: forges the writer SPIFFE ID, signed by the ROGUE root --
mkcsr rogue "/CN=agent-writer"; sign rogue rogue-root ext-writer.cnf -days 1

# ---- Expired agent: real chain + valid SPIFFE ID, but past notAfter ------
mkcsr expired "/CN=agent-reader"
sign expired int-ca ext-reader.cnf \
  -not_before 20250101000000Z -not_after 20250102000000Z

# ---- Trust bundle Envoy validates clients against: intermediate + root ----
# (same ordering the cloud mtls gateway uses: leaf's issuer first, then root)
cat int-ca.crt root-ca.crt > trust-bundle.crt

rm -f ext-*.cnf *.srl int-ca.csr
echo "PKI generated in $(pwd):"
for c in root-ca int-ca gateway reader writer rogue expired; do
  printf "  %-10s %s\n" "$c" \
    "$(openssl x509 -in $c.crt -noout -subject -ext subjectAltName 2>/dev/null | tr '\n' ' ' | sed 's/  */ /g')"
done
echo "  trust-bundle.crt = int-ca.crt + root-ca.crt (what Envoy loads as the client CA)"
