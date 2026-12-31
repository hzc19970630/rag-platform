#!/usr/bin/env bash
# Original M13 A1.2 (delivered): create the RLS runtime roles and grant their privileges.
# Idempotent, safe to re-run against an existing database. Passwords come from
# the environment (or .env): RAG_APP_DB_PASSWORD / RAG_MAINTENANCE_DB_PASSWORD.
set -euo pipefail

caller_rag_app_db_password="${RAG_APP_DB_PASSWORD:-}"
caller_rag_maintenance_db_password="${RAG_MAINTENANCE_DB_PASSWORD:-}"
caller_postgres_user="${POSTGRES_USER:-}"
caller_postgres_db="${POSTGRES_DB:-}"

env_file="${ENV_FILE:-.env}"
case "$env_file" in
  /*|./*) ;;
  *) env_file="./$env_file" ;;
esac

# Safely read a single key from a dotenv file without sourcing or eval so
# unquoted metacharacters like `(`, `)`, `;`, or `$` never execute or fail.
read_env_var() {
  local file="$1" key="$2" raw="" line val
  [[ -f "$file" ]] || return 0
  while IFS= read -r line || [[ -n "$line" ]]; do
    line="${line%$'\r'}"
    line="${line#"${line%%[![:space:]]*}"}"
    [[ -z "$line" || "$line" == \#* ]] && continue
    if [[ "$line" == export[[:space:]]* ]]; then
      line="${line#export}"
      line="${line#"${line%%[![:space:]]*}"}"
    fi
    if [[ "$line" == "${key}="* ]]; then
      raw="${line#*=}"
    fi
  done < "$file"
  val="$raw"
  if [[ ${#val} -ge 2 && "$val" == \"*\" ]]; then
    val="${val#\"}"
    val="${val%\"}"
  elif [[ ${#val} -ge 2 && "$val" == \'*\' ]]; then
    val="${val#\'}"
    val="${val%\'}"
  fi
  printf '%s' "$val"
}

app_env="${APP_ENV:-}"
if [[ -z "$app_env" ]]; then
  app_env="$(read_env_var "$env_file" APP_ENV)"
fi

RAG_APP_DB_PASSWORD="${caller_rag_app_db_password:-$(read_env_var "$env_file" RAG_APP_DB_PASSWORD)}"
RAG_MAINTENANCE_DB_PASSWORD="${caller_rag_maintenance_db_password:-$(read_env_var "$env_file" RAG_MAINTENANCE_DB_PASSWORD)}"
POSTGRES_USER="${caller_postgres_user:-$(read_env_var "$env_file" POSTGRES_USER)}"
POSTGRES_DB="${caller_postgres_db:-$(read_env_var "$env_file" POSTGRES_DB)}"

if [[ "$app_env" != "production" ]]; then
  RAG_APP_DB_PASSWORD="${RAG_APP_DB_PASSWORD:-change-me-app}"
  RAG_MAINTENANCE_DB_PASSWORD="${RAG_MAINTENANCE_DB_PASSWORD:-change-me-maintenance}"
fi

if [[ -z "${RAG_APP_DB_PASSWORD:-}" ]]; then
  echo "RAG_APP_DB_PASSWORD is required (rag_app login password)" >&2
  exit 1
fi
if [[ -z "${RAG_MAINTENANCE_DB_PASSWORD:-}" ]]; then
  echo "RAG_MAINTENANCE_DB_PASSWORD is required (rag_maintenance login password)" >&2
  exit 1
fi

compose=(docker compose -f deploy/docker-compose/docker-compose.yml)
if [[ -f "$env_file" ]]; then
  compose=(docker compose --env-file "$env_file" -f deploy/docker-compose/docker-compose.yml)
fi

"${compose[@]}" exec -T postgres psql \
  -U "${POSTGRES_USER:-rag_platform}" \
  -d "${POSTGRES_DB:-rag_platform}" \
  -v ON_ERROR_STOP=1 \
  -v db_name="${POSTGRES_DB:-rag_platform}" \
  -v app_password="$RAG_APP_DB_PASSWORD" \
  -v maintenance_password="$RAG_MAINTENANCE_DB_PASSWORD" <<'SQL'
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'rag_app') THEN
        CREATE ROLE rag_app NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'rag_maintenance') THEN
        CREATE ROLE rag_maintenance NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE BYPASSRLS;
    END IF;
END
$$;

-- Passwords never appear in the SQL history: psql interpolates the variables
-- after parsing, and the script itself is not echoed by make.
ALTER ROLE rag_app LOGIN PASSWORD :'app_password' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS;
ALTER ROLE rag_maintenance LOGIN PASSWORD :'maintenance_password' NOSUPERUSER NOCREATEDB NOCREATEROLE BYPASSRLS;

GRANT CONNECT ON DATABASE :"db_name" TO rag_app, rag_maintenance;
GRANT USAGE ON SCHEMA public TO rag_app, rag_maintenance;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO rag_app, rag_maintenance;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO rag_app, rag_maintenance;
GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public TO rag_app, rag_maintenance;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO rag_app, rag_maintenance;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO rag_app, rag_maintenance;

-- Least-privilege revocations for rag_app: never allow the runtime role to
-- delete global non-RLS tables (which would cascade-delete audit trails) or
-- mutate/forge append-only audit logs and retention checkpoints.
DO $$
BEGIN
    IF to_regclass('public.tenants') IS NOT NULL THEN
        REVOKE DELETE, TRUNCATE ON TABLE public.tenants FROM rag_app;
    END IF;
    IF to_regclass('public.users') IS NOT NULL THEN
        REVOKE DELETE, TRUNCATE ON TABLE public.users FROM rag_app;
    END IF;
    IF to_regclass('public.platform_settings') IS NOT NULL THEN
        REVOKE DELETE, TRUNCATE ON TABLE public.platform_settings FROM rag_app;
    END IF;
    IF to_regclass('public.seed_runs') IS NOT NULL THEN
        REVOKE DELETE, TRUNCATE ON TABLE public.seed_runs FROM rag_app;
    END IF;
    IF to_regclass('public.audit_logs') IS NOT NULL THEN
        REVOKE UPDATE, DELETE, TRUNCATE ON TABLE public.audit_logs FROM rag_app;
    END IF;
    IF to_regclass('public.audit_chain_heads') IS NOT NULL THEN
        REVOKE DELETE, TRUNCATE ON TABLE public.audit_chain_heads FROM rag_app;
    END IF;
    IF to_regclass('public.audit_chain_checkpoints') IS NOT NULL THEN
        REVOKE INSERT, UPDATE, DELETE, TRUNCATE ON TABLE public.audit_chain_checkpoints FROM rag_app;
    END IF;
END
$$;
SQL

echo "RLS roles ready: rag_app (NOBYPASSRLS), rag_maintenance (BYPASSRLS)"
