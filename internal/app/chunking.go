package app

import (
	"context"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/tenantconfig"
)

type tenantChunkingResolver struct {
	service *tenantconfig.Service
}

// TenantChunkingResolver adapts the tenant configuration service to the
// pipeline's per-document chunking policy port.
func TenantChunkingResolver(service *tenantconfig.Service) ingestion.ChunkingResolver {
	return tenantChunkingResolver{service: service}
}

func (r tenantChunkingResolver) ChunkerFor(ctx context.Context, tenantID, knowledgeBaseID string) (ingestion.Chunker, error) {
	policy, err := r.service.ChunkingForKnowledgeBase(ctx, tenantID, knowledgeBaseID)
	if err != nil {
		return nil, err
	}
	return chunkerForPolicy(policy), nil
}

func chunkerForPolicy(policy tenantconfig.ChunkPolicy) ingestion.Chunker {
	switch strings.ToLower(strings.TrimSpace(policy.Strategy)) {
	case ingestion.StrategyTokenAware, ingestion.StrategyHierarchical:
		return ingestion.NewTokenAwareChunker(ingestion.TokenAwareChunkerOptions{
			ChunkSize:    policy.Size,
			OverlapRunes: policy.Overlap,
			MinRunes:     policy.MinSize,
			Markers:      policy.Markers,
			Strategy:     policy.Strategy,
		})
	default:
		return ingestion.NewRuneChunker(ingestion.RuneChunkerOptions{
			Size: policy.Size, Overlap: policy.Overlap, Markers: policy.Markers, MinSize: policy.MinSize,
		})
	}
}
