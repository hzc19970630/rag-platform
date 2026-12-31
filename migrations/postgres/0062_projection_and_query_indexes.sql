-- migrate: no-transaction
-- High-value composite and partial vector indexes for Wiki knowledge search,
-- document version lookups, and live table asset authorization checks.
-- Uses CONCURRENTLY so large existing tables are never write-blocked on upgrade.

-- Speeds up Wiki hybrid search filtering on knowledge_index_records by tenant,
-- knowledge base, status, embedding model, and dimension.
CREATE INDEX CONCURRENTLY IF NOT EXISTS knowledge_index_records_vector_scope_idx
    ON knowledge_index_records (tenant_id, knowledge_base_id, status, embedding_model, embedding_dimension);

-- Partial HNSW vector indexes for common embedding dimensions (1024 and 1536),
-- matching the exact cast, operator class, and predicate in
-- internal/knowledgeprojection/search.go (knowledgeVectorTemplate).
CREATE INDEX CONCURRENTLY IF NOT EXISTS knowledge_index_records_vector_1024_idx
    ON knowledge_index_records
    USING hnsw ((embedding::halfvec(1024)) halfvec_cosine_ops)
    WITH (m = 16, ef_construction = 64)
    WHERE status = 'ACTIVE' AND embedding IS NOT NULL AND embedding_dimension = 1024;

CREATE INDEX CONCURRENTLY IF NOT EXISTS knowledge_index_records_vector_1536_idx
    ON knowledge_index_records
    USING hnsw ((embedding::halfvec(1536)) halfvec_cosine_ops)
    WITH (m = 16, ef_construction = 64)
    WHERE status = 'ACTIVE' AND embedding IS NOT NULL AND embedding_dimension = 1536;

-- Speeds up per-document version history and latest status queries.
CREATE INDEX CONCURRENTLY IF NOT EXISTS document_versions_document_status_created_idx
    ON document_versions (tenant_id, document_id, status, created_at DESC);

-- Speeds up liveTableAsset and tenant-scoped table_assets version lookups.
CREATE INDEX CONCURRENTLY IF NOT EXISTS table_assets_scope_version_idx
    ON table_assets (tenant_id, knowledge_base_id, document_version_id);
