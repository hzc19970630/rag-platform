package retrieval

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
)

type federatedKeywordStub struct {
	hits    []Hit
	lastReq RecallRequest
}

func (s *federatedKeywordStub) SearchKeyword(_ context.Context, req RecallRequest) ([]Hit, error) {
	s.lastReq = req
	allowed := make(map[string]bool, len(req.KnowledgeBaseIDs))
	for _, id := range req.KnowledgeBaseIDs {
		allowed[id] = true
	}
	out := make([]Hit, 0, len(s.hits))
	for _, hit := range s.hits {
		if allowed[hit.KnowledgeBaseID] {
			out = append(out, hit)
		}
	}
	return out, nil
}

func TestFederatedSearchQuotasDedupeAndAuthorization(t *testing.T) {
	stub := &federatedKeywordStub{
		hits: []Hit{
			{ChunkID: "c1", DocumentID: "d1", KnowledgeBaseID: "kb-1", Content: "Shared clause", ContentHash: "h-shared", Score: 10, Rank: 1, Channel: ChannelKeyword},
			{ChunkID: "c2", DocumentID: "d2", KnowledgeBaseID: "kb-1", Content: "KB1 second", ContentHash: "h-kb1-2", Score: 9, Rank: 2, Channel: ChannelKeyword},
			{ChunkID: "c3", DocumentID: "d3", KnowledgeBaseID: "kb-1", Content: "KB1 third", ContentHash: "h-kb1-3", Score: 8, Rank: 3, Channel: ChannelKeyword},
			{ChunkID: "c4", DocumentID: "d4", KnowledgeBaseID: "kb-2", Content: "Shared clause", ContentHash: "h-shared", Score: 7, Rank: 4, Channel: ChannelKeyword},
			{ChunkID: "c5", DocumentID: "d5", KnowledgeBaseID: "kb-2", Content: "KB2 unique", ContentHash: "h-kb2-1", Score: 6, Rank: 5, Channel: ChannelKeyword},
			{ChunkID: "c6", DocumentID: "d6", KnowledgeBaseID: "kb-3", Content: "KB3 secret", ContentHash: "h-kb3-1", Score: 5, Rank: 6, Channel: ChannelKeyword},
		},
	}
	svc := NewService(Options{
		Keyword: stub,
		Defaults: Params{
			TopK:              10,
			KeywordTopK:       10,
			ContextTokenLimit: 4000,
			MaxPerDocument:    3,
			RRFK:              60,
		},
	})
	scope := authz.AuthorizationScope{
		TenantID:         "tenant-a",
		SubjectID:        "user-a",
		KnowledgeBaseIDs: []string{"kb-1", "kb-2"},
		ACLVersion:       "tenant:tenant-a:1",
	}

	// 1. Cross-KB dedupe + per-KB cap + counts.
	res, err := svc.Retrieve(context.Background(), scope, QueryInput{
		RequestID:                  "req-1",
		Query:                      "shared clause",
		KnowledgeBaseIDs:           []string{"kb-1", "kb-2"},
		MaxPerKnowledgeBase:        2,
		DedupeAcrossKnowledgeBases: true,
	})
	if err != nil {
		t.Fatalf("federated Retrieve: %v", err)
	}
	if len(res.Items) != 3 {
		t.Fatalf("items = %d (%+v), want 3 (c1, c2 from kb-1; c5 from kb-2; c3 capped; c4 deduped)", len(res.Items), res.Items)
	}
	if res.KnowledgeBaseCounts["kb-1"] != 2 || res.KnowledgeBaseCounts["kb-2"] != 1 {
		t.Fatalf("KnowledgeBaseCounts = %+v, want kb-1:2 kb-2:1", res.KnowledgeBaseCounts)
	}
	if stub.lastReq.TopK != 20 {
		t.Fatalf("oversampled KeywordTopK = %d, want 20", stub.lastReq.TopK)
	}

	// 2. Unauthorized KB in explicit knowledgeBaseIds must fail-closed with 403.
	if _, err := svc.Retrieve(context.Background(), scope, QueryInput{
		Query:            "secret",
		KnowledgeBaseIDs: []string{"kb-1", "kb-3"},
	}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("unauthorized KB err = %v, want ErrForbidden", err)
	}

	// 3. Mutual exclusion between knowledgeBaseId and knowledgeBaseIds.
	if _, err := svc.Retrieve(context.Background(), scope, QueryInput{
		Query:            "test",
		KnowledgeBaseID:  "kb-1",
		KnowledgeBaseIDs: []string{"kb-1", "kb-2"},
	}); err == nil {
		t.Fatal("expected error when both knowledgeBaseId and knowledgeBaseIds are supplied")
	}

	// 4. Exceeding MaxFederatedKnowledgeBases is rejected.
	tooMany := make([]string, MaxFederatedKnowledgeBases+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("kb-%d", i+1)
	}
	wideScope := scope
	wideScope.KnowledgeBaseIDs = tooMany
	if _, err := svc.Retrieve(context.Background(), wideScope, QueryInput{
		Query:            "test",
		KnowledgeBaseIDs: tooMany,
	}); err == nil {
		t.Fatal("expected error when knowledgeBaseIds exceeds MaxFederatedKnowledgeBases")
	}
	if _, err := svc.Retrieve(context.Background(), wideScope, QueryInput{
		Query: "test",
	}); err == nil {
		t.Fatal("expected error when unscoped federated search exceeds MaxFederatedKnowledgeBases")
	}
}

