DROP TRIGGER IF EXISTS audit_chain_heads_no_tamper ON audit_chain_heads;
DROP FUNCTION IF EXISTS audit_chain_heads_prevent_tamper();
DROP TRIGGER IF EXISTS audit_chain_checkpoints_no_app_insert ON audit_chain_checkpoints;
DROP FUNCTION IF EXISTS audit_chain_checkpoints_prevent_non_maint_insert();

-- Restore 0066 trigger functions so rolling back 0068 cleanly returns to 0066 behavior.
CREATE OR REPLACE FUNCTION audit_logs_prevent_mutation()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'audit_logs is append-only and immutable';
    END IF;
    IF TG_OP = 'TRUNCATE' THEN
        RAISE EXCEPTION 'audit_logs cannot be truncated';
    END IF;
    IF TG_OP = 'DELETE' THEN
        IF current_setting('app.audit_retention_purge', true) = 'on'
           AND EXISTS (
               SELECT 1
               FROM pg_roles
               WHERE rolname = current_user
                 AND (rolsuper OR rolbypassrls)
           ) THEN
            RETURN OLD;
        END IF;
        IF NOT EXISTS (SELECT 1 FROM tenants WHERE id = OLD.tenant_id) THEN
            RETURN OLD;
        END IF;
        RAISE EXCEPTION 'audit_logs deletion requires maintenance role with retention purge guard';
    END IF;
    RETURN OLD;
END;
$$;

CREATE OR REPLACE FUNCTION audit_chain_prevent_delete()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'TRUNCATE' THEN
        IF EXISTS (
            SELECT 1
            FROM pg_roles
            WHERE rolname = current_user
              AND (rolsuper OR rolbypassrls)
        ) THEN
            RETURN NULL;
        END IF;
        RAISE EXCEPTION '% truncate requires maintenance role', TG_TABLE_NAME;
    END IF;
    IF TG_OP = 'DELETE' THEN
        IF EXISTS (
            SELECT 1
            FROM pg_roles
            WHERE rolname = current_user
              AND (rolsuper OR rolbypassrls)
        ) THEN
            RETURN OLD;
        END IF;
        IF NOT EXISTS (SELECT 1 FROM tenants WHERE id = OLD.tenant_id) THEN
            RETURN OLD;
        END IF;
        RAISE EXCEPTION '% deletion requires maintenance role', TG_TABLE_NAME;
    END IF;
    RETURN OLD;
END;
$$;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'rag_app') THEN
        IF to_regclass('public.tenants') IS NOT NULL THEN
            GRANT DELETE ON TABLE public.tenants TO rag_app;
        END IF;
        IF to_regclass('public.users') IS NOT NULL THEN
            GRANT DELETE ON TABLE public.users TO rag_app;
        END IF;
        IF to_regclass('public.platform_settings') IS NOT NULL THEN
            GRANT DELETE ON TABLE public.platform_settings TO rag_app;
        END IF;
        IF to_regclass('public.seed_runs') IS NOT NULL THEN
            GRANT DELETE ON TABLE public.seed_runs TO rag_app;
        END IF;
        IF to_regclass('public.audit_logs') IS NOT NULL THEN
            GRANT UPDATE, DELETE ON TABLE public.audit_logs TO rag_app;
        END IF;
        IF to_regclass('public.audit_chain_heads') IS NOT NULL THEN
            GRANT DELETE ON TABLE public.audit_chain_heads TO rag_app;
        END IF;
        IF to_regclass('public.audit_chain_checkpoints') IS NOT NULL THEN
            GRANT INSERT, UPDATE, DELETE ON TABLE public.audit_chain_checkpoints TO rag_app;
        END IF;
    END IF;
END
$$;
