#!/usr/bin/env bash
# Fails when a container image reference is not pinned by digest. The digest is
# the multi-arch index digest, so the same pin works on amd64 and arm64.
# Pass --strict-no-agpl to additionally fail on AGPL-licensed image references
# (paradedb/paradedb, pgsty/minio, minio/minio, minio/mc, bitnami/minio, grafana/grafana).
set -euo pipefail

strict_no_agpl=0
for arg in "$@"; do
  case "$arg" in
    --strict-no-agpl)
      strict_no_agpl=1
      ;;
    -h|--help)
      printf 'Usage: %s [--strict-no-agpl]\n' "$0"
      exit 0
      ;;
    *)
      printf 'unknown argument: %s\n' "$arg" >&2
      exit 2
      ;;
  esac
done

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root_dir"

failures=0

unwrap_reference() {
  local ref="$1"
  if [[ "$ref" == \"*\" && "$ref" == *\" ]]; then
    ref="${ref#\"}"
    ref="${ref%\"}"
  elif [[ "$ref" == \'*\' && "$ref" == *\' ]]; then
    ref="${ref#\'}"
    ref="${ref%\'}"
  fi
  # Unwrap Compose/shell default-value interpolation `${VAR:-repo:tag@sha256:...}` so
  # both plain references and overridable defaults are validated by every policy check.
  while [[ "$ref" =~ ^\$\{[^:]+:-(.+)\}$ ]]; do
    ref="${BASH_REMATCH[1]}"
  done
  printf '%s' "$ref"
}

require_digest() {
  local source="$1" reference
  reference="$(unwrap_reference "$2")"
  if [[ "$reference" == *":latest" ]] || [[ "$reference" == *":latest@"* ]]; then
    printf 'floating :latest tag in %s: %s\n' "$source" "$reference" >&2
    failures=1
  fi
  if [[ "$reference" != *"@sha256:"* ]]; then
    printf 'unpinned image in %s: %s\n' "$source" "$reference" >&2
    failures=1
  fi
}

reject_restricted_redis() {
  local source="$1" reference normalized
  reference="$(unwrap_reference "$2")"
  normalized="${reference#docker.io/}"
  normalized="${normalized#index.docker.io/}"
  normalized="${normalized#registry-1.docker.io/}"
  case "$normalized" in
    redis:*|redis@*|library/redis:*|library/redis@*|*/library/redis:*|*/library/redis@*)
      printf 'license policy violation in %s: %s (use BSD-3-Clause valkey/valkey instead of RSALv2/SSPLv1 redis)\n' "$source" "$reference" >&2
      failures=1
      ;;
  esac
}

reject_agpl_image() {
  [[ "$strict_no_agpl" -eq 1 ]] || return 0
  local source="$1" reference normalized
  reference="$(unwrap_reference "$2")"
  normalized="${reference#docker.io/}"
  normalized="${normalized#index.docker.io/}"
  normalized="${normalized#registry-1.docker.io/}"
  case "$normalized" in
    paradedb/paradedb:*|paradedb/paradedb@*|*/paradedb/paradedb:*|*/paradedb/paradedb@*|\
    pgsty/minio:*|pgsty/minio@*|*/pgsty/minio:*|*/pgsty/minio@*|\
    minio/minio:*|minio/minio@*|*/minio/minio:*|*/minio/minio@*|\
    minio/mc:*|minio/mc@*|*/minio/mc:*|*/minio/mc@*|\
    bitnami/minio:*|bitnami/minio@*|*/bitnami/minio:*|*/bitnami/minio@*|\
    grafana/grafana:*|grafana/grafana@*|*/grafana/grafana:*|*/grafana/grafana@*|\
    grafana/grafana-oss:*|grafana/grafana-oss@*|*/grafana/grafana-oss:*|*/grafana/grafana-oss@*)
      printf 'AGPL license policy violation in %s: %s (--strict-no-agpl)\n' "$source" "$reference" >&2
      failures=1
      ;;
  esac
}

check_image_ref() {
  local source="$1" reference="$2"
  require_digest "$source" "$reference"
  reject_restricted_redis "$source" "$reference"
  reject_agpl_image "$source" "$reference"
}

shopt -s nullglob
for compose_file in deploy/docker-compose/*.yml deploy/tls/*.yml deploy/tls/*/*.yml; do
  # The release overlay intentionally references repo-built images by version
  # tag; production pins them with RAG_API_IMAGE/RAG_DOCREADER_IMAGE@sha256.
  # Base compose files, TLS overlays, and third-party images remain digest-pinned.
  if [[ "$(basename "$compose_file")" == "release.compose.yml" ]]; then
    continue
  fi
  while IFS= read -r reference; do
    [[ -n "$reference" ]] || continue
    check_image_ref "$compose_file" "$reference"
  done < <(sed -nE 's/^[[:space:]]+image:[[:space:]]*([^[:space:]#]+).*/\1/p' "$compose_file")
done

for ha_file in deploy/ha/*.yaml; do
  while IFS= read -r reference; do
    [[ -n "$reference" ]] || continue
    check_image_ref "$ha_file" "$reference"
  done < <(sed -nE 's/^[[:space:]]+(image|imageName):[[:space:]]*([^[:space:]#]+).*/\2/p' "$ha_file")
done

if [[ -f scripts/m4_backup_restore.sh ]]; then
  found_m4_image=0
  while IFS= read -r reference; do
    [[ -n "$reference" ]] || continue
    found_m4_image=1
    check_image_ref "scripts/m4_backup_restore.sh" "$reference"
  done < <(sed -nE 's/^[[:space:]]*paradedb_image=([^#[:space:]]+).*/\1/p' scripts/m4_backup_restore.sh)
  if [[ "$found_m4_image" -eq 0 ]]; then
    printf 'missing paradedb_image pin in scripts/m4_backup_restore.sh\n' >&2
    failures=1
  fi
fi

if [[ -f scripts/gen_gm_certs.sh ]]; then
  found_gm_image=0
  while IFS= read -r reference; do
    [[ -n "$reference" ]] || continue
    found_gm_image=1
    check_image_ref "scripts/gen_gm_certs.sh" "$reference"
  done < <(sed -nE 's/^[[:space:]]*tongsuo_image=([^#[:space:]]+).*/\1/p' scripts/gen_gm_certs.sh)
  if [[ "$found_gm_image" -eq 0 ]]; then
    printf 'missing tongsuo_image pin in scripts/gen_gm_certs.sh\n' >&2
    failures=1
  fi
fi

for dockerfile in Dockerfile Dockerfile.mcp services/*/Dockerfile web/Dockerfile web/Dockerfile.prod; do
  [[ -f "$dockerfile" ]] || continue
  while IFS= read -r reference; do
    [[ -n "$reference" ]] || continue
    [[ "$reference" == "scratch" ]] && continue
    check_image_ref "$dockerfile" "$reference"
  done < <(sed -nE 's/^[[:space:]]*FROM[[:space:]]+(--platform=[^[:space:]]+[[:space:]]+)?([^[:space:]]+).*/\2/p' "$dockerfile")
done

for make_var in GO_IMAGE OBSERVABILITY_IMAGE; do
  found_make_var=0
  while IFS= read -r reference; do
    [[ -n "$reference" ]] || continue
    found_make_var=1
    check_image_ref "Makefile ${make_var}" "$reference"
  done < <(sed -nE "s/^${make_var}[[:space:]]*\?=[[:space:]]*([^[:space:]#]+).*/\1/p" Makefile)
  if [[ "$found_make_var" -eq 0 ]]; then
    printf 'missing %s pin in Makefile\n' "$make_var" >&2
    failures=1
  fi
done

if [[ -f .github/workflows/ci.yml ]]; then
  found_pg_vanilla=0
  while IFS= read -r reference; do
    [[ -n "$reference" ]] || continue
    found_pg_vanilla=1
    check_image_ref ".github/workflows/ci.yml PG_VANILLA_IMAGE" "$reference"
  done < <(sed -nE 's/^[[:space:]]*PG_VANILLA_IMAGE=([^#[:space:]]+).*/\1/p' .github/workflows/ci.yml)
  if [[ "$found_pg_vanilla" -eq 0 ]]; then
    printf 'missing PG_VANILLA_IMAGE pin in .github/workflows/ci.yml\n' >&2
    failures=1
  fi

  found_ci_prom=0
  while IFS= read -r reference; do
    [[ -n "$reference" ]] || continue
    found_ci_prom=1
    check_image_ref ".github/workflows/ci.yml prom/prometheus" "$reference"
  done < <(grep -oE 'prom/prometheus:[^"'\''[:space:]#]+' .github/workflows/ci.yml)
  if [[ "$found_ci_prom" -eq 0 ]]; then
    printf 'missing prom/prometheus pin in .github/workflows/ci.yml\n' >&2
    failures=1
  fi
fi

for helm_values in deploy/helm/rag-platform/values*.yaml; do
  while IFS= read -r reference; do
    [[ -n "$reference" ]] || continue
    check_image_ref "$helm_values" "$reference"
  done < <(sed -nE 's/^[[:space:]]+image:[[:space:]]*([^[:space:]#]+).*/\1/p' "$helm_values")
done

if [[ "$failures" -ne 0 ]]; then
  printf 'image pin check failed; use tag@sha256:<multi-arch digest>\n' >&2
  exit 1
fi
if [[ "$strict_no_agpl" -eq 1 ]]; then
  printf 'all image references are digest-pinned and AGPL-free\n'
else
  printf 'all image references are digest-pinned\n'
fi
