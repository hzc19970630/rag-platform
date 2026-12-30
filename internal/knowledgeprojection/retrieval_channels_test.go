package knowledgeprojection

import (
	"context"
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
)

func TestRelationRecallChannelRespectsAuthorizationAndExcludesDeniedChunks(t *testing.T) {
	fixture := newGraphFixture(t)
	channel := fixture.service.RelationChannel()
	if channel.Name() != retrieval.ChannelRelation {
		t.Fatalf("channel name = %q, want %q", channel.Name(), retrieval.ChannelRelation)
	}

	hits, err := channel.Recall(context.Background(), retrieval.RecallRequest{
		TenantID:         "t1",
		KnowledgeBaseIDs: []string{"kb1"},
		Scope:            authz.AuthorizationScope{TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, ACLVersion: "tenant:t1:1"},
		Query:            "Alpha",
	}, retrieval.Params{TopK: 10})
	if err != nil {
		t.Fatalf("relation recall: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("expected authorized relation hits for Alpha")
	}
	for _, hit := range hits {
		if hit.ChunkID == "c3" || strings.Contains(hit.Content, "Hidden") {
			t.Fatalf("unauthorized chunk/entity leaked into relation hits: %+v", hit)
		}
		if hit.Channel != retrieval.ChannelRelation || !strings.HasPrefix(hit.SourcePath, "relation:") {
			t.Fatalf("unexpected hit metadata: %+v", hit)
		}
	}

	// Tag-filtered recall skips derived relation projections so untagged edges cannot leak.
	taggedHits, err := channel.Recall(context.Background(), retrieval.RecallRequest{
		TenantID:         "t1",
		KnowledgeBaseIDs: []string{"kb1"},
		Scope:            authz.AuthorizationScope{TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, ACLVersion: "tenant:t1:1"},
		Query:            "Alpha",
		TagIDs:           []string{"tag-faq"},
	}, retrieval.Params{TopK: 10})
	if err != nil || len(taggedHits) != 0 {
		t.Fatalf("tagged relation recall must return empty hits, got %+v, %v", taggedHits, err)
	}

	// Nil service / empty KB list returns cleanly without error.
	if empty, err := (&Service{}).WikiChannel().Recall(context.Background(), retrieval.RecallRequest{}, retrieval.Params{TopK: 5}); err != nil || len(empty) != 0 {
		t.Fatalf("empty wiki channel = %+v, %v", empty, err)
	}
	if empty, err := (&Service{}).RelationChannel().Recall(context.Background(), retrieval.RecallRequest{}, retrieval.Params{TopK: 5}); err != nil || len(empty) != 0 {
		t.Fatalf("empty relation channel = %+v, %v", empty, err)
	}
}

func TestWikiRecallChannelAndRankTrimHelpers(t *testing.T) {
	service, db := newWikiSecurityFixture(t)
	wikiChannel := service.WikiChannel()
	if wikiChannel.Name() != retrieval.ChannelWiki {
		t.Fatalf("wiki channel name = %q, want %q", wikiChannel.Name(), retrieval.ChannelWiki)
	}

	// Wiki disabled by default returns cleanly without hits.
	hits, err := wikiChannel.Recall(context.Background(), retrieval.RecallRequest{
		TenantID:         "t1",
		KnowledgeBaseIDs: []string{"kb1"},
		Query:            "Page",
	}, retrieval.Params{TopK: 0})
	if err != nil || len(hits) != 0 {
		t.Fatalf("disabled wiki recall = %+v, %v", hits, err)
	}

	// With wikiEnabled=true, searchScope exercises validation and recall propagation.
	if err := db.Table("knowledge_bases").Where("id = ?", "kb1").Update("indexing_strategy", `{"wikiEnabled":true}`).Error; err != nil {
		t.Fatalf("enable wiki strategy: %v", err)
	}
	if _, err := wikiChannel.Recall(context.Background(), retrieval.RecallRequest{
		TenantID:         "t1",
		KnowledgeBaseIDs: []string{"kb1"},
		Query:            "   ",
	}, retrieval.Params{TopK: 3}); err == nil {
		t.Fatal("blank query with wiki enabled must propagate invalid error")
	}

	// Tag-filtered recall skips derived wiki projections cleanly.
	if taggedWiki, err := wikiChannel.Recall(context.Background(), retrieval.RecallRequest{
		TenantID:         "t1",
		KnowledgeBaseIDs: []string{"kb1"},
		Query:            "   ",
		TagIDs:           []string{"tag-faq"},
	}, retrieval.Params{TopK: 3}); err != nil || len(taggedWiki) != 0 {
		t.Fatalf("tagged wiki recall must return empty hits, got %+v, %v", taggedWiki, err)
	}

	scope := effectiveRecallScope(retrieval.RecallRequest{
		TenantID:         "t1",
		KnowledgeBaseIDs: []string{"kb1", "kb2"},
	})
	if scope.TenantID != "t1" || len(scope.KnowledgeBaseIDs) != 2 {
		t.Fatalf("effectiveRecallScope fallback failed: %+v", scope)
	}

	if ranked := rankTrimHits(nil, 5); ranked != nil {
		t.Fatalf("empty hits must rank to nil, got %+v", ranked)
	}
	ranked := rankTrimHits([]retrieval.Hit{
		{ChunkID: "c2", Score: 0.5},
		{ChunkID: "c1", Score: 0.5},
		{ChunkID: "c3", Score: 0.9},
		{ChunkID: "c4", Score: 0.1},
	}, 3)
	if len(ranked) != 3 || ranked[0].ChunkID != "c3" || ranked[1].ChunkID != "c1" || ranked[2].ChunkID != "c2" {
		t.Fatalf("unexpected rankTrimHits order/slice: %+v", ranked)
	}
	for idx, hit := range ranked {
		if hit.Rank != idx+1 {
			t.Fatalf("expected rank %d, got %d", idx+1, hit.Rank)
		}
	}
}
