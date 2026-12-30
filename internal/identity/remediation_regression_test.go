package identity

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

func TestListAPIKeysEnforcesTenantAdminRole(t *testing.T) {
	db := openIdentityDB(t)
	seedIdentityDB(t, db)
	service := newIdentityAuthService(t, db, nil)
	ctx := context.Background()

	owner := authz.Principal{SubjectID: "owner-a", TenantID: "tenant-a", CredentialType: "session"}
	viewer := authz.Principal{SubjectID: "viewer-a", TenantID: "tenant-a", CredentialType: "session"}
	ghost := authz.Principal{SubjectID: "ghost", TenantID: "tenant-a", CredentialType: "session"}
	apiKeyCaller := authz.Principal{SubjectID: "owner-a", TenantID: "tenant-a", CredentialType: "api_key"}

	if _, _, err := service.CreateAPIKey(ctx, owner, CreateAPIKeyInput{Name: "ops-key"}); err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if _, err := service.ListAPIKeys(ctx, viewer); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("viewer ListAPIKeys = %v, want ErrForbidden", err)
	}
	if _, err := service.ListAPIKeys(ctx, ghost); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("ghost ListAPIKeys = %v, want ErrForbidden", err)
	}
	if _, err := service.ListAPIKeys(ctx, apiKeyCaller); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("api_key ListAPIKeys = %v, want ErrForbidden", err)
	}
	keys, err := service.ListAPIKeys(ctx, owner)
	if err != nil || len(keys) != 1 {
		t.Fatalf("owner ListAPIKeys = (%+v, %v)", keys, err)
	}
}

func TestLocalAdminPasswordChangesRevokeAPIKeysAndKillSwitchBlocksAPIKeys(t *testing.T) {
	ctx := context.Background()
	db := openLocalAdminTestDB(t)
	if err := db.AutoMigrate(&models.APIKey{}); err != nil {
		t.Fatalf("migrate api_keys: %v", err)
	}

	boot, err := BootstrapLocalAdmin(ctx, db, BootstrapLocalAdminInput{
		TenantID: "t-local", TenantName: "Local Bank", Email: "local@bank.test",
		DisplayName: "Break Glass", Password: "InitPassword#2026!",
	})
	if err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}

	enabledSvc := newLocalAdminService(t, db, true)
	disabledSvc := newLocalAdminService(t, db, false)

	sess, err := enabledSvc.LoginLocal(ctx, "local@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("LoginLocal: %v", err)
	}

	// Create an API key as local admin before changing password.
	_, rawKey1, err := enabledSvc.CreateAPIKey(ctx, sess.Principal, CreateAPIKeyInput{Name: "key-before-change"})
	if err != nil {
		t.Fatalf("CreateAPIKey 1: %v", err)
	}
	// When LOCAL_ADMIN_LOGIN_ENABLED=false, AuthenticateAPIKey MUST reject local-admin API keys!
	if _, err := disabledSvc.AuthenticateAPIKey(ctx, rawKey1); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("disabled AuthenticateAPIKey for local admin = %v, want ErrUnauthenticated", err)
	}
	// When enabled, it authenticates and preserves AuthSource="local".
	p1, err := enabledSvc.AuthenticateAPIKey(ctx, rawKey1)
	if err != nil || p1.AuthSource != models.AuthSourceLocal {
		t.Fatalf("enabled AuthenticateAPIKey = (%+v, %v)", p1, err)
	}

	// ChangeLocalPassword MUST revoke rawKey1!
	rotated, err := enabledSvc.ChangeLocalPassword(ctx, sess.Principal, "InitPassword#2026!", "RotatedStrong#2026!", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("ChangeLocalPassword: %v", err)
	}
	if _, err := enabledSvc.AuthenticateAPIKey(ctx, rawKey1); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("rawKey1 must be revoked after ChangeLocalPassword, got %v", err)
	}

	// Create a second API key, then call ResetLocalAdminPassword -> MUST revoke rawKey2!
	_, rawKey2, err := enabledSvc.CreateAPIKey(ctx, rotated.Principal, CreateAPIKeyInput{Name: "key-before-reset"})
	if err != nil {
		t.Fatalf("CreateAPIKey 2: %v", err)
	}
	if _, err := enabledSvc.AuthenticateAPIKey(ctx, rawKey2); err != nil {
		t.Fatalf("rawKey2 should be valid before reset: %v", err)
	}
	// Also seed an orphaned API key created by the same local admin in another tenant without membership;
	// ResetLocalAdminPassword must revoke ALL API keys owned by this user across tenants!
	now := time.Now().UTC()
	if err := db.Create(&models.APIKey{
		ID: "key-orphan-tenant", TenantID: "t-removed", CreatedBy: boot.UserID, Name: "Orphan Key",
		KeyPrefix: "rk_orph1", KeyHash: "orphan_hash", Capabilities: `["knowledge_base:read"]`, KnowledgeBaseIDs: `[]`,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed orphan api key: %v", err)
	}
	if _, err := ResetLocalAdminPassword(ctx, db, "local@bank.test", "ResetStrong#2027!", 12); err != nil {
		t.Fatalf("ResetLocalAdminPassword: %v", err)
	}
	if _, err := enabledSvc.AuthenticateAPIKey(ctx, rawKey2); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("rawKey2 must be revoked after ResetLocalAdminPassword, got %v", err)
	}
	var orphanKey models.APIKey
	if err := db.First(&orphanKey, "id = ?", "key-orphan-tenant").Error; err != nil || orphanKey.RevokedAt == nil {
		t.Fatalf("orphaned API key in removed tenant must also be revoked on reset: %+v err=%v", orphanKey, err)
	}
	_ = boot
}

