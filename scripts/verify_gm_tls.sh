#!/usr/bin/env bash
# Live GM/T 0024 (TLCP 1.1 / NTLS) dual-certificate handshake & /healthz probe.
#
# Usage:
#   ./scripts/verify_gm_tls.sh [host:port] [ca_cert_path] [server_name] [http_path]
#
# Runs scripts/gmprobe inside the pinned Go container to establish a strict
# GM/T 0024 TLCP 1.1 handshake against a Tengine + Tongsuo reverse proxy and
# asserts:
#   1. Protocol is TLCP 1.1 (0x0101 / GM/T 0024)
#   2. Cipher suite uses SM2 + SM4 + SM3 (ECC/ECDHE-SM2-SM4-GCM/CBC-SM3)
#   3. Dual SM2 certificates (sign + enc) verify against ca.crt
#   4. HTTP GET /healthz over the GM TLS tunnel returns 200 OK
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
target="${1:-127.0.0.1:8443}"
target="${target#https://}"
target="${target#http://}"
target="${target%%/*}"
ca_cert="${2:-${repo_root}/deploy/tls/gm/certs/ca.crt}"
server_name="${3:-localhost}"
http_path="${4:-/healthz}"

go_image="${GO_IMAGE:-golang:1.26-alpine@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe}"
go_proxy="${GO_PROXY:-https://goproxy.cn,direct}"

if [[ ! -f "$ca_cert" ]]; then
  printf 'FAIL: CA certificate not found at %s (run ./scripts/gen_gm_certs.sh first)\n' "$ca_cert" >&2
  exit 1
fi
ca_dir="$(cd "$(dirname "$ca_cert")" && pwd)"
ca_base="$(basename "$ca_cert")"

host_part="${target%:*}"
port_part="${target##*:}"
connect_target="$target"
docker_net_args=()
if [[ "$host_part" == "127.0.0.1" || "$host_part" == "localhost" ]]; then
  if [[ "$(uname -s)" == "Linux" ]]; then
    docker_net_args+=(--network=host)
  else
    docker_net_args+=(--add-host=host.docker.internal:host-gateway)
    connect_target="host.docker.internal:${port_part}"
  fi
fi

docker run --rm "${docker_net_args[@]}" \
  -v "${repo_root}/scripts/gmprobe:/probe" -w /probe \
  -v "${ca_dir}:/certs:ro" \
  -v rag-go-modcache:/go/pkg/mod \
  -v rag-go-buildcache:/root/.cache/go-build \
  -e GOPROXY="$go_proxy" \
  "$go_image" \
  go run . -addr "$connect_target" -server-name "$server_name" -ca "/certs/${ca_base}" -path "$http_path"
