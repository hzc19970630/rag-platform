package retrieval

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type recordingReranker struct {
	seenQuery string
}

func (r *recordingReranker) Name() string { return "recording-reranker" }

func (r *recordingReranker) Rerank(_ context.Context, query string, candidates []Candidate) ([]Candidate, error) {
	r.seenQuery = query
	out := make([]Candidate, len(candidates))
	copy(out, candidates)
	for i := range out {
		score := 0.9
		out[i].RerankScore = &score
	}
	return out, nil
}

type failingExpander struct {
	err error
}

func (f failingExpander) Expand(context.Context, RecallRequest, []Candidate, ExpansionOptions) ([]Candidate, error) {
	return nil, f.err
}

func TestCoverageNoticesEnforcesFolderAndSourceACLs(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.Document{}, &models.DocumentVersion{}, &models.DocumentSourceACL{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Now().UTC()
	deletedAt := now.Add(-time.Minute)
	docs := []models.Document{
		{ID: "doc-pub", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u1", Filename: "pub.xlsx", MimeType: "text/csv", LatestVersionID: "v-pub", FolderID: "fld-pub", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
		{ID: "doc-sec-folder", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u1", Filename: "sec.xlsx", MimeType: "text/csv", LatestVersionID: "v-sec", FolderID: "fld-secret", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
		{ID: "doc-src-acl", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u1", Filename: "acl.xlsx", MimeType: "text/csv", LatestVersionID: "v-acl", FolderID: "fld-pub", SourceACLEnforced: true, Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
		{ID: "doc-deleted", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u1", Filename: "del.xlsx", MimeType: "text/csv", LatestVersionID: "v-del", FolderID: "fld-pub", DeletedAt: &deletedAt, Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
	}
	if err := db.Create(&docs).Error; err != nil {
		t.Fatalf("seed docs: %v", err)
	}
	versions := []models.DocumentVersion{
		{ID: "v-pub", DocumentID: "doc-pub", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 1, StorageMode: "sampled", ParseTruncated: true, Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
		{ID: "v-sec", DocumentID: "doc-sec-folder", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 1, StorageMode: "sampled", ParseTruncated: true, Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
		{ID: "v-acl", DocumentID: "doc-src-acl", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 1, StorageMode: "sampled", ParseTruncated: true, Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
		{ID: "v-del", DocumentID: "doc-deleted", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 1, StorageMode: "sampled", ParseTruncated: true, Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
	}
	if err := db.Create(&versions).Error; err != nil {
		t.Fatalf("seed versions: %v", err)
	}
	if err := db.Create(&models.DocumentSourceACL{
		TenantID: "t1", KnowledgeBaseID: "kb1", DocumentID: "doc-src-acl",
		PrincipalType: "user", PrincipalID: "user-allowed", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed source acl: %v", err)
	}

	svc := NewService(Options{DB: db})
	ctx := context.Background()
	noticeDocs := func(notices []CoverageNotice) map[string]bool {
		out := make(map[string]bool, len(notices))
		for _, n := range notices {
			out[n.DocumentID] = true
		}
		return out
	}

	// Folder-restricted + Source-ACL-restricted user without source grant:
	// sees ONLY doc-pub (never doc-sec-folder, doc-src-acl, or doc-deleted).
	deniedScope := authz.AuthorizationScope{
		TenantID:               "t1",
		SubjectID:              "user-denied",
		KnowledgeBaseIDs:       []string{"kb1"},
		FolderScopes:           map[string]authz.FolderAccess{"kb1": {FolderIDs: []string{"fld-pub"}}},
		SourceACLRestrictedKBs: map[string]bool{"kb1": true},
	}
	gotDenied := noticeDocs(svc.coverageNotices(ctx, deniedScope, []string{"kb1"}))
	if len(gotDenied) != 1 || !gotDenied["doc-pub"] {
		t.Fatalf("folder+source-ACL restricted user leaked metadata: got %v, want {doc-pub}", gotDenied)
	}

	// User WITH source ACL grant sees doc-pub and doc-src-acl, never doc-sec-folder or doc-deleted.
	allowedScope := authz.AuthorizationScope{
		TenantID:               "t1",
		SubjectID:              "user-allowed",
		KnowledgeBaseIDs:       []string{"kb1"},
		FolderScopes:           map[string]authz.FolderAccess{"kb1": {FolderIDs: []string{"fld-pub"}}},
		SourceACLRestrictedKBs: map[string]bool{"kb1": true},
	}
	gotAllowed := noticeDocs(svc.coverageNotices(ctx, allowedScope, []string{"kb1"}))
	if len(gotAllowed) != 2 || !gotAllowed["doc-pub"] || !gotAllowed["doc-src-acl"] {
		t.Fatalf("source-ACL allowed user got %v, want {doc-pub, doc-src-acl}", gotAllowed)
	}

	// Empty folder scope fails closed.
	emptyFolderScope := authz.AuthorizationScope{
		TenantID:         "t1",
		SubjectID:        "user-denied",
		KnowledgeBaseIDs: []string{"kb1"},
		FolderScopes:     map[string]authz.FolderAccess{"kb1": {}},
	}
	if notices := svc.coverageNotices(ctx, emptyFolderScope, []string{"kb1"}); len(notices) != 0 {
		t.Fatalf("empty folder scope must return no coverage notices, got %+v", notices)
	}
}

func TestRetrievePassesRewrittenQueryToReranker(t *testing.T) {
	keyword := &fakeKeywordSearcher{hits: []Hit{retrievalHit()}}
	rewriter := &fakeRewriter{output: "standalone rewritten query"}
	reranker := &recordingReranker{}
	params := testParams()
	params.RerankEnabled = true
	service := NewService(Options{
		Keyword:  keyword,
		Rewriter: rewriter,
		Reranker: reranker,
		Defaults: params,
	})
	set, err := service.Retrieve(context.Background(), retrievalScope(), QueryInput{
		Query:   "what about that one?",
		History: []HistoryTurn{{Role: "user", Content: "tell me about policy A"}, {Role: "assistant", Content: "policy A details"}},
	})
	if err != nil {
		t.Fatalf("retrieve: %v", err)
	}
	if !set.RerankApplied {
		t.Fatal("expected rerank to be applied")
	}
	if reranker.seenQuery != "standalone rewritten query" {
		t.Fatalf("reranker received %q, want rewritten query %q", reranker.seenQuery, "standalone rewritten query")
	}
}

func TestRetrieveDegradesGracefullyWhenChunkExpanderFails(t *testing.T) {
	keyword := &fakeKeywordSearcher{hits: []Hit{retrievalHit()}}
	service := NewService(Options{
		Keyword:  keyword,
		Expander: failingExpander{err: errors.New("expander timeout")},
		Defaults: testParams(),
	})
	set, err := service.Retrieve(context.Background(), retrievalScope(), QueryInput{Query: "evidence text"})
	if err != nil {
		t.Fatalf("expander failure must degrade gracefully instead of failing retrieval: %v", err)
	}
	if len(set.Items) != 1 || set.Items[0].ChunkID != "chunk-a" {
		t.Fatalf("expected unexpanded candidate to survive degradation, got %+v", set.Items)
	}
}

func TestRRFusionPreservesExtraChannelsAndAvoidsFusionKeyCollision(t *testing.T) {
	fused := RRFusion{}.Fuse(map[string][]Hit{
		ChannelKeyword: {
			{ChunkID: "c1", DocumentID: "d1", KnowledgeBaseID: "kb1", Content: "full chunk content", Rank: 1, Score: 1.0},
		},
		ChannelVector: {
			{ChunkID: "c1", DocumentID: "d1", KnowledgeBaseID: "kb1", Content: "full chunk content", Rank: 1, Score: 0.9},
		},
		ChannelWiki: {
			{ChunkID: "c1", DocumentID: "d1", KnowledgeBaseID: "kb1", Content: "same-key wiki hit", Rank: 1, Score: 0.8},
			{ChunkID: "c1", FusionKey: "wiki:page-1", DocumentID: "d1", KnowledgeBaseID: "kb1", Content: "[Wiki: Page 1]\nsummary", SourcePath: "wiki:page-1", Rank: 2, Score: 0.7},
		},
		ChannelRelation: {
			{ChunkID: "c1", FusionKey: "relation:edge-1", DocumentID: "d1", KnowledgeBaseID: "kb1", Content: "[Relation] A -> B", SourcePath: "relation:edge-1", Rank: 1, Score: 0.95},
		},
	}, Params{RRFK: 60})

	if len(fused) != 3 {
		t.Fatalf("expected 3 distinct candidates (chunk + wiki + relation), got %d: %+v", len(fused), fused)
	}
	var chunkCand, wikiCand, relCand *Candidate
	for i := range fused {
		switch fused[i].FusionKey {
		case "":
			chunkCand = &fused[i]
		case "wiki:page-1":
			wikiCand = &fused[i]
		case "relation:edge-1":
			relCand = &fused[i]
		}
	}
	if chunkCand == nil || wikiCand == nil || relCand == nil {
		t.Fatalf("missing expected candidate: chunk=%v wiki=%v rel=%v", chunkCand, wikiCand, relCand)
	}
	if chunkCand.Content != "full chunk content" {
		t.Fatalf("chunk content was clobbered: %q", chunkCand.Content)
	}
	if len(chunkCand.Channels) != 2 || chunkCand.Channels[0] != ChannelBoth || chunkCand.Channels[1] != ChannelWiki {
		t.Fatalf("RRFusion erased extra channel alongside both: got %v, want [both wiki]", chunkCand.Channels)
	}
	if wikiCand.ChunkID != "c1" || relCand.ChunkID != "c1" {
		t.Fatalf("derived candidates must preserve backing evidence ChunkID: wiki=%q rel=%q", wikiCand.ChunkID, relCand.ChunkID)
	}
}
