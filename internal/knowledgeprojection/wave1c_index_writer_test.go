package knowledgeprojection

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/status"
)

type spyKnowledgeIndexWriter struct {
	upserted []KnowledgeIndexEntry
	deleted  map[string][]string
}

func (w *spyKnowledgeIndexWriter) IndexKnowledgeRecords(_ context.Context, records []KnowledgeIndexEntry) error {
	w.upserted = append(w.upserted, records...)
	return nil
}

func (w *spyKnowledgeIndexWriter) DeleteKnowledgeRecords(_ context.Context, tenantID string, pageIDs []string) error {
	if w.deleted == nil {
		w.deleted = make(map[string][]string)
	}
	w.deleted[tenantID] = append(w.deleted[tenantID], pageIDs...)
	return nil
}

func TestKnowledgeIndexWriterHookReceivesActivationAndInvalidation(t *testing.T) {
	service, db := newWikiSecurityFixture(t)
	if err := db.AutoMigrate(
		&models.WikiGeneration{}, &models.WikiGenerationPage{},
		&models.KnowledgeProjectionState{}, &models.ProjectionChange{},
	); err != nil {
		t.Fatalf("migrate generation tables: %v", err)
	}
	writer := &spyKnowledgeIndexWriter{}
	service.SetKnowledgeIndexWriter(writer)

	now := time.Now().UTC()
	ctx := context.Background()
	gen := models.WikiGeneration{
		ID: "gen-hook-1", TenantID: "t1", KnowledgeBaseID: "kb1",
		GenerationNo: 1, Status: status.GenerationReady, ProjectionRunID: "run-hook-1",
		TargetEpoch: 1, SourceHash: "h1", CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&gen).Error; err != nil {
		t.Fatalf("seed generation: %v", err)
	}
	if err := db.Create(&models.KnowledgeProjectionState{
		TenantID: "t1", KnowledgeBaseID: "kb1", TargetEpoch: 1, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed state: %v", err)
	}
	page := models.WikiPage{
		ID: "wp-hook-1", TenantID: "t1", KnowledgeBaseID: "kb1",
		PageType: "document", Slug: "doc-hook", Title: "Hook Page",
		Status: PageDraft, ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}
	ver := models.WikiPageVersion{
		ID: "wpv-hook-1", WikiPageID: page.ID, TenantID: "t1", KnowledgeBaseID: "kb1",
		Version: 1, Content: "indexed body", Blocks: "[]", SourceHash: "h1",
		ReviewStatus: ReviewApproved, ACLVersion: 1, CreatedAt: now,
	}
	rec := models.KnowledgeIndexRecord{
		ID: "kir-hook-1", TenantID: "t1", KnowledgeBaseID: "kb1",
		WikiPageID: page.ID, WikiPageVersionID: ver.ID, Title: page.Title, Content: ver.Content,
		ContentHash: "ch1", Embedding: "[0.1,0.2]", EmbeddingModel: "m", EmbeddingDimension: 2,
		ACLVersion: 1, Status: IndexActive, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&page).Error; err != nil {
		t.Fatalf("seed page: %v", err)
	}
	if err := db.Create(&ver).Error; err != nil {
		t.Fatalf("seed version: %v", err)
	}
	if err := service.commitGenerationActivation(ctx, "t1", "kb1", gen, models.KnowledgeProjectionState{TargetEpoch: 1}, []wikiActivationPage{
		{page: page, version: ver, record: rec},
	}, now); err != nil {
		t.Fatalf("commitGenerationActivation: %v", err)
	}
	if len(writer.upserted) != 1 || writer.upserted[0].PageID != "wp-hook-1" || writer.upserted[0].VersionID != "wpv-hook-1" {
		t.Fatalf("expected IndexKnowledgeRecords hook call on activation, got %+v", writer.upserted)
	}

	service.invalidatePage(ctx, "t1", "wp-hook-1")
	if got := writer.deleted["t1"]; len(got) != 1 || got[0] != "wp-hook-1" {
		t.Fatalf("expected DeleteKnowledgeRecords hook call on invalidatePage, got %+v", writer.deleted)
	}
}

func TestInvalidateKnowledgeBaseDeletesStalePagesFromExternalIndexWriter(t *testing.T) {
	service, db := newWikiSecurityFixture(t)
	if err := db.AutoMigrate(
		&models.KnowledgeProjectionState{}, &models.ProjectionChange{}, &models.ProjectionRun{},
	); err != nil {
		t.Fatalf("migrate tables: %v", err)
	}
	writer := &spyKnowledgeIndexWriter{}
	service.SetKnowledgeIndexWriter(writer)

	now := time.Now().UTC()
	ctx := context.Background()
	if err := db.Create(&models.KnowledgeProjectionState{
		TenantID: "t1", KnowledgeBaseID: "kb1", TargetEpoch: 1, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed state: %v", err)
	}
	for _, rec := range []models.KnowledgeIndexRecord{
		{
			ID: "kir-kb-1", TenantID: "t1", KnowledgeBaseID: "kb1",
			WikiPageID: "wp-kb-1", WikiPageVersionID: "wpv-1", Title: "Page 1", Content: "body 1",
			ContentHash: "h1", Embedding: "[0.1,0.2]", EmbeddingModel: "m", EmbeddingDimension: 2,
			ACLVersion: 1, Status: IndexActive, CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "kir-kb-2", TenantID: "t1", KnowledgeBaseID: "kb1",
			WikiPageID: "wp-kb-1", WikiPageVersionID: "wpv-1b", Title: "Page 1 dup", Content: "body 1b",
			ContentHash: "h1b", Embedding: "[0.1,0.2]", EmbeddingModel: "m", EmbeddingDimension: 2,
			ACLVersion: 1, Status: IndexActive, CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "kir-kb-3", TenantID: "t1", KnowledgeBaseID: "kb1",
			WikiPageID: "wp-kb-2", WikiPageVersionID: "wpv-2", Title: "Page 2", Content: "body 2",
			ContentHash: "h2", Embedding: "[0.1,0.2]", EmbeddingModel: "m", EmbeddingDimension: 2,
			ACLVersion: 1, Status: IndexActive, CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "kir-other-kb", TenantID: "t1", KnowledgeBaseID: "kb-other",
			WikiPageID: "wp-other", WikiPageVersionID: "wpv-other", Title: "Other KB", Content: "other",
			ContentHash: "ho", Embedding: "[0.1,0.2]", EmbeddingModel: "m", EmbeddingDimension: 2,
			ACLVersion: 1, Status: IndexActive, CreatedAt: now, UpdatedAt: now,
		},
	} {
		if err := db.Create(&rec).Error; err != nil {
			t.Fatalf("seed knowledge_index_record %s: %v", rec.ID, err)
		}
	}

	if err := service.InvalidateKnowledgeBase(ctx, "t1", "kb1", "acl_changed"); err != nil {
		t.Fatalf("InvalidateKnowledgeBase: %v", err)
	}
	got := append([]string(nil), writer.deleted["t1"]...)
	sort.Strings(got)
	if len(got) != 2 || got[0] != "wp-kb-1" || got[1] != "wp-kb-2" {
		t.Fatalf("expected distinct deleted page IDs [wp-kb-1 wp-kb-2], got %+v", got)
	}
	var remaining int64
	if err := db.Model(&models.KnowledgeIndexRecord{}).Where("tenant_id = ? AND knowledge_base_id = ?", "t1", "kb1").Count(&remaining).Error; err != nil {
		t.Fatalf("count remaining records: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("expected 0 remaining knowledge_index_records for kb1, got %d", remaining)
	}
}
