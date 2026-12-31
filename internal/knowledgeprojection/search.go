package knowledgeprojection

import (
	"context"
	"fmt"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/search"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/platform/vecutil"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
)

// SearchOptions bounds one Knowledge Index query. The limit is applied after
// authorization filtering so a denied page cannot consume a slot.
type SearchOptions struct {
	KnowledgeBaseID string
	Query           string
	Limit           int
}

type knowledgeCandidate struct {
	hit   KnowledgeHit
	score float64
}

var knowledgeBM25Query = fmt.Sprintf(`
SELECT k.wiki_page_id AS page_id,
       k.wiki_page_version_id AS version_id,
       k.knowledge_base_id AS knowledge_base_id,
       k.title AS title,
       k.content AS content,
       pdb.score(k.id) AS score
FROM knowledge_index_records k
JOIN knowledge_bases kb ON kb.id = k.knowledge_base_id
JOIN wiki_pages p ON p.id = k.wiki_page_id
WHERE k.tenant_id = ?
  AND k.knowledge_base_id = ?
  AND k.status = '%s'
  AND kb.acl_version = k.acl_version
  AND p.status = '%s'
  AND p.published_version_id = k.wiki_page_version_id
  AND k.content @@@ ?
ORDER BY score DESC
LIMIT ?`, status.Active, status.Published)

const knowledgeVectorTemplate = `
SELECT k.wiki_page_id AS page_id,
       k.wiki_page_version_id AS version_id,
       k.knowledge_base_id AS knowledge_base_id,
       k.title AS title,
       k.content AS content,
       1 - (k.embedding::halfvec(%d) <=> ?::halfvec(%d)) AS score
FROM knowledge_index_records k
JOIN knowledge_bases kb ON kb.id = k.knowledge_base_id
JOIN wiki_pages p ON p.id = k.wiki_page_id
WHERE k.tenant_id = ?
  AND k.knowledge_base_id = ?
  AND k.status = '%s'
  AND kb.acl_version = k.acl_version
  AND p.status = '%s'
  AND p.published_version_id = k.wiki_page_version_id
  AND k.embedding_model = ?
  AND k.embedding_dimension = %d
  AND k.embedding IS NOT NULL
ORDER BY k.embedding::halfvec(%d) <=> ?::halfvec(%d) ASC
LIMIT ?`

// Search runs the Knowledge Index query: BM25 and page-vector recall, RRF
// fusion, then the source-level authorization re-check. Wiki pages are derived
// views, so a page is returned only when every source chunk is still the
// current Evidence version and the caller may read every one of those chunks.
func (s *Service) Search(ctx context.Context, principal authz.Principal, options SearchOptions) (SearchResult, error) {
	query := normalizeSearchQuery(options.Query)
	if query == "" {
		return SearchResult{}, apperror.Invalidf("query is required")
	}
	knowledgeBaseID := options.KnowledgeBaseID
	if knowledgeBaseID == "" {
		return SearchResult{}, apperror.Invalidf("knowledge base id is required")
	}
	scope, err := s.authorize(ctx, principal, knowledgeBaseID, "read")
	if err != nil {
		return SearchResult{}, err
	}
	options.Query = query
	return s.searchScope(ctx, scope, options)
}

