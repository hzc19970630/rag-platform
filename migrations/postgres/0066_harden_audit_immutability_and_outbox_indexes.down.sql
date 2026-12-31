-- migrate: no-transaction
DROP INDEX CONCURRENTLY IF EXISTS outbox_events_pending_partial_idx;
DROP INDEX CONCURRENTLY IF EXISTS outbox_events_aggregate_id_idx;

DROP TRIGGER IF EXISTS audit_chain_checkpoints_no_truncate ON audit_chain_checkpoints;
DROP TRIGGER IF EXISTS audit_chain_checkpoints_no_delete ON audit_chain_checkpoints;
DROP TRIGGER IF EXISTS audit_chain_heads_no_truncate ON audit_chain_heads;
DROP TRIGGER IF EXISTS audit_chain_heads_no_delete ON audit_chain_heads;
DROP TRIGGER IF EXISTS audit_logs_no_truncate ON audit_logs;
DROP FUNCTION IF EXISTS audit_chain_prevent_delete();

CREATE OR REPLACE FUNCTION audit_logs_prevent_mutation()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'audit_logs is append-only and immutable';
    END IF;
    IF TG_OP = 'DELETE' THEN
        IF current_setting('app.audit_retention_purge', true) = 'on' THEN
            RETURN OLD;
        END IF;
        IF NOT EXISTS (SELECT 1 FROM tenants WHERE id = OLD.tenant_id) THEN
            RETURN OLD;
        END IF;
        RAISE EXCEPTION 'audit_logs deletion requires retention purge guard';
    END IF;
    RETURN OLD;
END;
$$;
