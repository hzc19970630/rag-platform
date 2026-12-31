package ingestion

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/projectionintent"
	"gorm.io/gorm"
)

type stubLegalHoldGuard struct {
	heldDocs      map[string]LegalHoldMatch
	batchErr      error
	retentionDays int
	expiryAction  string
	autoRules     []AutoExpireRule
	blockedAudits []string
}

func (g *stubLegalHoldGuard) CheckDocumentHold(_ context.Context, _, _, documentID string, _ []string) (*LegalHoldMatch, error) {
	if match, ok := g.heldDocs[documentID]; ok {
		cp := match
		return &cp, nil
	}
	return nil, nil
}

func (g *stubLegalHoldGuard) BatchHeldDocumentIDs(_ context.Context, _ string, docs []models.Document) (map[string]LegalHoldMatch, error) {
	if g.batchErr != nil {
		return nil, g.batchErr
	}
	out := map[string]LegalHoldMatch{}
	for _, d := range docs {
		if match, ok := g.heldDocs[d.ID]; ok {
			out[d.ID] = match
		}
	}
	return out, nil
}

func (g *stubLegalHoldGuard) RecordBlockedDeletion(_ context.Context, _, _, action, _, resourceID, _, _, _ string, _ LegalHoldMatch, source string) {
	g.blockedAudits = append(g.blockedAudits, action+":"+resourceID+":"+source)
}

func (g *stubLegalHoldGuard) RecordBlockedDeletions(_ context.Context, _ string, entries []BlockedDeletionRecord) {
	for _, entry := range entries {
		g.blockedAudits = append(g.blockedAudits, entry.Action+":"+entry.ResourceID+":"+entry.Source)
	}
}

func (g *stubLegalHoldGuard) ResolveRetention(_ context.Context, _, _ string) (int, string, error) {
	return g.retentionDays, g.expiryAction, nil
}

func (g *stubLegalHoldGuard) ListAutoExpirePolicies(_ context.Context) ([]AutoExpireRule, error) {
	return g.autoRules, nil
}

