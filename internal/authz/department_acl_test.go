package authz

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

func TestDepartmentTreeAndGroupFolderACLInheritanceAndRevocation(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:b6d_authz_test?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Folder{}, &models.FolderACLEntry{},
		&models.Department{}, &models.DepartmentMember{},
		&models.SCIMGroup{}, &models.SCIMGroupMember{},
		&models.AuthorizationRevision{}, &models.AuditLog{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	now := time.Now().UTC()
	must := func(v any) {
		if err := db.Create(v).Error; err != nil {
			t.Fatalf("seed %T: %v", v, err)
		}
	}
	must(&models.Tenant{ID: "t1", Name: "Bank A", CreatedAt: now})
	must(&models.User{ID: "u-child", Email: "child@bank.test", DisplayName: "AML Analyst", CreatedAt: now, UpdatedAt: now})
	must(&models.User{ID: "u-grp", Email: "grp@bank.test", DisplayName: "Audit Group User", CreatedAt: now, UpdatedAt: now})
	must(&models.User{ID: "u-out", Email: "out@bank.test", DisplayName: "Outsider", CreatedAt: now, UpdatedAt: now})
	must(&models.Membership{TenantID: "t1", UserID: "u-child", Role: "viewer", CreatedAt: now, UpdatedAt: now})
	must(&models.Membership{TenantID: "t1", UserID: "u-grp", Role: "viewer", CreatedAt: now, UpdatedAt: now})
	must(&models.Membership{TenantID: "t1", UserID: "u-out", Role: "viewer", CreatedAt: now, UpdatedAt: now})
	must(&models.KnowledgeBase{ID: "kb1", TenantID: "t1", Name: "Policies", OwnerID: "u-out", CreatedAt: now, UpdatedAt: now})
	must(&models.Folder{ID: "f-risk", TenantID: "t1", KnowledgeBaseID: "kb1", Name: "Risk", Path: "/f-risk/", Depth: 1, CreatedAt: now, UpdatedAt: now})
	fRiskID := "f-risk"
	must(&models.Folder{ID: "f-risk-sub", TenantID: "t1", KnowledgeBaseID: "kb1", ParentID: &fRiskID, Name: "AML", Path: "/f-risk/f-risk-sub/", Depth: 2, CreatedAt: now, UpdatedAt: now})
	must(&models.Folder{ID: "f-hr", TenantID: "t1", KnowledgeBaseID: "kb1", Name: "HR", Path: "/f-hr/", Depth: 1, CreatedAt: now, UpdatedAt: now})

	// Department tree: dept-risk -> dept-aml; u-child is in dept-aml.
	dRisk := "dept-risk"
	must(&models.Department{ID: "dept-risk", TenantID: "t1", Name: "Risk Dept", Path: "/dept-risk/", Depth: 1, Source: "manual", CreatedAt: now, UpdatedAt: now})
	must(&models.Department{ID: "dept-aml", TenantID: "t1", ParentID: &dRisk, Name: "AML Team", Path: "/dept-risk/dept-aml/", Depth: 2, Source: "manual", CreatedAt: now, UpdatedAt: now})
	must(&models.DepartmentMember{TenantID: "t1", DepartmentID: "dept-aml", UserID: "u-child", Source: "manual", CreatedAt: now})

	// SCIM group: grp-audit; u-grp is a member.
	must(&models.SCIMGroup{ID: "grp-audit", TenantID: "t1", DisplayName: "Auditors", CreatedAt: now, UpdatedAt: now})
	must(&models.SCIMGroupMember{TenantID: "t1", GroupID: "grp-audit", UserID: "u-grp", CreatedAt: now})

	// Grant parent dept-risk editor on f-risk; grant grp-audit viewer on f-hr.
	must(&models.FolderACLEntry{TenantID: "t1", KnowledgeBaseID: "kb1", FolderID: "f-risk", PrincipalType: "department", PrincipalID: "dept-risk", Role: "editor", CreatedAt: now, UpdatedAt: now})
	must(&models.FolderACLEntry{TenantID: "t1", KnowledgeBaseID: "kb1", FolderID: "f-hr", PrincipalType: "group", PrincipalID: "grp-audit", Role: "viewer", CreatedAt: now, UpdatedAt: now})

	svc, err := NewService(NewPostgresStores(db))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()
	childPrincipal := Principal{TenantID: "t1", SubjectID: "u-child", CredentialType: "session"}
	grpPrincipal := Principal{TenantID: "t1", SubjectID: "u-grp", CredentialType: "session"}

	// 1. Child-department member inherits parent-department editor grant down folder subtree.
	if ok, err := svc.AuthorizeResource(ctx, childPrincipal, ResourceTarget{KnowledgeBaseID: "kb1", FolderID: "f-risk-sub"}, "write"); err != nil || !ok {
		t.Fatalf("child dept member write on f-risk-sub = %v, err=%v; want true", ok, err)
	}
	if ok, err := svc.AuthorizeResource(ctx, childPrincipal, ResourceTarget{KnowledgeBaseID: "kb1", FolderID: "f-hr"}, "read"); err != nil || ok {
		t.Fatalf("child dept member read on sibling f-hr = %v, err=%v; want false", ok, err)
	}
	scope, err := svc.BuildScope(ctx, childPrincipal, QueryTarget{KnowledgeBaseID: "kb1"})
	if err != nil {
		t.Fatalf("BuildScope child dept member: %v", err)
	}
	if !contains(scope.WritableFolderIDs["kb1"], "f-risk-sub") || contains(scope.FolderScopes["kb1"].FolderIDs, "f-hr") {
		t.Fatalf("unexpected child dept scope: %+v", scope)
	}

	// 2. SCIM group member inherits group viewer grant on f-hr (read allowed, write denied).
	if ok, err := svc.AuthorizeResource(ctx, grpPrincipal, ResourceTarget{KnowledgeBaseID: "kb1", FolderID: "f-hr"}, "read"); err != nil || !ok {
		t.Fatalf("group member read f-hr = %v, err=%v; want true", ok, err)
	}
	if ok, err := svc.AuthorizeResource(ctx, grpPrincipal, ResourceTarget{KnowledgeBaseID: "kb1", FolderID: "f-hr"}, "write"); err != nil || ok {
		t.Fatalf("group viewer write f-hr = %v, err=%v; want false", ok, err)
	}

	// 3. Removing u-child from dept-aml + BumpRevision revokes access immediately.
	if err := db.Where("department_id = ? AND user_id = ?", "dept-aml", "u-child").Delete(&models.DepartmentMember{}).Error; err != nil {
		t.Fatalf("remove dept member: %v", err)
	}
	if err := svc.BumpRevision(ctx, "t1"); err != nil {
		t.Fatalf("BumpRevision: %v", err)
	}
	if ok, err := svc.AuthorizeResource(ctx, childPrincipal, ResourceTarget{KnowledgeBaseID: "kb1", FolderID: "f-risk-sub"}, "read"); err != nil || ok {
		t.Fatalf("revoked dept member read = %v, err=%v; want false", ok, err)
	}
}

func TestDepartmentTreeDepth12InheritanceNotTruncatedByCasbin(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Folder{}, &models.FolderACLEntry{},
		&models.Department{}, &models.DepartmentMember{},
		&models.SCIMGroup{}, &models.SCIMGroupMember{},
		&models.AuthorizationRevision{}, &models.AuditLog{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	now := time.Now().UTC()
	must := func(v any) {
		t.Helper()
		if err := db.Create(v).Error; err != nil {
			t.Fatalf("seed %T: %v", v, err)
		}
	}
	must(&models.Tenant{ID: "t1", Name: "Deep Org", CreatedAt: now})
	must(&models.User{ID: "u-leaf", Email: "leaf@bank.test", DisplayName: "Leaf User", CreatedAt: now, UpdatedAt: now})
	must(&models.User{ID: "u-owner", Email: "owner@bank.test", DisplayName: "Owner", CreatedAt: now, UpdatedAt: now})
	must(&models.Membership{TenantID: "t1", UserID: "u-leaf", Role: "viewer", CreatedAt: now, UpdatedAt: now})
	must(&models.Membership{TenantID: "t1", UserID: "u-owner", Role: "owner", CreatedAt: now, UpdatedAt: now})
	must(&models.KnowledgeBase{ID: "kb1", TenantID: "t1", Name: "Deep KB", OwnerID: "u-owner", CreatedAt: now, UpdatedAt: now})
	must(&models.Folder{ID: "f-top", TenantID: "t1", KnowledgeBaseID: "kb1", Name: "Top", Path: "/f-top/", Depth: 1, CreatedAt: now, UpdatedAt: now})
	fTop := "f-top"
	must(&models.Folder{ID: "f-sub", TenantID: "t1", KnowledgeBaseID: "kb1", ParentID: &fTop, Name: "Sub", Path: "/f-top/f-sub/", Depth: 2, CreatedAt: now, UpdatedAt: now})

	// Build a depth-12 department chain: dept-1 -> dept-2 -> ... -> dept-12.
	// user -> dept-12 -> ... -> dept-1 -> folder_acl_role = 13 role hops (> Casbin default 10).
	var parentID *string
	pathPrefix := "/"
	for depth := 1; depth <= 12; depth++ {
		id := fmt.Sprintf("dept-%02d", depth)
		path := pathPrefix + id + "/"
		must(&models.Department{
			ID: id, TenantID: "t1", ParentID: parentID, Name: id,
			Path: path, Depth: depth, Source: "manual", CreatedAt: now, UpdatedAt: now,
		})
		idCopy := id
		parentID = &idCopy
		pathPrefix = path
	}
	must(&models.DepartmentMember{TenantID: "t1", DepartmentID: "dept-12", UserID: "u-leaf", Source: "manual", CreatedAt: now})
	must(&models.FolderACLEntry{
		TenantID: "t1", KnowledgeBaseID: "kb1", FolderID: "f-top",
		PrincipalType: "department", PrincipalID: "dept-01", Role: "editor",
		CreatedAt: now, UpdatedAt: now,
	})

	svc, err := NewService(NewPostgresStores(db))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()
	leaf := Principal{TenantID: "t1", SubjectID: "u-leaf", CredentialType: "session"}

	if ok, err := svc.AuthorizeResource(ctx, leaf, ResourceTarget{KnowledgeBaseID: "kb1", FolderID: "f-sub"}, "read"); err != nil || !ok {
		t.Fatalf("depth-12 dept member read on f-sub = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := svc.AuthorizeResource(ctx, leaf, ResourceTarget{KnowledgeBaseID: "kb1", FolderID: "f-sub"}, "write"); err != nil || !ok {
		t.Fatalf("depth-12 dept member write on f-sub = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := svc.AuthorizeResource(ctx, leaf, ResourceTarget{KnowledgeBaseID: "kb1", FolderID: "f-sub"}, "delete"); err != nil || ok {
		t.Fatalf("depth-12 dept editor delete on f-sub = (%v, %v), want (false, nil)", ok, err)
	}
}
