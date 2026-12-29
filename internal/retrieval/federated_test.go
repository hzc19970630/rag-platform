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
