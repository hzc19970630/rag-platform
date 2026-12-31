package vector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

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
const (
	maxVectorLimit      = 2000
	defaultHNSWEFSearch = 40
	// maxHNSWEFSearch is pgvector's hard upper bound for hnsw.ef_search (1..1000).
	maxHNSWEFSearch = 1000
	// maxHalfvecDimension is pgvector's hard upper bound for halfvec HNSW indexes.
	maxHalfvecDimension = 4000
)

// Searcher runs cosine recall against the chunks HNSW index. The index is
// partial on embedding_dimension, so the query filters on the same column and
// the dimension must be inlined as a type modifier.
type Searcher struct {
	db                       *gorm.DB
	metrics                  metrics.Recorder
	iterativeScanUnsupported atomic.Bool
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
),
matched AS (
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
    LIMIT ?
)
SELECT chunk_id,
       chunk_revision,
       document_id,
       document_version_id,
       knowledge_base_id,
       parent_id,
       ordinal,
       content,
       content_hash,
       heading_path,
       page_number,
       source_path,
       score,
       ann_rows
FROM matched
UNION ALL
SELECT '' AS chunk_id,
       0 AS chunk_revision,
       '' AS document_id,
       '' AS document_version_id,
       '' AS knowledge_base_id,
       '' AS parent_id,
       0 AS ordinal,
       '' AS content,
       '' AS content_hash,
       '' AS heading_path,
       0 AS page_number,
       '' AS source_path,
       CAST(0.0 AS DOUBLE PRECISION) AS score,
       (SELECT count(*) FROM ann) AS ann_rows
WHERE NOT EXISTS (SELECT 1 FROM matched)
  AND (SELECT count(*) FROM ann) > 0
