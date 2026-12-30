package legalhold

import (
	"context"
	"errors"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

func TestCheckObjectPrefixDeletionBlocksCanonicalDocumentKBAndTenantPrefixes(t *testing.T) {
	f := newHoldFixture(t)
	ctx := context.Background()
	ownerA := p("tenant-a", "owner-a", "session")

	// Place a KB-scoped hold on kb-a (created by owner-a).
	_, err := f.service.CreateHold(ctx, ownerA, CreateHoldInput{
		ScopeType:  ScopeKnowledgeBase,
		ScopeID:    "kb-a",
		CaseNumber: "CASE-PREFIX-1",
		Reason:     "Canonical prefix preservation",
		Custodian:  "owner-a",
	})
	if err != nil {
		t.Fatalf("CreateHold: %v", err)
	}

	guarded := NewGuardedObjectStore(f.objects, f.service)
	blockedPrefixes := []string{
		"tenants/tenant-a/knowledge-bases/kb-a/documents/doc-a1/",
		"tenants/tenant-a/knowledge-bases/kb-a/documents/doc-a1/versions/ver-a1-v1/",
		"tenants/tenant-a/documents/doc-a1/",
		"tenants/tenant-a/nested/area/documents/doc-a1/",
		"tenants/tenant-a/knowledge-bases/kb-a/",
		"tenants/tenant-a/knowledge-bases/",
		"tenants/tenant-a/",
		"/tenants/tenant-a/knowledge-bases/kb-a/tmp/../documents/doc-a1/",
	}
	for _, prefix := range blockedPrefixes {
		if err := guarded.DeletePrefix(ctx, prefix); !errors.Is(err, apperror.ErrLegalHoldActive) {
			t.Fatalf("DeletePrefix(%q) = %v, want ErrLegalHoldActive", prefix, err)
		}
	}

	// Unrelated sibling namespaces under tenants/tenant-a/ (not root/knowledge-bases/documents) must NOT be falsely blocked.
	for _, allowedPrefix := range []string{
		"tenants/tenant-a/tmp/scratch/",
		"tenants/tenant-a/uploads/session-1/",
		"tenants/tenant-b/knowledge-bases/kb-b/documents/doc-b1/",
	} {
		if err := guarded.DeletePrefix(ctx, allowedPrefix); err != nil {
			t.Fatalf("DeletePrefix(%q) = %v, want nil", allowedPrefix, err)
		}
	}
}

func TestBlockedObjectDeletionAuditsNeverBlameHoldCreator(t *testing.T) {
	f := newHoldFixture(t)
	ctx := context.Background()
	ownerA := p("tenant-a", "owner-a", "session")

	// Hold is created by owner-a.
	hold, err := f.service.CreateHold(ctx, ownerA, CreateHoldInput{
		ScopeType:  ScopeDocument,
		ScopeID:    "doc-a1",
		CaseNumber: "CASE-ACTOR-1",
		Reason:     "Audit attribution check",
		Custodian:  "owner-a",
	})
	if err != nil {
		t.Fatalf("CreateHold: %v", err)
	}

	guarded := NewGuardedObjectStore(f.objects, f.service)

	// 1. Canonical single-key deletion without actor in context -> "object_guard" (never owner-a).
	if err := guarded.Delete(ctx, "tenants/tenant-a/knowledge-bases/kb-a/documents/doc-a1/versions/ver-a1-v1/source/file.pdf"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("canonical Delete = %v, want ErrLegalHoldActive", err)
	}
	// 2. Non-canonical single-key deletion WITH actor in context -> "admin-a" (never owner-a).
	ctxWithActor := WithObjectGuardActor(ctx, "admin-a")
	if err := guarded.Delete(ctxWithActor, "tenant-a/kb-a/doc-a1/v1.pdf"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("non-canonical Delete = %v, want ErrLegalHoldActive", err)
	}
	// 3. Canonical prefix deletion WITH actor in context -> "member-a" (never owner-a).
	ctxWithMember := WithObjectGuardActor(ctx, "member-a")
	if err := guarded.DeletePrefix(ctxWithMember, "tenants/tenant-a/knowledge-bases/kb-a/documents/doc-a1/"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("prefix DeletePrefix = %v, want ErrLegalHoldActive", err)
	}
	// 4. Direct RecordBlockedDeletion with empty actor & cancelled ctx -> still persists with "system" (never match.CreatedBy).
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	f.service.RecordBlockedDeletion(cancelledCtx, "tenant-a", "", "purge", "document", "doc-a1", "", "", "", HoldMatch{
		HoldID:     hold.ID,
		CaseNumber: hold.CaseNumber,
		ScopeType:  ScopeDocument,
		CreatedBy:  "owner-a",
	}, "retention_worker")

	var rows []models.AuditLog
	if err := f.db.Where("tenant_id = ? AND allowed = ? AND resource_id = ?", "tenant-a", false, "doc-a1").
		Order("id ASC").
		Find(&rows).Error; err != nil {
		t.Fatalf("query audit logs: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("expected 4 blocked deletion audit rows, got %d: %+v", len(rows), rows)
	}
	wantActors := []string{"object_guard", "admin-a", "member-a", "system"}
	for i, want := range wantActors {
		if rows[i].ActorID != want {
			t.Fatalf("audit row[%d] ActorID = %q, want %q (must never be hold creator owner-a)", i, rows[i].ActorID, want)
		}
		if rows[i].ActorID == "owner-a" {
			t.Fatalf("audit row[%d] wrongly attributed blocked deletion to hold creator owner-a", i)
		}
	}
}
