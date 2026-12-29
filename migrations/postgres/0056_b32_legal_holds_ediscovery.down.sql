DROP TABLE IF EXISTS ediscovery_exports;
DROP TABLE IF EXISTS retention_policies;
DROP TABLE IF EXISTS legal_holds;

ALTER TABLE documents
    DROP COLUMN IF EXISTS purged_content_at,
    DROP COLUMN IF EXISTS metadata_only;
