#!/usr/bin/env bash
# Fails when a container image reference is not pinned by digest. The digest is
# the multi-arch index digest, so the same pin works on amd64 and arm64.
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root_dir"

failures=0

require_digest() {
  local source="$1" reference="$2"
  # Unwrap Compose default-value interpolation `${VAR:-repo:tag@sha256:...}` so
  # both plain references and overridable defaults must pin a digest.
  if [[ "$reference" =~ ^\$\{[^:]+:-(.+)\}$ ]]; then
    reference="${BASH_REMATCH[1]}"
  fi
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
  local source="$1" reference="$2"
  case "$reference" in
    redis:*|docker.io/library/redis:*|docker.io/redis:*)
      printf 'license policy violation in %s: %s (use BSD-3-Clause valkey/valkey instead of RSALv2/SSPLv1 redis)\n' "$source" "$reference" >&2
      failures=1
      ;;
  esac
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
    require_digest "$compose_file" "$reference"
    reject_restricted_redis "$compose_file" "$reference"
  done < <(sed -nE 's/^[[:space:]]+image:[[:space:]]*([^[:space:]#]+).*/\1/p' "$compose_file")
done

if [[ -f scripts/m4_backup_restore.sh ]]; then
  found_m4_image=0
  while IFS= read -r reference; do
    [[ -n "$reference" ]] || continue
    found_m4_image=1
    require_digest "scripts/m4_backup_restore.sh" "$reference"
  done < <(grep -oE 'paradedb/paradedb:[^"'\''[:space:]}]+' scripts/m4_backup_restore.sh)
  if [[ "$found_m4_image" -eq 0 ]]; then
    printf 'missing paradedb image pin in scripts/m4_backup_restore.sh\n' >&2
    failures=1
  fi
fi

for dockerfile in Dockerfile Dockerfile.mcp services/*/Dockerfile web/Dockerfile web/Dockerfile.prod; do
  [[ -f "$dockerfile" ]] || continue
  while IFS= read -r reference; do
    [[ -n "$reference" ]] || continue
    [[ "$reference" == "scratch" ]] && continue
    require_digest "$dockerfile" "$reference"
  done < <(sed -nE 's/^[[:space:]]*FROM[[:space:]]+(--platform=[^[:space:]]+[[:space:]]+)?([^[:space:]]+).*/\2/p' "$dockerfile")
done

while IFS= read -r reference; do
  [[ -n "$reference" ]] || continue
  require_digest "Makefile GO_IMAGE" "$reference"
done < <(sed -nE 's/^GO_IMAGE[[:space:]]*\?=[[:space:]]*([^[:space:]]+).*/\1/p' Makefile)

if [[ -f deploy/helm/rag-platform/values.yaml ]]; then
  while IFS= read -r reference; do
    [[ -n "$reference" ]] || continue
    require_digest "deploy/helm/rag-platform/values.yaml" "$reference"
    reject_restricted_redis "deploy/helm/rag-platform/values.yaml" "$reference"
  done < <(sed -nE 's/^[[:space:]]+image:[[:space:]]*([^[:space:]#]+).*/\1/p' deploy/helm/rag-platform/values.yaml)
fi

if [[ "$failures" -ne 0 ]]; then
  printf 'image pin check failed; use tag@sha256:<multi-arch digest>\n' >&2
  exit 1
fi
printf 'all image references are digest-pinned\n'
