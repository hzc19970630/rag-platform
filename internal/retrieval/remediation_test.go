package retrieval

import (
	"context"
	"errors"
	"math"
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

type staticReranker struct {
	scores map[string]float64
}

func (r staticReranker) Name() string { return "static-reranker" }

func (r staticReranker) Rerank(_ context.Context, _ string, candidates []Candidate) ([]Candidate, error) {
	out := make([]Candidate, len(candidates))
	copy(out, candidates)
	for i := range out {
		if score, ok := r.scores[out[i].ChunkID]; ok {
			v := score
			out[i].RerankScore = &v
		}
	}
	SortCandidates(out)
	return out, nil
}

type scriptedExpander struct {
	extra []Candidate
}

func (e scriptedExpander) Expand(_ context.Context, _ RecallRequest, selected []Candidate, _ ExpansionOptions) ([]Candidate, error) {
	out := make([]Candidate, 0, len(selected)+len(e.extra))
	out = append(out, selected...)
	out = append(out, e.extra...)
	return out, nil
}

func TestRerankWithExpansionPreservesScaleForPositiveAndNegativeLogits(t *testing.T) {
	runCase := func(t *testing.T, scores map[string]float64, wantOrder []string) {
		t.Helper()
		keyword := &fakeKeywordSearcher{
			hits: []Hit{
				{ChunkID: "anchor-b", DocumentID: "doc-b", DocumentVersionID: "ver-b", KnowledgeBaseID: "kb-1", ParentID: "parent-b", Content: "b text", Score: 0.9, Rank: 1},
				{ChunkID: "anchor-a", DocumentID: "doc-a", DocumentVersionID: "ver-a", KnowledgeBaseID: "kb-1", ParentID: "parent-a", Content: "a text", Score: 0.5, Rank: 2},
			},
		}
		expander := scriptedExpander{
			extra: []Candidate{
				// Expanded parent & neighbor arrive with RerankScore == nil and positive RRF-scale Score (~0.008).
				{ChunkID: "parent-a", DocumentID: "doc-a", DocumentVersionID: "ver-a", KnowledgeBaseID: "kb-1", Content: "parent of a", Score: 0.008, Channels: []string{ChannelParent}},
				{ChunkID: "neighbor-b", DocumentID: "doc-b", DocumentVersionID: "ver-b", KnowledgeBaseID: "kb-1", Content: "neighbor of b", Score: 0.012, Channels: []string{ChannelNeighbor}},
			},
		}
		params := baseParams()
		params.RerankEnabled = true
		params.RerankThreshold = -10
		params.TopK = 4
		params.ExpansionScoreFactor = 0.5
		service := NewService(Options{
			Keyword:  keyword,
			Reranker: staticReranker{scores: scores},
			Expander: expander,
			Defaults: params,
		})
		set, err := service.Retrieve(context.Background(), authz.AuthorizationScope{
			TenantID: "tenant-1", KnowledgeBaseIDs: []string{"kb-1"}, ACLVersion: "1",
		}, QueryInput{Query: "test query", KnowledgeBaseID: "kb-1"})
		if err != nil {
			t.Fatalf("Retrieve: %v", err)
		}
		if len(set.Items) != len(wantOrder) {
			t.Fatalf("items = %d, want %d: %+v", len(set.Items), len(wantOrder), set.Items)
		}
		for i, want := range wantOrder {
			if set.Items[i].ChunkID != want {
				t.Fatalf("position %d = %q (rerank=%v, score=%v), want %q; full=%+v",
					i, set.Items[i].ChunkID, set.Items[i].RerankScore, set.Items[i].Score, want, set.Items)
			}
			if set.Items[i].RerankScore == nil {
				t.Fatalf("candidate %q missing propagated RerankScore", set.Items[i].ChunkID)
			}
		}
	}

	// Positive reranker scores: anchor-a (0.9) > parent-a (0.45) > anchor-b (0.2) > neighbor-b (0.1).
	t.Run("positive probabilities", func(t *testing.T) {
		runCase(t, map[string]float64{"anchor-a": 0.9, "anchor-b": 0.2}, []string{"anchor-a", "parent-a", "anchor-b", "neighbor-b"})
	})

	// Negative cross-encoder logits: positive RRF-scale expanded chunks MUST NOT leapfrog anchors!
	// anchor-a (-0.5) > parent-a (-0.75) > anchor-b (-2.0) > neighbor-b (-3.0).
	t.Run("negative cross-encoder logits", func(t *testing.T) {
		runCase(t, map[string]float64{"anchor-a": -0.5, "anchor-b": -2.0}, []string{"anchor-a", "parent-a", "anchor-b", "neighbor-b"})
	})
}

type denyingAuthorizer struct {
	denied map[string]bool
}

func (a denyingAuthorizer) FilterReadable(_ context.Context, _ authz.AuthorizationScope, refs []authz.ResourceRef) ([]authz.ResourceRef, error) {
	kept := make([]authz.ResourceRef, 0, len(refs))
	for _, ref := range refs {
		if !a.denied[ref.ResourceID] {
			kept = append(kept, ref)
		}
	}
	return kept, nil
}

func TestRecheckAuthorizationBackfillsBeforeTopKAndChecksMultiSourceChunks(t *testing.T) {
	keyword := &fakeKeywordSearcher{
		hits: []Hit{
			{ChunkID: "c1-revoked", DocumentID: "d1", DocumentVersionID: "v1", KnowledgeBaseID: "kb-1", Content: "revoked 1", Score: 10, Rank: 1},
			{ChunkID: "c2-revoked", DocumentID: "d2", DocumentVersionID: "v2", KnowledgeBaseID: "kb-1", Content: "revoked 2", Score: 9, Rank: 2},
			{ChunkID: "c3-ok", FusionKey: "wiki:mixed", SourceChunkIDs: []string{"c3-ok", "c-secret"}, DocumentID: "d3", DocumentVersionID: "v3", KnowledgeBaseID: "kb-1", Content: "mixed wiki", Score: 8, Rank: 3},
			{ChunkID: "c4-ok", DocumentID: "d4", DocumentVersionID: "v4", KnowledgeBaseID: "kb-1", Content: "readable 4", Score: 7, Rank: 4},
			{ChunkID: "c5-ok", DocumentID: "d5", DocumentVersionID: "v5", KnowledgeBaseID: "kb-1", Content: "readable 5", Score: 6, Rank: 5},
		},
	}
	params := baseParams()
	params.TopK = 2
	service := NewService(Options{
		Keyword:  keyword,
		Authz:    denyingAuthorizer{denied: map[string]bool{"c1-revoked": true, "c2-revoked": true, "c-secret": true}},
		Defaults: params,
	})
	set, err := service.Retrieve(context.Background(), authz.AuthorizationScope{
		TenantID: "tenant-1", KnowledgeBaseIDs: []string{"kb-1"}, ACLVersion: "1",
	}, QueryInput{Query: "backfill", KnowledgeBaseID: "kb-1"})
	if err != nil {
		t.Fatalf("Retrieve: %v", err)
	}
	if set.DroppedByAuthorization != 3 {
		t.Fatalf("DroppedByAuthorization = %d, want 3 (c1-revoked, c2-revoked, and multi-source wiki:mixed)", set.DroppedByAuthorization)
	}
	if len(set.Items) != 2 || set.Items[0].ChunkID != "c4-ok" || set.Items[1].ChunkID != "c5-ok" {
		t.Fatalf("post-authz backfill failed before TopK: got %+v, want [c4-ok c5-ok]", set.Items)
	}
}

type kbScopedAuthorizer struct {
	allowed map[string]bool // "kbID\x00chunkID"
}

func (a kbScopedAuthorizer) FilterReadable(_ context.Context, _ authz.AuthorizationScope, refs []authz.ResourceRef) ([]authz.ResourceRef, error) {
	kept := make([]authz.ResourceRef, 0, len(refs))
	for _, ref := range refs {
		if a.allowed[ref.KnowledgeBaseID+"\x00"+ref.ResourceID] {
			kept = append(kept, ref)
		}
	}
	return kept, nil
}

func TestRerankNaNSafetyAndCrossKBRecheckAuthorization(t *testing.T) {
	// 1. discountedRerankScore must not emit NaN when scoreFactor is NaN or Inf.
	for _, badFactor := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), 0, 1, -0.5} {
		got := discountedRerankScore(0.8, badFactor)
		if math.IsNaN(got) || math.IsInf(got, 0) || got >= 0.8 {
			t.Fatalf("discountedRerankScore(0.8, %v) = %v, want finite < 0.8", badFactor, got)
		}
	}

	// 2. aboveRerankThreshold must drop NaN rerank scores.
	nanScore := math.NaN()
	goodScore := 0.5
	filtered := aboveRerankThreshold([]Candidate{
		{ChunkID: "nan-c", RerankScore: &nanScore},
		{ChunkID: "good-c", RerankScore: &goodScore},
	}, 0.1)
	if len(filtered) != 1 || filtered[0].ChunkID != "good-c" {
		t.Fatalf("aboveRerankThreshold failed to drop NaN score: %+v", filtered)
	}

	// 3. captureRerankAnchors ignores NaN/Inf so expanded chunks are not poisoned.
	infScore := math.Inf(1)
	anchors := captureRerankAnchors([]Candidate{
		{ChunkID: "nan-c", DocumentID: "d1", RerankScore: &nanScore},
		{ChunkID: "inf-c", DocumentID: "d1", RerankScore: &infScore},
		{ChunkID: "good-c", DocumentID: "d1", RerankScore: &goodScore},
	})
	if !anchors.hasScores || math.IsNaN(anchors.minScore) || anchors.minScore != 0.5 {
		t.Fatalf("captureRerankAnchors poisoned by NaN/Inf: %+v", anchors)
	}

	// 4. SortCandidates maintains strict weak ordering with NaN scores ranked last.
	lowScore := -1.0
	list := []Candidate{
		{ChunkID: "c-nan", RerankScore: &nanScore},
		{ChunkID: "c-low", RerankScore: &lowScore},
		{ChunkID: "c-good", RerankScore: &goodScore},
	}
	SortCandidates(list)
	if list[0].ChunkID != "c-good" || list[1].ChunkID != "c-low" || list[2].ChunkID != "c-nan" {
		t.Fatalf("SortCandidates order with NaN = [%s %s %s], want [c-good c-low c-nan]", list[0].ChunkID, list[1].ChunkID, list[2].ChunkID)
	}

	// 5. recheckAuthorization scopes allowed checks by (KnowledgeBaseID, ChunkID).
	svc := NewService(Options{
		Authz: kbScopedAuthorizer{allowed: map[string]bool{"kb-a\x00shared-id": true}},
	})
	kept, dropped, err := svc.recheckAuthorization(context.Background(), authz.AuthorizationScope{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb-a", "kb-b"},
	}, []Candidate{
		{ChunkID: "shared-id", KnowledgeBaseID: "kb-a"},
		{ChunkID: "shared-id", KnowledgeBaseID: "kb-b"},
	})
	if err != nil {
		t.Fatalf("recheckAuthorization: %v", err)
	}
	if dropped != 1 || len(kept) != 1 || kept[0].KnowledgeBaseID != "kb-a" {
		t.Fatalf("cross-KB chunk id collision bypassed authorization: kept=%+v dropped=%d", kept, dropped)
	}
}
