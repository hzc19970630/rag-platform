#!/usr/bin/env bash
# Switch all canonical tenant RLS tables between the shadow and off policy layouts.
#   shadow: permissive tenant_shadow_allow policies + rls_shadow_write triggers enabled
#   off:    no policies, row-level security disabled, rls_shadow_write triggers disabled
# Enforce (0024 + 0065) is applied by `make migrate`/cmd/migrate, not by this script.
set -euo pipefail

mode="${1:-}"
case "$mode" in
  shadow|off) ;;
  *) echo "usage: $0 shadow|off" >&2; exit 2 ;;
esac

if [[ -f .env ]]; then
  set -a
  # shellcheck disable=SC1091
  . ./.env
  set +a
fi

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"
compose=(docker compose --env-file .env -f deploy/docker-compose/docker-compose.yml)

tenant_sql_array="$(python3 "$repo_root/scripts/rls_tables.py" --include-children --format sql-array)"
[[ -n "$tenant_sql_array" ]] || { echo "failed to load canonical RLS table list" >&2; exit 1; }

"${compose[@]}" exec -T postgres psql -U "${POSTGRES_USER:-rag_platform}" -d "${POSTGRES_DB:-rag_platform}" -v ON_ERROR_STOP=1 -v mode="$mode" <<SQL
SELECT set_config('app.rls_mode', :'mode', false);
DO \$\$
DECLARE
    tbl TEXT;
    target_mode TEXT := current_setting('app.rls_mode');
    tenant_tables TEXT[] := ARRAY[${tenant_sql_array}];
BEGIN
    FOREACH tbl IN ARRAY tenant_tables LOOP
        EXECUTE format('DROP POLICY IF EXISTS tenant_isolation ON %I', tbl);
        EXECUTE format('DROP POLICY IF EXISTS tenant_shadow_allow ON %I', tbl);
        IF target_mode = 'shadow' THEN
            EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', tbl);
            EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', tbl);
            EXECUTE format('CREATE POLICY tenant_shadow_allow ON %I FOR ALL TO PUBLIC USING (true) WITH CHECK (true)', tbl);
            IF EXISTS (
                SELECT 1
                FROM pg_trigger t
                JOIN pg_class c ON c.oid = t.tgrelid
                JOIN pg_namespace n ON n.oid = c.relnamespace
                WHERE n.nspname = 'public'
                  AND c.relname = tbl
                  AND t.tgname = 'rls_shadow_write'
                  AND NOT t.tgisinternal
            ) THEN
                EXECUTE format('ALTER TABLE %I ENABLE TRIGGER rls_shadow_write', tbl);
            END IF;
        ELSE
            EXECUTE format('ALTER TABLE %I DISABLE ROW LEVEL SECURITY', tbl);
            EXECUTE format('ALTER TABLE %I NO FORCE ROW LEVEL SECURITY', tbl);
            IF EXISTS (
                SELECT 1
                FROM pg_trigger t
                JOIN pg_class c ON c.oid = t.tgrelid
                JOIN pg_namespace n ON n.oid = c.relnamespace
                WHERE n.nspname = 'public'
                  AND c.relname = tbl
                  AND t.tgname = 'rls_shadow_write'
                  AND NOT t.tgisinternal
            ) THEN
                EXECUTE format('ALTER TABLE %I DISABLE TRIGGER rls_shadow_write', tbl);
            END IF;
        END IF;
    END LOOP;
END
\$\$;

SELECT 'rls_mode=' || current_setting('app.rls_mode');
SQL

echo "RLS policies switched to $mode; restart api and worker if TENANT_RLS_MODE changed"
