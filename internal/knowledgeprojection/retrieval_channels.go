package knowledgeprojection

import (
	"context"
	"fmt"
	"sort"

	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
)

// WikiChannel exposes the published Knowledge Index as a retrieval.RecallChannel
// so hybrid query plans fuse wiki summaries alongside chunk evidence.
func (s *Service) WikiChannel() retrieval.RecallChannel {
	return wikiRecallChannel{service: s}
}

// RelationChannel exposes the active Relation Store snapshot as a
// retrieval.RecallChannel so relational queries fuse verified graph triples
// backed by their evidence chunks.
func (s *Service) RelationChannel() retrieval.RecallChannel {
	return relationRecallChannel{service: s}
}

type wikiRecallChannel struct {
	service *Service
}

func (c wikiRecallChannel) Name() string { return retrieval.ChannelWiki }

func (c wikiRecallChannel) Recall(ctx context.Context, request retrieval.RecallRequest, params retrieval.Params) ([]retrieval.Hit, error) {
	if c.service == nil || c.service.db == nil || len(request.KnowledgeBaseIDs) == 0 || len(request.TagIDs) > 0 || request.Scope.HasSourceACLRestriction(request.KnowledgeBaseIDs) {
		return nil, nil
	}
	scope := effectiveRecallScope(request)
	limit := params.TopK
	if limit <= 0 {
		limit = 5
	}
	var hits []retrieval.Hit
	for _, kbID := range request.KnowledgeBaseIDs {
		res, err := c.service.searchScope(ctx, scope, SearchOptions{
			KnowledgeBaseID: kbID,
			Query:           request.Query,
			Limit:           limit,
		})
		if err != nil {
			return nil, err
		}
		for _, item := range res.Items {
			if len(item.Sources) == 0 {
				continue
			}
			src := item.Sources[0]
			sourceChunkIDs := collectWikiSourceChunkIDs(item.Sources)
			hits = append(hits, retrieval.Hit{
				ChunkID:           src.ChunkID,
				FusionKey:         "wiki:" + item.PageID,
				SourceChunkIDs:    sourceChunkIDs,
				DocumentID:        src.DocumentID,
				DocumentVersionID: src.DocumentVersionID,
				KnowledgeBaseID:   item.KnowledgeBaseID,
				Content:           fmt.Sprintf("[Wiki: %s]\n%s", item.Title, item.Content),
				HeadingPath:       src.HeadingPath,
				PageNumber:        src.PageNumber,
				SourcePath:        "wiki:" + item.PageID,
				Score:             item.Score,
				Channel:           retrieval.ChannelWiki,
			})
		}
	}
	return rankTrimHits(hits, limit), nil
}

type relationRecallChannel struct {
	service *Service
}

func (c relationRecallChannel) Name() string { return retrieval.ChannelRelation }

func (c relationRecallChannel) Recall(ctx context.Context, request retrieval.RecallRequest, params retrieval.Params) ([]retrieval.Hit, error) {
	if c.service == nil || c.service.store == nil || len(request.KnowledgeBaseIDs) == 0 || len(request.TagIDs) > 0 || request.Scope.HasSourceACLRestriction(request.KnowledgeBaseIDs) {
		return nil, nil
	}
	scope := effectiveRecallScope(request)
	limit := params.TopK
	if limit <= 0 {
		limit = 5
	}
	var hits []retrieval.Hit
	for _, kbID := range request.KnowledgeBaseIDs {
		res, err := c.service.queryGraphScope(ctx, scope, GraphQueryOptions{
			KnowledgeBaseID: kbID,
			Query:           request.Query,
			Depth:           defaultGraphDepth,
			Limit:           defaultGraphLimit,
		})
		if err != nil {
			return nil, err
		}
		for _, edge := range res.Edges {
			if len(edge.Sources) == 0 {
				continue
			}
			src := edge.Sources[0]
			sourceChunkIDs := collectGraphSourceChunkIDs(edge.Sources)
			hits = append(hits, retrieval.Hit{
				ChunkID:           src.ChunkID,
				FusionKey:         "relation:" + edge.ID,
				SourceChunkIDs:    sourceChunkIDs,
				DocumentID:        src.DocumentID,
				DocumentVersionID: src.DocumentVersionID,
				KnowledgeBaseID:   kbID,
				Content:           fmt.Sprintf("[Relation] %s --[%s]--> %s (confidence %.2f)", edge.Subject, edge.Predicate, edge.Object, edge.Confidence),
				HeadingPath:       src.HeadingPath,
				PageNumber:        src.PageNumber,
				SourcePath:        "relation:" + edge.ID,
				Score:             edge.Confidence,
				Channel:           retrieval.ChannelRelation,
			})
		}
	}
	return rankTrimHits(hits, limit), nil
}

func effectiveRecallScope(request retrieval.RecallRequest) authz.AuthorizationScope {
	scope := request.Scope
	if scope.TenantID == "" {
		scope.TenantID = request.TenantID
	}
	if len(scope.KnowledgeBaseIDs) == 0 {
		scope.KnowledgeBaseIDs = request.KnowledgeBaseIDs
	}
	return scope
}

func collectWikiSourceChunkIDs(sources []models.WikiPageSource) []string {
	ids := make([]string, 0, len(sources))
	seen := make(map[string]struct{}, len(sources))
	for _, src := range sources {
		if src.ChunkID == "" {
			continue
		}
		if _, exists := seen[src.ChunkID]; exists {
			continue
		}
		seen[src.ChunkID] = struct{}{}
		ids = append(ids, src.ChunkID)
	}
	return ids
}

func collectGraphSourceChunkIDs(sources []GraphSource) []string {
	ids := make([]string, 0, len(sources))
	seen := make(map[string]struct{}, len(sources))
	for _, src := range sources {
		if src.ChunkID == "" {
			continue
		}
		if _, exists := seen[src.ChunkID]; exists {
			continue
		}
		seen[src.ChunkID] = struct{}{}
		ids = append(ids, src.ChunkID)
	}
	return ids
}

func rankTrimHits(hits []retrieval.Hit, limit int) []retrieval.Hit {
	if len(hits) == 0 {
		return nil
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		if hits[i].ChunkID != hits[j].ChunkID {
			return hits[i].ChunkID < hits[j].ChunkID
		}
		return hits[i].FusionKey < hits[j].FusionKey
	})
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	for i := range hits {
		hits[i].Rank = i + 1
	}
	return hits
}
