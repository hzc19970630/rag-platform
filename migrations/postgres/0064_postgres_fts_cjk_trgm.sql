-- migrate: no-transaction
-- Trigram GIN indexes accelerating CJK `lower(content) LIKE '%term%'` recall
-- for the zero-AGPL `postgres_fts` search backend on PostgreSQL, AWS RDS/Aurora,
-- openGauss, and KingbaseES. Uses the standard contrib `pg_trgm` extension and
-- CONCURRENTLY so large existing tables are never write-blocked during upgrade.

CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE INDEX CONCURRENTLY IF NOT EXISTS chunks_content_trgm_idx
    ON chunks
    USING gin (lower(content) gin_trgm_ops);

CREATE INDEX CONCURRENTLY IF NOT EXISTS knowledge_index_content_trgm_idx
    ON knowledge_index_records
    USING gin (lower(content) gin_trgm_ops);
