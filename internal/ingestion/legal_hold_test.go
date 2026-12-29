package ingestion

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

type stubLegalHoldGuard struct {
	heldDocs      map[string]LegalHoldMatch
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