func (s *Service) searchScope(ctx context.Context, scope authz.AuthorizationScope, options SearchOptions) (SearchResult, error) {
	if s.db == nil || s.authz == nil {
		return SearchResult{Query: options.Query, Items: []KnowledgeHit{}}, nil
	}
	query := normalizeSearchQuery(options.Query)
	if query == "" {
		return SearchResult{}, apperror.Invalidf("query is required")
	}
	knowledgeBaseID := options.KnowledgeBaseID
	if knowledgeBaseID == "" {
		return SearchResult{}, apperror.Invalidf("knowledge base id is required")
	}
	knowledgeBase, err := s.loadKnowledgeBase(ctx, scope.TenantID, knowledgeBaseID)
	if err != nil {
		return SearchResult{}, apperror.ErrNotFound
	}
	strategy, err := retrieval.ParseIndexingStrategy(knowledgeBase.IndexingStrategy)
	if err != nil {
		return SearchResult{}, err
	}
	if !strategy.WikiEnabled {
		return SearchResult{Query: query, Items: []KnowledgeHit{}}, nil
	}
	state, foundState, err := s.loadProjectionState(ctx, scope.TenantID, knowledgeBaseID)
	if err != nil {
		return SearchResult{}, err
	}
	if foundState && state.InvalidatedAt != nil {
		return SearchResult{Query: query, Items: []KnowledgeHit{}}, nil
	}
	limit := options.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}

	fetchLimit := limit
	if scopeRestrictedForKB(scope, knowledgeBaseID) && fetchLimit < 50 {
		fetchLimit *= 4
		if fetchLimit > 50 {
			fetchLimit = 50
		}
	}

	keywordHits, keywordErr := s.searchKnowledgeKeyword(ctx, scope.TenantID, knowledgeBaseID, query, fetchLimit)
	vectorHits, vectorErr := s.searchKnowledgeVector(ctx, scope.TenantID, knowledgeBaseID, query, fetchLimit)
	if keywordErr != nil && vectorErr != nil {
		return SearchResult{}, fmt.Errorf("knowledge recall failed: keyword: %v; vector: %v", keywordErr, vectorErr)
	}
	if keywordErr != nil {
		keywordHits = nil
	} else if s.keywordSearcher != nil && len(keywordHits) > 0 {
		// Pluggable backends (such as OpenSearch) may lag behind Postgres
		// publication, archival, or ACL version bumps; verify every returned
		// page/version is still PUBLISHED on this KB at the current acl_version
		// before fusing it into ranking.
		keywordHits, err = s.filterPublishedKnowledgeHits(ctx, knowledgeBase, keywordHits)
		if err != nil {
			return SearchResult{}, err
		}
	}
	if vectorErr != nil {
		vectorHits = nil
	}
	candidates := fuseKnowledge(keywordHits, vectorHits, retrieval.DefaultParams().RRFK)
	if len(candidates) == 0 {
		return SearchResult{Query: query, Items: []KnowledgeHit{}}, nil
	}

	items, err := s.filterKnowledgeCandidates(ctx, scope, candidates, limit)
	if err != nil {
		return SearchResult{}, err
	}
	joinStatus, err := s.joinStatus(ctx, knowledgeBase, strategy)
	if err != nil {
		return SearchResult{}, err
	}
	return SearchResult{Query: query, Items: items, Joined: joinStatus == JoinKnowledgeReady}, nil
}

// filterKnowledgeCandidates verifies source currency and caller authorization
// in two batched queries across all fused candidates (1 evidence check + 1 ACL
// filter) instead of querying per candidate in a loop.
func (s *Service) filterKnowledgeCandidates(ctx context.Context, scope authz.AuthorizationScope, candidates []knowledgeCandidate, limit int) ([]KnowledgeHit, error) {
	if len(candidates) == 0 {
		return []KnowledgeHit{}, nil
	}
	versionIDs := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		versionIDs = append(versionIDs, candidate.hit.VersionID)
	}
	var rows []models.WikiPageSource
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), scope.TenantID).
		Where("wiki_page_version_id IN ?", versionIDs).
		Order("wiki_page_version_id, chunk_id").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	sourcesByVersion := make(map[string][]models.WikiPageSource, len(candidates))
	for _, row := range rows {
		sourcesByVersion[row.WikiPageVersionID] = append(sourcesByVersion[row.WikiPageVersionID], row)
	}

	validChunks, err := s.validSourceChunks(ctx, rows)
	if err != nil {
		return nil, err
	}

	validCandidates := make([]knowledgeCandidate, 0, len(candidates))
	allRefs := make([]authz.ResourceRef, 0, len(rows))
	seenRef := make(map[string]struct{}, len(rows))
	for _, candidate := range candidates {
		sources := sourcesByVersion[candidate.hit.VersionID]
		if len(sources) == 0 {
			s.invalidatePage(ctx, scope.TenantID, candidate.hit.PageID)
			continue
		}
		allCurrent := true
		for _, source := range sources {
			if !validChunks[source.ChunkID] {
				allCurrent = false
				break
			}
		}
		if !allCurrent {
			s.invalidatePage(ctx, scope.TenantID, candidate.hit.PageID)
			continue
		}
		validCandidates = append(validCandidates, candidate)
		for _, source := range sources {
			key := source.KnowledgeBaseID + "\x00" + source.ChunkID
			if _, exists := seenRef[key]; exists {
				continue
			}
			seenRef[key] = struct{}{}
			allRefs = append(allRefs, authz.ResourceRef{
				TenantID:        source.TenantID,
				KnowledgeBaseID: source.KnowledgeBaseID,
				ResourceID:      source.ChunkID,
				ResourceType:    "chunk",
			})
		}
	}
	if len(validCandidates) == 0 {
		return []KnowledgeHit{}, nil
	}

	readableRefs, err := s.authz.FilterReadable(ctx, scope, allRefs)
	if err != nil {
		return nil, err
	}
	readableChunks := make(map[string]bool, len(readableRefs))
	for _, ref := range readableRefs {
		readableChunks[ref.ResourceID] = true
	}

	items := make([]KnowledgeHit, 0, len(validCandidates))
	for _, candidate := range validCandidates {
		sources := sourcesByVersion[candidate.hit.VersionID]
		allReadable := true
		for _, source := range sources {
			if !readableChunks[source.ChunkID] {
				// One restricted source is enough to hide the whole page: the
				// page inherits the intersection of all source permissions.
				allReadable = false
				break
			}
		}
		if !allReadable {
			continue
		}
		candidate.hit.Sources = sources
		items = append(items, candidate.hit)
		if limit > 0 && len(items) == limit {
			break
		}
	}
	return items, nil
}

