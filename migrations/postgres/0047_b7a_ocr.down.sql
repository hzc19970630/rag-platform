DROP TABLE IF EXISTS ocr_cache;
ALTER TABLE document_versions DROP COLUMN IF EXISTS page_coverage;
ALTER TABLE model_catalog_entries DROP COLUMN IF EXISTS supports_vision;
