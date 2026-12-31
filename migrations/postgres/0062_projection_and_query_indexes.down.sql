-- migrate: no-transaction
DROP INDEX CONCURRENTLY IF EXISTS table_assets_scope_version_idx;
DROP INDEX CONCURRENTLY IF EXISTS document_versions_document_status_created_idx;
DROP INDEX CONCURRENTLY IF EXISTS knowledge_index_records_vector_1536_idx;
DROP INDEX CONCURRENTLY IF EXISTS knowledge_index_records_vector_1024_idx;
DROP INDEX CONCURRENTLY IF EXISTS knowledge_index_records_vector_scope_idx;
