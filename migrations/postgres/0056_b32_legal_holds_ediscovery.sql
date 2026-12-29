-- B32: Legal holds, tenant/knowledge-base retention policies, metadata-only expiry
-- markers on documents, and asynchronous eDiscovery export jobs with RLS.

ALTER TABLE documents
    ADD COLUMN IF NOT EXISTS metadata_only BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS purged_content_at TIMESTAMPTZ;

CREATE TABLE IF NOT EXISTS legal_holds (
    id VARCHAR(64) PRIMARY KEY,
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    scope_type VARCHAR(32) NOT NULL,
    scope_id VARCHAR(64) NOT NULL DEFAULT '',
    case_number VARCHAR(128) NOT NULL,
    reason TEXT NOT NULL,
    custodian VARCHAR(255) NOT NULL DEFAULT '',
    created_by VARCHAR(64) NOT NULL REFERENCES users(id),
    starts_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ends_at TIMESTAMPTZ,
    status VARCHAR(32) NOT NULL DEFAULT 'ACTIVE',
    dual_control BOOLEAN NOT NULL DEFAULT FALSE,
    release_requested_by VARCHAR(64) REFERENCES users(id),
    release_requested_at TIMESTAMPTZ,
    release_request_reason TEXT NOT NULL DEFAULT '',
    released_by VARCHAR(64) REFERENCES users(id),
    released_at TIMESTAMPTZ,
    release_reason TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS legal_holds_tenant_active_idx
    ON legal_holds (tenant_id, status, scope_type, scope_id);
CREATE INDEX IF NOT EXISTS legal_holds_tenant_case_idx
    ON legal_holds (tenant_id, case_number);
CREATE INDEX IF NOT EXISTS legal_holds_tenant_window_idx
    ON legal_holds (tenant_id, starts_at, ends_at);

ALTER TABLE legal_holds ENABLE ROW LEVEL SECURITY;
ALTER TABLE legal_holds FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON legal_holds;
DROP POLICY IF EXISTS tenant_isolation ON legal_holds;
CREATE POLICY tenant_isolation ON legal_holds FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON legal_holds;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON legal_holds
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE legal_holds IS 'B32 litigation/regulatory holds blocking soft delete, retention purge, and object deletion.';

CREATE TABLE IF NOT EXISTS retention_policies (
    id VARCHAR(64) PRIMARY KEY,
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    knowledge_base_id VARCHAR(64) NOT NULL DEFAULT '',
    retention_days INT NOT NULL DEFAULT 0,
    expiry_action VARCHAR(32) NOT NULL DEFAULT 'delete',
    auto_expire_days INT NOT NULL DEFAULT 0,
    dual_control_release BOOLEAN NOT NULL DEFAULT FALSE,
    updated_by VARCHAR(64) NOT NULL REFERENCES users(id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS retention_policies_tenant_kb_unique
    ON retention_policies (tenant_id, knowledge_base_id);

ALTER TABLE retention_policies ENABLE ROW LEVEL SECURITY;
ALTER TABLE retention_policies FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON retention_policies;
DROP POLICY IF EXISTS tenant_isolation ON retention_policies;
CREATE POLICY tenant_isolation ON retention_policies FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON retention_policies;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON retention_policies
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE retention_policies IS 'B32 tenant and knowledge-base retention days, expiry action (delete or keep_metadata_only), and dual-control release default.';

CREATE TABLE IF NOT EXISTS ediscovery_exports (
    id VARCHAR(64) PRIMARY KEY,
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    legal_hold_id VARCHAR(64) NOT NULL DEFAULT '',
    case_number VARCHAR(128) NOT NULL DEFAULT '',
    custodian VARCHAR(255) NOT NULL DEFAULT '',
    knowledge_base_id VARCHAR(64) NOT NULL DEFAULT '',
    document_ids JSONB NOT NULL DEFAULT '[]'::jsonb,
    date_from TIMESTAMPTZ,
    date_to TIMESTAMPTZ,
    status VARCHAR(32) NOT NULL DEFAULT 'QUEUED',
    scope_declaration JSONB NOT NULL DEFAULT '{}'::jsonb,
    object_key VARCHAR(1024) NOT NULL DEFAULT '',
    bundle_sha256 VARCHAR(64) NOT NULL DEFAULT '',
    manifest_sha256 VARCHAR(64) NOT NULL DEFAULT '',
    bundle_size_bytes BIGINT NOT NULL DEFAULT 0,
    document_count INT NOT NULL DEFAULT 0,
    version_count INT NOT NULL DEFAULT 0,
    citation_count INT NOT NULL DEFAULT 0,
    audit_event_count INT NOT NULL DEFAULT 0,
    error_code VARCHAR(128) NOT NULL DEFAULT '',
    error_message TEXT NOT NULL DEFAULT '',
    requested_by VARCHAR(64) NOT NULL REFERENCES users(id),
    expires_at TIMESTAMPTZ,
    started_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS ediscovery_exports_tenant_idx
    ON ediscovery_exports (tenant_id, created_at DESC);
CREATE INDEX IF NOT EXISTS ediscovery_exports_status_idx
    ON ediscovery_exports (status, expires_at);

ALTER TABLE ediscovery_exports ENABLE ROW LEVEL SECURITY;
ALTER TABLE ediscovery_exports FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON ediscovery_exports;
DROP POLICY IF EXISTS tenant_isolation ON ediscovery_exports;
CREATE POLICY tenant_isolation ON ediscovery_exports FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON ediscovery_exports;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON ediscovery_exports
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE ediscovery_exports IS 'B32 asynchronous tenant-scoped eDiscovery export bundles with SHA-256 manifests.';