func (s *Service) filterPublishedKnowledgeHits(ctx context.Context, knowledgeBase models.KnowledgeBase, hits []KnowledgeHit) ([]KnowledgeHit, error) {
	if len(hits) == 0 {
		return hits, nil
	}
	pageIDs := make([]string, 0, len(hits))
	seen := make(map[string]struct{}, len(hits))
	for _, hit := range hits {
		if hit.PageID == "" || hit.VersionID == "" {
			continue
		}
		if hit.KnowledgeBaseID != "" && hit.KnowledgeBaseID != knowledgeBase.ID {
			continue
		}
		if _, dup := seen[hit.PageID]; dup {
			continue
		}
		seen[hit.PageID] = struct{}{}
		pageIDs = append(pageIDs, hit.PageID)
	}
	if len(pageIDs) == 0 {
		return nil, nil
	}
	var pages []models.WikiPage
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), knowledgeBase.TenantID).
		Select("id, published_version_id, acl_version, status").
		Where("knowledge_base_id = ? AND id IN ? AND status = ? AND acl_version = ?",
			knowledgeBase.ID, pageIDs, PagePublished, knowledgeBase.ACLVersion).
		Find(&pages).Error; err != nil {
		return nil, fmt.Errorf("validate published wiki pages: %w", err)
	}
	publishedVersionByPage := make(map[string]string, len(pages))
	for _, page := range pages {
		if page.PublishedVersionID != nil && *page.PublishedVersionID != "" {
			publishedVersionByPage[page.ID] = *page.PublishedVersionID
		}
	}
	kept := make([]KnowledgeHit, 0, len(hits))
	for _, hit := range hits {
		if hit.PageID == "" || hit.VersionID == "" {
			continue
		}
		if hit.KnowledgeBaseID != "" && hit.KnowledgeBaseID != knowledgeBase.ID {
			continue
		}
		if publishedVersionByPage[hit.PageID] != hit.VersionID {
			continue
		}
		if hit.KnowledgeBaseID == "" {
			hit.KnowledgeBaseID = knowledgeBase.ID
		}
		kept = append(kept, hit)
	}
	return kept, nil
}

