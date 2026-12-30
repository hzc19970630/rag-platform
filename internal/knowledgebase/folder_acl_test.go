package knowledgebase

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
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

func TestFolderACLOrgPrincipalsDepartmentAndGroup(t *testing.T) {
	service, _ := newKBFixture(t)
	if err := service.db.AutoMigrate(&models.Folder{}, &models.FolderACLEntry{}, &models.Department{}, &models.SCIMGroup{}); err != nil {
		t.Fatalf("automigrate org principals: %v", err)
	}
	now := time.Now().UTC()
	_ = service.db.Create(&models.Folder{
		ID: "fld-org-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Name: "Compliance", Path: "/Compliance/", Depth: 0, CreatedAt: now, UpdatedAt: now,
	}).Error
	_ = service.db.Create(&models.Department{
		ID: "dept-risk", TenantID: "tenant-a", Name: "Risk Control", Path: "/dept-risk/", Depth: 1, Source: "manual", CreatedAt: now, UpdatedAt: now,
	}).Error
	_ = service.db.Create(&models.SCIMGroup{
		ID: "scg-audit", TenantID: "tenant-a", DisplayName: "External Auditors", CreatedAt: now, UpdatedAt: now,
	}).Error

	ctx := context.Background()
	if _, err := service.SetFolderACL(ctx, ownerA(), "fld-org-1", FolderACLInput{
		PrincipalType: "department", PrincipalID: "dept-risk", Role: "editor",
	}); err != nil {
		t.Fatalf("SetFolderACL department: %v", err)
	}
	if _, err := service.SetFolderACL(ctx, ownerA(), "fld-org-1", FolderACLInput{
		PrincipalType: "group", PrincipalID: "scg-audit", Role: "viewer",
	}); err != nil {
		t.Fatalf("SetFolderACL group: %v", err)
	}
	// Unknown department / invalid principal type rejected.
	if _, err := service.SetFolderACL(ctx, ownerA(), "fld-org-1", FolderACLInput{
		PrincipalType: "department", PrincipalID: "dept-missing", Role: "viewer",
	}); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("missing dept = %v, want ErrNotFound", err)
	}
	if _, err := service.SetFolderACL(ctx, ownerA(), "fld-org-1", FolderACLInput{
		PrincipalType: "bogus", PrincipalID: "x", Role: "viewer",
	}); err == nil {
		t.Fatal("unsupported principal_type must fail")
	}

	view, err := service.ListFolderACL(ctx, ownerA(), "fld-org-1")
	if err != nil || len(view.Items) != 2 {
		t.Fatalf("ListFolderACL: err=%v len=%d", err, len(view.Items))
	}
	if view.PrincipalNames["department:dept-risk"] != "Risk Control" || view.PrincipalNames["group:scg-audit"] != "External Auditors" {
		t.Fatalf("unexpected resolved principal names: %+v", view.PrincipalNames)
	}
	kbList, err := service.ListKnowledgeBaseFolderACLs(ctx, ownerA(), "kb-a")
	if err != nil || len(kbList) != 2 {
		t.Fatalf("ListKnowledgeBaseFolderACLs: err=%v len=%d", err, len(kbList))
	}
	if err := service.DeleteFolderACL(ctx, ownerA(), "fld-org-1", "dept-risk", "department"); err != nil {
		t.Fatalf("DeleteFolderACL department: %v", err)
	}
	if err := service.DeleteFolderACL(ctx, ownerA(), "fld-org-1", "scg-audit", "group"); err != nil {
		t.Fatalf("DeleteFolderACL group: %v", err)
	}
}

