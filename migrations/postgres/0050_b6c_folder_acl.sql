-- B6-c folder-level ACL: additive viewer/editor grants on a folder that
-- inherit down the folders.path subtree. Knowledge-base members and tenant
-- owners/admins keep full-space access; folder ACL entries grant additive
-- subtree access to non-members (or extra write scope to KB viewers) without
-- introducing deny rules or altering B6-a folders schema.

CREATE TABLE IF NOT EXISTS folder_acl_entries (
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    knowledge_base_id VARCHAR(64) NOT NULL REFERENCES knowledge_bases(id) ON DELETE CASCADE,
    folder_id VARCHAR(64) NOT NULL REFERENCES folders(id) ON DELETE CASCADE,
    user_id VARCHAR(64) NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role VARCHAR(32) NOT NULL CHECK (role IN ('viewer', 'editor')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (folder_id, user_id)
);

CREATE INDEX IF NOT EXISTS folder_acl_entries_user_idx
    ON folder_acl_entries (tenant_id, knowledge_base_id, user_id);
CREATE INDEX IF NOT EXISTS folder_acl_entries_kb_folder_idx
    ON folder_acl_entries (tenant_id, knowledge_base_id, folder_id);

ALTER TABLE folder_acl_entries ENABLE ROW LEVEL SECURITY;
ALTER TABLE folder_acl_entries FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON folder_acl_entries;
DROP POLICY IF EXISTS tenant_isolation ON folder_acl_entries;
CREATE POLICY tenant_isolation ON folder_acl_entries FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON folder_acl_entries;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON folder_acl_entries
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE folder_acl_entries IS 'B6-c folder-level additive viewer/editor ACL entries inheriting along folders.path subtree.';
