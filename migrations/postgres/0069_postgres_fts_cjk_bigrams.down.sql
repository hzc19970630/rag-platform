-- migrate: no-transaction
DROP INDEX CONCURRENTLY IF EXISTS knowledge_index_records_cjk_bigrams_gin_idx;
DROP INDEX CONCURRENTLY IF EXISTS chunks_cjk_bigrams_gin_idx;
DROP FUNCTION IF EXISTS rag_cjk_bigrams(text);
