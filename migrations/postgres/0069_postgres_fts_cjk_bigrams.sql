-- migrate: no-transaction
-- CJK 2-character bigram GIN expression indexes accelerating zero-AGPL
-- `postgres_fts` Chinese/Japanese/Korean keyword recall on vanilla PostgreSQL,
-- AWS RDS/Aurora, openGauss, and KingbaseES without zhparser or pg_search.
-- Unlike pg_trgm (which requires >=3 characters), `rag_cjk_bigrams(content)`
-- indexes every adjacent 2-character CJK pair so natural 2-char Chinese words
-- (e.g. "预算", "审批") stay on the GIN index with zero full-table Seq Scans.

CREATE OR REPLACE FUNCTION rag_cjk_bigrams(input text)
RETURNS text[]
LANGUAGE sql
IMMUTABLE
PARALLEL SAFE
AS $$
    SELECT COALESCE(
        ARRAY(
            SELECT DISTINCT substr(m[1], i, 2)
            FROM regexp_matches(
                lower(COALESCE(input, '')),
                '[\u3400-\u4DBF\u4E00-\u9FFF\uF900-\uFAFF\u3040-\u309F\u30A0-\u30FF\u31F0-\u31FF\u1100-\u11FF\u3130-\u318F\uAC00-\uD7AF\U00020000-\U0002CEAF]{2,}',
                'g'
            ) AS m
            CROSS JOIN LATERAL generate_series(1, char_length(m[1]) - 1) AS i
        ),
        ARRAY[]::text[]
    );
$$;

CREATE INDEX CONCURRENTLY IF NOT EXISTS chunks_cjk_bigrams_gin_idx
    ON chunks
    USING gin (rag_cjk_bigrams(content))
    WHERE parent_id IS NOT NULL;

CREATE INDEX CONCURRENTLY IF NOT EXISTS knowledge_index_records_cjk_bigrams_gin_idx
    ON knowledge_index_records
    USING gin (rag_cjk_bigrams(content))
    WHERE status = 'ACTIVE';
