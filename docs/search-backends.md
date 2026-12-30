# Pluggable Keyword Search Backends

RAG Platform decouples keyword recall for both the **Evidence Index** (`ports.KeywordSearcher`) and the **Knowledge Index** (`search.KnowledgeKeywordSearcher`) behind a single factory (`internal/platform/search/factory.go`). This allows commercial, cloud-managed, Xinchuang (openGauss / KingbaseES), and high-scale deployments to choose the right search engine without modifying domain or retrieval code.

## Backend Comparison

| Dimension | `paradedb` (Default) | `postgres_fts` (Zero-AGPL) | `opensearch` (External Scale-Out) |
| --- | --- | --- | --- |
| **Underlying Engine** | ParadeDB `pg_search` (Tantivy BM25 in PostgreSQL) | Built-in SQL FTS (`to_tsvector('simple', ...)` + `ts_rank_cd`) + weighted CJK bigram `strpos` | OpenSearch 2.x/3.x or Elasticsearch 8.x REST JSON API |
| **License / Compliance** | AGPL-3.0 (requires commercial license or AGPL compliance for redistribution) | **Zero AGPL / zero extensions** (PostgreSQL License / standard SQL) | OpenSearch: **Apache-2.0**; Elasticsearch: Elastic License / SSPL |
| **Database Compatibility** | Self-hosted ParadeDB PostgreSQL 17 | Vanilla PostgreSQL 15+, AWS RDS/Aurora PG, Cloud SQL, AlloyDB, **openGauss**, **KingbaseES** | Any supported relational DB + dedicated OpenSearch/ES cluster |
| **Required Migration** | `0004`, `0010` (`USING bm25`) | `0063_postgres_fts_indexes.sql` (`USING gin`) | `OpenSearchSearcher.EnsureIndexes(ctx)` (`<prefix>_chunks`, `<prefix>_knowledge`) |
| **Write / Sync Path** | Automatic (in-table PG row) | Automatic (in-table PG row) | `evidenceindex.MultiWriter` mirrors chunks after PG commit (`_bulk` / `_delete_by_query`) |
| **Latin Ranking** | Tantivy BM25 (`pdb.score`) | GIN-backed `ts_rank_cd` over `'simple'` tsvector | Lucene BM25 (`multi_match` on `content`, `heading_path^1.5`) |
| **CJK Recall** | Bigram disjunction via `SanitizeBM25Query` | Script-split weighted whole-run + bigram `strpos(lower(...), ?)` | Lucene BM25 over sanitized terms (supports custom `cjk`/`ik`/`smartcn` index analyzers) |
| **ACL & Tenant Pushdown** | Exact SQL (`FolderSQLFilter` + D4 `document_source_acls` + PG RLS) | Exact SQL (`FolderSQLFilter` + D4 `document_source_acls` + PG RLS) | Strict `bool.filter` pushdown (`tenant_id`, `knowledge_base_id`, `status=EVIDENCE_READY`, `tag_ids` AND, folder ID/path, D4 `source_acl_enforced` + `allowed_principals` / live `AllowedDocumentIDsFunc`) |
| **Recommended Scale** | Single-node PG up to ~1M chunks | Zero-AGPL / managed PG / Xinchuang up to ~500k–1M chunks | Multi-million chunks, isolated search compute, high QPS |

---

## Architecture & Security Guarantees

### 1. Shared Query Sanitization (`ExtractSearchTerms`)
All three backends sanitize raw user input through `search.ExtractSearchTerms` / `search.SanitizeBM25Query`:
- Strips all parser syntax characters (quotes, parentheses, colons, boolean symbols, wildcards, SQL punctuation).
- Removes reserved query operators (`and`, `or`, `not`) and English/Chinese stopwords so disjunction queries never degenerate into matching every chunk.
- Caps total clauses at `64` unique terms to prevent clause explosion on long CJK inputs.
- For `postgres_fts`, `extractFTSTerms` additionally splits mixed-script tokens (e.g. `PostgreSQL数据库` → Latin `postgresql` + CJK `数据库`/`数据`/`据库`) and validates every `to_tsquery` lexeme against Unicode letters/digits only.

