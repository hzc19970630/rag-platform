-- B8: Financial minimum compliance hardening:
--   1. Tamper-evident hash chain columns and append-only trigger on audit_logs
--   2. Per-tenant audit chain head and retention purge checkpoint tables (RLS)
--   3. Tenant / knowledge-base PII/DLP policy table (RLS)
--   4. Tenant model egress narrowing policy table (RLS)

ALTER TABLE audit_logs
    ADD COLUMN IF NOT EXISTS chain_seq BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS prev_hash VARCHAR(64) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS entry_hash VARCHAR(64) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS hash_alg VARCHAR(32) NOT NULL DEFAULT 'legacy',
    ADD COLUMN IF NOT EXISTS hash_kid VARCHAR(64) NOT NULL DEFAULT '';

CREATE UNIQUE INDEX IF NOT EXISTS audit_logs_tenant_chain_seq_uidx
    ON audit_logs (tenant_id, chain_seq)
    WHERE chain_seq > 0;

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

DROP TRIGGER IF EXISTS audit_logs_immutable ON audit_logs;
CREATE TRIGGER audit_logs_immutable
    BEFORE UPDATE OR DELETE ON audit_logs
    FOR EACH ROW EXECUTE FUNCTION audit_logs_prevent_mutation();

CREATE TABLE IF NOT EXISTS audit_chain_heads (
    tenant_id VARCHAR(64) PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
    last_seq BIGINT NOT NULL DEFAULT 0,
    last_hash VARCHAR(64) NOT NULL DEFAULT '',
    anchor_seq BIGINT NOT NULL DEFAULT 0,
    anchor_hash VARCHAR(64) NOT NULL DEFAULT '',
    last_verified_seq BIGINT NOT NULL DEFAULT 0,
    last_verified_at TIMESTAMPTZ,
    last_verified_valid BOOLEAN,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

ALTER TABLE audit_chain_heads ENABLE ROW LEVEL SECURITY;
ALTER TABLE audit_chain_heads FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON audit_chain_heads;
DROP POLICY IF EXISTS tenant_isolation ON audit_chain_heads;
CREATE POLICY tenant_isolation ON audit_chain_heads FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON audit_chain_heads;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON audit_chain_heads
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE audit_chain_heads IS 'B8 per-tenant tamper-evident audit hash chain head and last verification summary.';

CREATE TABLE IF NOT EXISTS audit_chain_checkpoints (
    id VARCHAR(64) PRIMARY KEY,
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    purged_up_to_seq BIGINT NOT NULL,
    anchor_hash VARCHAR(64) NOT NULL,
    purged_count BIGINT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS audit_chain_checkpoints_tenant_seq_idx
    ON audit_chain_checkpoints (tenant_id, purged_up_to_seq DESC);

ALTER TABLE audit_chain_checkpoints ENABLE ROW LEVEL SECURITY;
ALTER TABLE audit_chain_checkpoints FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON audit_chain_checkpoints;
DROP POLICY IF EXISTS tenant_isolation ON audit_chain_checkpoints;
CREATE POLICY tenant_isolation ON audit_chain_checkpoints FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON audit_chain_checkpoints;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON audit_chain_checkpoints
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE audit_chain_checkpoints IS 'B8 retention-purge hash chain anchors allowing unbroken verification after expired rows are purged.';

CREATE TABLE IF NOT EXISTS dlp_policies (
    id VARCHAR(64) PRIMARY KEY,
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    knowledge_base_id VARCHAR(64) NOT NULL DEFAULT '',
    enabled BOOLEAN NOT NULL DEFAULT FALSE,
    mode VARCHAR(24) NOT NULL DEFAULT 'mask',
    apply_on_ingest BOOLEAN NOT NULL DEFAULT TRUE,
    apply_on_query BOOLEAN NOT NULL DEFAULT TRUE,
    apply_on_output BOOLEAN NOT NULL DEFAULT TRUE,
    builtin_rules JSONB NOT NULL DEFAULT '[]'::jsonb,
    custom_rules JSONB NOT NULL DEFAULT '[]'::jsonb,
    updated_by VARCHAR(64) NOT NULL REFERENCES users(id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS dlp_policies_tenant_kb_uidx
    ON dlp_policies (tenant_id, knowledge_base_id);

ALTER TABLE dlp_policies ENABLE ROW LEVEL SECURITY;
ALTER TABLE dlp_policies FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON dlp_policies;
DROP POLICY IF EXISTS tenant_isolation ON dlp_policies;
CREATE POLICY tenant_isolation ON dlp_policies FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON dlp_policies;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON dlp_policies
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE dlp_policies IS 'B8 tenant and knowledge-base PII/DLP masking and blocking policies.';

CREATE TABLE IF NOT EXISTS tenant_egress_policies (
    tenant_id VARCHAR(64) PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
    enabled BOOLEAN NOT NULL DEFAULT FALSE,
    allowed_hosts JSONB NOT NULL DEFAULT '[]'::jsonb,
    deny_private_ips BOOLEAN NOT NULL DEFAULT FALSE,
    require_https BOOLEAN NOT NULL DEFAULT FALSE,
    updated_by VARCHAR(64) NOT NULL REFERENCES users(id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

ALTER TABLE tenant_egress_policies ENABLE ROW LEVEL SECURITY;
ALTER TABLE tenant_egress_policies FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON tenant_egress_policies;
DROP POLICY IF EXISTS tenant_isolation ON tenant_egress_policies;
CREATE POLICY tenant_isolation ON tenant_egress_policies FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON tenant_egress_policies;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON tenant_egress_policies
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE tenant_egress_policies IS 'B8 per-tenant model egress narrowing policy intersected with deployment allowlist.';
