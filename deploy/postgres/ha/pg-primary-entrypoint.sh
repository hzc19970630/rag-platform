#!/usr/bin/env bash
# Ensures the WAL archive directory is writable by postgres before delegating to
# the official image entrypoint.
set -euo pipefail

archive_dir="${POSTGRES_WAL_ARCHIVE_DIR:-/var/lib/postgresql/wal_archive}"
mkdir -p "$archive_dir"
chown -R postgres:postgres "$archive_dir"
chmod 700 "$archive_dir"

exec docker-entrypoint.sh "$@"
