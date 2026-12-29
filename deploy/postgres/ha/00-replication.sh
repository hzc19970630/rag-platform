#!/usr/bin/env bash
# Initializes physical replication role, slot, and pg_hba rules on pg-primary.
set -euo pipefail

REPL_USER="${POSTGRES_REPLICATION_USER:-replicator}"
REPL_PASSWORD="${POSTGRES_REPLICATION_PASSWORD:-change-me-repl-local}"
REPL_SLOT="${POSTGRES_REPLICATION_SLOT:-standby_1}"

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$POSTGRES_DB" \
  -v repl_user="$REPL_USER" \
  -v repl_password="$REPL_PASSWORD" \
  -v repl_slot="$REPL_SLOT" <<'SQL'
SELECT CASE
  WHEN EXISTS (SELECT 1 FROM pg_roles WHERE rolname = :'repl_user') THEN
    format('ALTER ROLE %I WITH REPLICATION LOGIN PASSWORD %L', :'repl_user', :'repl_password')
  ELSE
    format('CREATE ROLE %I WITH REPLICATION LOGIN PASSWORD %L', :'repl_user', :'repl_password')
END \gexec

SELECT pg_create_physical_replication_slot(:'repl_slot')
WHERE NOT EXISTS (
  SELECT 1 FROM pg_replication_slots WHERE slot_name = :'repl_slot'
);
SQL

{
  echo "host replication ${REPL_USER} all scram-sha-256"
  echo "host all all all scram-sha-256"
} >> "$PGDATA/pg_hba.conf"

echo "HA PostgreSQL replication user and slot configured"
