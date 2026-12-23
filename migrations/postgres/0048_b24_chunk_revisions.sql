-- B24: immutable chunk revisions and citation revision pinning.
--
-- Editors can correct OCR/chunking mistakes on the current EVIDENCE_READY
-- version without mutating historical evidence in place. Previous chunk text
-- stays in chunk_revisions and existing message_citations record chunk_revision
-- so historical citations keep resolving their original text.

ALTER TABLE chunks
    ADD COLUMN IF NOT EXISTS current_revision INTEGER NOT NULL DEFAULT 1;

ALTER TABLE message_citations
    ADD COLUMN IF NOT EXISTS chunk_revision INTEGER;

CREATE TABLE IF NOT EXISTS chunk_revisions (
    id VARCHAR(128) PRIMARY KEY,
    tenant_id VARCHAR(64) NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    knowledge_base_id VARCHAR(64) NOT NULL REFERENCES knowledge_bases(id) ON DELETE CASCADE,
    chunk_id VARCHAR(96) NOT NULL REFERENCES chunks(id) ON DELETE CASCADE,
    revision INTEGER NOT NULL,
    content TEXT NOT NULL,
    content_hash VARCHAR(64) NOT NULL,
    editor VARCHAR(64) NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chunk_revisions_chunk_revision_unique UNIQUE (chunk_id, revision)
);

CREATE INDEX IF NOT EXISTS chunk_revisions_scope_idx
    ON chunk_revisions (tenant_id, knowledge_base_id, chunk_id, revision DESC);

INSERT INTO chunk_revisions (
    id, tenant_id, knowledge_base_id, chunk_id, revision, content, content_hash, editor, reason, created_at
)
SELECT
    c.id || ':r1',
    c.tenant_id,
    c.knowledge_base_id,
    c.id,
    1,
    c.content,
    c.content_hash,
    'system',
    'initial',
    c.created_at
FROM chunks c
WHERE c.parent_id IS NOT NULL
ON CONFLICT (chunk_id, revision) DO NOTHING;

UPDATE message_citations
SET chunk_revision = 1
WHERE chunk_id IS NOT NULL AND chunk_revision IS NULL;

ALTER TABLE chunk_revisions ENABLE ROW LEVEL SECURITY;
ALTER TABLE chunk_revisions FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON chunk_revisions;
DROP POLICY IF EXISTS tenant_isolation ON chunk_revisions;
CREATE POLICY tenant_isolation ON chunk_revisions FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON chunk_revisions;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON chunk_revisions
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();
