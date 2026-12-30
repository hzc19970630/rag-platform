package retrieval

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type countingJoinStatus struct {
	calls  atomic.Int32
	status CapabilityStatus
}

func (c *countingJoinStatus) CapabilityStatus(context.Context, string, string) (CapabilityStatus, error) {
	c.calls.Add(1)
	return c.status, nil
}

func TestRetrieveDeduplicatesCapabilityStatusCallsBetweenGateAndPlanner(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.KnowledgeBase{}); err != nil {
		t.Fatalf("migrate kb: %v", err)
	}
	if err := db.Create(&models.KnowledgeBase{
		ID: "kb-wiki", TenantID: "t1", OwnerID: "u1", Name: "Wiki KB",
		RetrievalConfig:  `{"top_k":6}`,
		IndexingStrategy: `{"vector_enabled":true,"keyword_enabled":true,"wiki_enabled":true,"required_capabilities":["evidence","wiki"]}`,
	}).Error; err != nil {
		t.Fatalf("seed kb: %v", err)
	}

	join := &countingJoinStatus{status: CapabilityStatus{WikiReady: true, RelationReady: false}}
	service := NewService(Options{
		DB:      db,
		Join:    join,
		Planner: AdaptivePlanner{Join: join},
		Channels: []RecallChannel{
			fixedHitsChannel{name: ChannelKeyword, hits: degradeHits()},
			fixedHitsChannel{name: ChannelWiki, hits: []Hit{{
				ChunkID: "wiki-1", DocumentID: "wp-1", KnowledgeBaseID: "kb-wiki",
				Content: "Summary overview.", SourcePath: "wiki:overview", Score: 0.8, Rank: 1,
			}}},
		},
		Defaults: baseParams(),
	})

	scope := authz.AuthorizationScope{TenantID: "t1", KnowledgeBaseIDs: []string{"kb-wiki"}, ACLVersion: "1"}
	// Summary query triggers both enforceCapabilities AND AdaptivePlanner.
	set, err := service.Retrieve(context.Background(), scope, QueryInput{
		RequestID: "req-cap-dedupe", KnowledgeBaseID: "kb-wiki", Query: "请总结整体架构概览",
	})
	if err != nil {
		t.Fatalf("Retrieve: %v", err)
	}
	if set.Plan.Intent != IntentSummary || set.Plan.Mode != ModeHybrid {
		t.Fatalf("unexpected plan: %+v", set.Plan)
	}
	if got := join.calls.Load(); got != 1 {
		t.Fatalf("CapabilityStatus called %d times for 1 KB, want 1 (must reuse fetched status in planner)", got)
	}
}

func TestRRFusionDeduplicatesDuplicateChunkIDWithinSingleChannel(t *testing.T) {
	hits := []Hit{
		{ChunkID: "dup-chunk", DocumentID: "d1", KnowledgeBaseID: "kb1", Content: "same", Score: 0.9, Rank: 1},
		{ChunkID: "dup-chunk", DocumentID: "d1", KnowledgeBaseID: "kb1", Content: "same", Score: 0.8, Rank: 2},
		{ChunkID: "other-chunk", DocumentID: "d2", KnowledgeBaseID: "kb1", Content: "other", Score: 0.7, Rank: 3},
	}
	fused := (RRFusion{}).Fuse(map[string][]Hit{ChannelKeyword: hits}, Params{RRFK: 60})
	if len(fused) != 2 {
		t.Fatalf("expected 2 unique candidates, got %d", len(fused))
	}
	// dup-chunk must contribute 1/(60+1) ONCE, NOT 1/61 + 1/62!
	wantDup := 1.0 / 61.0
	if fused[0].ChunkID != "dup-chunk" || fused[0].Score != wantDup {
		t.Fatalf("dup-chunk score = %v, want %v (must not double-count within single channel)", fused[0].Score, wantDup)
	}
	if len(fused[0].Channels) != 1 {
		t.Fatalf("dup-chunk channels = %v, want [keyword]", fused[0].Channels)
	}
}

type failingRecallChannel struct {
	name string
	err  error
}

func (c failingRecallChannel) Name() string { return c.name }
func (c failingRecallChannel) Recall(context.Context, RecallRequest, Params) ([]Hit, error) {
	return nil, c.err
}

