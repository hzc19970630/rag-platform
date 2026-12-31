package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/apperror"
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

type governedSpaceResolver struct {
	fakeSpaceResolver
	budgetErr error
	checked   []string
	recorded  []modelregistry.UsageRecordInput
	released  []string
}

func (g *governedSpaceResolver) CheckBudget(_ context.Context, _, _, operation, requestID, _ string) (modelregistry.BudgetCheckResult, error) {
	g.checked = append(g.checked, operation+":"+requestID)
	if g.budgetErr != nil {
		return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusExceeded}, g.budgetErr
	}
	return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusOK, ReservationID: requestID}, nil
}

func (g *governedSpaceResolver) RecordUsage(_ context.Context, input modelregistry.UsageRecordInput) error {
	g.recorded = append(g.recorded, input)
	return nil
}

func (g *governedSpaceResolver) ReleaseBudgetReservation(_ context.Context, _, _, requestID string) {
	g.released = append(g.released, requestID)
}

type usageFakeEmbedder struct {
	name          string
	dimension     int
	tokens        int
	partialTokens int
	err           error
	calls         int
}

func (u *usageFakeEmbedder) Name() string   { return u.name }
func (u *usageFakeEmbedder) Dimension() int { return u.dimension }
func (u *usageFakeEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	vecs, _, err := u.EmbedWithUsage(ctx, texts)
	return vecs, err
}
func (u *usageFakeEmbedder) EmbedWithUsage(_ context.Context, texts []string) ([][]float32, int, error) {
	u.calls++
	if u.err != nil {
		return nil, u.partialTokens, u.err
	}
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = make([]float32, u.dimension)
	}
	return out, u.tokens, nil
}

func TestEmbeddingRouterMetersBudgetUsageAndReleasesOnError(t *testing.T) {
	space := modelregistry.EmbeddingSpace{
		Binding:    embedding.Binding{Model: "deploy-embed", Dimension: 4},
		Deployment: true,
	}

	// 1. Success checks budget and records EmbedWithUsage prompt_tokens under operation="embedding".
	gov := &governedSpaceResolver{fakeSpaceResolver: fakeSpaceResolver{space: space}}
	inner := &usageFakeEmbedder{name: "deploy-embed", dimension: 4, tokens: 77}
	router := newEmbeddingRouter(inner, gov, config.Config{Embedding: config.EmbeddingConfig{BatchSize: 16, TimeoutSec: 5}})
	_, embedder, err := router.ResolveEmbedding(context.Background(), "tenant-1", "kb-1")
	if err != nil {
		t.Fatalf("ResolveEmbedding: %v", err)
	}
	vecs, err := embedder.Embed(context.Background(), []string{"hello world"})
	if err != nil || len(vecs) != 1 {
		t.Fatalf("Embed = (%v, %v)", vecs, err)
	}
	if len(gov.checked) != 1 || len(gov.recorded) != 1 || len(gov.released) != 0 {
		t.Fatalf("unexpected governance counts: checked=%v recorded=%+v released=%v", gov.checked, gov.recorded, gov.released)
	}
	if gov.recorded[0].Operation != "embedding" || gov.recorded[0].PromptTokens != 77 || gov.recorded[0].Model != "deploy-embed" {
		t.Fatalf("unexpected embedding usage record: %+v", gov.recorded[0])
	}

	// 2. Quota exceeded blocks before calling inner embedder.
	gov.budgetErr = apperror.ErrQuotaExceeded
	callsBefore := inner.calls
	if _, err := embedder.Embed(context.Background(), []string{"blocked"}); !errors.Is(err, apperror.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded, got %v", err)
	}
	if inner.calls != callsBefore {
		t.Fatalf("inner embedder must not run when budget exceeded")
	}

	// 3. Inner embedder error with 0 partial tokens releases budget reservation.
	gov.budgetErr = nil
	inner.err = errors.New("provider 500")
	inner.partialTokens = 0
	if _, err := embedder.Embed(context.Background(), []string{"fail"}); err == nil {
		t.Fatal("expected inner embedder error")
	}
	if len(gov.released) != 1 {
		t.Fatalf("expected 1 release on embed error, got %v", gov.released)
	}

	// 4. Inner embedder error after earlier batches succeeded bills partial tokens instead of dropping them.
	inner.partialTokens = 41
	if _, err := embedder.Embed(context.Background(), []string{"batch-1", "batch-2"}); err == nil {
		t.Fatal("expected partial-batch error")
	}
	if len(gov.recorded) != 2 || gov.recorded[1].PromptTokens != 41 {
		t.Fatalf("expected partial tokens 41 recorded on multi-batch failure, got %+v", gov.recorded)
	}
	if len(gov.released) != 1 {
		t.Fatalf("partial spend settled via RecordUsage must not double-release, got releases=%v", gov.released)
	}
}
