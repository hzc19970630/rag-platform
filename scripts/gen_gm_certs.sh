#!/usr/bin/env bash
# Generate a local/test GM/T 0024 (TLCP) SM2 CA + dual-certificate pair
# (server_sign + server_enc) using a Tongsuo container image.
#
# Usage:
#   ./scripts/gen_gm_certs.sh [out_dir] [common_name]
#
# Never commit generated private keys; deploy/tls/gm/certs/ is gitignored.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
out_dir="${1:-${repo_root}/deploy/tls/gm/certs}"
cn="${2:-rag-gm.local}"
tongsuo_image="${GM_TONGSUO_IMAGE:-ghcr.io/alibaba/tengine:3.2.0@sha256:8b0cd268ed04205ea6da4e98a7779acf0a386a323f2c47eb99c7938fb980f325}"

mkdir -p "$out_dir"
out_dir_abs="$(cd "$out_dir" && pwd)"

# Use OpenSSL 3.x / Tongsuo inside the Tengine GM image (supports SM2 + SM3).
docker run --rm --entrypoint sh -v "${out_dir_abs}:/certs" -w /certs "$tongsuo_image" -eu -c '
  OPENSSL_BIN="$(command -v openssl || command -v tongsuo || true)"
  if [ -z "$OPENSSL_BIN" ]; then
    for cand in /usr/local/tongsuo/bin/openssl /opt/tongsuo/bin/openssl /usr/bin/openssl; do
      if [ -x "$cand" ]; then OPENSSL_BIN="$cand"; break; fi
    done
  fi
  if [ -z "$OPENSSL_BIN" ]; then
    echo "ERROR: could not find Tongsuo openssl binary in image" >&2
    exit 1
  fi

  CN="'"$cn"'"

  cat > /tmp/gm_ext.cnf <<EOF
[v3_ca]
basicConstraints = critical,CA:TRUE
keyUsage = critical,keyCertSign,cRLSign
subjectKeyIdentifier = hash

[v3_sign]
basicConstraints = CA:FALSE
keyUsage = critical,digitalSignature,nonRepudiation
extendedKeyUsage = serverAuth
subjectAltName = DNS:${CN},DNS:localhost,IP:127.0.0.1

[v3_enc]
basicConstraints = CA:FALSE
keyUsage = critical,keyEncipherment,dataEncipherment,keyAgreement
extendedKeyUsage = serverAuth
subjectAltName = DNS:${CN},DNS:localhost,IP:127.0.0.1
EOF

  # 1. SM2 Root CA (GM/T 0009 default distid=1234567812345678)
  "$OPENSSL_BIN" ecparam -name SM2 -genkey -noout -out ca.key
  "$OPENSSL_BIN" req -new -x509 -sm3 -sigopt distid:1234567812345678 \
    -key ca.key -days 3650 \
    -subj "/C=CN/O=RAG-Platform/CN=RAG-Platform GM Test CA" \
    -config /tmp/gm_ext.cnf -extensions v3_ca -out ca.crt

  # 2. Server SM2 Signing Certificate (server_sign)
  "$OPENSSL_BIN" ecparam -name SM2 -genkey -noout -out server_sign.key
  "$OPENSSL_BIN" req -new -sm3 -sigopt distid:1234567812345678 \
    -key server_sign.key \
    -subj "/C=CN/O=RAG-Platform/CN=${CN}" -out server_sign.csr
  "$OPENSSL_BIN" x509 -req -sm3 -sigopt distid:1234567812345678 \
    -vfyopt distid:1234567812345678 \
    -in server_sign.csr -CA ca.crt -CAkey ca.key \
    -CAcreateserial -days 825 -extfile /tmp/gm_ext.cnf -extensions v3_sign \
    -out server_sign.crt

  # 3. Server SM2 Encryption Certificate (server_enc)
  "$OPENSSL_BIN" ecparam -name SM2 -genkey -noout -out server_enc.key
  "$OPENSSL_BIN" req -new -sm3 -sigopt distid:1234567812345678 \
    -key server_enc.key \
    -subj "/C=CN/O=RAG-Platform/CN=${CN}" -out server_enc.csr
  "$OPENSSL_BIN" x509 -req -sm3 -sigopt distid:1234567812345678 \
    -vfyopt distid:1234567812345678 \
    -in server_enc.csr -CA ca.crt -CAkey ca.key \
    -CAcreateserial -days 825 -extfile /tmp/gm_ext.cnf -extensions v3_enc \
    -out server_enc.crt

  rm -f server_sign.csr server_enc.csr ca.srl /tmp/gm_ext.cnf
  chmod 600 ca.key server_sign.key server_enc.key
  chmod 644 ca.crt server_sign.crt server_enc.crt

  # Self-verify both leaf certs against CA before exiting.
  "$OPENSSL_BIN" verify -vfyopt distid:1234567812345678 -CAfile ca.crt server_sign.crt
  "$OPENSSL_BIN" verify -vfyopt distid:1234567812345678 -CAfile ca.crt server_enc.crt
'

printf 'Generated GM/T 0024 SM2 CA + dual certificates in %s\n' "$out_dir_abs"