func TestLegalHoldBlocksDeleteFolderPurgeAndWorkerRetention(t *testing.T) {
	service, db, objects := newReparseFixture(t)
	ctx := context.Background()
	principal := ownerPrincipal()

	guard := &stubLegalHoldGuard{
		heldDocs: map[string]LegalHoldMatch{
			"doc-a": {HoldID: "lh-1", CaseNumber: "CASE-1", ScopeType: "document", CreatedBy: "user-a"},
		},
		retentionDays: 7,
		expiryAction:  "delete",
	}
	service.SetLegalHoldGuard(guard)

	// 1. API Delete blocked with ErrLegalHoldActive + audit.
	if err := service.Delete(ctx, principal, "doc-a"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("Delete under hold = %v, want ErrLegalHoldActive", err)
	}
	if err := service.TombstoneExternal(ctx, "tenant-a", "doc-a", "user-a"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("TombstoneExternal under hold = %v, want ErrLegalHoldActive", err)
	}

	// 2. Recursive DeleteFolder containing a held document is blocked atomically.
	folder, err := service.CreateFolder(ctx, principal, "kb-a", "Protected", "")
	if err != nil {
		t.Fatalf("CreateFolder: %v", err)
	}
	if err := db.Model(&models.Document{}).Where("id = ?", "doc-a").Update("folder_id", folder.ID).Error; err != nil {
		t.Fatalf("assign folder: %v", err)
	}
	if err := service.DeleteFolder(ctx, principal, folder.ID, true); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("DeleteFolder(recursive) under hold = %v, want ErrLegalHoldActive", err)
	}

	// 3. Soft-deleted expired doc under hold cannot be Purged via API or PurgeExpired,
	//    while an unheld expired doc in the same batch IS purged.
	past := time.Now().Add(-2 * time.Hour)
	if err := db.Model(&models.Document{}).Where("id = ?", "doc-a").Updates(map[string]any{
		"deleted_at": &past, "purge_after": &past, "folder_id": nil,
	}).Error; err != nil {
		t.Fatalf("mark doc-a expired: %v", err)
	}
	if err := service.Purge(ctx, principal, "doc-a"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("Purge under hold = %v, want ErrLegalHoldActive", err)
	}

	unheld, err := service.Upload(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a", Filename: "unheld.txt", MimeType: "text/plain", Content: []byte("unheld body"),
	})
	if err != nil {
		t.Fatalf("upload unheld: %v", err)
	}
	if err := service.Delete(ctx, principal, unheld.Document.ID); err != nil {
		t.Fatalf("delete unheld: %v", err)
	}
	if err := db.Model(&models.Document{}).Where("id = ?", unheld.Document.ID).Update("purge_after", &past).Error; err != nil {
		t.Fatalf("expire unheld: %v", err)
	}

	purged, err := service.PurgeExpired(ctx, 10)
	if err != nil || purged != 1 {
		t.Fatalf("PurgeExpired = %d, err=%v (want 1 unheld purged, held skipped)", purged, err)
	}
	// doc-a and its S3 object must still exist.
	var heldDoc models.Document
	if err := db.First(&heldDoc, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("held doc-a was unexpectedly purged: %v", err)
	}
	// Release hold -> now PurgeExpired finishes purging doc-a under keep_metadata_only policy!
	delete(guard.heldDocs, "doc-a")
	guard.expiryAction = "keep_metadata_only"
	purged, err = service.PurgeExpired(ctx, 10)
	if err != nil || purged != 1 {
		t.Fatalf("post-release PurgeExpired = %d, err=%v", purged, err)
	}
	var kept models.Document
	if err := db.First(&kept, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("metadata-only doc-a should preserve metadata row: %v", err)
	}
	if !kept.MetadataOnly || kept.PurgedContentAt == nil || kept.PurgeAfter != nil {
		t.Fatalf("unexpected metadata-only state: %+v", kept)
	}
	if _, err := service.Restore(ctx, principal, "doc-a"); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("Restore metadata-only doc = %v, want ErrConflict", err)
	}
	// Source object removed under keep_metadata_only.
	if _, ok := objects.data["tenant-a/kb-a/doc-a/v1.txt"]; ok {
		t.Fatalf("expected source object deleted under keep_metadata_only")
	}

	// 4. Tenant-wide auto-expire rule excludes KBs with explicit overrides.
	oldDoc, err := service.Upload(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a", Filename: "aged.txt", MimeType: "text/plain", Content: []byte("old content"),
	})
	if err != nil {
		t.Fatalf("upload aged: %v", err)
	}
	veryOld := time.Now().Add(-100 * 24 * time.Hour)
	if err := db.Model(&models.Document{}).Where("id = ?", oldDoc.Document.ID).Update("created_at", veryOld).Error; err != nil {
		t.Fatalf("backdate aged doc: %v", err)
	}
	guard.autoRules = []AutoExpireRule{{
		TenantID:                 "tenant-a",
		KnowledgeBaseID:          "",
		AutoExpireDays:           30,
		ExpiryAction:             "delete",
		ExcludedKnowledgeBaseIDs: []string{"kb-a"},
	}}
	purged, err = service.PurgeExpired(ctx, 10)
	if err != nil || purged != 0 {
		t.Fatalf("excluded KB auto-expire PurgeExpired = %d, err=%v (want 0)", purged, err)
	}
	guard.autoRules = []AutoExpireRule{{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", AutoExpireDays: 30, ExpiryAction: "delete"}}
	purged, err = service.PurgeExpired(ctx, 10)
	if err != nil || purged != 1 {
		t.Fatalf("auto-expire PurgeExpired = %d, err=%v", purged, err)
	}
	// 5. Keyset pagination skips a full batch of held expired docs and purges newer unheld doc.
	guard.autoRules = nil
	heldDoc1, err := service.Upload(ctx, principal, UploadInput{KnowledgeBaseID: "kb-a", Filename: "h1.txt", MimeType: "text/plain", Content: []byte("h1")})
	if err != nil {
		t.Fatalf("upload h1: %v", err)
	}
	unheldDoc2, err := service.Upload(ctx, principal, UploadInput{KnowledgeBaseID: "kb-a", Filename: "u2.txt", MimeType: "text/plain", Content: []byte("u2")})
	if err != nil {
		t.Fatalf("upload u2: %v", err)
	}
	guard.heldDocs[heldDoc1.Document.ID] = LegalHoldMatch{HoldID: "lh-batch", CaseNumber: "CASE-B", ScopeType: "document", CreatedBy: "user-a"}
	older := time.Now().Add(-3 * time.Hour)
	newer := time.Now().Add(-1 * time.Hour)
	_ = db.Model(&models.Document{}).Where("id = ?", heldDoc1.Document.ID).Updates(map[string]any{"deleted_at": &older, "purge_after": &older}).Error
	_ = db.Model(&models.Document{}).Where("id = ?", unheldDoc2.Document.ID).Updates(map[string]any{"deleted_at": &newer, "purge_after": &newer}).Error
	guard.expiryAction = "delete"
	purged, err = service.PurgeExpired(ctx, 1)
	if err != nil || purged != 1 {
		t.Fatalf("keyset PurgeExpired(limit=1) = %d, err=%v (want 1 unheld purged across round 2)", purged, err)
	}
	if len(guard.blockedAudits) < 5 {
		t.Fatalf("expected blocked deletion audits recorded, got %v", guard.blockedAudits)
	}
}

// Regression tests for R4:
//  1. purgeDocument and purgeDocumentContentKeepMetadata commit DB BEFORE
//     deleting S3 objects, so a DB rollback never causes permanent object loss.
//  2. purgeDocument fails closed when loading the document fails, and
//     PurgeExpired fails closed when BatchHeldDocumentIDs errors.
//  3. purgeDocumentContentKeepMetadata removes TableAsset rows alongside S3
//     Parquet files so no orphan TableAsset points to deleted objects.
//  4. BatchDocuments(BatchDelete) returns legal_hold_active instead of internal_error.
func TestPurgeSafetyDBBeforeS3FailClosedAndTableAssetCleanup(t *testing.T) {
	service, db, objects := newReparseFixture(t)
	service.SetTablehousePrefix("tablehouse")
	ctx := context.Background()
	principal := ownerPrincipal()

	// Seed a normalized object, tablehouse parquet object, and TableAsset for doc-a.
	objects.data["norm-a"] = []byte(`{"blocks":[]}`)
	parquetKey := "tablehouse/tenant=tenant-a/kb=kb-a/doc=doc-a/sheet1.parquet"
	objects.data[parquetKey] = []byte("parquet-bytes")
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").
		Update("normalized_key", "norm-a").Error; err != nil {
		t.Fatalf("set normalized key: %v", err)
	}
	now := time.Now().UTC()
	if err := db.Create(&models.TableAsset{
		ID: "ta-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-a", DocumentVersionID: "ver-1",
		Sheet: "Sheet1", Header: `["a"]`, StorageURI: parquetKey, StorageFormat: "parquet",
		MaterializeStatus: MaterializeStatusReady, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed table asset: %v", err)
	}

	// 1. BatchDocuments(BatchDelete) under legal hold returns explicit legal_hold_active code.
	guard := &stubLegalHoldGuard{
		heldDocs: map[string]LegalHoldMatch{
			"doc-a": {HoldID: "lh-batch-1", CaseNumber: "CASE-9", ScopeType: "document", CreatedBy: "user-a"},
		},
		retentionDays: 7,
		expiryAction:  "keep_metadata_only",
	}
	service.SetLegalHoldGuard(guard)
	batchRes, err := service.BatchDocuments(ctx, principal, "kb-a", BatchInput{
		Action: BatchDelete, DocumentIDs: []string{"doc-a"},
	})
	if err != nil {
		t.Fatalf("BatchDocuments(delete): %v", err)
	}
	if len(batchRes) != 1 || batchRes[0].OK || batchRes[0].ErrorCode != apperror.CodeLegalHoldActive {
		t.Fatalf("BatchDocuments(delete held) = %+v, want errorCode=%s", batchRes, apperror.CodeLegalHoldActive)
	}

	// 2. PurgeExpired fails CLOSED when BatchHeldDocumentIDs returns an error.
	delete(guard.heldDocs, "doc-a")
	past := now.Add(-time.Hour)
	if err := db.Model(&models.Document{}).Where("id = ?", "doc-a").Updates(map[string]any{
		"deleted_at": &past, "purge_after": &past,
	}).Error; err != nil {
		t.Fatalf("expire doc-a: %v", err)
	}
	guard.batchErr = errors.New("legal hold service unavailable")
	if purged, err := service.PurgeExpired(ctx, 10); err == nil || purged != 0 {
		t.Fatalf("PurgeExpired with BatchHeldDocumentIDs error = (%d, %v), want fail-closed error", purged, err)
	}
	guard.batchErr = nil

	// 3. purgeDocument fails CLOSED when document row cannot be loaded (missing doc),
	//    without deleting any objects.
	if err := service.purgeDocument(ctx, "tenant-a", "doc-missing"); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("purgeDocument(missing) = %v, want ErrNotFound", err)
	}

	// 4. DB rollback during purgeDocument MUST preserve all S3 objects!
	const cbDeleteFail = "test:fail_doc_delete"
	if err := db.Callback().Delete().Before("gorm:delete").Register(cbDeleteFail, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "documents" {
			_ = tx.AddError(errors.New("simulated db delete rollback"))
		}
	}); err != nil {
		t.Fatalf("register delete callback: %v", err)
	}
	if err := service.purgeDocument(ctx, "tenant-a", "doc-a"); err == nil {
		t.Fatal("expected purgeDocument to fail on simulated DB rollback")
	}
	_ = db.Callback().Delete().Remove(cbDeleteFail)
	for _, key := range []string{"source-key", "norm-a", parquetKey} {
		if _, exists := objects.data[key]; !exists {
			t.Fatalf("purgeDocument deleted S3 object %q BEFORE DB commit/rollback!", key)
		}
	}

	// 5. DB rollback during purgeDocumentContentKeepMetadata MUST preserve all S3 objects!
	var doc models.Document
	if err := db.First(&doc, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("reload doc-a: %v", err)
	}
	const cbUpdateFail = "test:fail_doc_update"
	if err := db.Callback().Update().Before("gorm:update").Register(cbUpdateFail, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "documents" {
			_ = tx.AddError(errors.New("simulated db update rollback"))
		}
	}); err != nil {
		t.Fatalf("register update callback: %v", err)
	}
	if err := service.purgeDocumentContentKeepMetadata(ctx, doc); err == nil {
		t.Fatal("expected purgeDocumentContentKeepMetadata to fail on simulated DB rollback")
	}
	_ = db.Callback().Update().Remove(cbUpdateFail)
	for _, key := range []string{"source-key", "norm-a", parquetKey} {
		if _, exists := objects.data[key]; !exists {
			t.Fatalf("purgeDocumentContentKeepMetadata deleted S3 object %q BEFORE DB commit!", key)
		}
	}

	// 6. Successful purgeDocumentContentKeepMetadata deletes TableAsset rows AND S3 objects.
	if err := service.purgeDocumentContentKeepMetadata(ctx, doc); err != nil {
		t.Fatalf("purgeDocumentContentKeepMetadata: %v", err)
	}
	var assetCount int64
	if err := db.Model(&models.TableAsset{}).Where("document_id = ?", "doc-a").Count(&assetCount).Error; err != nil {
		t.Fatalf("count table_assets: %v", err)
	}
	if assetCount != 0 {
		t.Fatalf("orphan TableAsset rows survived metadata-only purge: count=%d", assetCount)
	}
	for _, key := range []string{"source-key", "norm-a", parquetKey} {
		if _, exists := objects.data[key]; exists {
			t.Fatalf("expected S3 object %q to be deleted after metadata-only purge commit", key)
		}
	}
}

