DROP TABLE IF EXISTS tenant_egress_policies;
DROP TABLE IF EXISTS dlp_policies;
DROP TABLE IF EXISTS audit_chain_checkpoints;
DROP TABLE IF EXISTS audit_chain_heads;

DROP TRIGGER IF EXISTS audit_logs_immutable ON audit_logs;
DROP FUNCTION IF EXISTS audit_logs_prevent_mutation();
DROP INDEX IF EXISTS audit_logs_tenant_chain_seq_uidx;

ALTER TABLE audit_logs
    DROP COLUMN IF EXISTS hash_kid,
    DROP COLUMN IF EXISTS hash_alg,
    DROP COLUMN IF EXISTS entry_hash,
    DROP COLUMN IF EXISTS prev_hash,
    DROP COLUMN IF EXISTS chain_seq;
