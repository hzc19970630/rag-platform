#!/usr/bin/env bash
# Promotes pg-standby to read-write primary and rebuilds ParadeDB BM25 indexes
# whose custom index segments are not WAL-replicated across physical standbys.
set -euo pipefail

PGDATA="${PGDATA:-/var/lib/postgresql/data}"
DB_USER="${POSTGRES_USER:-rag_platform}"
DB_NAME="${POSTGRES_DB:-rag_ha}"

gosu postgres pg_ctl -D "$PGDATA" promote -W

in_recovery="t"
for _ in $(seq 1 30); do
  in_recovery="$(gosu postgres psql -U "$DB_USER" -d "$DB_NAME" -Atc "SELECT pg_is_in_recovery();" 2>/dev/null || echo "t")"
  if [[ "$in_recovery" == "f" ]]; then
    break
  fi
  sleep 0.2
done

if [[ "$in_recovery" != "f" ]]; then
  echo "pg-standby failed to exit recovery mode (pg_is_in_recovery=${in_recovery})" >&2
  exit 1
fi

gosu postgres psql -v ON_ERROR_STOP=1 -U "$DB_USER" -d "$DB_NAME" <<'SQL'
SELECT 'REINDEX INDEX ' || quote_ident(ns.nspname) || '.' || quote_ident(cl.relname) || ';'
FROM pg_class cl
JOIN pg_am am ON cl.relam = am.oid
JOIN pg_namespace ns ON ns.oid = cl.relnamespace
WHERE am.amname = 'bm25'
ORDER BY cl.relname \gexec
SQL

echo "pg-standby promoted and BM25 indexes rebuilt"