type spyProjectionInvalidator struct {
	invalidatedDocs []string
}

func (s *spyProjectionInvalidator) InvalidateDocument(_ context.Context, _, _, documentID, _, _ string) error {
	s.invalidatedDocs = append(s.invalidatedDocs, documentID)
	return nil
}

func (s *spyProjectionInvalidator) MarkDocumentStale(context.Context, string, string, string, string, string) error {
	return nil
}

func TestServiceGetToleratesPurgedPipelineHistory(t *testing.T) {
	service, db, _ := newReparseFixture(t)
	ctx := context.Background()
	principal := ownerPrincipal()

	uploaded, err := service.Upload(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a", Filename: "hist.txt", MimeType: "text/plain", Content: []byte("history body"),
	})
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	old := time.Now().Add(-120 * 24 * time.Hour)
	if err := db.Model(&models.PipelineRun{}).Where("id = ?", uploaded.Pipeline.ID).
		Updates(map[string]any{"status": StatusEvidenceReady, "updated_at": old}).Error; err != nil {
		t.Fatalf("age pipeline: %v", err)
	}
	if _, err := service.PurgeTaskHistory(ctx, time.Now().Add(-30*24*time.Hour), 10); err != nil {
		t.Fatalf("PurgeTaskHistory: %v", err)
	}
	view, err := service.Get(ctx, principal, uploaded.Document.ID)
	if err != nil {
		t.Fatalf("Get after PurgeTaskHistory must succeed, got %v", err)
	}
	if view.Document.ID != uploaded.Document.ID || view.Version.ID != uploaded.Version.ID {
		t.Fatalf("unexpected view: %+v", view)
	}
	if view.Pipeline.ID != "" || len(view.Stages) != 0 {
		t.Fatalf("expected empty purged pipeline/stages, got pipeline=%+v stages=%+v", view.Pipeline, view.Stages)
	}
}

