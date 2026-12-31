package vector

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/platform/search"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/platform/vecutil"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
)

// maxVectorLimit bounds an accidental oversample configuration. It is a
// safety valve, not a tuning target: the probe never needs more than a few
// hundred rows per query.
const maxVectorLimit = 2000

// Searcher runs cosine recall against the chunks HNSW index. The index is
// partial on embedding_dimension, so the query filters on the same column and
// the dimension must be inlined as a type modifier.
type Searcher struct {
	db      *gorm.DB
	metrics metrics.Recorder
}

// NewSearcherWithMetrics shares the process metrics registry with the vector
// adapter so underfilled tenant-filtered scans are visible in /metrics.
func NewSearcherWithMetrics(db *gorm.DB, recorder metrics.Recorder) *Searcher {
	if recorder == nil {
		recorder = metrics.Nop{}
	}
	return &Searcher{db: db, metrics: recorder}
}

const vectorRecallTemplate = `
WITH ann AS (
    SELECT e.chunk_id AS chunk_id,
           1 - (e.embedding::halfvec(%d) <=> ?::halfvec(%d)) AS score
    FROM chunk_embeddings e
    WHERE e.tenant_id = ?
      AND e.knowledge_base_id IN (?)
      AND e.model = ?
      AND e.dimension = %d
    ORDER BY e.embedding::halfvec(%d) <=> ?::halfvec(%d) ASC
    LIMIT ?
)
SELECT c.id AS chunk_id,
       COALESCE(c.current_revision, 1) AS chunk_revision,
       dv.document_id AS document_id,
       c.document_version_id AS document_version_id,
       c.knowledge_base_id AS knowledge_base_id,
       COALESCE(c.parent_id, '') AS parent_id,
       c.ordinal AS ordinal,
       c.content AS content,
       c.content_hash AS content_hash,
       c.heading_path AS heading_path,
       c.page_number AS page_number,
       c.source_path AS source_path,
       ann.score AS score,
       (SELECT count(*) FROM ann) AS ann_rows
FROM ann
JOIN chunks c ON c.id = ann.chunk_id
JOIN document_versions dv ON dv.id = c.document_version_id
JOIN documents d ON d.id = dv.document_id
WHERE c.status = ?
  AND c.parent_id IS NOT NULL
  AND d.latest_version_id = c.document_version_id
  AND d.status = ?
  AND d.deleted_at IS NULL
ORDER BY ann.score DESC
LIMIT ?`

const vectorTagFilter = "\n  AND (SELECT count(*) FROM document_tags dt WHERE dt.document_id = dv.document_id AND dt.tenant_id = ? AND dt.tag_id IN (?)) = ?\n"

// vectorFilteredRecallTemplate eliminates the CTE LIMIT barrier so pgvector's
// hnsw.iterative_scan continues traversing the HNSW graph until LIMIT matching
// rows satisfy tenant, folder/source ACL, tag, latest-version, and active-doc
// filters, then re-sorts the bounded candidate set by exact descending score
// (required because relaxed_order returns approximately ordered rows).
const vectorFilteredRecallTemplate = `
SELECT * FROM (
SELECT c.id AS chunk_id,
       COALESCE(c.current_revision, 1) AS chunk_revision,
       dv.document_id AS document_id,
       c.document_version_id AS document_version_id,
       c.knowledge_base_id AS knowledge_base_id,
       COALESCE(c.parent_id, '') AS parent_id,
       c.ordinal AS ordinal,
       c.content AS content,
       c.content_hash AS content_hash,
       c.heading_path AS heading_path,
       c.page_number AS page_number,
       c.source_path AS source_path,
       1 - (e.embedding::halfvec(%d) <=> ?::halfvec(%d)) AS score,
       0 AS ann_rows
FROM chunk_embeddings e
JOIN chunks c ON c.id = e.chunk_id AND c.tenant_id = e.tenant_id
JOIN document_versions dv ON dv.id = c.document_version_id AND dv.tenant_id = e.tenant_id
JOIN documents d ON d.id = dv.document_id AND d.tenant_id = e.tenant_id
WHERE e.tenant_id = ?
  AND e.knowledge_base_id IN (?)
  AND e.model = ?
  AND e.dimension = %d
  AND c.status = ?
  AND c.parent_id IS NOT NULL
  AND d.latest_version_id = c.document_version_id
  AND d.status = ?
  AND d.deleted_at IS NULL
ORDER BY e.embedding::halfvec(%d) <=> ?::halfvec(%d) ASC
LIMIT ?
) AS sub
ORDER BY sub.score DESC`