func TestPlanExecutorRecordsMetricsOnPartialChannelFailure(t *testing.T) {
	recorder := &recordingMetrics{}
	exec := NewPlanExecutor([]RecallChannel{
		failingRecallChannel{name: ChannelVector, err: errors.New("vector backend timeout")},
		fixedHitsChannel{name: ChannelKeyword, hits: degradeHits()},
	}, nil)
	exec.SetMetrics(recorder)

	candidates, err := exec.Execute(context.Background(), QueryPlan{
		TenantID:         "t1",
		KnowledgeBaseIDs: []string{"kb1"},
		Rewrite:          "architecture",
		TopK:             5,
		VectorEnabled:    true,
		KeywordEnabled:   true,
		Channels:         []string{ChannelVector, ChannelKeyword},
	}, baseParams(), RecallRequest{
		TenantID:         "t1",
		KnowledgeBaseIDs: []string{"kb1"},
		Query:            "architecture",
		TopK:             5,
		Scope:            authz.AuthorizationScope{TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}},
	})
	if err != nil {
		t.Fatalf("partial channel failure must still succeed with surviving channel: %v", err)
	}
	if len(candidates) != 2 {
		t.Fatalf("expected 2 surviving keyword candidates, got %+v", candidates)
	}
	if !recorder.has("retrieval_channel_errors_total", "channel", ChannelVector) {
		t.Fatalf("expected retrieval_channel_errors_total{channel=vector} to be recorded, got %+v", recorder.records)
	}
}

func TestFederatedSearchLoadsAndMergesKBConfigsAndStrategies(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.KnowledgeBase{}); err != nil {
		t.Fatalf("migrate kb: %v", err)
	}
	if err := db.Create([]models.KnowledgeBase{
		{
			ID: "kb-1", TenantID: "t1", OwnerID: "u1", Name: "KB1",
			RetrievalConfig:  `{"top_k":12,"rerank_enabled":true,"embedding_top_k":30}`,
			IndexingStrategy: `{"vector_enabled":true,"keyword_enabled":true,"wiki_enabled":true,"required_capabilities":["evidence"]}`,
		},
		{
			ID: "kb-2", TenantID: "t1", OwnerID: "u1", Name: "KB2",
			RetrievalConfig:  `{"top_k":6,"rerank_enabled":false,"embedding_top_k":20}`,
			IndexingStrategy: `{"vector_enabled":true,"keyword_enabled":true,"wiki_enabled":false,"required_capabilities":["evidence"]}`,
		},
	}).Error; err != nil {
		t.Fatalf("seed kbs: %v", err)
	}

	service := NewService(Options{
		DB:       db,
		Defaults: baseParams(),
	})
	scope := authz.AuthorizationScope{TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1", "kb-2"}}
	strategy, params, perKB, err := service.resolveTargetConfig(context.Background(), scope, QueryInput{}, []string{"kb-1", "kb-2"})
	if err != nil {
		t.Fatalf("resolveTargetConfig federated: %v", err)
	}
	// Federated merge: TopK takes max (12), EmbeddingTopK takes max (30), RerankEnabled ORs true.
	if params.TopK != 12 {
		t.Fatalf("federated TopK = %d, want 12", params.TopK)
	}
	if !params.RerankEnabled {
		t.Fatalf("federated RerankEnabled = false, want true")
	}
	if params.EmbeddingTopK != 30 {
		t.Fatalf("federated EmbeddingTopK = %d, want 30", params.EmbeddingTopK)
	}
	if !strategy.WikiEnabled || !perKB["kb-1"].WikiEnabled || perKB["kb-2"].WikiEnabled {
		t.Fatalf("unexpected federated strategies: merged=%+v perKB=%+v", strategy, perKB)
	}
}

func TestRetrieveAvoidsDoubleOuterBreakerAndMapsResilienceCircuitOpen(t *testing.T) {
	recorder := &recordingMetrics{}
	reranker := &degradingReranker{err: resilience.ErrCircuitOpen}
	service := newDegradeService(reranker, nil, recorder, nil)
	if service.rerankBreaker != nil {
		t.Fatal("default Options.RerankBreaker == nil must not install a redundant outer circuit breaker")
	}
	set, err := service.Retrieve(context.Background(), degradeScope(), degradeInput())
	if err != nil {
		t.Fatalf("resilience.ErrCircuitOpen must degrade gracefully: %v", err)
	}
	if set.RerankApplied {
		t.Fatal("expected RerankApplied=false when reranker circuit is open")
	}
	if !recorder.has("rerank_degraded_total", "reason", "breaker_open") {
		t.Fatalf("expected breaker_open degrade metric for resilience.ErrCircuitOpen, got %+v", recorder.records)
	}
}