### 2. Zero-AGPL Native `postgres_fts`
- **Latin/Alphanumeric Queries**: Execute `to_tsvector('simple', c.content) @@ to_tsquery('simple', ?)` with `ts_rank_cd(...)`, matching the partial GIN expression indexes created by `migrations/postgres/0063_postgres_fts_indexes.sql`:
  - `chunks_fts_simple_gin_idx` (`WHERE parent_id IS NOT NULL`)
  - `knowledge_index_records_fts_simple_gin_idx` (`WHERE status = 'ACTIVE'`)
- **CJK Queries**: PostgreSQL's built-in `'simple'` configuration tokenizes on whitespace/punctuation and does not segment continuous Chinese/Japanese/Korean text. `postgres_fts` automatically falls back to weighted `strpos(lower(...), ?)` disjunctions over each CJK run (weight `2.0` for runs > 2 runes) and its bigrams (weight `1.0`), normalized to `(0, 1]`. Queries remain tightly bounded by `chunks_scope_idx (tenant_id, knowledge_base_id, document_version_id, status)`.
- **Security Parity**: Enforces the exact same predicates as `BM25Searcher` inside `tenantdb.InTx`: `c.tenant_id = ?`, `c.knowledge_base_id IN ?`, `c.status = 'EVIDENCE_READY'`, `c.parent_id IS NOT NULL`, `d.latest_version_id = c.document_version_id`, `d.status = 'EVIDENCE_READY'`, `d.deleted_at IS NULL`, `ports.FolderSQLFilter` (B6-c/B6-d folder grants + D4 `document_source_acls`), and `document_tags` AND-filtering.
- **Honest Tradeoff**: Pure-Latin queries hit the GIN index directly; pure-CJK queries scan within the KB's `chunks_scope_idx` slice using `strpos`. This eliminates any need for `pg_search`, `zhparser`, or `pg_trgm` extensions on managed RDS/openGauss/KingbaseES. For very large CJK corpora (> 500k chunks inside a single KB), prefer `opensearch` with a CJK analyzer (`ik_smart` / `cjk`).

### 3. External `opensearch` Adapter & `evidenceindex.MultiWriter`
- **Index Lifecycle**:
  - `EnsureIndexes(ctx)` idempotently creates `<prefix>_chunks` and `<prefix>_knowledge` with strict `keyword` / `text` / `boolean` / `integer` mappings. Index prefixes are strictly validated (`^[a-z0-9][a-z0-9_-]{0,63}$`) to prevent URL path traversal.
  - `MultiWriter` wraps PostgreSQL `*evidenceindex.Writer` and an optional `ExternalSearchSink` (`*search.OpenSearchSearcher`):
    1. **Chunk stage (`IndexChunks`)**: Writes child chunks after Postgres commit with status `CHUNKED` (excluded from search until published). Parent chunks are skipped.
    2. **Publish stage (`IndexVersion`)**: Verifies Postgres embedded chunks first, then promotes child chunks in OpenSearch to `status = EVIDENCE_READY` with enriched `folder_id`, `folder_path`, `tag_ids`, `source_acl_enforced`, and `allowed_principals`.
    3. **Chunk revision edit (`IndexChunks`)**: Re-indexes the edited `EVIDENCE_READY` chunk immediately after Postgres commit.
    4. **Delete / reprocess (`DeleteVersion`)**: Issues tenant-scoped `_delete_by_query` (`tenant_id` + `document_version_id`). Both IDs are mandatory; unscoped deletes are rejected.