func (s *Service) searchKnowledgeKeyword(ctx context.Context, tenantID, knowledgeBaseID, query string, limit int) ([]KnowledgeHit, error) {
	if s.keywordSearcher != nil {
		return s.keywordSearcher.SearchKnowledgeKeyword(ctx, tenantID, knowledgeBaseID, query, limit)
	}
	expression := search.SanitizeBM25Query(query)
	if expression == "" {
		return nil, nil
	}
	var hits []KnowledgeHit
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		rows, err := tx.Raw(knowledgeBM25Query, tenantID, knowledgeBaseID, expression, limit).Rows()
		if err != nil {
			return fmt.Errorf("knowledge bm25 recall: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var hit KnowledgeHit
			if err := rows.Scan(&hit.PageID, &hit.VersionID, &hit.KnowledgeBaseID, &hit.Title, &hit.Content, &hit.Score); err != nil {
				return fmt.Errorf("scan knowledge bm25 hit: %w", err)
			}
			hits = append(hits, hit)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return hits, nil
}

func (s *Service) searchKnowledgeVector(ctx context.Context, tenantID, knowledgeBaseID, query string, limit int) ([]KnowledgeHit, error) {
	binding, adapter, err := s.embeddingFor(ctx, tenantID, knowledgeBaseID)
	if err != nil {
		return nil, err
	}
	vectors, err := adapter.Embed(ctx, []string{query})
	if err != nil {
		return nil, fmt.Errorf("embed knowledge query: %w", err)
	}
	if len(vectors) != 1 || len(vectors[0]) != binding.Dimension {
		return nil, fmt.Errorf("embed knowledge query returned an unexpected vector")
	}
	dimension := binding.Dimension
	statement := fmt.Sprintf(knowledgeVectorTemplate, dimension, dimension, status.Active, status.Published, dimension, dimension, dimension)
	literal := vecutil.Literal(vectors[0])
	var hits []KnowledgeHit
	err = tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		rows, err := tx.Raw(statement, literal, tenantID, knowledgeBaseID, binding.Model, literal, limit).Rows()
		if err != nil {
			return fmt.Errorf("knowledge vector recall: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var hit KnowledgeHit
			if err := rows.Scan(&hit.PageID, &hit.VersionID, &hit.KnowledgeBaseID, &hit.Title, &hit.Content, &hit.Score); err != nil {
				return fmt.Errorf("scan knowledge vector hit: %w", err)
			}
			hits = append(hits, hit)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return hits, nil
}

func fuseKnowledge(keywordHits, vectorHits []KnowledgeHit, rrfK int) []knowledgeCandidate {
	fused := retrieval.FuseRankedLists([][]KnowledgeHit{keywordHits, vectorHits}, rrfK, func(hit KnowledgeHit) string {
		return hit.PageID
	})
	result := make([]knowledgeCandidate, 0, len(fused))
	for _, entry := range fused {
		entry.Item.Score = entry.Score
		result = append(result, knowledgeCandidate{hit: entry.Item, score: entry.Score})
	}
	return result
}

// validSourceChunks returns the ids of sources that still point at the current,
// evidence-ready version and chunk. A missing id means the page is stale.
func (s *Service) validSourceChunks(ctx context.Context, sources []models.WikiPageSource) (map[string]bool, error) {
	valid := map[string]bool{}
	if len(sources) == 0 {
		return valid, nil
	}
	versionIDs := make([]string, 0, len(sources))
	chunkIDs := make([]string, 0, len(sources))
	tenantIDs := make([]string, 0, 1)
	seenVer := make(map[string]struct{}, len(sources))
	seenChunk := make(map[string]struct{}, len(sources))
	seenTenant := make(map[string]struct{}, 1)
	for _, source := range sources {
		if source.TenantID != "" {
			if _, ok := seenTenant[source.TenantID]; !ok {
				seenTenant[source.TenantID] = struct{}{}
				tenantIDs = append(tenantIDs, source.TenantID)
			}
		}
		if source.DocumentVersionID != "" {
			if _, ok := seenVer[source.DocumentVersionID]; !ok {
				seenVer[source.DocumentVersionID] = struct{}{}
				versionIDs = append(versionIDs, source.DocumentVersionID)
			}
		}
		if source.ChunkID != "" {
			if _, ok := seenChunk[source.ChunkID]; !ok {
				seenChunk[source.ChunkID] = struct{}{}
				chunkIDs = append(chunkIDs, source.ChunkID)
			}
		}
	}
	if len(versionIDs) == 0 || len(chunkIDs) == 0 {
		return valid, nil
	}
	var rows []struct {
		DocumentVersionID string
		ChunkID           string
	}
	runQuery := func(db *gorm.DB) error {
		query := db.Table("wiki_page_sources s").
			Select("s.document_version_id, s.chunk_id").
			Joins("JOIN document_versions dv ON dv.id = s.document_version_id").
			Joins("JOIN documents d ON d.id = s.document_id").
			Joins("JOIN chunks c ON c.id = s.chunk_id AND c.document_version_id = s.document_version_id").
			Where("s.document_version_id IN ? AND s.chunk_id IN ?", versionIDs, chunkIDs).
			Where("d.latest_version_id = s.document_version_id AND d.deleted_at IS NULL").
			Where("d.status = ? AND dv.status = ? AND c.status = ?", status.EvidenceReady, status.EvidenceReady, status.EvidenceReady)
		if len(tenantIDs) > 0 {
			query = query.Where("s.tenant_id IN ? AND d.tenant_id = s.tenant_id AND dv.tenant_id = s.tenant_id AND c.tenant_id = s.tenant_id", tenantIDs)
		}
		return query.Scan(&rows).Error
	}
	var err error
	if len(tenantIDs) == 1 {
		err = tenantdb.InTx(ctx, s.db, tenantIDs[0], runQuery)
	} else {
		err = runQuery(s.db.WithContext(ctx))
	}
	if err != nil {
		return nil, fmt.Errorf("validate knowledge sources: %w", err)
	}
	for _, row := range rows {
		valid[row.ChunkID] = true
	}
	return valid, nil
}

func normalizeSearchQuery(value string) string {
	return strings.Join(strings.Fields(value), " ")
}
