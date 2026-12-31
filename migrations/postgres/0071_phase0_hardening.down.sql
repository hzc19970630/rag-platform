ALTER TABLE model_providers
    DROP COLUMN IF EXISTS rerank_protocol;

ALTER TABLE document_versions
    DROP COLUMN IF EXISTS mime_type,
    DROP COLUMN IF EXISTS filename;