- **Fail-Closed ACL Pushdown**:
  - Every query enforces `tenant_id`, `knowledge_base_id`, `status = EVIDENCE_READY`, `exists(parent_id)`, and one `term` filter per required `tag_id` (AND semantics).
  - Empty `FolderScopes` entries deny access (`denyAll` short-circuit with zero network calls).
  - When `Scope.BypassSourceACL` is false, documents with `source_acl_enforced = true` are **always excluded** unless the KB is explicitly source-ACL-scoped AND the caller matches either:
    - Live `OpenSearchOptions.AllowedDocumentIDsFunc` results (`terms` on `document_id`, failing closed on error or empty set), or
    - Indexed `allowed_principals` tokens (`user:<id>`, `department:<id>`, `group:<id>`), failing closed if the caller has no principal tokens.
  - **Defense-in-Depth & ACL Sync Caveat**: Because OpenSearch is an eventually consistent external projection, out-of-band ACL mutations (folder moves, tag edits, D4 connector ACL-only syncs) should trigger a document re-index or wire `AllowedDocumentIDsFunc` for live D4 lookup. Regardless, RAG Platform's retrieval executor always performs a post-recall `Authorizer.FilterReadable` check against PostgreSQL before returning any evidence.
- **Resilience**: Every HTTP call runs inside `resilience.Guard` (circuit breaker, per-tenant bulkhead, exponential jitter retries on transport/429/5xx, multi-endpoint round-robin failover, and `8 MiB` bounded response reads).

---

## Go Factory Usage

```go
searchCfg := search.BackendConfig{
    Backend: search.BackendPostgresFTS, // "paradedb" | "postgres_fts" | "opensearch"
    OpenSearch: search.OpenSearchOptions{
        Endpoints:   []string{"https://opensearch.internal:9200"},
        IndexPrefix: "rag_platform",
        APIKey:      os.Getenv("OPENSEARCH_API_KEY"),
    },
}

keywordSearcher, err := search.NewKeywordSearcher(searchCfg, db)
knowledgeSearcher, err := search.NewKnowledgeKeywordSearcher(searchCfg, db)

// When using OpenSearch, wrap the Postgres EvidenceIndexWriter with MultiWriter:
// osSearcher := keywordSearcher.(*search.OpenSearchSearcher)
// indexWriter := evidenceindex.NewMultiWriter(evidenceindex.New(db), osSearcher)
```

---

## Migration & Operations Guide

### Migrating from `paradedb` to `postgres_fts` (Zero Re-Ingestion)
1. Apply migration `0063_postgres_fts_indexes.sql` (builds `chunks_fts_simple_gin_idx` and `knowledge_index_records_fts_simple_gin_idx` idempotently using standard SQL).
2. Verify index usage on a Latin query with `EXPLAIN`:
   ```sql
   EXPLAIN SELECT id FROM chunks
   WHERE parent_id IS NOT NULL
     AND to_tsvector('simple', content) @@ to_tsquery('simple', 'deployment | architecture');
   ```
3. Switch the configured search backend from `paradedb` to `postgres_fts` and roll out `api` / `worker`.
4. (Optional, when moving to vanilla PG / RDS / openGauss / KingbaseES) Omit ParadeDB `pg_search` extension creation and BM25 indexes.
5. **Rollback**: Switch backend back to `paradedb` and optionally apply `0063_postgres_fts_indexes.down.sql`.

### Migrating to `opensearch`
1. Provision an OpenSearch 2.x/3.x or Elasticsearch 8.x cluster with TLS and API key or basic authentication.
2. Call `EnsureIndexes(ctx)` during startup or bootstrap to create `<prefix>_chunks` and `<prefix>_knowledge`.
3. Enable `evidenceindex.MultiWriter` so new uploads, edits, and deletions mirror to OpenSearch after PostgreSQL commits.
4. Backfill existing `EVIDENCE_READY` chunks (and active wiki pages) into OpenSearch in batches (`IndexChunks` / `IndexKnowledgeRecords`), then switch search backend configuration to `opensearch`.
5. Monitor circuit breaker open states (`resilience.ErrCircuitOpen`) and `_bulk` error metrics during rollout.
