-- B33: Access review campaigns and point-in-time permission review items
-- with tenant row-level security and shadow audit triggers.

CREATE TABLE IF NOT EXISTS access_review_campaigns (
    id VARCHAR(64) PRIMARY KEY,
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name VARCHAR(255) NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    scope_type VARCHAR(32) NOT NULL,
    scope_id VARCHAR(64) NOT NULL DEFAULT '',
    cycle VARCHAR(32) NOT NULL DEFAULT 'quarterly',
    reviewer_id VARCHAR(64) NOT NULL REFERENCES users(id),
    due_at TIMESTAMPTZ NOT NULL,
    stale_days INT NOT NULL DEFAULT 90,
    status VARCHAR(32) NOT NULL DEFAULT 'OPEN',
    created_by VARCHAR(64) NOT NULL REFERENCES users(id),
    completed_by VARCHAR(64) REFERENCES users(id),
    completed_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS access_review_campaigns_tenant_idx
    ON access_review_campaigns (tenant_id, created_at DESC);
CREATE INDEX IF NOT EXISTS access_review_campaigns_reviewer_idx
    ON access_review_campaigns (tenant_id, reviewer_id, status);

ALTER TABLE access_review_campaigns ENABLE ROW LEVEL SECURITY;
ALTER TABLE access_review_campaigns FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON access_review_campaigns;
DROP POLICY IF EXISTS tenant_isolation ON access_review_campaigns;
CREATE POLICY tenant_isolation ON access_review_campaigns FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON access_review_campaigns;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON access_review_campaigns
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE access_review_campaigns IS 'B33 tenant- or knowledge-base-scoped periodic access review campaigns.';

CREATE TABLE IF NOT EXISTS access_review_items (
    id VARCHAR(64) PRIMARY KEY,
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    campaign_id VARCHAR(64) NOT NULL REFERENCES access_review_campaigns(id) ON DELETE CASCADE,
    subject_type VARCHAR(32) NOT NULL,
    subject_id VARCHAR(128) NOT NULL,
    subject_label VARCHAR(255) NOT NULL DEFAULT '',
    knowledge_base_id VARCHAR(64) NOT NULL DEFAULT '',
    folder_id VARCHAR(64) NOT NULL DEFAULT '',
    granted_role VARCHAR(64) NOT NULL DEFAULT '',
    snapshot_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    risk_flags JSONB NOT NULL DEFAULT '[]'::jsonb,
    decision VARCHAR(32) NOT NULL DEFAULT 'PENDING',
    decision_reason TEXT NOT NULL DEFAULT '',
    exception_expires_at TIMESTAMPTZ,
    decided_by VARCHAR(64) REFERENCES users(id),
    decided_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS access_review_items_campaign_idx
    ON access_review_items (tenant_id, campaign_id, decision, created_at);
CREATE INDEX IF NOT EXISTS access_review_items_subject_idx
    ON access_review_items (tenant_id, subject_type, subject_id);

ALTER TABLE access_review_items ENABLE ROW LEVEL SECURITY;
ALTER TABLE access_review_items FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON access_review_items;
DROP POLICY IF EXISTS tenant_isolation ON access_review_items;
CREATE POLICY tenant_isolation ON access_review_items FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON access_review_items;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON access_review_items
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE access_review_items IS 'B33 point-in-time snapshotted access review items and reviewer decisions (no plaintext secrets).';