const vectorEFSearchStatement = "SET LOCAL hnsw.ef_search = %d"

// vectorIterativeScanStatement enables pgvector's filtered-scan continuation.
// It is a fixed literal rather than a configurable string so a caller cannot
// inject an arbitrary SET value.
const vectorIterativeScanStatement = "SET LOCAL hnsw.iterative_scan = relaxed_order"

// vectorScanLimit bounds the SQL LIMIT used for one recall query. Overfetch is
// only useful up to the point where the filtered result can fill TopK; the cap
// keeps a misconfigured oversample from turning into an accidental full scan.
func vectorScanLimit(topK, oversample int) int {
	if oversample <= 0 {
		oversample = 1
	}
	limit := topK * oversample
	if limit > maxVectorLimit {
		limit = maxVectorLimit
	}
	return limit
}

func (s *Searcher) SearchVector(ctx context.Context, request ports.RecallRequest, embedding []float32) ([]ports.Hit, error) {
	dimension := len(embedding)
	if dimension <= 0 {
		return nil, fmt.Errorf("query embedding is empty")
	}
	if request.TopK <= 0 || len(request.KnowledgeBaseIDs) == 0 {
		return nil, nil
	}
	efSearch := request.EFSearch
	if efSearch < 0 {
		return nil, fmt.Errorf("vector ef_search must not be negative")
	}
	oversample := request.Oversample
	if oversample <= 0 {
		oversample = 1
	}
	folderClause, folderArgs, denyAll := search.FolderSQLFilter("d", request.KnowledgeBaseIDs, request.Scope)
	if denyAll {
		return nil, nil
	}
	limit := vectorScanLimit(request.TopK, oversample)
	// dimension is a validated positive integer, so inlining it as a type
	// modifier is safe; it cannot carry user input.
	literal := vecutil.Literal(embedding)
	hasSelectiveFilter := folderClause != "" || len(request.TagIDs) > 0

	buildFilteredQuery := func(scanLimit int) (string, []any) {
		q := fmt.Sprintf(vectorFilteredRecallTemplate, dimension, dimension, dimension, dimension, dimension)
		a := []any{
			literal,
			request.TenantID, request.KnowledgeBaseIDs, request.EmbeddingModel,
			status.EvidenceReady, status.EvidenceReady,
		}
		if folderClause != "" {
			q = strings.Replace(q, "ORDER BY e.embedding::halfvec", "\n  AND "+folderClause+"\nORDER BY e.embedding::halfvec", 1)
			a = append(a, folderArgs...)
		}
		if len(request.TagIDs) > 0 {
			q = strings.Replace(q, "ORDER BY e.embedding::halfvec", vectorTagFilter+"ORDER BY e.embedding::halfvec", 1)
			a = append(a, request.TenantID, request.TagIDs, len(request.TagIDs))
		}
		a = append(a, literal, scanLimit)
		return q, a
	}

	var query string
	var args []any
	useIterativeScan := request.IterativeScan
	if hasSelectiveFilter {
		// Push selective ACL/tag filters directly into the ordered HNSW scan so
		// pgvector's iterative_scan avoids post-filter recall collapse while
		// respecting the operator's IterativeScan kill switch.
		query, args = buildFilteredQuery(limit)
	} else {
		query = fmt.Sprintf(vectorRecallTemplate, dimension, dimension, dimension, dimension, dimension)
		args = []any{
			literal,
			request.TenantID, request.KnowledgeBaseIDs, request.EmbeddingModel,
			literal, limit,
			status.EvidenceReady, status.EvidenceReady,
			request.TopK,
		}
	}

	runScan := func(tx *gorm.DB, q string, a []any, iterative bool) ([]ports.Hit, int, error) {
		if efSearch > 0 {
			// efSearch is a validated non-negative int, so inlining is safe.
			if err := tx.Exec(fmt.Sprintf(vectorEFSearchStatement, efSearch)).Error; err != nil {
				return nil, 0, fmt.Errorf("set hnsw.ef_search: %w", err)
			}
		}
		if iterative {
			if err := tx.Exec(vectorIterativeScanStatement).Error; err != nil {
				return nil, 0, fmt.Errorf("set hnsw.iterative_scan: %w", err)
			}
		}
		rows, err := tx.Raw(q, a...).Rows()
		if err != nil {
			return nil, 0, fmt.Errorf("vector recall: %w", err)
		}
		defer rows.Close()

		var out []ports.Hit
		annRows := 0
		rank := 0
		for rows.Next() {
			var hit ports.Hit
			var scannedAnnRows int
			if err := rows.Scan(&hit.ChunkID, &hit.ChunkRevision, &hit.DocumentID, &hit.DocumentVersionID, &hit.KnowledgeBaseID, &hit.ParentID, &hit.Ordinal, &hit.Content, &hit.ContentHash, &hit.HeadingPath, &hit.PageNumber, &hit.SourcePath, &hit.Score, &scannedAnnRows); err != nil {
				return nil, 0, fmt.Errorf("scan vector hit: %w", err)
			}
			if scannedAnnRows > annRows {
				annRows = scannedAnnRows
			}
			// Similarity is 1 - cosine distance, so the threshold is a 0-1 floor.
			if hit.Score < request.Threshold {
				continue
			}
			rank++
			hit.Rank = rank
			hit.Channel = ports.ChannelVector
			out = append(out, hit)
			if len(out) == request.TopK {
				break
			}
		}
		if err := rows.Err(); err != nil {
			return nil, 0, err
		}
		return out, annRows, nil
	}

	var hits []ports.Hit
	var annRows int
	err := tenantdb.InTx(ctx, s.db, request.TenantID, func(tx *gorm.DB) error {
		var scanErr error
		hits, annRows, scanErr = runScan(tx, query, args, useIterativeScan)
		return scanErr
	})
	if err != nil {
		return nil, err
	}

	// If an unfiltered CTE scan saturated its ANN LIMIT yet still underfilled
	// TopK (e.g., due to superseded or soft-deleted chunks dropped after the
	// CTE), run one joined iterative scan in a separate transaction so a
	// fallback error can never poison the primary scan transaction.
	if !hasSelectiveFilter && useIterativeScan && len(hits) < request.TopK && limit < maxVectorLimit && (annRows >= limit || len(hits) == 0) {
		fallbackQuery, fallbackArgs := buildFilteredQuery(limit)
		var fallbackHits []ports.Hit
		fbErr := tenantdb.InTx(ctx, s.db, request.TenantID, func(tx *gorm.DB) error {
			var scanErr error
			fallbackHits, _, scanErr = runScan(tx, fallbackQuery, fallbackArgs, true)
			return scanErr
		})
		if fbErr == nil && len(fallbackHits) > len(hits) {
			hits = fallbackHits
		}
	}

	// An underfilled scan is the symptom of a tenant filter applied after the
	// ANN candidate list was chosen. Keep the signal visible instead of
	// silently returning fewer rows than the caller asked for.
	if len(hits) < request.TopK {
		if s.metrics != nil {
			s.metrics.Inc("vector_recall_underfill_total", metrics.Labels(
				"ef_search", strconv.Itoa(efSearch),
				"oversample", strconv.Itoa(oversample),
			))
		}
		slog.Warn("vector_recall_underfill",
			"tenant_id", request.TenantID,
			"knowledge_base_count", len(request.KnowledgeBaseIDs),
			"requested", request.TopK,
			"returned", len(hits),
			"ef_search", efSearch,
			"oversample", oversample,
		)
	}
	return hits, nil
}
