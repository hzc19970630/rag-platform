-- migrate: no-transaction
-- Standard PostgreSQL / openGauss / KingbaseES full-text search (FTS) GIN
-- expression indexes supporting the zero-AGPL `postgres_fts` search backend.
-- Uses only the built-in `'simple'` text search configuration with no
-- third-party extensions (zero ParadeDB / pg_search dependency), and builds
-- CONCURRENTLY so large existing tables are never write-blocked on upgrade.

CREATE INDEX CONCURRENTLY IF NOT EXISTS chunks_fts_simple_gin_idx
    ON chunks
    USING gin (to_tsvector('simple', content))
    WHERE parent_id IS NOT NULL;

CREATE INDEX CONCURRENTLY IF NOT EXISTS knowledge_index_records_fts_simple_gin_idx
    ON knowledge_index_records
    USING gin (to_tsvector('simple', content))
    WHERE status = 'ACTIVE';
