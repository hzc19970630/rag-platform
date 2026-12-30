ALTER TABLE connector_items
    DROP COLUMN IF EXISTS acl_hash;

DROP INDEX IF EXISTS idx_folder_acl_entries_connector;
ALTER TABLE folder_acl_entries
    DROP COLUMN IF EXISTS external_key,
    DROP COLUMN IF EXISTS source_connector_id;

DROP INDEX IF EXISTS idx_documents_source_acl_enforced;
ALTER TABLE documents
    DROP COLUMN IF EXISTS source_acl_enforced;

DROP TRIGGER IF EXISTS rls_shadow_write ON document_source_acls;
DROP POLICY IF EXISTS tenant_isolation ON document_source_acls;
DROP TABLE IF EXISTS document_source_acls;