ORDER BY score DESC`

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

var warnIterativeScanUnsupportedOnce sync.Once

func isUnrecognizedConfigParam(err error) bool {
	if err == nil {
		return false
	}
	var sqlState interface{ SQLState() string }
	if errors.As(err, &sqlState) && sqlState.SQLState() == "42704" {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "unrecognized configuration parameter")
}

func (s *Searcher) setIterativeScan(tx *gorm.DB) (bool, error) {
	if s != nil && s.iterativeScanUnsupported.Load() {
		return false, nil
	}
	isPG := tx.Dialector != nil && tx.Dialector.Name() == "postgres"
	if !isPG {
		if err := tx.Exec(vectorIterativeScanStatement).Error; err != nil {
			return false, fmt.Errorf("set hnsw.iterative_scan: %w", err)
		}
		return true, nil
	}
	// pgvector 0.7.x supports halfvec HNSW indexes (minPgvectorVersion=0.7.0)
	// while hnsw.iterative_scan arrived in 0.8.0. Use a SAVEPOINT so an
	// unrecognized GUC on 0.7.x degrades gracefully without aborting the tx.
	if err := tx.Exec("SAVEPOINT vector_iterative_scan").Error; err != nil {
		if execErr := tx.Exec(vectorIterativeScanStatement).Error; execErr != nil {
			return false, fmt.Errorf("set hnsw.iterative_scan: %w", execErr)
		}
		return true, nil
	}
	if err := tx.Exec(vectorIterativeScanStatement).Error; err != nil {
		if isUnrecognizedConfigParam(err) {
			if s != nil {
				s.iterativeScanUnsupported.Store(true)
			}
			_ = tx.Exec("ROLLBACK TO SAVEPOINT vector_iterative_scan").Error
			_ = tx.Exec("RELEASE SAVEPOINT vector_iterative_scan").Error
			warnIterativeScanUnsupportedOnce.Do(func() {
				slog.Warn("vector_iterative_scan_unsupported", "error", err, "hint", "upgrade pgvector to >= 0.8.0 for hnsw.iterative_scan")
			})
			return false, nil
		}
		_ = tx.Exec("ROLLBACK TO SAVEPOINT vector_iterative_scan").Error
		return false, fmt.Errorf("set hnsw.iterative_scan: %w", err)
	}
	_ = tx.Exec("RELEASE SAVEPOINT vector_iterative_scan").Error
	return true, nil
}

func clampHNSWEFSearch(value int) int {
	if value < defaultHNSWEFSearch {
		return defaultHNSWEFSearch
	}
	if value > maxHNSWEFSearch {
		return maxHNSWEFSearch
	}
	return value
}

func dedupeVectorStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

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
	if dimension > maxHalfvecDimension {
		return nil, fmt.Errorf("query embedding dimension %d exceeds halfvec limit %d", dimension, maxHalfvecDimension)
	}
	kbIDs := dedupeVectorStrings(request.KnowledgeBaseIDs)
	if request.TopK <= 0 || len(kbIDs) == 0 {
		return nil, nil
	}
	tagIDs := dedupeVectorStrings(request.TagIDs)
	efSearch := request.EFSearch
	if efSearch < 0 {
		return nil, fmt.Errorf("vector ef_search must not be negative")
	}
	oversample := request.Oversample
	if oversample <= 0 {
		oversample = 1
	}
	folderClause, folderArgs, denyAll := search.FolderSQLFilter("d", kbIDs, request.Scope)
	if denyAll {
		return nil, nil
	}
	limit := vectorScanLimit(request.TopK, oversample)
	// dimension is a validated positive integer, so inlining it as a type
	// modifier is safe; it cannot carry user input.
	literal := vecutil.Literal(embedding)
	hasSelectiveFilter := folderClause != "" || len(tagIDs) > 0

	buildFilteredQuery := func(scanLimit int) (string, []any) {
		q := fmt.Sprintf(vectorFilteredRecallTemplate, dimension, dimension, dimension, dimension, dimension)
		a := []any{
			literal,
			request.TenantID, kbIDs, request.EmbeddingModel,
			status.EvidenceReady, status.EvidenceReady,
		}
		if folderClause != "" {
			q = strings.Replace(q, "ORDER BY e.embedding::halfvec", "\n  AND "+folderClause+"\nORDER BY e.embedding::halfvec", 1)
			a = append(a, folderArgs...)
		}
		if len(tagIDs) > 0 {
			q = strings.Replace(q, "ORDER BY e.embedding::halfvec", vectorTagFilter+"ORDER BY e.embedding::halfvec", 1)
			a = append(a, request.TenantID, tagIDs, len(tagIDs))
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
			request.TenantID, kbIDs, request.EmbeddingModel,
			literal, limit,
			status.EvidenceReady, status.EvidenceReady,
			request.TopK,
		}
	}

	runScan := func(tx *gorm.DB, q string, a []any, iterative bool, scanLimit int) ([]ports.Hit, int, int, bool, error) {
		iterativeActive := false
		iterativeDegraded := false
		if iterative {
			supported, err := s.setIterativeScan(tx)
			if err != nil {
				return nil, 0, 0, false, err
			}
			iterativeActive = supported
			iterativeDegraded = !supported
		}
		effectiveEF := efSearch
		if effectiveEF > maxHNSWEFSearch {
			effectiveEF = maxHNSWEFSearch
		}
		if !iterativeActive && (iterativeDegraded || hasSelectiveFilter || scanLimit > defaultHNSWEFSearch) {
			boosted := clampHNSWEFSearch(scanLimit)
			if boosted > effectiveEF {
				effectiveEF = boosted
			}
		}
		if effectiveEF > 0 {
			// effectiveEF is a validated bounded int, so inlining is safe.
			if err := tx.Exec(fmt.Sprintf(vectorEFSearchStatement, effectiveEF)).Error; err != nil {
				return nil, 0, 0, false, fmt.Errorf("set hnsw.ef_search: %w", err)
			}
		}
		rows, err := tx.Raw(q, a...).Rows()
		if err != nil {
			return nil, 0, 0, false, fmt.Errorf("vector recall: %w", err)
		}
		defer rows.Close()

		var out []ports.Hit
		annRows := 0
		rawRows := 0
		thresholdPruned := false
		rank := 0
		for rows.Next() {
			var hit ports.Hit
			var scannedAnnRows int
			if err := rows.Scan(&hit.ChunkID, &hit.ChunkRevision, &hit.DocumentID, &hit.DocumentVersionID, &hit.KnowledgeBaseID, &hit.ParentID, &hit.Ordinal, &hit.Content, &hit.ContentHash, &hit.HeadingPath, &hit.PageNumber, &hit.SourcePath, &hit.Score, &scannedAnnRows); err != nil {
				return nil, 0, 0, false, fmt.Errorf("scan vector hit: %w", err)
			}
			if scannedAnnRows > annRows {
				annRows = scannedAnnRows
			}
			// Sentinel row emitted only when matched is empty and ann > 0 so we
			// can distinguish an empty KB from a saturated stale-candidate CTE.
			if hit.ChunkID == "" {
				continue
			}
			rawRows++
			// Similarity is 1 - cosine distance, so the threshold is a 0-1 floor.
			if hit.Score < request.Threshold {
				thresholdPruned = true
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
			return nil, 0, 0, false, err
		}
		return out, annRows, rawRows, thresholdPruned, nil
	}

	var hits []ports.Hit
	var annRows int
	var rawRows int
	var thresholdPruned bool
	err := tenantdb.InTx(ctx, s.db, request.TenantID, func(tx *gorm.DB) error {
		var scanErr error
		hits, annRows, rawRows, thresholdPruned, scanErr = runScan(tx, query, args, useIterativeScan, limit)
		return scanErr
	})
	if err != nil {
		return nil, err
	}

	// If an unfiltered CTE scan saturated its ANN LIMIT yet still underfilled
	// TopK before score thresholding (including zero outer rows because all CTE
	// candidates were superseded/soft-deleted, detected via the sentinel row's
	// ann_rows), run one joined iterative scan in a separate transaction so a
	// fallback error cannot poison the primary transaction. Empty KBs (annRows
	// == 0), threshold-pruned scans, and pgvector < 0.8 instances where
	// hnsw.iterative_scan is unsupported skip the fallback cleanly.
	if !hasSelectiveFilter && useIterativeScan && !s.iterativeScanUnsupported.Load() && rawRows < request.TopK && !thresholdPruned && annRows >= limit {
		fallbackQuery, fallbackArgs := buildFilteredQuery(limit)
		var (
			fallbackHits            []ports.Hit
			fallbackRawRows         int
			fallbackThresholdPruned bool
		)
		fbErr := tenantdb.InTx(ctx, s.db, request.TenantID, func(tx *gorm.DB) error {
			var scanErr error
			fallbackHits, _, fallbackRawRows, fallbackThresholdPruned, scanErr = runScan(tx, fallbackQuery, fallbackArgs, true, limit)
			return scanErr
		})
		if fbErr != nil {
			slog.Warn("vector_recall_fallback_failed",
				"tenant_id", request.TenantID,
				"knowledge_base_count", len(kbIDs),
				"requested", request.TopK,
				"primary_hits", len(hits),
				"error", fbErr,
			)
		} else if len(fallbackHits) > len(hits) {
			hits = fallbackHits
			rawRows = fallbackRawRows
			thresholdPruned = fallbackThresholdPruned
		} else if len(fallbackHits) == len(hits) && (fallbackRawRows > rawRows || (fallbackThresholdPruned && fallbackRawRows >= request.TopK)) {
			rawRows = fallbackRawRows
			thresholdPruned = fallbackThresholdPruned
		}
	}

	// An underfilled scan is the symptom of a tenant filter applied after the
	// ANN candidate list was chosen. Keep the signal visible instead of
	// silently returning fewer rows than the caller asked for — unless the full
	// candidate pool satisfied TopK and rows were simply pruned by the caller's
	// similarity threshold.
	if len(hits) < request.TopK && !(thresholdPruned && rawRows >= request.TopK) {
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
