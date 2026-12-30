package app

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
)

type fakeSpaceResolver struct {
	space modelregistry.EmbeddingSpace
	err   error
}

func (f fakeSpaceResolver) ResolveEmbedding(context.Context, string, string) (modelregistry.EmbeddingSpace, error) {
	return f.space, f.err
}

func (f fakeSpaceResolver) ResolveEmbeddingModelSpace(context.Context, string, string) (modelregistry.EmbeddingSpace, error) {
	return f.space, f.err
}

type fakeEmbedder struct {
	name      string
	dimension int
}

func (f fakeEmbedder) Embed(context.Context, []string) ([][]float32, error) { return nil, nil }
func (f fakeEmbedder) Dimension() int                                       { return f.dimension }
func (f fakeEmbedder) Name() string                                         { return f.name }

func newRouterForTest(space modelregistry.EmbeddingSpace) *embeddingRouter {
	return newEmbeddingRouter(fakeEmbedder{name: "deploy-embed", dimension: 8}, fakeSpaceResolver{space: space}, config.Config{
		Embedding: config.EmbeddingConfig{BatchSize: 16, TimeoutSec: 5},
	})
}

func TestEmbeddingRouterUsesDeploymentAdapter(t *testing.T) {
	router := newRouterForTest(modelregistry.EmbeddingSpace{
		Binding:    embedding.Binding{Model: "deploy-embed", Dimension: 8},
		Deployment: true,
	})
	binding, adapter, err := router.ResolveEmbedding(context.Background(), "tenant-1", "kb-a")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if binding.Model != "deploy-embed" || binding.Dimension != 8 {
		t.Fatalf("unexpected binding: %+v", binding)
	}
	if adapter.Name() != "deploy-embed" || adapter.Dimension() != 8 {
		t.Fatalf("unexpected adapter: %s/%d", adapter.Name(), adapter.Dimension())
	}
}

func TestEmbeddingRouterRejectsDeploymentMismatch(t *testing.T) {
	router := newRouterForTest(modelregistry.EmbeddingSpace{
		Binding:    embedding.Binding{Model: "other-embed", Dimension: 8},
		Deployment: true,
	})
	if _, _, err := router.ResolveEmbedding(context.Background(), "tenant-1", "kb-a"); err == nil || !strings.Contains(err.Error(), "not served by the deployment adapter") {
		t.Fatalf("expected deployment mismatch, got %v", err)
	}
}

func TestEmbeddingRouterBuildsTenantAdapter(t *testing.T) {
	router := newRouterForTest(modelregistry.EmbeddingSpace{
		Binding: embedding.Binding{Model: "tenant-embed", Dimension: 12},
		Route: modelregistry.ProviderRoute{
			ProviderID: "provider-1", Kind: modelregistry.ProviderKindOpenAICompatible,
			BaseURL: "https://embed.example/v1", Model: "tenant-embed", Dimension: 12,
		},
	})
	binding, adapter, err := router.ResolveEmbedding(context.Background(), "tenant-1", "kb-a")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if binding.Model != "tenant-embed" || binding.Dimension != 12 {
		t.Fatalf("unexpected binding: %+v", binding)
	}
	if adapter.Name() != "tenant-embed" || adapter.Dimension() != 12 {
		t.Fatalf("unexpected adapter: %s/%d", adapter.Name(), adapter.Dimension())
	}
}

func TestEmbeddingRouterRejectsMissingRoute(t *testing.T) {
	router := newRouterForTest(modelregistry.EmbeddingSpace{
		Binding: embedding.Binding{Model: "tenant-embed", Dimension: 12},
	})
	if _, _, err := router.ResolveEmbedding(context.Background(), "tenant-1", "kb-a"); err == nil || !strings.Contains(err.Error(), "no provider route") {
		t.Fatalf("expected missing route error, got %v", err)
	}
}

func TestEmbeddingRouterCacheRetainsHotTenantsOnEviction(t *testing.T) {
	router := newRouterForTest(modelregistry.EmbeddingSpace{})
	if router.cache.maxSize != adapterCacheMaxEntries {
		t.Fatalf("default embedding router cache maxSize = %d, want %d", router.cache.maxSize, adapterCacheMaxEntries)
	}
	router.cache = newAdapterCache[*ingestion.RemoteEmbedder](4)
	makeSpace := func(id string) modelregistry.EmbeddingSpace {
		return modelregistry.EmbeddingSpace{
			Binding: embedding.Binding{Model: "embed-" + id, Dimension: 8},
			Route: modelregistry.ProviderRoute{
				ProviderID: "prov-" + id, Kind: modelregistry.ProviderKindOpenAICompatible,
				BaseURL: "https://embed.example/v1", Model: "embed-" + id, Dimension: 8,
			},
		}
	}
	for i := 1; i <= 4; i++ {
		if _, err := router.adapter(makeSpace(fmt.Sprint(i))); err != nil {
			t.Fatalf("adapter %d: %v", i, err)
		}
	}
	// Touch prov-1 and prov-2 so they stay hot while prov-3 and prov-4 age out.
	first, err := router.adapter(makeSpace("1"))
	if err != nil {
		t.Fatalf("touch adapter 1: %v", err)
	}
	if _, err := router.adapter(makeSpace("2")); err != nil {
		t.Fatalf("touch adapter 2: %v", err)
	}
	if _, err := router.adapter(makeSpace("5")); err != nil {
		t.Fatalf("adapter 5: %v", err)
	}
	if got := router.cache.len(); got != 3 {
		t.Fatalf("embedding cache len after half eviction = %d, want 3", got)
	}
	firstAgain, err := router.adapter(makeSpace("1"))
	if err != nil {
		t.Fatalf("reload adapter 1: %v", err)
	}
	if firstAgain != first {
		t.Fatal("hot tenant embedding adapter was unexpectedly evicted")
	}
}
