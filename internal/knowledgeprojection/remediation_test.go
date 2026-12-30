package knowledgeprojection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/evidence"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/contracts/projectioncache"
	"github.com/hzc19970630/rag-platform/internal/knowledgeprojection/relation"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/prompts"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type sourceACLRestrictedAuthorizer struct {
	fakeAuthorizer
	restrictedKBs map[string]bool
	onlyKBs       map[string]bool
}

func (a sourceACLRestrictedAuthorizer) BuildScope(_ context.Context, principal authz.Principal, target authz.QueryTarget) (authz.AuthorizationScope, error) {
	return authz.AuthorizationScope{
		SubjectID:              principal.SubjectID,
		TenantID:               principal.TenantID,
		KnowledgeBaseIDs:       []string{target.KnowledgeBaseID},
		SourceACLRestrictedKBs: a.restrictedKBs,
		SourceACLOnlyKBs:       a.onlyKBs,
	}, nil
}

func TestSourceACLRestrictionFiltersWikiPagesVersionsAndGraphSnapshot(t *testing.T) {
	// 1. Wiki ListPages / GetPage / ListVersions under SourceACLRestrictedKBs (no FolderScopes).
	service, db := newWikiSecurityFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	if err := db.Create(&models.Document{
		ID: "d2", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u1", Filename: "secret.md",
		MimeType: "text/markdown", Status: "EVIDENCE_READY", LatestVersionID: "dv2", SourceACLEnforced: true,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed doc d2: %v", err)
	}
	if err := db.Create(&models.DocumentVersion{
		ID: "dv2", DocumentID: "d2", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 1,
		ContentHash: "h2", SizeBytes: 1, SourceObjectKey: "src2", Status: "EVIDENCE_READY",
		ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed ver dv2: %v", err)
	}
	if err := db.Create(&models.Chunk{
		ID: "c2", TenantID: "t1", KnowledgeBaseID: "kb1", DocumentVersionID: "dv2", Ordinal: 0,
		Content: "secret chunk", ContentHash: "ch2", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed chunk c2: %v", err)
	}
	cur1 := "wv1"
	_ = db.Model(&models.WikiPage{}).Where("id = ?", "wp1").Update("current_version_id", &cur1).Error
	_ = db.Model(&models.WikiPageVersion{}).Where("id = ?", "wv1").Update("blocks", "[]").Error
	cur2 := "wv2"
	_ = db.Create(&models.WikiPage{
		ID: "wp2", TenantID: "t1", KnowledgeBaseID: "kb1", PageType: "document", Slug: "secret",
		Title: "Secret", Status: PageDraft, CurrentVersionID: &cur2, ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}).Error
	_ = db.Create(&models.WikiPageVersion{
		ID: "wv2", WikiPageID: "wp2", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 1,
		Content: "secret content", Blocks: "[]", SourceHash: "sh2", ReviewStatus: ReviewPending, ACLVersion: 1, CreatedAt: now,
	}).Error
	_ = db.Create(&models.WikiPageSource{
		TenantID: "t1", KnowledgeBaseID: "kb1", WikiPageVersionID: "wv2",
		DocumentID: "d2", DocumentVersionID: "dv2", ChunkID: "c2", SourcePath: "secret.md",
	}).Error

	service.authz = sourceACLRestrictedAuthorizer{
		fakeAuthorizer: fakeAuthorizer{deniedChunks: map[string]bool{"c2": true}},
		restrictedKBs:  map[string]bool{"kb1": true},
	}

	principal := projectPrincipal()
	pages, err := service.ListPages(ctx, principal, "kb1")
	if err != nil {
		t.Fatalf("ListPages: %v", err)
	}
	if len(pages) != 1 || pages[0].Page.ID != "wp1" {
		t.Fatalf("source-ACL restricted ListPages leaked wp2: got %+v", pages)
	}
	if _, err := service.GetPage(ctx, principal, "wp1"); err != nil {
		t.Fatalf("GetPage wp1: %v", err)
	}
	if _, err := service.GetPage(ctx, principal, "wp2"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("source-ACL restricted GetPage wp2 = %v, want ErrForbidden", err)
	}
	if _, err := service.ListVersions(ctx, principal, "wp2"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("source-ACL restricted ListVersions wp2 = %v, want ErrForbidden", err)
	}

	// 2. Graph snapshot under SourceACLRestrictedKBs (no FolderScopes).
	fixture := newGraphFixture(t)
	fixture.service.authz = sourceACLRestrictedAuthorizer{
		fakeAuthorizer: fakeAuthorizer{deniedChunks: map[string]bool{"c2": true, "c3": true}},
		restrictedKBs:  map[string]bool{"kb1": true},
	}
	detail, err := fixture.service.GetGraphSnapshot(ctx, principal, "gs1")
	if err != nil {
		t.Fatalf("GetGraphSnapshot: %v", err)
	}
	if len(detail.Relations) != 3 {
		t.Fatalf("source-ACL restricted snapshot leaked relations: got %d, want 3", len(detail.Relations))
	}
	for _, entity := range detail.Entities {
		if entity.ID == "ge-hidden" || entity.ID == "ge-shared" {
			t.Fatalf("source-ACL restricted snapshot leaked entity %s", entity.ID)
		}
	}
}

func TestListRelationRunsScopesByTenantID(t *testing.T) {
	service, db := newProjectionViewsFixture(t)
	now := time.Now().UTC()
	if err := db.Create(&[]models.ProjectionRun{
		{ID: "rel-t1", TenantID: "t1", KnowledgeBaseID: "kb1", ProjectionType: ProjectionTypeRelation, Status: RelationReady, CreatedAt: now, UpdatedAt: now},
		{ID: "rel-t2", TenantID: "t2", KnowledgeBaseID: "kb1", ProjectionType: ProjectionTypeRelation, Status: RelationReady, CreatedAt: now.Add(time.Second), UpdatedAt: now},
	}).Error; err != nil {
		t.Fatalf("seed relation runs: %v", err)
	}
	runs, err := service.ListRelationRuns(context.Background(), projectPrincipal(), "kb1", 20)
	if err != nil {
		t.Fatalf("ListRelationRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].ID != "rel-t1" || runs[0].TenantID != "t1" {
		t.Fatalf("ListRelationRuns leaked cross-tenant run: %+v", runs)
	}
}

func TestRollbackGenerationChecksACLVersionAndSources(t *testing.T) {
	setupRollback := func(t *testing.T) (*Service, *gorm.DB) {
		t.Helper()
		service, db := newTriggerFixture(t)
		now := time.Now().UTC()
		_ = db.Model(&models.WikiPage{}).Where("id = ?", "wp1").Updates(map[string]any{
			"status": PagePublished, "current_version_id": "wv2", "published_version_id": "wv2", "updated_at": now,
		}).Error
		_ = db.Model(&models.WikiPageVersion{}).Where("id = ?", "wv1").Updates(map[string]any{
			"content": "old", "review_status": ReviewApproved, "source_hash": "h1", "acl_version": 1,
		}).Error
		_ = db.Create(&models.WikiPageVersion{
			ID: "wv2", WikiPageID: "wp1", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 2,
			Content: "new", SourceHash: "h2", ReviewStatus: ReviewApproved, ACLVersion: 1, CreatedAt: now,
		}).Error
		_ = db.Create(&[]models.WikiGeneration{
			{ID: "gen-old", TenantID: "t1", KnowledgeBaseID: "kb1", GenerationNo: 1, Status: status.Superseded, TargetEpoch: 1, CreatedAt: now, UpdatedAt: now},
			{ID: "gen-new", TenantID: "t1", KnowledgeBaseID: "kb1", GenerationNo: 2, Status: status.Active, TargetEpoch: 2, CreatedAt: now, UpdatedAt: now},
		}).Error
		_ = db.Create(&[]models.WikiGenerationPage{
			{TenantID: "t1", KnowledgeBaseID: "kb1", GenerationID: "gen-old", WikiPageID: "wp1", WikiPageVersionID: stringPtr("wv1"), Status: status.GenerationPageGenerated, CreatedAt: now, UpdatedAt: now},
			{TenantID: "t1", KnowledgeBaseID: "kb1", GenerationID: "gen-new", WikiPageID: "wp1", WikiPageVersionID: stringPtr("wv2"), Status: status.GenerationPageGenerated, CreatedAt: now, UpdatedAt: now},
		}).Error
		_ = db.Where("tenant_id = ? AND knowledge_base_id = ?", "t1", "kb1").Delete(&models.KnowledgeProjectionState{}).Error
		_ = db.Create(&models.KnowledgeProjectionState{
			TenantID: "t1", KnowledgeBaseID: "kb1", ActiveWikiGenerationID: stringPtr("gen-new"),
			TargetEpoch: 2, WikiAppliedEpoch: 2, UpdatedAt: now,
		}).Error
		return service, db
	}

	ctx := context.Background()
	principal := authz.Principal{SubjectID: "u1", TenantID: "t1", CredentialType: "session"}

	t.Run("blocks ACL version drift", func(t *testing.T) {
		service, db := setupRollback(t)
		if err := db.Model(&models.KnowledgeBase{}).Where("id = ?", "kb1").Update("acl_version", 2).Error; err != nil {
			t.Fatalf("bump kb acl: %v", err)
		}
		_, err := service.RollbackGeneration(ctx, principal, "kb1", "gen-old")
		if !errors.Is(err, apperror.ErrConflict) || !strings.Contains(err.Error(), "acl_changed") {
			t.Fatalf("rollback across ACL bump = %v, want ErrConflict(acl_changed)", err)
		}
	})

	t.Run("blocks deleted source document", func(t *testing.T) {
		service, db := setupRollback(t)
		now := time.Now().UTC()
		if err := db.Model(&models.Document{}).Where("id = ?", "d1").Update("deleted_at", &now).Error; err != nil {
			t.Fatalf("delete doc: %v", err)
		}
		_, err := service.RollbackGeneration(ctx, principal, "kb1", "gen-old")
		if !errors.Is(err, apperror.ErrConflict) {
			t.Fatalf("rollback with deleted source = %v, want ErrConflict", err)
		}
	})
}

func TestMatchSeedsNaturalLanguageAndWordBoundaries(t *testing.T) {
	graph := &snapshotGraph{
		entities: []graphEntityRecord{
			{ID: "e-alpha", Canonical: "alpha", Name: "Alpha", Aliases: []aliasRecord{{Alias: "A-One", Normalized: "a one"}}},
			{ID: "e-cjk", Canonical: "核心网关", Name: "核心网关"},
			{ID: "e-latin", Canonical: "café", Name: "Café"},
			{ID: "e-cyrillic", Canonical: "альфа", Name: "Альфа"},
			{ID: "e-short", Canonical: "a", Name: "a"},
		},
	}
	// Natural language English query matches entity & alias.
	if seeds := graph.matchSeeds("What does Alpha depend on?"); len(seeds) != 1 || seeds[0] != "e-alpha" {
		t.Fatalf("natural-language English query seeds = %v, want [e-alpha]", seeds)
	}
	if seeds := graph.matchSeeds("Tell me about A-One services!"); len(seeds) != 1 || seeds[0] != "e-alpha" {
		t.Fatalf("natural-language alias query seeds = %v, want [e-alpha]", seeds)
	}
	// Mixed CJK + ASCII matches Alpha without requiring spaces around CJK.
	if seeds := graph.matchSeeds("Alpha的下游依赖是什么？"); len(seeds) != 1 || seeds[0] != "e-alpha" {
		t.Fatalf("mixed CJK+ASCII query seeds = %v, want [e-alpha]", seeds)
	}
	// CJK entity inside natural-language Chinese question matches.
	if seeds := graph.matchSeeds("请问核心网关负责什么功能？"); len(seeds) != 1 || seeds[0] != "e-cjk" {
		t.Fatalf("CJK natural-language query seeds = %v, want [e-cjk]", seeds)
	}
	// Accented Latin & Cyrillic entities preserve Unicode word boundaries.
	if seeds := graph.matchSeeds("Find the café menu"); len(seeds) != 1 || seeds[0] != "e-latin" {
		t.Fatalf("accented Latin exact-word query seeds = %v, want [e-latin]", seeds)
	}
	if seeds := graph.matchSeeds("Find the caféteria menu"); len(seeds) != 0 {
		t.Fatalf("accented Latin word-boundary violation: caféteria falsely matched %v", seeds)
	}
	if seeds := graph.matchSeeds("О сервисе Альфа подробнее"); len(seeds) != 1 || seeds[0] != "e-cyrillic" {
		t.Fatalf("Cyrillic exact-word query seeds = %v, want [e-cyrillic]", seeds)
	}
	if seeds := graph.matchSeeds("Изучаем альфабет системы"); len(seeds) != 0 {
		t.Fatalf("Cyrillic word-boundary violation: альфабет falsely matched %v", seeds)
	}
	// Substring inside a different ASCII word must NOT false-match.
	if seeds := graph.matchSeeds("Explain the alphabet ordering"); len(seeds) != 0 {
		t.Fatalf("word-boundary violation: alphabet falsely matched %v", seeds)
	}
	// 1-rune entity must not match inside longer queries, only exact match.
	if seeds := graph.matchSeeds("what is a beta"); len(seeds) != 0 {
		t.Fatalf("1-rune entity falsely matched natural-language query: %v", seeds)
	}
	if seeds := graph.matchSeeds("a"); len(seeds) != 1 || seeds[0] != "e-short" {
		t.Fatalf("exact match on 1-rune entity failed: %v", seeds)
	}
}

func TestRelationChannelFusionKeyPreventsRRFContentOverwrite(t *testing.T) {
	fixture := newGraphFixture(t)
	hits, err := fixture.service.RelationChannel().Recall(context.Background(), retrieval.RecallRequest{
		TenantID:         "t1",
		KnowledgeBaseIDs: []string{"kb1"},
		Scope:            authz.AuthorizationScope{TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, ACLVersion: "tenant:t1:1"},
		Query:            "What does Alpha connect to?",
	}, retrieval.Params{TopK: 10})
	if err != nil {
		t.Fatalf("relation recall: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("expected relation hits for natural-language query")
	}
	for _, h := range hits {
		if h.FusionKey == "" || !strings.HasPrefix(h.FusionKey, "relation:") {
			t.Fatalf("expected distinct relation FusionKey, got %+v", h)
		}
		if h.ChunkID == "" {
			t.Fatalf("expected real backing ChunkID to be preserved, got %+v", h)
		}
	}

	// Fuse with vector hits referencing the same backing chunk c1: full chunk text must survive!
	fused := retrieval.RRFusion{}.Fuse(map[string][]retrieval.Hit{
		retrieval.ChannelRelation: hits,
		retrieval.ChannelVector: {
			{ChunkID: "c1", DocumentID: "d1", KnowledgeBaseID: "kb1", Content: "Full detailed chunk c1 text", Rank: 1, Score: 0.95},
		},
	}, retrieval.Params{RRFK: 60})

	foundChunk := false
	foundRelation := false
	for _, c := range fused {
		if c.ChunkID == "c1" && c.FusionKey == "" && c.Content == "Full detailed chunk c1 text" {
			foundChunk = true
		}
		if strings.HasPrefix(c.FusionKey, "relation:") && strings.HasPrefix(c.Content, "[Relation]") {
			foundRelation = true
		}
	}
	if !foundChunk || !foundRelation {
		t.Fatalf("RRF fusion dropped chunk or relation content: foundChunk=%v foundRelation=%v fused=%+v", foundChunk, foundRelation, fused)
	}
}

type memProjectionCache struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (c *memProjectionCache) keyStr(k projectioncache.Key) string {
	return fmt.Sprintf("%s|%s|%s|%s|%s|%s", k.TenantID, k.KnowledgeBaseID, k.ProjectionType, k.Artifact, k.PackageID, k.InputHash)
}

func (c *memProjectionCache) Get(_ context.Context, key projectioncache.Key) ([]byte, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.data[c.keyStr(key)]
	return v, ok, nil
}

func (c *memProjectionCache) Put(_ context.Context, key projectioncache.Key, payload []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data == nil {
		c.data = map[string][]byte{}
	}
	c.data[c.keyStr(key)] = append([]byte(nil), payload...)
	return nil
}

func (c *memProjectionCache) DeleteScope(context.Context, string, string, string) error {
	return nil
}

type countingRelationChatter struct {
	calls int
}

func (c *countingRelationChatter) Name() string { return "counting-rel-model" }

func (c *countingRelationChatter) Complete(_ context.Context, _ model.ChatRequest) (model.ChatResponse, error) {
	c.calls++
	return model.ChatResponse{Text: `{"entities":[],"relations":[]}`, Model: c.Name()}, nil
}

func TestRelationUnitExtractionReusesCacheAcrossRuns(t *testing.T) {
	promptReg, err := prompts.Load("../../config/prompt_templates")
	if err != nil {
		t.Fatalf("load prompts: %v", err)
	}
	chatter := &countingRelationChatter{}
	extractor, err := relation.NewExtractor(chatter, promptReg)
	if err != nil {
		t.Fatalf("new extractor: %v", err)
	}
	cache := &memProjectionCache{}

	pkg := evidence.Package{
		ID:          "pkg-stable",
		Envelope:    evidence.Envelope{TenantID: "t1", KnowledgeBaseID: "kb1", DocumentID: "d1", DocumentVersionID: "dv1"},
		ContentHash: "h1",
		ACLVersion:  1,
		Status:      "EVIDENCE_READY",
		Chunks: []evidence.Chunk{
			{ID: "c1", ParentID: "p1", Ordinal: 1, Content: "[[Alpha|uses|Beta]]", ContentHash: "ch1"},
		},
	}
	service := NewService(Options{
		Evidence:  &countingEvidenceReader{packages: []evidence.Package{pkg}},
		Extractor: extractor,
		Cache:     cache,
	})
	chunkIDsJSON, _ := json.Marshal([]string{"c1"})

	run1 := &models.ProjectionRun{ID: "run-1-11111", TenantID: "t1", KnowledgeBaseID: "kb1", ProjectionType: ProjectionTypeRelation}
	unit1 := models.ProjectionUnit{ID: "run-1-11111:EXTRACT:pkg-stable:0", ProjectionRunID: run1.ID, PackageID: "pkg-stable", BatchIndex: 0, ChunkIDs: string(chunkIDsJSON)}
	if _, err := service.extractUnitPayload(context.Background(), run1, unit1); err != nil {
		t.Fatalf("run 1 extract: %v", err)
	}
	if chatter.calls != 1 {
		t.Fatalf("expected 1 model call on cold cache, got %d", chatter.calls)
	}

	// Second run with a brand-new run.ID / unit.ID for the same (kb, pkg, batchIndex)
	// must hit the cache and make 0 additional LLM calls!
	run2 := &models.ProjectionRun{ID: "run-2-99999", TenantID: "t1", KnowledgeBaseID: "kb1", ProjectionType: ProjectionTypeRelation}
	unit2 := models.ProjectionUnit{ID: "run-2-99999:EXTRACT:pkg-stable:0", ProjectionRunID: run2.ID, PackageID: "pkg-stable", BatchIndex: 0, ChunkIDs: string(chunkIDsJSON)}
	if _, err := service.extractUnitPayload(context.Background(), run2, unit2); err != nil {
		t.Fatalf("run 2 extract: %v", err)
	}
	if chatter.calls != 1 {
		t.Fatalf("cross-run cache miss: expected 1 total model call, got %d", chatter.calls)
	}
}

func TestBatchSchedulerFixesMaxWaitStarvationDisabledKBsAndNilGenerator(t *testing.T) {
	ctx := context.Background()

	t.Run("BatchMaxWait forces progress under continuous writes", func(t *testing.T) {
		service, db := newTriggerFixture(t)
		service.batchQuiet = 2 * time.Minute
		service.batchMaxWait = 5 * time.Minute

		if _, err := service.RecordChange(ctx, ChangeInput{
			TenantID: "t1", KnowledgeBaseID: "kb1", Kind: ChangeAdd,
			EvidencePackageID: "pkg-1", IdempotencyKey: "package:pkg-1",
		}); err != nil {
			t.Fatalf("record first change: %v", err)
		}
		// Age the first pending change beyond batchMaxWait while keeping LastChangeAt fresh (within quiet window).
		oldTime := time.Now().UTC().Add(-10 * time.Minute)
		if err := db.Model(&models.ProjectionChange{}).Where("knowledge_base_id = ?", "kb1").Update("created_at", oldTime).Error; err != nil {
			t.Fatalf("age first change: %v", err)
		}
		if _, err := service.RecordChange(ctx, ChangeInput{
			TenantID: "t1", KnowledgeBaseID: "kb1", Kind: ChangeAdd,
			EvidencePackageID: "pkg-2", IdempotencyKey: "package:pkg-2",
		}); err != nil {
			t.Fatalf("record recent change: %v", err)
		}
		started, err := service.SchedulePendingChanges(ctx, 10)
		if err != nil {
			t.Fatalf("SchedulePendingChanges: %v", err)
		}
		if started != 2 {
			t.Fatalf("BatchMaxWait starvation: scheduled %d runs, want 2", started)
		}
	})

	t.Run("Disabled projections do not occupy scheduler limit", func(t *testing.T) {
		service, db := newTriggerFixture(t)
		now := time.Now().UTC()
		past := now.Add(-10 * time.Minute)

		// Seed 8 KBs with GraphEnabled=false whose wiki is already caught up
		// (target_epoch=1, wiki_applied_epoch=1, relation_applied_epoch=0).
		for i := 0; i < 8; i++ {
			kbID := fmt.Sprintf("kb-nograph-%d", i)
			_ = db.Create(&models.KnowledgeBase{
				ID: kbID, TenantID: "t1", OwnerID: "u1", Name: kbID, ACLVersion: 1,
				IndexingStrategy: `{"wiki_enabled":true,"graph_enabled":false,"required_capabilities":["evidence"]}`,
				CreatedAt:        past, UpdatedAt: past,
			}).Error
			_ = db.Create(&models.KnowledgeProjectionState{
				TenantID: "t1", KnowledgeBaseID: kbID, TargetEpoch: 1, WikiAppliedEpoch: 1, RelationAppliedEpoch: 0,
				LastChangeAt: &past, UpdatedAt: past.Add(time.Duration(i) * time.Second),
			}).Error
		}
		// Seed kb1 (newer UpdatedAt, so it sits behind the 8 disabled-graph KBs in ORDER BY updated_at).
		if err := db.Create(&models.KnowledgeProjectionState{
			TenantID: "t1", KnowledgeBaseID: "kb1", TargetEpoch: 1, WikiAppliedEpoch: 0, RelationAppliedEpoch: 0,
			LastChangeAt: &past, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed kb1 state: %v", err)
		}

		// With limit=3 (< 8 disabled KBs), kb1 must STILL be scheduled!
		started, err := service.SchedulePendingChanges(ctx, 3)
		if err != nil {
			t.Fatalf("SchedulePendingChanges: %v", err)
		}
		if started != 2 {
			t.Fatalf("disabled-graph KBs starved enabled kb1: started=%d, want 2", started)
		}
	})

	t.Run("Nil generator does not panic when WikiEnabled is true", func(t *testing.T) {
		service, db := newTriggerFixture(t)
		service.generator = nil
		past := time.Now().UTC().Add(-10 * time.Minute)
		_ = db.Create(&models.KnowledgeProjectionState{
			TenantID: "t1", KnowledgeBaseID: "kb1", TargetEpoch: 1, WikiAppliedEpoch: 0, RelationAppliedEpoch: 0,
			LastChangeAt: &past, UpdatedAt: past,
		}).Error
		started, err := service.SchedulePendingChanges(ctx, 10)
		if err != nil {
			t.Fatalf("SchedulePendingChanges with nil generator: %v", err)
		}
		if started != 1 {
			t.Fatalf("expected only relation projection to start with nil generator, got %d", started)
		}
		// When both generator and relation are nil, scheduler returns early cleanly.
		service.relation = nil
		startedNone, err := service.SchedulePendingChanges(ctx, 10)
		if err != nil || startedNone != 0 {
			t.Fatalf("both nil projections: started=%d err=%v, want 0, nil", startedNone, err)
		}
	})

	t.Run("Keyset pagination never skips KBs across pages when updated_at mutates", func(t *testing.T) {
		service, db := newTriggerFixture(t)
		service.relation = nil // wiki only for fast deterministic count
		past := time.Now().UTC().Add(-10 * time.Minute)
		const totalKBs = 55 // exceeds internal batchSize=50, exercising page 2 cursor!
		for i := 0; i < totalKBs; i++ {
			kbID := fmt.Sprintf("kb-page-%03d", i)
			if err := db.Create(&models.KnowledgeBase{
				ID: kbID, TenantID: "t1", OwnerID: "u1", Name: kbID, ACLVersion: 1,
				IndexingStrategy: `{"wiki_enabled":true,"graph_enabled":false,"required_capabilities":["evidence"]}`,
				CreatedAt:        past, UpdatedAt: past,
			}).Error; err != nil {
				t.Fatalf("seed kb %s: %v", kbID, err)
			}
			if err := db.Create(&models.KnowledgeProjectionState{
				TenantID: "t1", KnowledgeBaseID: kbID, TargetEpoch: 1, WikiAppliedEpoch: 0, RelationAppliedEpoch: 0,
				LastChangeAt: &past, UpdatedAt: past.Add(time.Duration(i) * time.Second),
			}).Error; err != nil {
				t.Fatalf("seed state %s: %v", kbID, err)
			}
		}
		// Limit 60 (>50) spans 2 pages: page 0 schedules 50 KBs (updating each row's
		// updated_at to NOW()), and page 1 must still visit the remaining 5 KBs!
		started, err := service.SchedulePendingChanges(ctx, 60)
		if err != nil {
			t.Fatalf("SchedulePendingChanges multi-page: %v", err)
		}
		if started != totalKBs {
			t.Fatalf("keyset pagination skipped KBs across pages: started=%d, want %d", started, totalKBs)
		}
	})
}

func TestEnsureProjectionStateRecomputesHashWhenEvidenceChanges(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&models.KnowledgeProjectionState{}, &models.EvidencePackage{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	reader := &countingEvidenceReader{
		packages: []evidence.Package{{ID: "pkg-1", ContentHash: "hash-v1"}},
	}
	promptReg, err := prompts.Load("../../config/prompt_templates")
	if err != nil {
		t.Fatalf("load prompts: %v", err)
	}
	relExtractor, err := relation.NewExtractor(&countingRelationChatter{}, promptReg)
	if err != nil {
		t.Fatalf("new relation extractor: %v", err)
	}
	service := NewService(Options{DB: db, Evidence: reader, Generator: testGenerator(t, "local-extractive"), Extractor: relExtractor})
	kb := models.KnowledgeBase{
		ID: "kb-1", TenantID: "tenant-1", ACLVersion: 1,
		IndexingStrategy: `{"wiki_enabled":true,"graph_enabled":false,"required_capabilities":["evidence"]}`,
	}
	strategy, err := retrieval.ParseIndexingStrategy(kb.IndexingStrategy)
	if err != nil {
		t.Fatalf("parse strategy: %v", err)
	}

	first, err := service.ensureProjectionState(context.Background(), kb, strategy)
	if err != nil {
		t.Fatalf("first ensureProjectionState: %v", err)
	}

	// Simulate an EvidencePackage updated AFTER state.UpdatedAt without ACL/prompt/model change.
	future := first.UpdatedAt.Add(5 * time.Second)
	if err := db.Create(&models.EvidencePackage{
		ID: "pkg-2", TenantID: "tenant-1", KnowledgeBaseID: "kb-1", DocumentVersionID: "dv-2",
		ContentHash: "hash-v2", ACLVersion: 1, Status: status.EvidenceReady, PackageJSON: "{}",
		CreatedAt: future, UpdatedAt: future,
	}).Error; err != nil {
		t.Fatalf("seed newer evidence package: %v", err)
	}
	reader.packages = []evidence.Package{
		{ID: "pkg-1", ContentHash: "hash-v1"},
		{ID: "pkg-2", ContentHash: "hash-v2"},
	}

	refreshed, err := service.ensureProjectionState(context.Background(), kb, strategy)
	if err != nil {
		t.Fatalf("refreshed ensureProjectionState: %v", err)
	}
	if refreshed.WikiExpectedHash == first.WikiExpectedHash {
		t.Fatalf("ensureProjectionState kept stale WikiExpectedHash %q after evidence changed", refreshed.WikiExpectedHash)
	}

	// Partial-state refresh: enable GraphEnabled (so RelationExpectedHash == "" makes
	// projectionStateCurrent return false) while evidence ALSO changes. Both
	// WikiExpectedHash AND RelationExpectedHash must be recomputed from current packages!
	reader.packages = []evidence.Package{
		{ID: "pkg-1", ContentHash: "hash-v1"},
		{ID: "pkg-2", ContentHash: "hash-v2"},
		{ID: "pkg-3", ContentHash: "hash-v3"},
	}
	bothStrategy := retrieval.IndexingStrategy{WikiEnabled: true, GraphEnabled: true}
	bothState, err := service.ensureProjectionState(context.Background(), kb, bothStrategy)
	if err != nil {
		t.Fatalf("partial-state ensureProjectionState: %v", err)
	}
	if bothState.WikiExpectedHash == refreshed.WikiExpectedHash {
		t.Fatalf("partial-state refresh left stale WikiExpectedHash %q when GraphEnabled was enabled", bothState.WikiExpectedHash)
	}
	if bothState.RelationExpectedHash == "" {
		t.Fatal("partial-state refresh failed to compute RelationExpectedHash")
	}
}