type federatedVectorStub struct {
	lastReq RecallRequest
}

func (s *federatedVectorStub) SearchVector(_ context.Context, req RecallRequest, _ []float32) ([]Hit, error) {
	s.lastReq = req
	return []Hit{{ChunkID: "v1", DocumentID: "d1", KnowledgeBaseID: "kb-1", Content: "vec hit", Score: 0.9, Rank: 1}}, nil
}

type fixedEmbedderStub struct{}

func (fixedEmbedderStub) Name() string   { return "stub-embed" }
func (fixedEmbedderStub) Dimension() int { return 2 }
func (fixedEmbedderStub) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{1, 0}
	}
	return out, nil
}

type recordingDLPGuard struct {
	lastQueryKB string
}

func (g *recordingDLPGuard) ProcessQuery(_ context.Context, _, kbID, _, text string) (string, error) {
	g.lastQueryKB = kbID
	return text, nil
}

func (g *recordingDLPGuard) ProcessOutput(_ context.Context, _, _, _, text string) (string, error) {
	return text, nil
}

func TestFederatedSearchOversamplesEmbeddingTopKAndPassesResolvedSingleKBToDLP(t *testing.T) {
	vecStub := &federatedVectorStub{}
	kwStub := &federatedKeywordStub{hits: []Hit{{ChunkID: "k1", DocumentID: "d1", KnowledgeBaseID: "kb-1", Content: "kw hit", Score: 1, Rank: 1}}}
	dlp := &recordingDLPGuard{}
	svc := NewService(Options{
		Keyword:  kwStub,
		Vector:   vecStub,
		Embedder: fixedEmbedderStub{},
		Defaults: Params{
			TopK:              10,
			KeywordTopK:       12,
			EmbeddingTopK:     15,
			ContextTokenLimit: 4000,
			RRFK:              60,
		},
	})
	svc.SetDLPGuard(dlp)
	scope := authz.AuthorizationScope{
		TenantID:         "tenant-a",
		SubjectID:        "user-a",
		KnowledgeBaseIDs: []string{"kb-1", "kb-2"},
		ACLVersion:       "tenant:tenant-a:1",
	}

	// Federated search with MaxPerKnowledgeBase > 0 oversamples BOTH KeywordTopK and EmbeddingTopK.
	if _, err := svc.Retrieve(context.Background(), scope, QueryInput{
		Query:               "federated query",
		KnowledgeBaseIDs:    []string{"kb-1", "kb-2"},
		MaxPerKnowledgeBase: 2,
	}); err != nil {
		t.Fatalf("federated Retrieve: %v", err)
	}
	if kwStub.lastReq.TopK != 24 {
		t.Fatalf("oversampled KeywordTopK = %d, want 24", kwStub.lastReq.TopK)
	}
	if vecStub.lastReq.TopK != 30 {
		t.Fatalf("oversampled EmbeddingTopK = %d, want 30", vecStub.lastReq.TopK)
	}

	// Single KB passed via KnowledgeBaseIDs resolves singleKBID cleanly for DLP.
	if _, err := svc.Retrieve(context.Background(), scope, QueryInput{
		Query:            "single kb query",
		KnowledgeBaseIDs: []string{"kb-2"},
	}); err != nil {
		t.Fatalf("single-kb Retrieve: %v", err)
	}
	if dlp.lastQueryKB != "kb-2" {
		t.Fatalf("DLP ProcessQuery received kbID = %q, want %q", dlp.lastQueryKB, "kb-2")
	}
}
