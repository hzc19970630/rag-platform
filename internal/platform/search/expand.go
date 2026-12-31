package search

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
)

// ChunkExpander loads parent chunks and sibling neighbours around the selected
// evidence. Every extra chunk is a real, citable row: expansion adds context
// without inventing synthetic text. Scope filters are reapplied so expansion
// cannot pull in a chunk from outside the caller's authorization scope.
type ChunkExpander struct {
	db *gorm.DB
}

func NewChunkExpander(db *gorm.DB) *ChunkExpander {
	return &ChunkExpander{db: db}
}

const chunkColumnList = `
       c.id AS chunk_id,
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
       c.source_path AS source_path`

const parentChunksQuery = `
SELECT` + chunkColumnList + `
FROM chunks c
JOIN document_versions dv ON dv.id = c.document_version_id
JOIN documents d ON d.id = dv.document_id
WHERE c.tenant_id = ?
  AND c.knowledge_base_id IN ?
  AND c.status IN (?, ?)
  AND c.id IN ?
  AND d.status = ?
  AND d.deleted_at IS NULL
  AND d.latest_version_id = dv.id`

const neighbourChunksQuery = `
SELECT` + chunkColumnList + `
FROM chunks c
JOIN document_versions dv ON dv.id = c.document_version_id
JOIN documents d ON d.id = dv.document_id
WHERE c.tenant_id = ?
  AND c.document_version_id = ?
  AND c.status = ?
  AND c.parent_id IS NOT NULL
  AND c.ordinal IN ?
  AND d.status = ?
  AND d.deleted_at IS NULL
  AND d.latest_version_id = dv.id
ORDER BY c.ordinal`

