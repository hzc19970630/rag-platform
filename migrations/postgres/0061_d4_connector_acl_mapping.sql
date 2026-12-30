-- D4 connector pluginization & source ACL mapping:
-- 1. document_source_acls: RLS-enforced table storing per-document source ACL
--    principals (user / department / group) synced by connectors running in
--    aclMode='source_item_acl'. Intentionally omits ON DELETE CASCADE on
--    connector_id so deleting a connector never accidentally exposes synced
--    confidential documents.
-- 2. documents.source_acl_enforced: fast boolean gate (partial-indexed) so
--    knowledge bases without source-ACL documents incur zero runtime overhead.
-- 3. folder_acl_entries.source_connector_id / external_key: attributes
--    connector-managed folder grants in aclMode='external_group_mapping' so
--    sync reconciliation never clobbers manual admin folder ACLs.
-- 4. connector_items.acl_hash: canonical hash of resolved item principals so
--    ACL-only changes reconcile without re-downloading or re-embedding files.

CREATE TABLE IF NOT EXISTS document_source_acls (
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    knowledge_base_id VARCHAR(64) NOT NULL REFERENCES knowledge_bases(id) ON DELETE CASCADE,
    document_id VARCHAR(64) NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
    connector_id VARCHAR(64) NOT NULL DEFAULT '',
    principal_type VARCHAR(32) NOT NULL CHECK (principal_type IN ('user', 'department', 'group')),
    principal_id VARCHAR(64) NOT NULL CHECK (principal_id <> ''),
    external_key VARCHAR(255) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (document_id, principal_type, principal_id)
);

CREATE INDEX IF NOT EXISTS idx_document_source_acls_lookup
    ON document_source_acls (tenant_id, principal_type, principal_id, knowledge_base_id, document_id);

CREATE INDEX IF NOT EXISTS idx_document_source_acls_connector
    ON document_source_acls (tenant_id, connector_id)
    WHERE connector_id <> '';

ALTER TABLE document_source_acls ENABLE ROW LEVEL SECURITY;
ALTER TABLE document_source_acls FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON document_source_acls;
DROP POLICY IF EXISTS tenant_isolation ON document_source_acls;
CREATE POLICY tenant_isolation ON document_source_acls FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON document_source_acls;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON document_source_acls
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();

COMMENT ON TABLE document_source_acls IS 'D4 connector-managed per-document source ACL principals enforced fail-closed across retrieval, chat, preview, and projections.';

ALTER TABLE documents
    ADD COLUMN IF NOT EXISTS source_acl_enforced BOOLEAN NOT NULL DEFAULT FALSE;

CREATE INDEX IF NOT EXISTS idx_documents_source_acl_enforced
    ON documents (tenant_id, knowledge_base_id)
    WHERE source_acl_enforced = TRUE AND deleted_at IS NULL;

ALTER TABLE folder_acl_entries
    ADD COLUMN IF NOT EXISTS source_connector_id VARCHAR(64) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS external_key VARCHAR(255) NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_folder_acl_entries_connector
    ON folder_acl_entries (tenant_id, source_connector_id)
    WHERE source_connector_id <> '';

ALTER TABLE connector_items
    ADD COLUMN IF NOT EXISTS acl_hash VARCHAR(64) NOT NULL DEFAULT '';