// Regression test for D4-9: manual SetFolderACL override must clear
// source_connector_id and external_key so connector syncs never overwrite or
// delete an admin's explicit override.
func TestSetFolderACLManualOverrideClearsConnectorOwnership(t *testing.T) {
	service, parentID, _, _ := seedFolderACLFixture(t)
	now := time.Now().UTC()
	ctx := context.Background()

	seeded := models.FolderACLEntry{
		TenantID:          "tenant-a",
		KnowledgeBaseID:   "kb-a",
		FolderID:          parentID,
		PrincipalType:     models.FolderACLPrincipalUser,
		PrincipalID:       "member-c",
		UserID:            "member-c",
		Role:              "viewer",
		SourceConnectorID: "conn-oa-1",
		ExternalKey:       "oa:user:member-c",
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := service.db.Create(&seeded).Error; err != nil {
		t.Fatalf("seed connector folder acl: %v", err)
	}

	updated, err := service.SetFolderACL(ctx, ownerA(), parentID, FolderACLInput{
		PrincipalType: models.FolderACLPrincipalUser,
		PrincipalID:   "member-c",
		Role:          "editor",
	})
	if err != nil {
		t.Fatalf("SetFolderACL manual override: %v", err)
	}
	if updated.Role != "editor" || updated.SourceConnectorID != "" || updated.ExternalKey != "" {
		t.Fatalf("manual override did not clear connector ownership: %+v", updated)
	}

	var stored models.FolderACLEntry
	if err := service.db.Where("folder_id = ? AND principal_type = ? AND principal_id = ?",
		parentID, models.FolderACLPrincipalUser, "member-c").First(&stored).Error; err != nil {
		t.Fatalf("reload folder acl: %v", err)
	}
	if stored.Role != "editor" || stored.SourceConnectorID != "" || stored.ExternalKey != "" {
		t.Fatalf("stored entry still carries connector ownership: %+v", stored)
	}
}

// Regression test: RemoveMember must execute member deletion and acl_version
// increment atomically inside one transaction so a failure updating acl_version
// rolls back the member deletion.
func TestRemoveMemberRollsBackDeleteWhenACLVersionUpdateFails(t *testing.T) {
	service, db := newKBFixture(t)
	ctx := context.Background()

	const cbName = "test:fail_kb_acl_update"
	if err := db.Callback().Update().Before("gorm:update").Register(cbName, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "knowledge_bases" {
			_ = tx.AddError(errors.New("simulated acl_version update failure"))
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	defer func() {
		_ = db.Callback().Update().Remove(cbName)
	}()

	err := service.RemoveMember(ctx, ownerA(), "kb-a", "viewer-a")
	if err == nil {
		t.Fatal("expected RemoveMember to fail when acl_version update fails")
	}

	var count int64
	if err := db.Model(&models.KnowledgeBaseMember{}).
		Where("knowledge_base_id = ? AND user_id = ?", "kb-a", "viewer-a").
		Count(&count).Error; err != nil {
		t.Fatalf("count member: %v", err)
	}
	if count != 1 {
		t.Fatalf("member row was deleted despite transaction rollback: count=%d", count)
	}

	var kb models.KnowledgeBase
	if err := db.First(&kb, "id = ?", "kb-a").Error; err != nil {
		t.Fatalf("load kb: %v", err)
	}
	if kb.ACLVersion != 1 {
		t.Fatalf("acl_version changed on failed remove: %d", kb.ACLVersion)
	}
}

type recordingProjectionLifecycle struct {
	invalidations []string
}

func (r *recordingProjectionLifecycle) InvalidateKnowledgeBase(_ context.Context, tenantID, kbID, reason string) error {
	r.invalidations = append(r.invalidations, tenantID+":"+kbID+":"+reason)
	return nil
}

func (r *recordingProjectionLifecycle) RebuildKnowledgeBase(context.Context, string, string) (int, error) {
	return 0, nil
}

func (r *recordingProjectionLifecycle) RebuildRelations(context.Context, string, string) (int, error) {
	return 0, nil
}

func TestFolderACLPrefixBoundaryAndACLVersionInvalidation(t *testing.T) {
	service, db := newKBFixture(t)
	if err := db.AutoMigrate(&models.Folder{}, &models.FolderACLEntry{}); err != nil {
		t.Fatalf("migrate folder acl tables: %v", err)
	}
	rec := &recordingProjectionLifecycle{}
	service.SetProjectionLifecycle(rec)

	now := time.Now().UTC()
	// Seed "/hr" (without trailing slash to exercise boundary normalization) and
	// sibling "/hr-ops" alongside true child "/hr/payroll".
	hrID := "fld-hr"
	hrOpsID := "fld-hr-ops"
	hrSubID := "fld-hr-sub"
	if err := db.Create([]models.Folder{
		{ID: hrID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "hr", Path: "/hr", Depth: 0, CreatedAt: now, UpdatedAt: now},
		{ID: hrOpsID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "hr-ops", Path: "/hr-ops", Depth: 0, CreatedAt: now, UpdatedAt: now},
		{ID: hrSubID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ParentID: &hrID, Name: "payroll", Path: "/hr/payroll", Depth: 1, CreatedAt: now, UpdatedAt: now},
	}).Error; err != nil {
		t.Fatalf("seed folders: %v", err)
	}

	ctx := context.Background()
	var kbBefore models.KnowledgeBase
	if err := db.First(&kbBefore, "id = ?", "kb-a").Error; err != nil {
		t.Fatalf("load kb before: %v", err)
	}

	if _, err := service.SetFolderACL(ctx, ownerA(), hrID, FolderACLInput{UserID: "member-c", Role: "viewer"}); err != nil {
		t.Fatalf("SetFolderACL /hr: %v", err)
	}

	var kbAfterSet models.KnowledgeBase
	if err := db.First(&kbAfterSet, "id = ?", "kb-a").Error; err != nil {
		t.Fatalf("load kb after set: %v", err)
	}
	if kbAfterSet.ACLVersion != kbBefore.ACLVersion+1 {
		t.Fatalf("SetFolderACL must bump kb.acl_version: before=%d after=%d", kbBefore.ACLVersion, kbAfterSet.ACLVersion)
	}
	if len(rec.invalidations) != 1 || rec.invalidations[0] != "tenant-a:kb-a:folder_acl_changed" {
		t.Fatalf("expected projection invalidation after SetFolderACL, got %v", rec.invalidations)
	}

	// Sibling "/hr-ops" must NOT inherit ACL from "/hr".
	hrOpsView, err := service.ListFolderACL(ctx, ownerA(), hrOpsID)
	if err != nil {
		t.Fatalf("ListFolderACL /hr-ops: %v", err)
	}
	if len(hrOpsView.Inherited) != 0 {
		t.Fatalf("sibling /hr-ops must not inherit ACL from /hr, got %+v", hrOpsView.Inherited)
	}

	// True descendant "/hr/payroll" MUST inherit ACL from "/hr".
	hrSubView, err := service.ListFolderACL(ctx, ownerA(), hrSubID)
	if err != nil {
		t.Fatalf("ListFolderACL /hr/payroll: %v", err)
	}
	if len(hrSubView.Inherited) != 1 || hrSubView.Inherited[0].SourceFolderID != hrID {
		t.Fatalf("child /hr/payroll must inherit ACL from /hr, got %+v", hrSubView.Inherited)
	}

	// DeleteFolderACL must also bump kb.acl_version and invalidate projections.
	if err := service.DeleteFolderACL(ctx, ownerA(), hrID, "member-c"); err != nil {
		t.Fatalf("DeleteFolderACL /hr: %v", err)
	}
	var kbAfterDel models.KnowledgeBase
	if err := db.First(&kbAfterDel, "id = ?", "kb-a").Error; err != nil {
		t.Fatalf("load kb after delete: %v", err)
	}
	if kbAfterDel.ACLVersion != kbAfterSet.ACLVersion+1 {
		t.Fatalf("DeleteFolderACL must bump kb.acl_version: before=%d after=%d", kbAfterSet.ACLVersion, kbAfterDel.ACLVersion)
	}
	if len(rec.invalidations) != 2 || rec.invalidations[1] != "tenant-a:kb-a:folder_acl_changed" {
		t.Fatalf("expected projection invalidation after DeleteFolderACL, got %v", rec.invalidations)
	}
}