func (e *ChunkExpander) Expand(ctx context.Context, request ports.RecallRequest, selected []ports.Candidate, options ports.ExpansionOptions) ([]ports.Candidate, error) {
	if len(selected) == 0 {
		return selected, nil
	}
	result := make([]ports.Candidate, len(selected))
	copy(result, selected)
	seen := map[string]bool{}
	anchorScore := map[string]float64{}
	for _, candidate := range selected {
		seen[candidate.ChunkID] = true
		if candidate.Score > anchorScore[candidate.ChunkID] {
			anchorScore[candidate.ChunkID] = candidate.Score
		}
	}

	if err := e.appendParents(ctx, request, selected, &result, seen, anchorScore, options.ScoreFactor); err != nil {
		return nil, err
	}
	if options.PerSide > 0 && options.MaxTotal > 0 {
		if err := e.appendNeighbours(ctx, request, selected, options, &result, seen, anchorScore); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (e *ChunkExpander) appendParents(ctx context.Context, request ports.RecallRequest, selected []ports.Candidate, result *[]ports.Candidate, seen map[string]bool, anchorScore map[string]float64, scoreFactor float64) error {
	parentIDs := make([]string, 0, len(selected))
	for _, candidate := range selected {
		if candidate.ParentID == "" || seen[candidate.ParentID] {
			continue
		}
		// Single-part FAQ chunks already contain the complete Q&A pair; expanding
		// their parent would duplicate context and could re-introduce stale
		// unedited parent text after B24 revision edits. Split long-answer parts
		// ("#partN") keep parent expansion to recover full answer context.
		if strings.HasPrefix(candidate.SourcePath, "faq:") && !strings.Contains(candidate.SourcePath, "#part") {
			continue
		}
		parentIDs = append(parentIDs, candidate.ParentID)
	}
	if len(parentIDs) == 0 {
		return nil
	}
	folderClause, folderArgs, denyAll := FolderSQLFilter("d", request.KnowledgeBaseIDs, request.Scope)
	if denyAll {
		return nil
	}
	query := parentChunksQuery
	args := []any{request.TenantID, request.KnowledgeBaseIDs, status.Parent, status.EvidenceReady, parentIDs, status.EvidenceReady}
	if folderClause != "" {
		query += "\n  AND " + folderClause
		args = append(args, folderArgs...)
	}
	hits, err := e.load(ctx, request.TenantID, query, args...)
	if err != nil {
		return err
	}
	for _, hit := range hits {
		if seen[hit.ChunkID] {
			continue
		}
		anchor := bestAnchor(selected, hit.ChunkID, hit.DocumentVersionID, anchorScore)
		appendExpanded(result, seen, hit, ports.ChannelParent, anchor, scoreFactor)
	}
	return nil
}

const neighbourChunksBatchQueryPrefix = `
SELECT` + chunkColumnList + `
FROM chunks c
JOIN document_versions dv ON dv.id = c.document_version_id
JOIN documents d ON d.id = dv.document_id
WHERE c.tenant_id = ?
  AND c.status = ?
  AND c.parent_id IS NOT NULL
  AND (`

const neighbourChunksBatchQuerySuffix = `)
  AND d.status = ?
  AND d.deleted_at IS NULL
  AND d.latest_version_id = dv.id`

func (e *ChunkExpander) appendNeighbours(ctx context.Context, request ports.RecallRequest, selected []ports.Candidate, options ports.ExpansionOptions, result *[]ports.Candidate, seen map[string]bool, anchorScore map[string]float64) error {
	ordinalsByVersion := map[string][]int{}
	for _, candidate := range selected {
		if candidate.DocumentVersionID == "" {
			continue
		}
		// B26 FAQ entries and derived Wiki/Relation hits are self-contained:
		// adjacent ordinals in the backing document belong to unrelated text
		// and must not be pulled in as neighbours.
		if strings.HasPrefix(candidate.SourcePath, "faq:") ||
			strings.HasPrefix(candidate.SourcePath, "wiki:") ||
			strings.HasPrefix(candidate.SourcePath, "relation:") {
			continue
		}
		ordinalsByVersion[candidate.DocumentVersionID] = append(ordinalsByVersion[candidate.DocumentVersionID], candidate.Ordinal)
	}
	if len(ordinalsByVersion) == 0 {
		return nil
	}
	// The cap makes iteration order observable: without a stable order the same
	// query could drop different neighbours once MaxTotal is reached.
	versionIDs := make([]string, 0, len(ordinalsByVersion))
	for versionID := range ordinalsByVersion {
		versionIDs = append(versionIDs, versionID)
	}
	sort.Strings(versionIDs)

	folderClause, folderArgs, denyAll := FolderSQLFilter("d", request.KnowledgeBaseIDs, request.Scope)
	if denyAll {
		return nil
	}

	type versionBatch struct {
		versionID string
		targets   []int
	}
	const maxNeighbourOrdinalBatch = 500
	const maxNeighbourQueryOrdinals = 1000
	var batches []versionBatch
	for _, versionID := range versionIDs {
		targets := neighbourOrdinals(ordinalsByVersion[versionID], options.PerSide)
		for start := 0; start < len(targets); start += maxNeighbourOrdinalBatch {
			end := start + maxNeighbourOrdinalBatch
			if end > len(targets) {
				end = len(targets)
			}
			batches = append(batches, versionBatch{versionID: versionID, targets: targets[start:end]})
		}
	}
	if len(batches) == 0 {
		return nil
	}

	// Execute all neighbour lookups across all distinct DocumentVersionIDs in a
	// single tenantdb.InTx transaction and batched SQL queries instead of N+1
	// transactions per version.
	var allHits []ports.Hit
	err := tenantdb.InTx(ctx, e.db, request.TenantID, func(tx *gorm.DB) error {
		i := 0
		for i < len(batches) {
			var clauses []string
			args := []any{request.TenantID, status.EvidenceReady}
			ordinalsInQuery := 0
			for i < len(batches) {
				if len(clauses) > 0 && ordinalsInQuery+len(batches[i].targets) > maxNeighbourQueryOrdinals {
					break
				}
				clauses = append(clauses, "(c.document_version_id = ? AND c.ordinal IN ?)")
				args = append(args, batches[i].versionID, batches[i].targets)
				ordinalsInQuery += len(batches[i].targets)
				i++
			}
			var q strings.Builder
			q.WriteString(neighbourChunksBatchQueryPrefix)
			q.WriteString(strings.Join(clauses, " OR "))
			q.WriteString(neighbourChunksBatchQuerySuffix)
			args = append(args, status.EvidenceReady)
			if folderClause != "" {
				q.WriteString("\n  AND ")
				q.WriteString(folderClause)
				args = append(args, folderArgs...)
			}
			q.WriteString("\nORDER BY c.document_version_id ASC, c.ordinal ASC")

			hits, err := scanExpansionRows(tx, q.String(), args...)
			if err != nil {
				return err
			}
			allHits = append(allHits, hits...)
		}
		return nil
	})
	if err != nil {
		return err
	}

	added := 0
	for _, hit := range allHits {
		if added >= options.MaxTotal {
			return nil
		}
		ordinals := ordinalsByVersion[hit.DocumentVersionID]
		if seen[hit.ChunkID] || !withinWindow(hit.Ordinal, ordinals, options.PerSide) || strings.HasPrefix(hit.SourcePath, "faq:") {
			continue
		}
		anchor := bestAnchor(selected, hit.ChunkID, hit.DocumentVersionID, anchorScore)
		appendExpanded(result, seen, hit, ports.ChannelNeighbor, anchor, options.ScoreFactor)
		added++
	}
	return nil
}

// neighbourOrdinals returns the exact sorted, deduplicated set of neighbour
// ordinals within perSide of each anchor. Using IN (...) avoids scanning huge
// intermediate ranges when anchors are far apart (e.g., ordinals 2 and 500).
func neighbourOrdinals(ordinals []int, perSide int) []int {
	if len(ordinals) == 0 || perSide < 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(ordinals)*(2*perSide+1))
	out := make([]int, 0, len(ordinals)*(2*perSide+1))
	for _, anchor := range ordinals {
		for offset := -perSide; offset <= perSide; offset++ {
			candidate := anchor + offset
			if candidate < 0 && anchor >= 0 {
				continue
			}
			if _, ok := seen[candidate]; ok {
				continue
			}
			seen[candidate] = struct{}{}
			out = append(out, candidate)
		}
	}
	sort.Ints(out)
	return out
}

// neighbourWindow is the ordinal span loaded around the selected chunks of one
// document version: perSide neighbours on each side of the outermost anchors.
// Loading the span in one query keeps expansion to a single round trip.
func neighbourWindow(ordinals []int, perSide int) (int, int) {
	low, high := ordinals[0], ordinals[0]
	for _, ordinal := range ordinals {
		if ordinal < low {
			low = ordinal
		}
		if ordinal > high {
			high = ordinal
		}
	}
	return low - perSide, high + perSide
}

func scanExpansionRows(tx *gorm.DB, query string, values ...any) ([]ports.Hit, error) {
	rows, err := tx.Raw(query, values...).Rows()
	if err != nil {
		return nil, fmt.Errorf("load expansion chunks: %w", err)
	}
	defer rows.Close()
	var hits []ports.Hit
	for rows.Next() {
		var hit ports.Hit
		if err := rows.Scan(&hit.ChunkID, &hit.ChunkRevision, &hit.DocumentID, &hit.DocumentVersionID, &hit.KnowledgeBaseID, &hit.ParentID, &hit.Ordinal, &hit.Content, &hit.ContentHash, &hit.HeadingPath, &hit.PageNumber, &hit.SourcePath); err != nil {
			return nil, fmt.Errorf("scan expansion chunk: %w", err)
		}
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return hits, nil
}

func (e *ChunkExpander) load(ctx context.Context, tenantID, query string, values ...any) ([]ports.Hit, error) {
	var hits []ports.Hit
	err := tenantdb.InTx(ctx, e.db, tenantID, func(tx *gorm.DB) error {
		loaded, err := scanExpansionRows(tx, query, values...)
		if err != nil {
			return err
		}
		hits = loaded
		return nil
	})
	if err != nil {
		return nil, err
	}
	return hits, nil
}

func appendExpanded(result *[]ports.Candidate, seen map[string]bool, hit ports.Hit, channel string, anchor float64, scoreFactor float64) {
	seen[hit.ChunkID] = true
	*result = append(*result, ports.Candidate{
		ChunkID:           hit.ChunkID,
		ChunkRevision:     hit.ChunkRevision,
		DocumentID:        hit.DocumentID,
		DocumentVersionID: hit.DocumentVersionID,
		KnowledgeBaseID:   hit.KnowledgeBaseID,
		ParentID:          hit.ParentID,
		Ordinal:           hit.Ordinal,
		Content:           hit.Content,
		ContentHash:       hit.ContentHash,
		HeadingPath:       hit.HeadingPath,
		PageNumber:        hit.PageNumber,
		SourcePath:        hit.SourcePath,
		Score:             anchor * scoreFactor,
		Channels:          []string{channel},
	})
}

// bestAnchor scores an expanded chunk against the strongest selected chunk of
// the same document version, so adjacent context inherits a proportional rank.
func bestAnchor(selected []ports.Candidate, chunkID, documentVersionID string, anchorScore map[string]float64) float64 {
	if score, ok := anchorScore[chunkID]; ok {
		return score
	}
	versionBest := 0.0
	foundVersion := false
	globalBest := 0.0
	for _, candidate := range selected {
		if candidate.Score > globalBest {
			globalBest = candidate.Score
		}
		if documentVersionID != "" && candidate.DocumentVersionID == documentVersionID {
			if !foundVersion || candidate.Score > versionBest {
				versionBest = candidate.Score
				foundVersion = true
			}
		}
	}
	if foundVersion {
		return versionBest
	}
	return globalBest
}

func withinWindow(ordinal int, selected []int, perSide int) bool {
	for _, candidate := range selected {
		delta := ordinal - candidate
		if delta < 0 {
			delta = -delta
		}
		if delta <= perSide {
			return true
		}
	}
	return false
}