func TestPurgeLiveDocumentRecordsProjectionDeleteAndInvalidates(t *testing.T) {
	service, db, _ := newReparseFixture(t)
	ctx := context.Background()
	principal := ownerPrincipal()

	invalidator := &spyProjectionInvalidator{}
	service.SetProjectionInvalidator(invalidator)

	live, err := service.Upload(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a", Filename: "auto-expire.txt", MimeType: "text/plain", Content: []byte("auto expire me"),
	})
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	veryOld := time.Now().Add(-100 * 24 * time.Hour)
	if err := db.Model(&models.Document{}).Where("id = ?", live.Document.ID).Update("created_at", veryOld).Error; err != nil {
		t.Fatalf("backdate: %v", err)
	}
	service.SetLegalHoldGuard(&stubLegalHoldGuard{
		retentionDays: 7,
		expiryAction:  "delete",
		autoRules: []AutoExpireRule{{
			TenantID: "tenant-a", KnowledgeBaseID: "kb-a", AutoExpireDays: 30, ExpiryAction: "delete",
		}},
	})

	purged, err := service.PurgeExpired(ctx, 10)
	if err != nil || purged != 1 {
		t.Fatalf("PurgeExpired = (%d, %v), want (1, nil)", purged, err)
	}
	var deleteChanges int64
	if err := db.Model(&models.ProjectionChange{}).
		Where("tenant_id = ? AND document_id = ? AND kind = ?", "tenant-a", live.Document.ID, projectionintent.KindDelete).
		Count(&deleteChanges).Error; err != nil {
		t.Fatalf("count projection delete intents: %v", err)
	}
	if deleteChanges != 1 {
		t.Fatalf("expected 1 projection KindDelete intent for auto-expired live doc, got %d", deleteChanges)
	}
	if len(invalidator.invalidatedDocs) != 1 || invalidator.invalidatedDocs[0] != live.Document.ID {
		t.Fatalf("expected InvalidateDocument called for %s, got %v", live.Document.ID, invalidator.invalidatedDocs)
	}
}