func TestAuthenticateAPIKeyRejectsSCIMDeactivatedUser(t *testing.T) {
	db := openSCIMTestDB(t)
	service, _ := newSCIMTestService(t, db, "", "admin")
	ctx := context.Background()

	owner := authz.Principal{SubjectID: "owner-a", TenantID: "tenant-a", CredentialType: "session"}
	_, rawKey, err := service.CreateAPIKey(ctx, owner, CreateAPIKeyInput{Name: "owner-key"})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	// Simulate an active API key row whose owner is marked active=false in scim_users.
	now := time.Now().UTC()
	if err := db.Create(&models.SCIMUser{
		TenantID: "tenant-a", UserID: "owner-a", UserName: "owner-a@example.test",
		Email: "owner-a@example.test", Active: false, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed deactivated scim user: %v", err)
	}
	if _, err := service.AuthenticateAPIKey(ctx, rawKey); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("AuthenticateAPIKey for SCIM-deactivated user = %v, want ErrUnauthenticated", err)
	}
}

func TestSCIMDeactivationCleansLegacyFolderACLDocumentSourceACLAndGroupMembers(t *testing.T) {
	db := openSCIMTestDB(t)
	if err := db.AutoMigrate(&models.Document{}, &models.DocumentSourceACL{}, &models.Department{}, &models.DepartmentMember{}); err != nil {
		t.Fatalf("migrate extra tables: %v", err)
	}
	service, _ := newSCIMTestService(t, db, "Auditors=viewer", "")
	ctx := context.Background()

	_, rawTok, err := service.CreateSCIMToken(ctx, authzPrincipal("owner-a", "tenant-a"), CreateSCIMTokenInput{Name: "IdP"})
	if err != nil {
		t.Fatalf("CreateSCIMToken: %v", err)
	}
	scimP, err := service.AuthenticateSCIMToken(ctx, rawTok)
	if err != nil {
		t.Fatalf("AuthenticateSCIMToken: %v", err)
	}
	user, err := service.CreateSCIMUser(ctx, scimP, SCIMUserInput{UserName: "bob@corp.test", Active: boolPtr(true)})
	if err != nil {
		t.Fatalf("CreateSCIMUser: %v", err)
	}
	grp, err := service.CreateSCIMGroup(ctx, scimP, SCIMGroupInput{DisplayName: "Auditors", MemberIDs: []string{user.ID}})
	if err != nil {
		t.Fatalf("CreateSCIMGroup: %v", err)
	}

	now := time.Now().UTC()
	// Seed legacy folder ACL (principal_type = '', folder_id = ''), document_source_acl for user, and document_source_acl for group.
	if err := db.Create(&models.FolderACLEntry{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: "", PrincipalType: "", PrincipalID: "", UserID: user.ID, Role: "viewer", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed legacy folder acl: %v", err)
	}
	if err := db.Create(&models.DocumentSourceACL{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-1", ConnectorID: "conn-1",
		PrincipalType: models.FolderACLPrincipalUser, PrincipalID: user.ID, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed user document source acl: %v", err)
	}
	if err := db.Create(&models.DocumentSourceACL{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-2", ConnectorID: "conn-1",
		PrincipalType: models.FolderACLPrincipalGroup, PrincipalID: grp.ID, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed group document source acl: %v", err)
	}

	// Deactivate user via active=false -> cleans legacy folder ACL, document_source_acls, AND scim_group_members!
	if _, err := service.PatchSCIMUser(ctx, scimP, user.ID, []SCIMPatchOp{
		{Op: "replace", Path: "active", Value: json.RawMessage("false")},
	}); err != nil {
		t.Fatalf("deactivate user: %v", err)
	}
	var legacyACLCount, userSrcACLCount, scimGrpMemCount int64
	db.Model(&models.FolderACLEntry{}).Where("tenant_id = ? AND user_id = ?", "tenant-a", user.ID).Count(&legacyACLCount)
	db.Model(&models.DocumentSourceACL{}).Where("tenant_id = ? AND principal_type = ? AND principal_id = ?", "tenant-a", models.FolderACLPrincipalUser, user.ID).Count(&userSrcACLCount)
	db.Model(&models.SCIMGroupMember{}).Where("tenant_id = ? AND user_id = ?", "tenant-a", user.ID).Count(&scimGrpMemCount)
	if legacyACLCount != 0 || userSrcACLCount != 0 || scimGrpMemCount != 0 {
		t.Fatalf("SCIM active=false left stale grants: legacyFolder=%d docSourceACL=%d scimGroupMember=%d", legacyACLCount, userSrcACLCount, scimGrpMemCount)
	}

	// Deleting SCIM group cleans group's DocumentSourceACL rows too!
	if err := service.DeleteSCIMGroup(ctx, scimP, grp.ID); err != nil {
		t.Fatalf("DeleteSCIMGroup: %v", err)
	}
	var grpSrcACLCount int64
	db.Model(&models.DocumentSourceACL{}).Where("tenant_id = ? AND principal_type = ? AND principal_id = ?", "tenant-a", models.FolderACLPrincipalGroup, grp.ID).Count(&grpSrcACLCount)
	if grpSrcACLCount != 0 {
		t.Fatalf("DeleteSCIMGroup left %d document_source_acls rows", grpSrcACLCount)
	}

	// DeleteDepartment cleans department's DocumentSourceACL rows too!
	owner := authz.Principal{SubjectID: "owner-a", TenantID: "tenant-a", CredentialType: "session"}
	dept, err := service.CreateDepartment(ctx, owner, DepartmentCreateInput{Name: "Risk"})
	if err != nil {
		t.Fatalf("CreateDepartment: %v", err)
	}
	if err := db.Create(&models.DocumentSourceACL{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-3", ConnectorID: "conn-1",
		PrincipalType: models.FolderACLPrincipalDepartment, PrincipalID: dept.ID, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed dept document source acl: %v", err)
	}
	if err := service.DeleteDepartment(ctx, owner, dept.ID); err != nil {
		t.Fatalf("DeleteDepartment: %v", err)
	}
	var deptSrcACLCount int64
	db.Model(&models.DocumentSourceACL{}).Where("tenant_id = ? AND principal_type = ? AND principal_id = ?", "tenant-a", models.FolderACLPrincipalDepartment, dept.ID).Count(&deptSrcACLCount)
	if deptSrcACLCount != 0 {
		t.Fatalf("DeleteDepartment left %d document_source_acls rows", deptSrcACLCount)
	}
}

func TestLDAPDeprovisioningCleansAllAccessTablesAndNotifiesAuthz(t *testing.T) {
	directory := &fakeLDAP{
		users: []LDAPIdentity{
			{DN: "cn=alice,ou=people,dc=example,dc=com", Username: "alice", Email: "alice@example.com", Groups: []string{"admins"}, TenantID: "tenant-a"},
			{DN: "cn=bob,ou=people,dc=example,dc=com", Username: "bob", Email: "bob@example.com", Groups: []string{"viewers"}, TenantID: "tenant-a"},
		},
		roles: map[string]string{"admins": "admin", "viewers": "viewer"},
	}
	service := newLDAPTestService(t, directory)
	if err := service.db.AutoMigrate(
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Folder{}, &models.FolderACLEntry{},
		&models.Document{}, &models.DocumentSourceACL{},
		&models.Department{}, &models.DepartmentMember{},
		&models.APIKey{},
	); err != nil {
		t.Fatalf("automigrate ldap deprovision tables: %v", err)
	}
	bumps := 0
	service.SetAuthorizationChangedHook(func(_ context.Context, tenantID string) error {
		if tenantID == "tenant-a" {
			bumps++
		}
		return nil
	})

	ctx := context.Background()
	if _, err := service.SyncLDAP(ctx); err != nil {
		t.Fatalf("first SyncLDAP: %v", err)
	}
	var bob models.User
	if err := service.db.First(&bob, "email = ?", "bob@example.com").Error; err != nil {
		t.Fatalf("load bob: %v", err)
	}
	now := time.Now().UTC()
	if _, err := service.LoginLDAP(ctx, "bob", "secret", "ua", "127.0.0.1"); err != nil {
		t.Fatalf("bob login: %v", err)
	}
	for _, seed := range []any{
		&models.KnowledgeBase{ID: "kb-1", TenantID: "tenant-a", OwnerID: bob.ID, Name: "KB 1", CreatedAt: now, UpdatedAt: now},
		&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-1", UserID: bob.ID, Role: "editor", CreatedAt: now, UpdatedAt: now},
		&models.FolderACLEntry{TenantID: "tenant-a", KnowledgeBaseID: "kb-1", FolderID: "f-1", PrincipalType: "user", PrincipalID: bob.ID, UserID: bob.ID, Role: "editor", CreatedAt: now, UpdatedAt: now},
		&models.DocumentSourceACL{TenantID: "tenant-a", KnowledgeBaseID: "kb-1", DocumentID: "doc-1", ConnectorID: "c-1", PrincipalType: "user", PrincipalID: bob.ID, CreatedAt: now},
		&models.DepartmentMember{TenantID: "tenant-a", DepartmentID: "dept-1", UserID: bob.ID, Source: "ldap", CreatedAt: now},
		&models.APIKey{ID: "key-bob", TenantID: "tenant-a", CreatedBy: bob.ID, Name: "Bob Key", KeyPrefix: "rk_bob1", KeyHash: "h", Capabilities: `["knowledge_base:read"]`, KnowledgeBaseIDs: `[]`, CreatedAt: now, UpdatedAt: now},
	} {
		if err := service.db.Create(seed).Error; err != nil {
			t.Fatalf("seed %T: %v", seed, err)
		}
	}

	// Remove bob from LDAP and sync.
	directory.users = directory.users[:1]
	res, err := service.SyncLDAP(ctx)
	if err != nil || res.Removed != 1 {
		t.Fatalf("second SyncLDAP = (%+v, %v)", res, err)
	}
	if bumps == 0 {
		t.Fatal("expected authz revision bump hook to fire on LDAP deprovisioning")
	}

	var kbCnt, fldCnt, srcCnt, deptCnt, memCnt, activeSess, activeKeys int64
	service.db.Model(&models.KnowledgeBaseMember{}).Where("user_id = ?", bob.ID).Count(&kbCnt)
	service.db.Model(&models.FolderACLEntry{}).Where("tenant_id = ? AND user_id = ?", "tenant-a", bob.ID).Count(&fldCnt)
	service.db.Model(&models.DocumentSourceACL{}).Where("tenant_id = ? AND principal_id = ?", "tenant-a", bob.ID).Count(&srcCnt)
	service.db.Model(&models.DepartmentMember{}).Where("tenant_id = ? AND user_id = ?", "tenant-a", bob.ID).Count(&deptCnt)
	service.db.Model(&models.Membership{}).Where("tenant_id = ? AND user_id = ?", "tenant-a", bob.ID).Count(&memCnt)
	service.db.Model(&models.AuthSession{}).Where("tenant_id = ? AND user_id = ? AND revoked_at IS NULL", "tenant-a", bob.ID).Count(&activeSess)
	service.db.Model(&models.APIKey{}).Where("tenant_id = ? AND created_by = ? AND revoked_at IS NULL", "tenant-a", bob.ID).Count(&activeKeys)
	if kbCnt != 0 || fldCnt != 0 || srcCnt != 0 || deptCnt != 0 || memCnt != 0 || activeSess != 0 || activeKeys != 0 {
		t.Fatalf("incomplete LDAP deprovisioning: kb=%d fld=%d src=%d dept=%d mem=%d sess=%d keys=%d",
			kbCnt, fldCnt, srcCnt, deptCnt, memCnt, activeSess, activeKeys)
	}
}

func TestSCIMFilterRejectsOversizedRawFilterBeforeTokenizing(t *testing.T) {
	huge := `userName eq "` + strings.Repeat("a", scimMaxFilterLength+10) + `"`
	_, _, err := buildSCIMFilterSQL(huge, scimUserFilterColumns)
	if err == nil {
		t.Fatal("expected oversized SCIM filter to be rejected")
	}
	var scimErr *SCIMError
	if !errors.As(err, &scimErr) || scimErr.Status != http.StatusBadRequest || scimErr.SCIMType != "invalidFilter" {
		t.Fatalf("oversized filter err = %v, want 400 invalidFilter", err)
	}
	// Whitespace-padded DoS string also rejected before scanning.
	wsHuge := strings.Repeat(" ", scimMaxFilterLength+1)
	if _, _, err := buildSCIMFilterSQL(wsHuge, scimUserFilterColumns); err == nil {
		t.Fatal("expected oversized whitespace SCIM filter to be rejected")
	}
}
