-- migrate: no-transaction
DROP INDEX CONCURRENTLY IF EXISTS knowledge_index_content_trgm_idx;
DROP INDEX CONCURRENTLY IF EXISTS chunks_content_trgm_idx;
