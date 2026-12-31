-- Hardens B8 audit chain immutability & role privileges:
--   1. Prevents non-maintenance roles (rag_app) from cascading audit_logs or
--      audit_chain_* deletions via tenants DELETE, and revokes DELETE/TRUNCATE
--      on global/audit tables plus INSERT/UPDATE on audit_chain_checkpoints
--      from rag_app.
--   2. Adds BEFORE INSERT and BEFORE UPDATE monotonicity, hash-integrity &
--      anchor-mutation protection on audit_chain_heads so rag_app cannot forge
--      anchor_seq/anchor_hash or corrupt last_hash in place.
--   3. Blocks TRUNCATE and unguarded DELETE on audit_chain_checkpoints for all
--      roles and restricts checkpoint insertion to maintenance roles.

CREATE OR REPLACE FUNCTION audit_logs_prevent_mutation()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    is_maint BOOLEAN;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'audit_logs is append-only and immutable';
    END IF;
    IF TG_OP = 'TRUNCATE' THEN
        RAISE EXCEPTION 'audit_logs cannot be truncated';
    END IF;
    IF TG_OP = 'DELETE' THEN
        SELECT EXISTS (
            SELECT 1
            FROM pg_roles
            WHERE rolname = current_user
              AND (rolsuper OR rolbypassrls)
        ) INTO is_maint;
        IF is_maint AND current_setting('app.audit_retention_purge', true) = 'on' THEN
            RETURN OLD;
        END IF;
        IF is_maint AND NOT EXISTS (SELECT 1 FROM tenants WHERE id = OLD.tenant_id) THEN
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
DECLARE
    is_maint BOOLEAN;
BEGIN
    SELECT EXISTS (
        SELECT 1
        FROM pg_roles
        WHERE rolname = current_user
          AND (rolsuper OR rolbypassrls)
    ) INTO is_maint;

    IF TG_TABLE_NAME = 'audit_chain_checkpoints' THEN
        IF TG_OP = 'TRUNCATE' THEN
            RAISE EXCEPTION 'audit_chain_checkpoints cannot be truncated';
        END IF;
        IF TG_OP = 'DELETE' THEN
            IF is_maint AND NOT EXISTS (SELECT 1 FROM tenants WHERE id = OLD.tenant_id) THEN
                RETURN OLD;
            END IF;
            RAISE EXCEPTION 'audit_chain_checkpoints deletion requires tenant cascade by maintenance role';
        END IF;
        RETURN OLD;
    END IF;

    IF TG_OP = 'TRUNCATE' THEN
        IF is_maint THEN
            RETURN NULL;
        END IF;
        RAISE EXCEPTION '% truncate requires maintenance role', TG_TABLE_NAME;
    END IF;
    IF TG_OP = 'DELETE' THEN
        IF is_maint THEN
            RETURN OLD;
        END IF;
        RAISE EXCEPTION '% deletion requires maintenance role', TG_TABLE_NAME;
    END IF;
    RETURN OLD;
END;
$$;

CREATE OR REPLACE FUNCTION audit_chain_checkpoints_prevent_non_maint_insert()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM pg_roles
        WHERE rolname = current_user
          AND (rolsuper OR rolbypassrls)
    ) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'audit_chain_checkpoints insertion requires maintenance role';
END;
$$;

DROP TRIGGER IF EXISTS audit_chain_checkpoints_no_app_insert ON audit_chain_checkpoints;
CREATE TRIGGER audit_chain_checkpoints_no_app_insert
    BEFORE INSERT ON audit_chain_checkpoints
    FOR EACH ROW EXECUTE FUNCTION audit_chain_checkpoints_prevent_non_maint_insert();

CREATE OR REPLACE FUNCTION audit_chain_heads_prevent_tamper()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF (NEW.anchor_seq <> 0 OR COALESCE(NEW.anchor_hash, '') NOT IN ('', repeat('0', 64)))
           AND NOT EXISTS (
               SELECT 1
               FROM pg_roles
               WHERE rolname = current_user
                 AND (rolsuper OR rolbypassrls)
           ) THEN
            RAISE EXCEPTION 'audit_chain_heads anchor initialization requires maintenance role';
        END IF;
        RETURN NEW;
    END IF;

    IF NEW.tenant_id IS DISTINCT FROM OLD.tenant_id THEN
        RAISE EXCEPTION 'audit_chain_heads tenant_id is immutable';
    END IF;
    IF NEW.last_seq < OLD.last_seq THEN
        RAISE EXCEPTION 'audit_chain_heads last_seq must be monotonic';
    END IF;
    IF NEW.last_seq = OLD.last_seq AND NEW.last_hash IS DISTINCT FROM OLD.last_hash THEN
        RAISE EXCEPTION 'audit_chain_heads last_hash cannot change without advancing last_seq';
    END IF;
    IF NEW.anchor_seq < OLD.anchor_seq OR NEW.anchor_seq > NEW.last_seq THEN
        RAISE EXCEPTION 'audit_chain_heads anchor_seq bounds invalid';
    END IF;
    IF NEW.anchor_seq IS DISTINCT FROM OLD.anchor_seq
       OR NEW.anchor_hash IS DISTINCT FROM OLD.anchor_hash THEN
        IF current_setting('app.audit_retention_purge', true) = 'on'
           AND EXISTS (
               SELECT 1
               FROM pg_roles
               WHERE rolname = current_user
                 AND (rolsuper OR rolbypassrls)
           ) THEN
            RETURN NEW;
        END IF;
        RAISE EXCEPTION 'audit_chain_heads anchor mutation requires maintenance role with retention purge guard';
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS audit_chain_heads_no_tamper ON audit_chain_heads;
CREATE TRIGGER audit_chain_heads_no_tamper
    BEFORE INSERT OR UPDATE ON audit_chain_heads
    FOR EACH ROW EXECUTE FUNCTION audit_chain_heads_prevent_tamper();

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'rag_app') THEN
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
    END IF;
END
$$;
