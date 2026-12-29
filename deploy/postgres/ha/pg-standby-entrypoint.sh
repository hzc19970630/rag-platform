#!/usr/bin/env bash
# Bootstraps pg-standby via pg_basebackup on first start, then starts PostgreSQL
# using the shared archive and streaming standby settings.
set -euo pipefail

PGDATA="${PGDATA:-/var/lib/postgresql/data}"
PRIMARY_HOST="${PG_PRIMARY_HOST:-pg-primary}"
PRIMARY_PORT="${PG_PRIMARY_PORT:-5432}"
REPL_USER="${POSTGRES_REPLICATION_USER:-replicator}"
REPL_PASSWORD="${POSTGRES_REPLICATION_PASSWORD:-change-me-repl-local}"
REPL_SLOT="${POSTGRES_REPLICATION_SLOT:-standby_1}"
ARCHIVE_DIR="${POSTGRES_WAL_ARCHIVE_DIR:-/var/lib/postgresql/wal_archive}"

mkdir -p "$PGDATA" "$ARCHIVE_DIR"
chown -R postgres:postgres "$PGDATA" "$ARCHIVE_DIR"
chmod 700 "$PGDATA" "$ARCHIVE_DIR"

if [[ ! -s "$PGDATA/PG_VERSION" ]]; then
  echo "Waiting for ${PRIMARY_HOST}:${PRIMARY_PORT} to finish initialization..."
  ready=0
  for _ in $(seq 1 90); do
    if PGPASSWORD="$POSTGRES_PASSWORD" psql -h "$PRIMARY_HOST" -p "$PRIMARY_PORT" \
      -U "$POSTGRES_USER" -d "$POSTGRES_DB" -tAc "SELECT 1 FROM pg_roles WHERE rolname = 'rag_app'" 2>/dev/null | grep -q '^1$'; then
      ready=1
      break
    fi
    sleep 1
  done
  if [[ "$ready" -ne 1 ]]; then
    echo "Timed out waiting for ${PRIMARY_HOST}:${PRIMARY_PORT}" >&2
    exit 1
  fi

  rm -rf "${PGDATA:?}"/*
  PGPASSWORD="$REPL_PASSWORD" gosu postgres pg_basebackup \
    -h "$PRIMARY_HOST" \
    -p "$PRIMARY_PORT" \
    -U "$REPL_USER" \
    -D "$PGDATA" \
    -Fp -Xs -P -R \
    -S "$REPL_SLOT"
  chmod 700 "$PGDATA"
fi

exec docker-entrypoint.sh "$@"