func TestCancelPendingOutboxCancelsPipelineRunStages(t *testing.T) {
	service, db, _ := newReparseFixture(t)
	ctx := context.Background()
	principal := ownerPrincipal()

	uploaded, err := service.Upload(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a", Filename: "stages.txt", MimeType: "text/plain", Content: []byte("stage outbox test"),
	})
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	// Seed pending stage 2-5 outbox events whose aggregate_id is the pipeline_run ID.
	now := time.Now().UTC()
	for _, stage := range []string{StageNormalize, StageChunk, StageEmbed, StageIndex} {
		if err := db.Create(&models.OutboxEvent{
			TenantID:       "tenant-a",
			AggregateType:  "pipeline_run",
			AggregateID:    uploaded.Pipeline.ID,
			EventType:      "document." + stage,
			IdempotencyKey: uploaded.Pipeline.ID + ":" + stage,
			Payload:        "{}",
			CreatedAt:      now,
		}).Error; err != nil {
			t.Fatalf("seed stage %s outbox: %v", stage, err)
		}
	}

	if err := service.Delete(ctx, principal, uploaded.Document.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	var pending int64
	if err := db.Model(&models.OutboxEvent{}).
		Where("tenant_id = ? AND aggregate_id IN ? AND published_at IS NULL",
			"tenant-a", []string{uploaded.Version.ID, uploaded.Pipeline.ID}).
		Count(&pending).Error; err != nil {
		t.Fatalf("count pending outbox: %v", err)
	}
	if pending != 0 {
		t.Fatalf("soft-delete left %d unpublished outbox events for stages 1-5", pending)
	}
}

