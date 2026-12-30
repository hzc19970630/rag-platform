package identity

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openIsolatedIdentitySQLite(t *testing.T, name string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s_%s?mode=memory&cache=shared", t.Name(), name)), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite %s: %v", name, err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.AuthSession{}, &models.APIKey{}, &models.AuditLog{},
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Folder{}, &models.FolderACLEntry{},
		&models.SCIMToken{}, &models.SCIMUser{}, &models.SCIMGroup{}, &models.SCIMGroupMember{},
		&models.Department{}, &models.DepartmentMember{},
	); err != nil {
		t.Fatalf("automigrate %s: %v", name, err)
	}
	now := time.Now().UTC()
	_ = db.Create(&models.Tenant{ID: "tenant-a", Name: "Tenant A", CreatedAt: now}).Error
	_ = db.Create(&models.User{ID: "owner-a", Email: "owner@a.test", DisplayName: "Owner A", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.User{ID: "member-a", Email: "member@a.test", DisplayName: "Member A", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.Membership{TenantID: "tenant-a", UserID: "owner-a", Role: "owner", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.Membership{TenantID: "tenant-a", UserID: "member-a", Role: "member", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.KnowledgeBase{ID: "kb-a", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB A", CreatedAt: now, UpdatedAt: now}).Error
	return db
}

// TestSetRuntimeDBRoutesGovernanceCRUDWhileKeepingAuthOnMaintenanceDB uses two
// physically distinct SQLite databases (maintenance vs runtime) so any query
// routed to the wrong handle is immediately caught by row-count assertions.
func TestSetRuntimeDBRoutesGovernanceCRUDWhileKeepingAuthOnMaintenanceDB(t *testing.T) {
	maintDB := openIsolatedIdentitySQLite(t, "maint")
	runtimeDB := openIsolatedIdentitySQLite(t, "runtime")

	svc, err := NewService(maintDB, AuthOptions{
		SigningKeys:       []string{"test:secret"},
		ActiveKeyID:       "test",
		SessionTTLSeconds: 3600,
		APIKeyPepper:      "pepper",
		DevAuthEnabled:    true,
		SCIM:              SCIMOptions{Enabled: true, DefaultRole: "member"},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	// Default falls back to s.db.
	if svc.tenantDB() != maintDB {
		t.Fatal("expected tenantDB() to default to maintenance DB when runtimeDB is nil")
	}
	svc.SetRuntimeDB(runtimeDB)
	if svc.tenantDB() != runtimeDB {
		t.Fatal("expected tenantDB() to return runtimeDB after SetRuntimeDB")
	}

	ctx := context.Background()
	owner := authz.Principal{TenantID: "tenant-a", SubjectID: "owner-a", CredentialType: "session"}

	// 1. Pre-tenant Login + Authenticate + Refresh stay on maintenance DB (s.db).
	session, err := svc.LoginDevelopment(ctx, "owner-a", "tenant-a", "test-ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("LoginDevelopment: %v", err)
	}
	if principal, err := svc.Authenticate(ctx, session.Token); err != nil || principal.SubjectID != "owner-a" {
		t.Fatalf("Authenticate = (%+v, %v), want owner-a", principal, err)
	}
	var maintSessions, runtimeSessions int64
	maintDB.Model(&models.AuthSession{}).Count(&maintSessions)
	runtimeDB.Model(&models.AuthSession{}).Count(&runtimeSessions)
	if maintSessions != 1 || runtimeSessions != 0 {
		t.Fatalf("session routing wrong: maint=%d runtime=%d (want 1, 0)", maintSessions, runtimeSessions)
	}

	// 2. APIKey CRUD routes through runtimeDB (FORCE RLS rag_app).
	keyView, _, err := svc.CreateAPIKey(ctx, owner, CreateAPIKeyInput{
		Name:             "Runtime Key",
		KnowledgeBaseIDs: []string{"kb-a"},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	keys, err := svc.ListAPIKeys(ctx, owner)
	if err != nil || len(keys) != 1 || keys[0].ID != keyView.ID {
		t.Fatalf("ListAPIKeys = (%+v, %v), want 1 runtime key", keys, err)
	}
	if err := svc.RevokeAPIKey(ctx, owner, keyView.ID); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}
	var maintKeys, runtimeKeys int64
	maintDB.Model(&models.APIKey{}).Count(&maintKeys)
	runtimeDB.Model(&models.APIKey{}).Count(&runtimeKeys)
	if maintKeys != 0 || runtimeKeys != 1 {
		t.Fatalf("api_keys routing wrong: maint=%d runtime=%d (want 0, 1)", maintKeys, runtimeKeys)
	}

	// 3. SCIM Token CRUD routes through runtimeDB while AuthenticateSCIMToken stays on maintDB.
	tokView, _, err := svc.CreateSCIMToken(ctx, owner, CreateSCIMTokenInput{Name: "Runtime SCIM"})
	if err != nil {
		t.Fatalf("CreateSCIMToken: %v", err)
	}
	toks, err := svc.ListSCIMTokens(ctx, owner)
	if err != nil || len(toks) != 1 || toks[0].ID != tokView.ID {
		t.Fatalf("ListSCIMTokens = (%+v, %v), want 1 runtime token", toks, err)
	}
	if err := svc.RevokeSCIMToken(ctx, owner, tokView.ID); err != nil {
		t.Fatalf("RevokeSCIMToken: %v", err)
	}
	var maintSCIMToks, runtimeSCIMToks int64
	maintDB.Model(&models.SCIMToken{}).Count(&maintSCIMToks)
	runtimeDB.Model(&models.SCIMToken{}).Count(&runtimeSCIMToks)
	if maintSCIMToks != 0 || runtimeSCIMToks != 1 {
		t.Fatalf("scim_tokens routing wrong: maint=%d runtime=%d (want 0, 1)", maintSCIMToks, runtimeSCIMToks)
	}

	// 4. SCIM User & Group CRUD routes through runtimeDB.
	scimP := SCIMPrincipal{TokenID: tokView.ID, TenantID: "tenant-a", ActorID: "owner-a"}
	scimUser, err := svc.CreateSCIMUser(ctx, scimP, SCIMUserInput{
		UserName:    "scim-runtime@a.test",
		Email:       "scim-runtime@a.test",
		DisplayName: "SCIM Runtime",
		Active:      boolPtr(true),
	})
	if err != nil {
		t.Fatalf("CreateSCIMUser: %v", err)
	}
	if _, err := svc.GetSCIMUser(ctx, scimP, scimUser.ID); err != nil {
		t.Fatalf("GetSCIMUser: %v", err)
	}
	if _, err := svc.PatchSCIMUser(ctx, scimP, scimUser.ID, []SCIMPatchOp{
		{Op: "replace", Path: "displayName", Value: json.RawMessage(`"SCIM Runtime Updated"`)},
	}); err != nil {
		t.Fatalf("PatchSCIMUser: %v", err)
	}
	scimGroup, err := svc.CreateSCIMGroup(ctx, scimP, SCIMGroupInput{
		DisplayName: "Runtime Group",
		MemberIDs:   []string{scimUser.ID},
	})
	if err != nil {
		t.Fatalf("CreateSCIMGroup: %v", err)
	}
	if groups, err := svc.ListIdentityGroups(ctx, owner); err != nil || len(groups) != 1 || groups[0].ID != scimGroup.ID {
		t.Fatalf("ListIdentityGroups = (%+v, %v), want 1 runtime group", groups, err)
	}
	var maintSCIMUsers, runtimeSCIMUsers, maintSCIMGroups, runtimeSCIMGroups int64
	maintDB.Model(&models.SCIMUser{}).Count(&maintSCIMUsers)
	runtimeDB.Model(&models.SCIMUser{}).Count(&runtimeSCIMUsers)
	maintDB.Model(&models.SCIMGroup{}).Count(&maintSCIMGroups)
	runtimeDB.Model(&models.SCIMGroup{}).Count(&runtimeSCIMGroups)
	if maintSCIMUsers != 0 || runtimeSCIMUsers != 1 || maintSCIMGroups != 0 || runtimeSCIMGroups != 1 {
		t.Fatalf("SCIM user/group routing wrong: maintUsers=%d runtimeUsers=%d maintGroups=%d runtimeGroups=%d",
			maintSCIMUsers, runtimeSCIMUsers, maintSCIMGroups, runtimeSCIMGroups)
	}

	// 5. Department & DepartmentMember CRUD routes through runtimeDB.
	dept, err := svc.CreateDepartment(ctx, owner, DepartmentCreateInput{Name: "Runtime Eng"})
	if err != nil {
		t.Fatalf("CreateDepartment: %v", err)
	}
	if _, err := svc.AddDepartmentMembers(ctx, owner, dept.ID, []string{"member-a"}); err != nil {
		t.Fatalf("AddDepartmentMembers: %v", err)
	}
	if depts, err := svc.ListDepartments(ctx, owner); err != nil || len(depts) != 1 || depts[0].MemberCount != 1 {
		t.Fatalf("ListDepartments = (%+v, %v), want 1 runtime dept with 1 member", depts, err)
	}
	if err := svc.RemoveDepartmentMember(ctx, owner, dept.ID, "member-a"); err != nil {
		t.Fatalf("RemoveDepartmentMember: %v", err)
	}
	if err := svc.DeleteDepartment(ctx, owner, dept.ID); err != nil {
		t.Fatalf("DeleteDepartment: %v", err)
	}
	var maintDepts, runtimeDepts int64
	maintDB.Model(&models.AuditLog{}).Where("resource_type = ?", "department").Count(&maintDepts)
	runtimeDB.Model(&models.AuditLog{}).Where("resource_type = ?", "department").Count(&runtimeDepts)
	if maintDepts != 0 || runtimeDepts == 0 {
		t.Fatalf("department audit routing wrong: maint=%d runtime=%d (want 0, >0)", maintDepts, runtimeDepts)
	}

	// Nil receiver guards must not panic.
	var nilSvc *Service
	nilSvc.SetRuntimeDB(runtimeDB)
	if nilSvc.tenantDB() != nil {
		t.Fatal("nil service tenantDB() should return nil")
	}
}
