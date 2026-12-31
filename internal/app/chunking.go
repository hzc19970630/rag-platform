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
	chunker, _ := ChunkerForPolicy(policy)
	return chunker, nil
}

// ChunkerForPolicy constructs the canonical chunker implementation and effective
// strategy label for a resolved chunking policy. Both cmd/worker and
// TenantChunkingResolver share this mapping so worker startup logs and
// per-document chunking never diverge.
func ChunkerForPolicy(policy tenantconfig.ChunkPolicy) (ingestion.Chunker, string) {
	switch strings.ToLower(strings.TrimSpace(policy.Strategy)) {
	case ingestion.StrategyMarkerAwareWindow, "rune":
		c := ingestion.NewRuneChunker(ingestion.RuneChunkerOptions{
			Size: policy.Size, Overlap: policy.Overlap, Markers: policy.Markers, MinSize: policy.MinSize,
		})
		return c, c.Strategy()
	case ingestion.StrategyHierarchical:
		c := ingestion.NewTokenAwareChunker(ingestion.TokenAwareChunkerOptions{
			ChunkSize:    policy.Size,
			OverlapRunes: policy.Overlap,
			MinRunes:     policy.MinSize,
			Markers:      policy.Markers,
			Strategy:     ingestion.StrategyHierarchical,
		})
		return c, c.Strategy()
	default:
		c := ingestion.NewTokenAwareChunker(ingestion.TokenAwareChunkerOptions{
			ChunkSize:    policy.Size,
			OverlapRunes: policy.Overlap,
			MinRunes:     policy.MinSize,
			Markers:      policy.Markers,
			Strategy:     ingestion.StrategyTokenAware,
		})
		return c, c.Strategy()
	}
}