func TestLegalHoldBlocksReparseRebuildTablesActivateVersionAndEditChunk(t *testing.T) {
	service, db, _ := newReparseFixture(t)
	if err := db.AutoMigrate(&models.EmbeddingMigration{}, &models.ChunkRevision{}); err != nil {
		t.Fatalf("migrate chunk revision tables: %v", err)
	}
	ctx := context.Background()
	principal := ownerPrincipal()
	now := time.Now().UTC()

	if err := db.Create(&models.Chunk{
		ID: "chunk-held-p", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: "ver-1", Ordinal: 0, Content: "parent", ContentHash: "hp",
		Status: StatusParent, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed parent chunk: %v", err)
	}
	if err := db.Create(&models.Chunk{
		ID: "chunk-held-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: "ver-1", ParentID: "chunk-held-p", Ordinal: 0, Content: "preserved clause",
		ContentHash: "hc", Status: StatusEvidenceReady, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed child chunk: %v", err)
	}

	guard := &stubLegalHoldGuard{
		heldDocs: map[string]LegalHoldMatch{
			"doc-a": {HoldID: "hold-1", CaseNumber: "CASE-HOLD", ScopeType: "document", CreatedBy: "user-a"},
		},
	}
	service.SetLegalHoldGuard(guard)

	if _, err := service.Reparse(ctx, principal, "doc-a"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("Reparse under legal hold = %v, want ErrLegalHoldActive", err)
	}
	if _, err := service.RebuildTables(ctx, principal, "doc-a"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("RebuildTables under legal hold = %v, want ErrLegalHoldActive", err)
	}
	if _, err := service.ActivateVersion(ctx, principal, "doc-a", "ver-1"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("ActivateVersion under legal hold = %v, want ErrLegalHoldActive", err)
	}
	if _, err := service.EditChunk(ctx, principal, "chunk-held-1", EditChunkInput{Content: "tampered"}); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("EditChunk under legal hold = %v, want ErrLegalHoldActive", err)
	}
	if _, err := service.ActivateChunkRevision(ctx, principal, "chunk-held-1", 1); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("ActivateChunkRevision under legal hold = %v, want ErrLegalHoldActive", err)
	}
	if _, err := service.SetIndexMode(ctx, principal, "doc-a", IndexModeLexical); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("SetIndexMode under legal hold = %v, want ErrLegalHoldActive", err)
	}
	var doc models.Document
	if err := db.First(&doc, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("reload doc-a: %v", err)
	}
	if doc.IndexMode == IndexModeLexical {
		t.Fatalf("SetIndexMode mutated documents.index_mode before legal hold rejection")
	}
	if _, err := service.Upload(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a",
		DocumentID:      "doc-a",
		Filename:        "held.txt",
		MimeType:        "text/plain",
		Content:         []byte("overwrite held document with new version"),
		IdempotencyKey:  "upload-held-new-ver",
	}); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("Upload new version under legal hold = %v, want ErrLegalHoldActive", err)
	}
}

