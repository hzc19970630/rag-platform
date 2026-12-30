package knowledgeprojection

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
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

type countingAuthorizer struct {
	fakeAuthorizer
	calls int
}

func (a *countingAuthorizer) FilterReadable(ctx context.Context, scope authz.AuthorizationScope, refs []authz.ResourceRef) ([]authz.ResourceRef, error) {
	a.calls++
	return a.fakeAuthorizer.FilterReadable(ctx, scope, refs)
}

func TestSearchAndGraphScopeRespectInvalidatedAt(t *testing.T) {
	// 1. Graph query returns empty when projection state is invalidated.
	fixture := newGraphFixture(t)
	now := time.Now().UTC()
	if err := fixture.db.Create(&models.KnowledgeProjectionState{
		TenantID: "t1", KnowledgeBaseID: "kb1", TargetEpoch: 2, InvalidatedAt: &now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed invalidated state: %v", err)
	}
	scope := authz.AuthorizationScope{TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, ACLVersion: "tenant:t1:1"}
	graphRes, err := fixture.service.queryGraphScope(context.Background(), scope, GraphQueryOptions{
		KnowledgeBaseID: "kb1", Query: "Alpha",
	})
	if err != nil {
		t.Fatalf("queryGraphScope invalidated: %v", err)
	}
	if len(graphRes.Edges) != 0 || len(graphRes.Nodes) != 0 {
		t.Fatalf("invalidated graph projection must serve no edges/nodes, got %+v", graphRes)
	}

	// 2. Wiki searchScope returns empty immediately when projection state is invalidated.
	wikiService, wikiDB := newWikiSecurityFixture(t)
	if err := wikiDB.Model(&models.KnowledgeBase{}).Where("id = ?", "kb1").
		Update("indexing_strategy", `{"wiki_enabled":true}`).Error; err != nil {
		t.Fatalf("enable wiki: %v", err)
	}
	if err := wikiDB.Create(&models.KnowledgeProjectionState{
		TenantID: "t1", KnowledgeBaseID: "kb1", TargetEpoch: 2, InvalidatedAt: &now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed wiki invalidated state: %v", err)
	}
	wikiRes, err := wikiService.searchScope(context.Background(), scope, SearchOptions{
		KnowledgeBaseID: "kb1", Query: "Page", Limit: 5,
	})
	if err != nil {
		t.Fatalf("searchScope invalidated: %v", err)
	}
	if len(wikiRes.Items) != 0 {
		t.Fatalf("invalidated wiki projection must serve no hits, got %+v", wikiRes.Items)
	}
}

func TestFilterKnowledgeCandidatesBatchesAuthzAndEnforcesMultiSourceACL(t *testing.T) {
	service, db := newWikiSecurityFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()

	// Seed a second document + chunk (denied) and a third document + chunk (allowed).
	for _, doc := range []models.Document{
		{ID: "d2", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u1", Filename: "d2.md", Status: ingestion.StatusEvidenceReady, LatestVersionID: "dv2", CreatedAt: now, UpdatedAt: now},
		{ID: "d3", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u1", Filename: "d3.md", Status: ingestion.StatusEvidenceReady, LatestVersionID: "dv3", CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(&doc).Error; err != nil {
			t.Fatalf("seed doc %s: %v", doc.ID, err)
		}
	}
	for _, ver := range []models.DocumentVersion{
		{ID: "dv2", DocumentID: "d2", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 1, Status: ingestion.StatusEvidenceReady, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		{ID: "dv3", DocumentID: "d3", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 1, Status: ingestion.StatusEvidenceReady, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(&ver).Error; err != nil {
			t.Fatalf("seed ver %s: %v", ver.ID, err)
		}
	}
	for _, ch := range []models.Chunk{
		{ID: "c2", TenantID: "t1", KnowledgeBaseID: "kb1", DocumentVersionID: "dv2", Ordinal: 0, Content: "secret", Status: ingestion.StatusEvidenceReady, CreatedAt: now, UpdatedAt: now},
		{ID: "c3", TenantID: "t1", KnowledgeBaseID: "kb1", DocumentVersionID: "dv3", Ordinal: 0, Content: "public 3", Status: ingestion.StatusEvidenceReady, CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(&ch).Error; err != nil {
			t.Fatalf("seed chunk %s: %v", ch.ID, err)
		}
	}
	// Page wp2 cites BOTH c1 (allowed) and c2 (denied) -> must be hidden.
	// Page wp3 cites BOTH c1 (allowed) and c3 (allowed) -> must be returned.
	for _, p := range []models.WikiPage{
		{ID: "wp2", TenantID: "t1", KnowledgeBaseID: "kb1", PageType: "document", Slug: "p2", Title: "Mixed", Status: PagePublished, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		{ID: "wp3", TenantID: "t1", KnowledgeBaseID: "kb1", PageType: "document", Slug: "p3", Title: "Public", Status: PagePublished, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(&p).Error; err != nil {
			t.Fatalf("seed page %s: %v", p.ID, err)
		}
	}
	for _, v := range []models.WikiPageVersion{
		{ID: "wv2", WikiPageID: "wp2", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 1, Content: "mixed", ReviewStatus: ReviewApproved, ACLVersion: 1, CreatedAt: now},
		{ID: "wv3", WikiPageID: "wp3", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 1, Content: "public", ReviewStatus: ReviewApproved, ACLVersion: 1, CreatedAt: now},
	} {
		if err := db.Create(&v).Error; err != nil {
			t.Fatalf("seed version %s: %v", v.ID, err)
		}
	}
	for _, src := range []models.WikiPageSource{
		{TenantID: "t1", KnowledgeBaseID: "kb1", WikiPageVersionID: "wv2", DocumentID: "d1", DocumentVersionID: "dv1", ChunkID: "c1", SourcePath: "d.md"},
		{TenantID: "t1", KnowledgeBaseID: "kb1", WikiPageVersionID: "wv2", DocumentID: "d2", DocumentVersionID: "dv2", ChunkID: "c2", SourcePath: "d2.md"},
		{TenantID: "t1", KnowledgeBaseID: "kb1", WikiPageVersionID: "wv3", DocumentID: "d1", DocumentVersionID: "dv1", ChunkID: "c1", SourcePath: "d.md"},
		{TenantID: "t1", KnowledgeBaseID: "kb1", WikiPageVersionID: "wv3", DocumentID: "d3", DocumentVersionID: "dv3", ChunkID: "c3", SourcePath: "d3.md"},
	} {
		if err := db.Create(&src).Error; err != nil {
			t.Fatalf("seed source: %v", err)
		}
	}

	counter := &countingAuthorizer{fakeAuthorizer: fakeAuthorizer{deniedChunks: map[string]bool{"c2": true}}}
	service.authz = counter
	scope := authz.AuthorizationScope{TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, ACLVersion: "1"}
	candidates := []knowledgeCandidate{
		{hit: KnowledgeHit{PageID: "wp1", VersionID: "wv1", KnowledgeBaseID: "kb1", Title: "Page"}, score: 0.9},
		{hit: KnowledgeHit{PageID: "wp2", VersionID: "wv2", KnowledgeBaseID: "kb1", Title: "Mixed"}, score: 0.8},
		{hit: KnowledgeHit{PageID: "wp3", VersionID: "wv3", KnowledgeBaseID: "kb1", Title: "Public"}, score: 0.7},
	}
	items, err := service.filterKnowledgeCandidates(ctx, scope, candidates, 10)
	if err != nil {
		t.Fatalf("filterKnowledgeCandidates: %v", err)
	}
	if counter.calls != 1 {
		t.Fatalf("FilterReadable called %d times, want 1 batched call", counter.calls)
	}
	if len(items) != 2 || items[0].PageID != "wp1" || items[1].PageID != "wp3" {
		t.Fatalf("filtered items = %+v, want [wp1 wp3]", items)
	}
	if got := collectWikiSourceChunkIDs(items[1].Sources); len(got) != 2 || got[0] != "c1" || got[1] != "c3" {
		t.Fatalf("collectWikiSourceChunkIDs = %v, want [c1 c3]", got)
	}
}

func TestRelationChannelAttachesAllSourceChunkIDs(t *testing.T) {
	fixture := newGraphFixture(t)
	hits, err := fixture.service.RelationChannel().Recall(context.Background(), retrieval.RecallRequest{
		TenantID:         "t1",
		KnowledgeBaseIDs: []string{"kb1"},
		Scope:            authz.AuthorizationScope{TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, ACLVersion: "tenant:t1:1"},
		Query:            "Alpha",
	}, retrieval.Params{TopK: 10})
	if err != nil {
		t.Fatalf("relation recall: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("expected relation hits")
	}
	for _, hit := range hits {
		if len(hit.SourceChunkIDs) == 0 {
			t.Fatalf("relation hit missing SourceChunkIDs: %+v", hit)
		}
		if hit.SourceChunkIDs[0] != hit.ChunkID {
			t.Fatalf("relation hit primary chunk %q not first in SourceChunkIDs %v", hit.ChunkID, hit.SourceChunkIDs)
		}
	}
	// Multi-source helper deduplicates while preserving all unique chunk IDs.
	got := collectGraphSourceChunkIDs([]GraphSource{{ChunkID: "c1"}, {ChunkID: "c2"}, {ChunkID: "c1"}})
	if len(got) != 2 || got[0] != "c1" || got[1] != "c2" {
		t.Fatalf("collectGraphSourceChunkIDs = %v, want [c1 c2]", got)
	}
}
