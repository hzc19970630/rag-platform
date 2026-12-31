-- Phase 0 hardening:
--   1. Preserve exact UTF-8/CJK filename and canonical mime_type on
--      document_versions so zero-downtime shadow cutover never decodes from
--      ASCII-sanitized object keys.
--   2. Persist optional rerank_protocol dialect on tenant model_providers so
--      BYOM Cohere v2 / TEI / vLLM / DashScope rerankers behind proxy paths
--      do not silently degrade to Cohere v1.
-- No new tables are added (76-table RLS inventory remains unchanged).

ALTER TABLE document_versions
    ADD COLUMN IF NOT EXISTS filename TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS mime_type TEXT NOT NULL DEFAULT '';

ALTER TABLE model_providers
    ADD COLUMN IF NOT EXISTS rerank_protocol VARCHAR(32) NOT NULL DEFAULT '';
