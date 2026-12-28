package knowledgebase

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

func authzRevision(t *testing.T, service *Service) int64 {
	t.Helper()
	var rev models.AuthorizationRevision
	if err := service.db.First(&rev, "tenant_id = ?", "tenant-a").Error; err != nil {
		return 0
	}
	return rev.Revision
}

var _ = authz.Principal{}

func seedFolderACLFixture(t *testing.T) (*Service, string, string, string) {
	t.Helper()
	service, db := newKBFixture(t)
	if err := db.AutoMigrate(&models.Folder{}, &models.FolderACLEntry{}); err != nil {
		t.Fatalf("migrate folder acl tables: %v", err)
	}
	now := time.Now().UTC()
	parentID := "fld-root"
	childID := "fld-child"
	otherID := "fld-other"
	folders := []models.Folder{
		{ID: parentID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "Engineering", Path: "/Engineering/", Depth: 0, CreatedAt: now, UpdatedAt: now},
		{ID: childID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ParentID: &parentID, Name: "Specs", Path: "/Engineering/Specs/", Depth: 1, CreatedAt: now, UpdatedAt: now},
		{ID: otherID, TenantID: "tenant-b", KnowledgeBaseID: "kb-b", Name: "Secret", Path: "/Secret/", Depth: 0, CreatedAt: now, UpdatedAt: now},
	}
	if err := db.Create(&folders).Error; err != nil {
		t.Fatalf("seed folders: %v", err)
	}
	return service, parentID, childID, otherID
}

func TestFolderACLCRUDAndInheritance(t *testing.T) {
	service, parentID, childID, otherFolderID := seedFolderACLFixture(t)
	ctx := context.Background()

	// Non-manager cannot view or mutate folder ACLs.
	if _, err := service.ListFolderACL(ctx, viewerA(), parentID); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("viewer ListFolderACL = %v, want ErrForbidden", err)
	}
	if _, err := service.SetFolderACL(ctx, viewerA(), parentID, FolderACLInput{UserID: "member-c", Role: "viewer"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("viewer SetFolderACL = %v, want ErrForbidden", err)
	}
	if _, err := service.ListKnowledgeBaseFolderACLs(ctx, memberC(), "kb-a"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("non-member ListKnowledgeBaseFolderACLs = %v, want ErrForbidden", err)
	}

	// Input validation and tenant boundaries.
	if _, err := service.SetFolderACL(ctx, ownerA(), parentID, FolderACLInput{UserID: "member-c", Role: "owner"}); err == nil {
		t.Fatal("invalid role must return error")
	} else if _, ok := apperror.AsValidation(err); !ok {
		t.Fatalf("invalid role = %v, want ValidationError", err)
	}
	if _, err := service.SetFolderACL(ctx, ownerA(), parentID, FolderACLInput{UserID: "outside-user", Role: "viewer"}); err == nil {
		t.Fatal("non-tenant user must return validation error")
	} else if _, ok := apperror.AsValidation(err); !ok {
		t.Fatalf("non-tenant user = %v, want ValidationError", err)
	}
	if _, err := service.SetFolderACL(ctx, ownerA(), otherFolderID, FolderACLInput{UserID: "member-c", Role: "viewer"}); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("cross-tenant folder = %v, want ErrNotFound", err)
	}

	// Grant viewer on parent, upsert to editor on parent, grant viewer on child for viewer-a.
	revBefore := authzRevision(t, service)
	entry, err := service.SetFolderACL(ctx, ownerA(), parentID, FolderACLInput{UserID: "member-c", Role: "viewer"})
	if err != nil || entry.Role != "viewer" || entry.FolderID != parentID || entry.KnowledgeBaseID != "kb-a" {
		t.Fatalf("SetFolderACL create = %+v, %v", entry, err)
	}
	updated, err := service.SetFolderACL(ctx, ownerA(), parentID, FolderACLInput{UserID: "member-c", Role: "editor"})
	if err != nil || updated.Role != "editor" {
		t.Fatalf("SetFolderACL upsert = %+v, %v", updated, err)
	}
	if _, err := service.SetFolderACL(ctx, ownerA(), childID, FolderACLInput{UserID: "viewer-a", Role: "editor"}); err != nil {
		t.Fatalf("SetFolderACL child = %v", err)
	}
	revAfterSet := authzRevision(t, service)
	if revAfterSet <= revBefore {
		t.Fatalf("expected revision bump after SetFolderACL: before=%d after=%d", revBefore, revAfterSet)
	}

	// Child folder sees its direct entry AND inherited grant from ancestor folder.
	childView, err := service.ListFolderACL(ctx, ownerA(), childID)
	if err != nil {
		t.Fatalf("ListFolderACL child: %v", err)
	}
	if len(childView.Items) != 1 || childView.Items[0].UserID != "viewer-a" || childView.Items[0].Role != "editor" {
		t.Fatalf("child direct items = %+v", childView.Items)
	}
	if len(childView.Inherited) != 1 || childView.Inherited[0].SourceFolderID != parentID || childView.Inherited[0].UserID != "member-c" || childView.Inherited[0].Role != "editor" {
		t.Fatalf("child inherited = %+v", childView.Inherited)
	}

	// Knowledge base listing aggregates all folder ACL entries with folder names/paths.
	kbList, err := service.ListKnowledgeBaseFolderACLs(ctx, ownerA(), "kb-a")
	if err != nil {
		t.Fatalf("ListKnowledgeBaseFolderACLs: %v", err)
	}
	if len(kbList) != 2 || kbList[0].FolderPath != "/Engineering/" || kbList[1].FolderPath != "/Engineering/Specs/" {
		t.Fatalf("kbList = %+v", kbList)
	}

	// Revoke checks missing entry -> ErrNotFound, valid revoke bumps revision and writes audit log.
	if err := service.DeleteFolderACL(ctx, ownerA(), parentID, "viewer-a"); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("delete missing entry = %v, want ErrNotFound", err)
	}
	if err := service.DeleteFolderACL(ctx, ownerA(), parentID, "member-c"); err != nil {
		t.Fatalf("DeleteFolderACL: %v", err)
	}
	revAfterDel := authzRevision(t, service)
	if revAfterDel <= revAfterSet {
		t.Fatalf("expected revision bump after DeleteFolderACL: before=%d after=%d", revAfterSet, revAfterDel)
	}

	var audits int64
	if err := service.db.Model(&models.AuditLog{}).Where("resource_type = ? AND resource_id = ?", "folder_acl", parentID).Count(&audits).Error; err != nil {
		t.Fatalf("count audit logs: %v", err)
	}
	if audits < 3 {
		t.Fatalf("expected audit logs for folder ACL mutations, got %d", audits)
	}

	// Deleting the knowledge base cleans up folder ACL entries too.
	if err := service.Delete(ctx, ownerA(), "kb-a"); err != nil {
		t.Fatalf("Delete kb-a: %v", err)
	}
	var remaining int64
	if err := service.db.Model(&models.FolderACLEntry{}).Where("knowledge_base_id = ?", "kb-a").Count(&remaining).Error; err != nil {
		t.Fatalf("count remaining folder acls: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("expected KB deletion to remove folder_acl_entries, got %d", remaining)
	}
}
