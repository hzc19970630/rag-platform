-- Hardens B8 audit chain checkpoint immutability: audit_chain_checkpoints are
-- append-only retention-purge anchors and must never be updated in place.

CREATE OR REPLACE FUNCTION audit_chain_checkpoints_prevent_update()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'audit_chain_checkpoints is append-only and immutable';
END;
$$;

DROP TRIGGER IF EXISTS audit_chain_checkpoints_no_update ON audit_chain_checkpoints;
CREATE TRIGGER audit_chain_checkpoints_no_update
    BEFORE UPDATE ON audit_chain_checkpoints
    FOR EACH ROW EXECUTE FUNCTION audit_chain_checkpoints_prevent_update();
