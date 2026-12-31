package identity

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

func setupDepartmentFixture(t *testing.T) (*Service, *gorm.DB, *int) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.AuthSession{}, &models.APIKey{}, &models.AuditLog{},
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Folder{}, &models.FolderACLEntry{},
		&models.SCIMToken{}, &models.SCIMUser{}, &models.SCIMGroup{}, &models.SCIMGroupMember{},
		&models.Department{}, &models.DepartmentMember{},
	); err != nil {
		t.Fatalf("automigrate departments: %v", err)
	}
	svc, err := NewService(db, AuthOptions{
		SigningKeys: []string{"test:secret"}, ActiveKeyID: "test", SessionTTLSeconds: 3600,
		APIKeyPepper: "pepper", DevAuthEnabled: true,
		SCIM: SCIMOptions{Enabled: true},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	bumps := 0
	svc.SetAuthorizationChangedHook(func(_ context.Context, _ string) error {
		bumps++
		return nil
	})
	now := time.Now().UTC()
	_ = db.Create(&models.Tenant{ID: "tenant-a", Name: "Tenant A", CreatedAt: now}).Error
	_ = db.Create(&models.Tenant{ID: "tenant-b", Name: "Tenant B", CreatedAt: now}).Error
	_ = db.Create(&models.User{ID: "owner-a", Email: "owner@a.test", DisplayName: "Owner A", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.User{ID: "owner-b", Email: "owner@b.test", DisplayName: "Owner B", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.User{ID: "u-mem-a", Email: "mem@a.test", DisplayName: "Member A", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.User{ID: "u-mem-a2", Email: "mem2@a.test", DisplayName: "Member A2", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.Membership{TenantID: "tenant-a", UserID: "owner-a", Role: "owner", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.Membership{TenantID: "tenant-b", UserID: "owner-b", Role: "owner", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.Membership{TenantID: "tenant-a", UserID: "u-mem-a", Role: "member", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.SCIMUser{TenantID: "tenant-a", UserID: "u-mem-a", UserName: "mem@a.test", Active: true, CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.Membership{TenantID: "tenant-a", UserID: "u-mem-a2", Role: "viewer", CreatedAt: now, UpdatedAt: now}).Error
	return svc, db, &bumps
}

func TestDepartmentTreeCRUDMoveCycleAndRBAC(t *testing.T) {
	svc, db, bumps := setupDepartmentFixture(t)
	ctx := context.Background()
	ownerA := authz.Principal{TenantID: "tenant-a", SubjectID: "owner-a", CredentialType: "session"}
	memberA := authz.Principal{TenantID: "tenant-a", SubjectID: "u-mem-a", CredentialType: "session"}
	ownerAPIKey := authz.Principal{TenantID: "tenant-a", SubjectID: "owner-a", CredentialType: "api_key", CredentialID: "key-1"}
	ownerB := authz.Principal{TenantID: "tenant-b", SubjectID: "owner-b", CredentialType: "session"}

	// Create 3-level hierarchy: HQ -> Risk -> AML.
	hq, err := svc.CreateDepartment(ctx, ownerA, DepartmentCreateInput{Name: "HQ"})
	if err != nil {
		t.Fatalf("create HQ: %v", err)
	}
	risk, err := svc.CreateDepartment(ctx, ownerA, DepartmentCreateInput{Name: "Risk", ParentID: &hq.ID, ExternalGroupKey: "corp-risk"})
	if err != nil {
		t.Fatalf("create Risk: %v", err)
	}
	aml, err := svc.CreateDepartment(ctx, ownerA, DepartmentCreateInput{Name: "AML", ParentID: &risk.ID})
	if err != nil {
		t.Fatalf("create AML: %v", err)
	}
	if aml.Depth != 3 || aml.Path != "/"+hq.ID+"/"+risk.ID+"/"+aml.ID+"/" {
		t.Fatalf("unexpected AML path/depth: %+v", aml)
	}

	// Sibling duplicate and externalGroupKey duplicate rejected with 409 conflict.
	if _, err := svc.CreateDepartment(ctx, ownerA, DepartmentCreateInput{Name: "risk", ParentID: &hq.ID}); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("duplicate sibling = %v, want conflict", err)
	}
	if _, err := svc.CreateDepartment(ctx, ownerA, DepartmentCreateInput{Name: "Other", ExternalGroupKey: "CORP-RISK"}); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("duplicate externalGroupKey = %v, want conflict", err)
	}

	// Cycle protection: cannot move HQ under AML or under itself.
	if _, err := svc.UpdateDepartment(ctx, ownerA, hq.ID, DepartmentUpdateInput{ParentID: &aml.ID, ParentIDSet: true}); err == nil {
		t.Fatal("moving parent into descendant must fail")
	}
	if _, err := svc.UpdateDepartment(ctx, ownerA, hq.ID, DepartmentUpdateInput{ParentID: &hq.ID, ParentIDSet: true}); err == nil {
		t.Fatal("moving department under itself must fail")
	}

	// Move Risk to root -> AML path and depth rewrite atomically in O(S).
	movedRisk, err := svc.UpdateDepartment(ctx, ownerA, risk.ID, DepartmentUpdateInput{ParentID: nil, ParentIDSet: true})
	if err != nil {
		t.Fatalf("move Risk to root: %v", err)
	}
	if movedRisk.Depth != 1 || movedRisk.Path != "/"+risk.ID+"/" {
		t.Fatalf("unexpected moved Risk: %+v", movedRisk)
	}
	list, err := svc.ListDepartments(ctx, memberA)
	if err != nil || len(list) != 3 {
		t.Fatalf("member ListDepartments: err=%v len=%d", err, len(list))
	}
	var amlAfter DepartmentView
	for _, d := range list {
		if d.ID == aml.ID {
			amlAfter = d
		}
	}
	if amlAfter.Depth != 2 || amlAfter.Path != "/"+risk.ID+"/"+aml.ID+"/" {
		t.Fatalf("descendant AML path not updated after move: %+v", amlAfter)
	}

	// Non-empty delete rejected.
	if err := svc.DeleteDepartment(ctx, ownerA, risk.ID); err == nil {
		t.Fatal("deleting department with children must fail")
	}

	// Member management + RBAC + API key rejection + cross-tenant isolation.
	if _, err := svc.AddDepartmentMembers(ctx, memberA, aml.ID, []string{"u-mem-a"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("non-admin AddDepartmentMembers = %v, want forbidden", err)
	}
	if _, err := svc.CreateDepartment(ctx, ownerAPIKey, DepartmentCreateInput{Name: "KeyDept"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("api_key CreateDepartment = %v, want forbidden", err)
	}
	if err := svc.DeleteDepartment(ctx, ownerB, aml.ID); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("cross-tenant DeleteDepartment = %v, want not found", err)
	}

	members, err := svc.AddDepartmentMembers(ctx, ownerA, aml.ID, []string{"u-mem-a", "u-mem-a2"})
	if err != nil || len(members) != 2 {
		t.Fatalf("AddDepartmentMembers: err=%v len=%d", err, len(members))
	}
	if err := svc.RemoveDepartmentMember(ctx, ownerA, aml.ID, "u-mem-a2"); err != nil {
		t.Fatalf("RemoveDepartmentMember: %v", err)
	}

	// Attach a folder ACL to AML, then delete AML -> ACL and members cleaned up.
	_ = db.Create(&models.FolderACLEntry{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-1", FolderID: "fld-1",
		PrincipalType: models.FolderACLPrincipalDepartment, PrincipalID: aml.ID, Role: "viewer",
	}).Error
	if err := svc.DeleteDepartment(ctx, ownerA, aml.ID); err != nil {
		t.Fatalf("DeleteDepartment AML: %v", err)
	}
	var leftoverACLs int64
	db.Model(&models.FolderACLEntry{}).Where("principal_type = ? AND principal_id = ?", "department", aml.ID).Count(&leftoverACLs)
	if leftoverACLs != 0 {
		t.Fatalf("expected 0 leftover department ACLs, got %d", leftoverACLs)
	}
	if *bumps == 0 {
		t.Fatal("expected authorization revision bumps on department mutations")
	}
}

func TestDepartmentIdPGroupSyncSCIMOIDCAndLDAP(t *testing.T) {
	svc, db, _ := setupDepartmentFixture(t)
	ctx := context.Background()
	ownerA := authz.Principal{TenantID: "tenant-a", SubjectID: "owner-a", CredentialType: "session"}
	scimPrincipal := SCIMPrincipal{TenantID: "tenant-a", TokenID: "tok-1", ActorID: "owner-a"}

	dept, err := svc.CreateDepartment(ctx, ownerA, DepartmentCreateInput{Name: "Compliance", ExternalGroupKey: "fin-compliance"})
	if err != nil {
		t.Fatalf("create bound dept: %v", err)
	}
	// Manually add u-mem-a2 so we can verify IdP sync NEVER clobbers manual assignments.
	if _, err := svc.AddDepartmentMembers(ctx, ownerA, dept.ID, []string{"u-mem-a2"}); err != nil {
		t.Fatalf("manual add: %v", err)
	}

	// 1. SCIM CreateSCIMGroup adds u-mem-a with source='scim'.
	grp, err := svc.CreateSCIMGroup(ctx, scimPrincipal, SCIMGroupInput{
		DisplayName: "fin-compliance",
		MemberIDs:   []string{"u-mem-a"},
	})
	if err != nil {
		t.Fatalf("CreateSCIMGroup: %v", err)
	}
	members, err := svc.ListDepartmentMembers(ctx, ownerA, dept.ID)
	if err != nil || len(members) != 2 {
		t.Fatalf("expected 2 members (1 manual + 1 scim), got %+v err=%v", members, err)
	}
	groups, err := svc.ListIdentityGroups(ctx, ownerA)
	if err != nil || len(groups) != 1 || groups[0].LinkedDepartmentID != dept.ID {
		t.Fatalf("ListIdentityGroups expected linked dept %s, got %+v err=%v", dept.ID, groups, err)
	}

	// 2. SCIM DeleteSCIMGroup removes SCIM-synced u-mem-a while KEEPING manual u-mem-a2!
	if err := svc.DeleteSCIMGroup(ctx, scimPrincipal, grp.ID); err != nil {
		t.Fatalf("DeleteSCIMGroup: %v", err)
	}
	membersAfterDel, err := svc.ListDepartmentMembers(ctx, ownerA, dept.ID)
	if err != nil || len(membersAfterDel) != 1 || membersAfterDel[0].UserID != "u-mem-a2" || membersAfterDel[0].Source != models.DepartmentSourceManual {
		t.Fatalf("manual member should survive SCIM group delete, got %+v", membersAfterDel)
	}

	// 3. OIDC/LDAP group sync (including LDAP DN CN extraction) adds & removes cleanly.
	if err := svc.syncUserDepartmentsFromGroups(ctx, "tenant-a", "u-mem-a", []string{"cn=fin-compliance,ou=groups,dc=corp"}, models.DepartmentSourceLDAP); err != nil {
		t.Fatalf("ldap dept sync: %v", err)
	}
	var row models.DepartmentMember
	if err := db.Where("department_id = ? AND user_id = ?", dept.ID, "u-mem-a").First(&row).Error; err != nil || row.Source != models.DepartmentSourceLDAP {
		t.Fatalf("expected ldap department member, got %+v err=%v", row, err)
	}
	// Next sync without the group removes the ldap row.
	if err := svc.syncUserDepartmentsFromGroups(ctx, "tenant-a", "u-mem-a", []string{"cn=other,dc=corp"}, models.DepartmentSourceLDAP); err != nil {
		t.Fatalf("ldap dept unsync: %v", err)
	}
	var count int64
	db.Model(&models.DepartmentMember{}).Where("department_id = ? AND user_id = ?", dept.ID, "u-mem-a").Count(&count)
	if count != 0 {
		t.Fatalf("expected stale ldap member removed, got %d", count)
	}
	_ = fmt.Sprint(count)
}

func TestDepartmentSubtreeMoveAndAPIKeyGuard(t *testing.T) {
	svc, _, _ := setupDepartmentFixture(t)
	ctx := context.Background()
	ownerA := authz.Principal{TenantID: "tenant-a", SubjectID: "owner-a", CredentialType: "session"}
	apiKey := authz.Principal{TenantID: "tenant-a", SubjectID: "owner-a", CredentialType: "api_key"}

	if _, err := svc.ListDepartments(ctx, apiKey); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("expected api_key ListDepartments forbidden, got %v", err)
	}
	if _, err := svc.ListIdentityGroups(ctx, apiKey); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("expected api_key ListIdentityGroups forbidden, got %v", err)
	}

	// Build 3-level tree: rootA -> branch -> leaf, plus rootB, then move branch under rootB.
	rootA, err := svc.CreateDepartment(ctx, ownerA, DepartmentCreateInput{Name: "RootA"})
	if err != nil {
		t.Fatalf("create RootA: %v", err)
	}
	rootB, err := svc.CreateDepartment(ctx, ownerA, DepartmentCreateInput{Name: "RootB"})
	if err != nil {
		t.Fatalf("create RootB: %v", err)
	}
	branch, err := svc.CreateDepartment(ctx, ownerA, DepartmentCreateInput{Name: "Branch", ParentID: &rootA.ID})
	if err != nil {
		t.Fatalf("create Branch: %v", err)
	}
	leaf, err := svc.CreateDepartment(ctx, ownerA, DepartmentCreateInput{Name: "Leaf", ParentID: &branch.ID})
	if err != nil {
		t.Fatalf("create Leaf: %v", err)
	}
	subB, err := svc.CreateDepartment(ctx, ownerA, DepartmentCreateInput{Name: "SubB", ParentID: &rootB.ID})
	if err != nil {
		t.Fatalf("create SubB: %v", err)
	}

	// Move Branch (depth 2 -> 3) under SubB (depth 2); Leaf must move depth 3 -> 4 in one SQL statement.
	moved, err := svc.UpdateDepartment(ctx, ownerA, branch.ID, DepartmentUpdateInput{
		ParentID:    &subB.ID,
		ParentIDSet: true,
	})
	if err != nil {
		t.Fatalf("move Branch under SubB: %v", err)
	}
	wantBranchPath := subB.Path + branch.ID + "/"
	if moved.Path != wantBranchPath || moved.Depth != 3 {
		t.Fatalf("unexpected moved branch: path=%q depth=%d", moved.Path, moved.Depth)
	}
	all, err := svc.ListDepartments(ctx, ownerA)
	if err != nil {
		t.Fatalf("ListDepartments: %v", err)
	}
	var gotLeaf DepartmentView
	for _, d := range all {
		if d.ID == leaf.ID {
			gotLeaf = d
		}
	}
	wantLeafPath := wantBranchPath + leaf.ID + "/"
	if gotLeaf.Path != wantLeafPath || gotLeaf.Depth != 4 {
		t.Fatalf("descendant leaf not rewritten by set-based UPDATE: want path=%q depth=4, got path=%q depth=%d", wantLeafPath, gotLeaf.Path, gotLeaf.Depth)
	}
}

func TestSCIMGroupRenameDetachesStaleDepartmentMembers(t *testing.T) {
	svc, db, _ := setupDepartmentFixture(t)
	ctx := context.Background()
	ownerA := authz.Principal{TenantID: "tenant-a", SubjectID: "owner-a", CredentialType: "session"}
	scimP := SCIMPrincipal{TenantID: "tenant-a", TokenID: "tok-1", ActorID: "scim:tok-1"}

	// Create two departments bound to distinct external_group_keys.
	oldDept, err := svc.CreateDepartment(ctx, ownerA, DepartmentCreateInput{Name: "Old Team", ExternalGroupKey: "team-old"})
	if err != nil {
		t.Fatalf("create oldDept: %v", err)
	}
	newDept, err := svc.CreateDepartment(ctx, ownerA, DepartmentCreateInput{Name: "New Team", ExternalGroupKey: "team-new"})
	if err != nil {
		t.Fatalf("create newDept: %v", err)
	}
	// Seed a manual member on oldDept to confirm manual assignments are never wiped.
	if _, err := svc.AddDepartmentMembers(ctx, ownerA, oldDept.ID, []string{"owner-a"}); err != nil {
		t.Fatalf("add manual member: %v", err)
	}
	// Provision SCIM group matching oldDept with u-mem-a.
	grp, err := svc.CreateSCIMGroup(ctx, scimP, SCIMGroupInput{
		DisplayName: "team-old",
		MemberIDs:   []string{"u-mem-a"},
	})
	if err != nil {
		t.Fatalf("CreateSCIMGroup: %v", err)
	}
	var cnt int64
	db.Model(&models.DepartmentMember{}).Where("department_id = ? AND user_id = ? AND source = ?", oldDept.ID, "u-mem-a", models.DepartmentSourceSCIM).Count(&cnt)
	if cnt != 1 {
		t.Fatalf("expected u-mem-a synced into oldDept, got %d", cnt)
	}

	// Rename SCIM group from team-old -> team-new.
	if _, err := svc.ReplaceSCIMGroup(ctx, scimP, grp.ID, SCIMGroupInput{
		DisplayName: "team-new",
		MemberIDs:   []string{"u-mem-a"},
	}); err != nil {
		t.Fatalf("ReplaceSCIMGroup rename: %v", err)
	}

	// u-mem-a must be detached from oldDept (scim), attached to newDept (scim),
	// and owner-a's manual membership on oldDept must remain intact!
	db.Model(&models.DepartmentMember{}).Where("department_id = ? AND user_id = ?", oldDept.ID, "u-mem-a").Count(&cnt)
	if cnt != 0 {
		t.Fatalf("expected stale SCIM member removed from oldDept after group rename, got %d", cnt)
	}
	db.Model(&models.DepartmentMember{}).Where("department_id = ? AND user_id = ? AND source = ?", newDept.ID, "u-mem-a", models.DepartmentSourceSCIM).Count(&cnt)
	if cnt != 1 {
		t.Fatalf("expected u-mem-a synced into newDept after group rename, got %d", cnt)
	}
	db.Model(&models.DepartmentMember{}).Where("department_id = ? AND user_id = ? AND source = ?", oldDept.ID, "owner-a", models.DepartmentSourceManual).Count(&cnt)
	if cnt != 1 {
		t.Fatalf("manual member on oldDept must survive SCIM group rename, got %d", cnt)
	}
}
