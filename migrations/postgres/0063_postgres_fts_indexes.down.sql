-- migrate: no-transaction
DROP INDEX CONCURRENTLY IF EXISTS knowledge_index_records_fts_simple_gin_idx;
DROP INDEX CONCURRENTLY IF EXISTS chunks_fts_simple_gin_idx;