func TestPurgeTaskHistoryRespectsLegalHoldKeysetPaginationAndVersionOutbox(t *testing.T) {
	service, db, _ := newReparseFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	old1 := now.Add(-60 * 24 * time.Hour)
	old2 := now.Add(-50 * 24 * time.Hour)
	old3 := now.Add(-40 * 24 * time.Hour)
	cutoff := now.Add(-30 * 24 * time.Hour)

	// Seed an unheld document + version alongside the fixture's held doc-a / ver-1.
	if err := db.Create(&models.Document{
		ID: "doc-unheld", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "user-a",
		Filename: "unheld.txt", MimeType: "text/plain", Status: StatusEvidenceReady, LatestVersionID: "ver-unheld",
		CreatedAt: old3, UpdatedAt: old3,
	}).Error; err != nil {
		t.Fatalf("seed doc-unheld: %v", err)
	}
	if err := db.Create(&models.DocumentVersion{
		ID: "ver-unheld", DocumentID: "doc-unheld", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 1, ContentHash: "hu", SizeBytes: 4, SourceObjectKey: "src-u", Status: StatusEvidenceReady,
		CreatedAt: old3, UpdatedAt: old3,
	}).Error; err != nil {
		t.Fatalf("seed ver-unheld: %v", err)
	}

	// Seed 2 held expired pipeline runs at the head (older updated_at) and 1 unheld after them.
	pipes := []models.PipelineRun{
		{ID: "pipe-held-1", PipelineType: PipelineTypeEvidence, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-a", DocumentVersionID: "ver-1", RequestID: "r1", TraceID: "t1", IdempotencyKey: "k-h1", Status: StatusEvidenceReady, CreatedAt: old1, UpdatedAt: old1},
		{ID: "pipe-held-2", PipelineType: PipelineTypeEvidence, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-a", DocumentVersionID: "ver-1", RequestID: "r2", TraceID: "t2", IdempotencyKey: "k-h2", Status: StatusFailed, CreatedAt: old2, UpdatedAt: old2},
		{ID: "pipe-unheld-1", PipelineType: PipelineTypeEvidence, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-unheld", DocumentVersionID: "ver-unheld", RequestID: "r3", TraceID: "t3", IdempotencyKey: "k-u1", Status: StatusEvidenceReady, CreatedAt: old3, UpdatedAt: old3},
	}
	for _, p := range pipes {
		if err := db.Create(&p).Error; err != nil {
			t.Fatalf("seed pipeline %s: %v", p.ID, err)
		}
		if err := db.Create(&models.OutboxEvent{
			TenantID: "tenant-a", AggregateType: "pipeline_run", AggregateID: p.ID,
			EventType: "document.parse", IdempotencyKey: p.ID + ":parse", Payload: "{}", CreatedAt: p.CreatedAt,
		}).Error; err != nil {
			t.Fatalf("seed pipeline outbox %s: %v", p.ID, err)
		}
	}
	// Seed version-level outbox events for both ver-1 (held) and ver-unheld (unheld).
	for _, vid := range []string{"ver-1", "ver-unheld"} {
		if err := db.Create(&models.OutboxEvent{
			TenantID: "tenant-a", AggregateType: "document_version", AggregateID: vid,
			EventType: "document.parse", IdempotencyKey: vid + ":parse", Payload: "{}", CreatedAt: old1,
		}).Error; err != nil {
			t.Fatalf("seed version outbox %s: %v", vid, err)
		}
	}
	// Seed 1 held dead letter (older) and 1 unheld dead letter (newer).
	dls := []models.TaskDeadLetter{
		{IdempotencyKey: "dl-held-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-1", TaskType: TypeTask, Stage: StageParse, Attempts: 3, LastError: "err", Status: "RESOLVED", ResolvedAt: &old1, CreatedAt: old1, UpdatedAt: old1},
		{IdempotencyKey: "dl-unheld-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-unheld", TaskType: TypeTask, Stage: StageParse, Attempts: 3, LastError: "err", Status: "RESOLVED", ResolvedAt: &old3, CreatedAt: old3, UpdatedAt: old3},
	}
	for _, dl := range dls {
		if err := db.Create(&dl).Error; err != nil {
			t.Fatalf("seed dead letter %s: %v", dl.IdempotencyKey, err)
		}
	}

	guard := &stubLegalHoldGuard{
		heldDocs: map[string]LegalHoldMatch{
			"doc-a": {HoldID: "lh-hist-1", CaseNumber: "CASE-HIST", ScopeType: "document", CreatedBy: "owner-a"},
		},
	}
	service.SetLegalHoldGuard(guard)

	// 1. Fail closed when legal hold guard returns an error.
	guard.batchErr = errors.New("hold store down")
	if purged, err := service.PurgeTaskHistory(ctx, cutoff, 10); err == nil || purged != 0 {
		t.Fatalf("PurgeTaskHistory with guard error = (%d, %v), want fail-closed error", purged, err)
	}
	guard.batchErr = nil

	// 2. With limit=1, bounded keyset pagination skips both held pipeline runs at head
	//    and purges pipe-unheld-1 plus dl-unheld-1, while preserving held rows & outbox!
	purged, err := service.PurgeTaskHistory(ctx, cutoff, 1)
	if err != nil {
		t.Fatalf("PurgeTaskHistory: %v", err)
	}
	if purged != 2 {
		t.Fatalf("purged = %d, want 2 (1 unheld pipeline + 1 unheld dead letter)", purged)
	}

	var remainingPipes []string
	db.Model(&models.PipelineRun{}).Order("id").Pluck("id", &remainingPipes)
	if len(remainingPipes) != 2 || remainingPipes[0] != "pipe-held-1" || remainingPipes[1] != "pipe-held-2" {
		t.Fatalf("remaining pipelines = %v, want [pipe-held-1 pipe-held-2]", remainingPipes)
	}
	var remainingDLs []string
	db.Model(&models.TaskDeadLetter{}).Pluck("idempotency_key", &remainingDLs)
	if len(remainingDLs) != 1 || remainingDLs[0] != "dl-held-1" {
		t.Fatalf("remaining dead letters = %v, want [dl-held-1]", remainingDLs)
	}
	var heldVerOutbox, unheldVerOutbox int64
	db.Model(&models.OutboxEvent{}).Where("aggregate_id = ?", "ver-1").Count(&heldVerOutbox)
	db.Model(&models.OutboxEvent{}).Where("aggregate_id = ?", "ver-unheld").Count(&unheldVerOutbox)
	if heldVerOutbox != 1 || unheldVerOutbox != 0 {
		t.Fatalf("version outbox counts = (held=%d, unheld=%d), want (1, 0)", heldVerOutbox, unheldVerOutbox)
	}
	if len(guard.blockedAudits) < 3 {
		t.Fatalf("expected blocked audits for 2 held pipelines + 1 held dead letter, got %v", guard.blockedAudits)
	}

	// 3. TaskInbox LIKE deletion escapes '_' in pipeline IDs so purging pipe_a
	//    never deletes a sibling pipeline's inbox key pipeXa:parse!
	if err := db.Create(&models.PipelineRun{
		ID: "pipe_a", PipelineType: PipelineTypeEvidence, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentID: "doc-unheld", DocumentVersionID: "ver-unheld", RequestID: "r-like", TraceID: "t-like",
		IdempotencyKey: "k-like", Status: StatusEvidenceReady, CreatedAt: old3, UpdatedAt: old3,
	}).Error; err != nil {
		t.Fatalf("seed pipe_a: %v", err)
	}
	tenantA := "tenant-a"
	for _, key := range []string{"pipe_a:parse", "pipeXa:parse"} {
		if err := db.Create(&models.TaskInbox{
			IdempotencyKey: key, TenantID: &tenantA, TaskType: TypeTask, Status: inboxSucceeded,
			CreatedAt: old3, UpdatedAt: old3,
		}).Error; err != nil {
			t.Fatalf("seed inbox %s: %v", key, err)
		}
	}
	if purged, err := service.PurgeTaskHistory(ctx, cutoff, 10); err != nil || purged != 1 {
		t.Fatalf("PurgeTaskHistory(pipe_a) = (%d, %v), want (1, nil)", purged, err)
	}
	var goneCount, keptCount int64
	db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", "pipe_a:parse").Count(&goneCount)
	db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", "pipeXa:parse").Count(&keptCount)
	if goneCount != 0 || keptCount != 1 {
		t.Fatalf("escaped LIKE inbox purge failed: pipe_a=%d pipeXa=%d, want (0, 1)", goneCount, keptCount)
	}
}
