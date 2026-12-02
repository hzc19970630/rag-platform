-- B7a: vision-model OCR for pages without a text layer.
--
-- supports_vision declares which chat entries accept image parts. page_coverage
-- is the per-page manifest the worker writes after transcription so mixed PDFs
-- report text/ocr/media_skipped per page. ocr_cache makes rebuilds and
-- re-uploads reuse a paid transcription; it is tenant-scoped because the cached
-- text is document content.

ALTER TABLE model_catalog_entries
    ADD COLUMN IF NOT EXISTS supports_vision BOOLEAN NOT NULL DEFAULT false;

COMMENT ON COLUMN model_catalog_entries.supports_vision IS
    'Chat models only: true when the provider accepts image parts; vision OCR uses it.';

ALTER TABLE document_versions
    ADD COLUMN IF NOT EXISTS page_coverage JSONB NOT NULL DEFAULT '[]'::jsonb;

COMMENT ON COLUMN document_versions.page_coverage IS
    'B7a per-page coverage: [{page, source: text|chart|ocr|media_skipped, reason, model}].';

CREATE TABLE IF NOT EXISTS ocr_cache (
    id BIGSERIAL PRIMARY KEY,
    tenant_id VARCHAR(64) NOT NULL,
    content_hash VARCHAR(128) NOT NULL,
    page INTEGER NOT NULL,
    model VARCHAR(128) NOT NULL,
    prompt_version VARCHAR(64) NOT NULL,
    text TEXT NOT NULL DEFAULT '',
    prompt_tokens INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT ocr_cache_key_unique UNIQUE (tenant_id, content_hash, page, model, prompt_version)
);

CREATE INDEX IF NOT EXISTS ocr_cache_tenant_idx ON ocr_cache (tenant_id, created_at DESC);

ALTER TABLE ocr_cache ENABLE ROW LEVEL SECURITY;
ALTER TABLE ocr_cache FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_shadow_allow ON ocr_cache;
DROP POLICY IF EXISTS tenant_isolation ON ocr_cache;
CREATE POLICY tenant_isolation ON ocr_cache FOR ALL TO PUBLIC
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

DROP TRIGGER IF EXISTS rls_shadow_write ON ocr_cache;
CREATE TRIGGER rls_shadow_write AFTER INSERT OR UPDATE OR DELETE ON ocr_cache
    FOR EACH ROW EXECUTE FUNCTION rls_shadow_violation();
