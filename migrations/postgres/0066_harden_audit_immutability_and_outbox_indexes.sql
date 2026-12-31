-- migrate: no-transaction
-- Hardens B8 audit log & hash-chain immutability so the runtime rag_app role
-- cannot bypass immutability via SET LOCAL app.audit_retention_purge = 'on'
-- or by deleting/truncating audit_chain_heads / audit_chain_checkpoints, and
-- adds non-blocking outbox_events lookup/pending indexes.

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

DROP TRIGGER IF EXISTS audit_logs_no_truncate ON audit_logs;
CREATE TRIGGER audit_logs_no_truncate
    BEFORE TRUNCATE ON audit_logs
    FOR EACH STATEMENT EXECUTE FUNCTION audit_logs_prevent_mutation();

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

DROP TRIGGER IF EXISTS audit_chain_heads_no_delete ON audit_chain_heads;
CREATE TRIGGER audit_chain_heads_no_delete
    BEFORE DELETE ON audit_chain_heads
    FOR EACH ROW EXECUTE FUNCTION audit_chain_prevent_delete();

DROP TRIGGER IF EXISTS audit_chain_heads_no_truncate ON audit_chain_heads;
CREATE TRIGGER audit_chain_heads_no_truncate
    BEFORE TRUNCATE ON audit_chain_heads
    FOR EACH STATEMENT EXECUTE FUNCTION audit_chain_prevent_delete();

DROP TRIGGER IF EXISTS audit_chain_checkpoints_no_delete ON audit_chain_checkpoints;
CREATE TRIGGER audit_chain_checkpoints_no_delete
    BEFORE DELETE ON audit_chain_checkpoints
    FOR EACH ROW EXECUTE FUNCTION audit_chain_prevent_delete();

DROP TRIGGER IF EXISTS audit_chain_checkpoints_no_truncate ON audit_chain_checkpoints;
CREATE TRIGGER audit_chain_checkpoints_no_truncate
    BEFORE TRUNCATE ON audit_chain_checkpoints
    FOR EACH STATEMENT EXECUTE FUNCTION audit_chain_prevent_delete();

CREATE INDEX CONCURRENTLY IF NOT EXISTS outbox_events_aggregate_id_idx
    ON outbox_events (aggregate_id);

CREATE INDEX CONCURRENTLY IF NOT EXISTS outbox_events_pending_partial_idx
    ON outbox_events (event_type, next_attempt_at, id)
    WHERE published_at IS NULL;
