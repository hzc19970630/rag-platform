package identity

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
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

func TestSCIMSyncGlobalUserUnscopedAcrossTenantsAndHasSCIMUsersCache(t *testing.T) {
	db := openSCIMTestDB(t)
	tenantdb.InstallTenantScopeCallbacks(db)
	prevMode := tenantdb.CurrentRLSMode()
	_ = tenantdb.ConfigureRLSMode(string(tenantdb.RLSModeEnforce))
	t.Cleanup(func() { _ = tenantdb.ConfigureRLSMode(string(prevMode)) })

	service, _ := newSCIMTestService(t, db, "", "member")
	ctx := context.Background()

	_, rawTokA, err := service.CreateSCIMToken(ctx, authzPrincipal("owner-a", "tenant-a"), CreateSCIMTokenInput{Name: "IdP A"})
	if err != nil {
		t.Fatalf("CreateSCIMToken A: %v", err)
	}
	scimA, err := service.AuthenticateSCIMToken(ctx, rawTokA)
	if err != nil {
		t.Fatalf("AuthenticateSCIMToken A: %v", err)
	}

	// Provision shared user in tenant-a and also grant membership in tenant-b.
	shared, err := service.CreateSCIMUser(ctx, scimA, SCIMUserInput{
		UserName:    "shared@corp.test",
		Email:       "shared@corp.test",
		DisplayName: "Original Shared Name",
		Active:      boolPtr(true),
	})
	if err != nil {
		t.Fatalf("CreateSCIMUser shared: %v", err)
	}
	now := time.Now().UTC()
	if err := db.Create(&models.Membership{TenantID: "tenant-b", UserID: shared.ID, Role: "member", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed tenant-b membership: %v", err)
	}

	// Run SCIM profile edit inside tenant-a context with RLSModeEnforce callbacks active:
	// syncGlobalUserFromSCIMTx MUST see tenant-b's membership via tenantdb.Unscoped and refuse to overwrite global users row.
	tenantACtx := tenantdb.WithTenant(ctx, "tenant-a")
	if _, err := service.PatchSCIMUser(tenantACtx, scimA, shared.ID, []SCIMPatchOp{
		{Op: "replace", Path: "displayName", Value: json.RawMessage(`"Tenant-A Hijacked Name"`)},
	}); err != nil {
		t.Fatalf("PatchSCIMUser shared: %v", err)
	}
	var globalShared models.User
	if err := db.First(&globalShared, "id = ?", shared.ID).Error; err != nil {
		t.Fatalf("load global shared user: %v", err)
	}
	if globalShared.DisplayName != "Original Shared Name" {
		t.Fatalf("cross-tenant SCIM edit overwrote shared global user: got %q, want %q", globalShared.DisplayName, "Original Shared Name")
	}

	// Exclusive single-tenant user still propagates edits to global users row.
	exclusive, err := service.CreateSCIMUser(ctx, scimA, SCIMUserInput{
		UserName:    "solo@corp.test",
		Email:       "solo@corp.test",
		DisplayName: "Solo Before",
		Active:      boolPtr(true),
	})
	if err != nil {
		t.Fatalf("CreateSCIMUser exclusive: %v", err)
	}
	if _, err := service.PatchSCIMUser(tenantACtx, scimA, exclusive.ID, []SCIMPatchOp{
		{Op: "replace", Path: "displayName", Value: json.RawMessage(`"Solo After"`)},
	}); err != nil {
		t.Fatalf("PatchSCIMUser exclusive: %v", err)
	}
	var globalSolo models.User
	if err := db.First(&globalSolo, "id = ?", exclusive.ID).Error; err != nil {
		t.Fatalf("load global solo user: %v", err)
	}
	if globalSolo.DisplayName != "Solo After" {
		t.Fatalf("single-tenant SCIM edit did not sync global user: got %q, want %q", globalSolo.DisplayName, "Solo After")
	}

	// Verify positive-only caching of scim_users table presence on Service.
	freshDB := openIdentityDB(t)
	freshSvc := newIdentityAuthService(t, freshDB, nil)
	if freshSvc.hasSCIMUsersTable.Load() {
		t.Fatal("expected hasSCIMUsersTable=false before check")
	}
	if deactivated, err := freshSvc.scimUserDeactivated(ctx, "tenant-a", "u-1"); err != nil || deactivated {
		t.Fatalf("scimUserDeactivated without table = (%v, %v), want (false, nil)", deactivated, err)
	}
	if freshSvc.hasSCIMUsersTable.Load() {
		t.Fatal("missing scim_users table must not be cached as true")
	}
	if err := freshDB.AutoMigrate(&models.SCIMUser{}); err != nil {
		t.Fatalf("migrate scim_users: %v", err)
	}
	if deactivated, err := freshSvc.scimUserDeactivated(ctx, "tenant-a", "u-1"); err != nil || deactivated {
		t.Fatalf("scimUserDeactivated after migrate = (%v, %v), want (false, nil)", deactivated, err)
	}
	if !freshSvc.hasSCIMUsersTable.Load() {
		t.Fatal("expected hasSCIMUsersTable to be cached true after table discovery")
	}
}

func TestLDAPResolveNotifiesAuthzChangedAndRespectsTimeout(t *testing.T) {
	directory := &fakeLDAP{
		users: []LDAPIdentity{
			{DN: "cn=carol,ou=people,dc=example,dc=com", Username: "carol", Email: "carol@example.com", Groups: []string{"viewers"}, TenantID: "tenant-a"},
		},
		roles: map[string]string{"admins": "admin", "viewers": "viewer"},
	}
	service := newLDAPTestService(t, directory)
	bumps := 0
	service.SetAuthorizationChangedHook(func(_ context.Context, tenantID string) error {
		if tenantID == "tenant-a" {
			bumps++
		}
		return nil
	})
	ctx := context.Background()

	// 1. Initial creation notifies authz changed.
	if _, err := service.LoginLDAP(ctx, "carol", "secret", "ua", "127.0.0.1"); err != nil {
		t.Fatalf("initial LoginLDAP: %v", err)
	}
	if bumps != 1 {
		t.Fatalf("expected 1 authz bump on new LDAP membership, got %d", bumps)
	}

	// 2. Re-login with unchanged role does NOT spuriously bump authz.
	if _, err := service.LoginLDAP(ctx, "carol", "secret", "ua", "127.0.0.1"); err != nil {
		t.Fatalf("unchanged LoginLDAP: %v", err)
	}
	if bumps != 1 {
		t.Fatalf("expected no authz bump when LDAP role unchanged, got %d", bumps)
	}

	// 3. Role promotion (viewer -> admin) notifies authz changed.
	directory.users[0].Groups = []string{"admins"}
	if _, err := service.LoginLDAP(ctx, "carol", "secret", "ua", "127.0.0.1"); err != nil {
		t.Fatalf("promoted LoginLDAP: %v", err)
	}
	if bumps != 2 {
		t.Fatalf("expected 2 authz bumps after LDAP role change, got %d", bumps)
	}

	// 4. LDAPClient timeout defaults and context deadline clamping.
	client := NewLDAPClient(LDAPOptions{URL: "ldap://127.0.0.1:1", TimeoutSeconds: 0})
	if got, err := client.effectiveTimeout(context.Background()); err != nil || got != defaultLDAPTimeout {
		t.Fatalf("default effectiveTimeout = (%v, %v), want (%v, nil)", got, err, defaultLDAPTimeout)
	}
	shortCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if got, err := client.effectiveTimeout(shortCtx); err != nil || got <= 0 || got > 250*time.Millisecond {
		t.Fatalf("clamped effectiveTimeout = (%v, %v), want <= 250ms", got, err)
	}
	cancelledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := client.connect(cancelledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("connect with cancelled ctx = %v, want context.Canceled", err)
	}
}

func TestLocalAdminArgon2SemaphoreBoundsConcurrencyAndHonorsContext(t *testing.T) {
	ctx := context.Background()
	db := openLocalAdminTestDB(t)
	if _, err := BootstrapLocalAdmin(ctx, db, BootstrapLocalAdminInput{
		TenantID: "t-sem", TenantName: "Sem Bank", Email: "sem@bank.test", Password: "InitPassword#2026!",
	}); err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}
	svc := newLocalAdminService(t, db, true)

	// Fill all maxArgon2Concurrency slots to simulate saturated password verification.
	for i := 0; i < maxArgon2Concurrency; i++ {
		argon2Sem <- struct{}{}
	}
	defer func() {
		for i := 0; i < maxArgon2Concurrency; i++ {
			<-argon2Sem
		}
	}()

	shortCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := svc.LoginLocal(shortCtx, "sem@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("saturated LoginLocal = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("LoginLocal did not respect context timeout while waiting for argon2 slot: %v", elapsed)
	}
}

type fakeSCIMPGState struct {
	mu       sync.Mutex
	queries  []string
	lockKeys []string
}

type fakeSCIMPGConnector struct{ state *fakeSCIMPGState }

func (c *fakeSCIMPGConnector) Connect(context.Context) (driver.Conn, error) {
	return &fakeSCIMPGConn{state: c.state}, nil
}
func (c *fakeSCIMPGConnector) Driver() driver.Driver { return &fakeSCIMPGDriver{state: c.state} }

type fakeSCIMPGDriver struct{ state *fakeSCIMPGState }

func (d *fakeSCIMPGDriver) Open(string) (driver.Conn, error) {
	return &fakeSCIMPGConn{state: d.state}, nil
}

type fakeSCIMPGConn struct{ state *fakeSCIMPGState }

func (c *fakeSCIMPGConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *fakeSCIMPGConn) Close() error                        { return nil }
func (c *fakeSCIMPGConn) Begin() (driver.Tx, error)           { return &fakeSCIMPGTx{}, nil }
func (c *fakeSCIMPGConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.state.mu.Lock()
	c.state.queries = append(c.state.queries, query)
	if strings.Contains(query, "pg_advisory_xact_lock") && len(args) > 0 {
		if s, ok := args[0].Value.(string); ok {
			c.state.lockKeys = append(c.state.lockKeys, s)
		}
	}
	c.state.mu.Unlock()
	return driver.RowsAffected(0), nil
}
func (c *fakeSCIMPGConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.state.mu.Lock()
	c.state.queries = append(c.state.queries, query)
	c.state.mu.Unlock()
	return &fakeSCIMPGZeroRows{}, nil
}

type fakeSCIMPGTx struct{}

func (t *fakeSCIMPGTx) Commit() error   { return nil }
func (t *fakeSCIMPGTx) Rollback() error { return nil }

type fakeSCIMPGZeroRows struct{ done bool }

func (r *fakeSCIMPGZeroRows) Columns() []string { return []string{"count"} }
func (r *fakeSCIMPGZeroRows) Close() error      { return nil }
func (r *fakeSCIMPGZeroRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = int64(0)
	return nil
}

func TestSCIMSyncGlobalUserFailsClosedUnderPostgresRLSEnforce(t *testing.T) {
	prevMode := tenantdb.CurrentRLSMode()
	_ = tenantdb.ConfigureRLSMode(string(tenantdb.RLSModeEnforce))
	t.Cleanup(func() { _ = tenantdb.ConfigureRLSMode(string(prevMode)) })

	state := &fakeSCIMPGState{}
	sqlDB := sql.OpenDB(&fakeSCIMPGConnector{state: state})
	defer sqlDB.Close()

	pgDB, err := gorm.Open(postgres.New(postgres.Config{
		Conn:                 sqlDB,
		PreferSimpleProtocol: true,
	}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open fake pg: %v", err)
	}

	if err := syncGlobalUserFromSCIMTx(pgDB, "tenant-a", models.SCIMUser{
		TenantID: "tenant-a", UserID: "user-1", Email: "spoofed@evil.test", DisplayName: "Spoofed Name",
	}, time.Now().UTC()); err != nil {
		t.Fatalf("syncGlobalUserFromSCIMTx: %v", err)
	}
	if len(state.queries) != 0 {
		t.Fatalf("under Postgres RLSModeEnforce, syncGlobalUserFromSCIMTx must fail closed without touching global users, got queries=%v", state.queries)
	}
}

func TestLDAPRoleDowngradeRevokesSessionsAndProtectsLastTenantOwner(t *testing.T) {
	directory := &fakeLDAP{
		users: []LDAPIdentity{
			{DN: "cn=owner,ou=people,dc=example,dc=com", Username: "owner", Email: "owner@example.com", Groups: []string{"owners"}, TenantID: "tenant-a"},
			{DN: "cn=dana,ou=people,dc=example,dc=com", Username: "dana", Email: "dana@example.com", Groups: []string{"admins"}, TenantID: "tenant-a"},
		},
		roles: map[string]string{"owners": "owner", "admins": "admin", "viewers": "viewer"},
	}
	service := newLDAPTestService(t, directory)
	ctx := context.Background()

	// 1. Seed owner and dana (admin), and create an active session for dana.
	ownerLogin, err := service.LoginLDAP(ctx, "owner", "secret", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("owner LoginLDAP: %v", err)
	}
	danaLogin, err := service.LoginLDAP(ctx, "dana", "secret", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("dana LoginLDAP: %v", err)
	}
	oldDanaToken := danaLogin.Token

	// 2. Downgrade dana from admin -> viewer and re-login: prior admin session MUST be revoked!
	directory.users[1].Groups = []string{"viewers"}
	if _, err := service.LoginLDAP(ctx, "dana", "secret", "ua", "127.0.0.1"); err != nil {
		t.Fatalf("dana downgraded LoginLDAP: %v", err)
	}
	if _, err := service.Authenticate(ctx, oldDanaToken); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("prior admin session must be revoked on LDAP role downgrade, got err=%v", err)
	}

	// 3. Attempting to demote the sole tenant owner via LDAP group change MUST fail closed!
	directory.users[0].Groups = []string{"viewers"}
	if _, err := service.LoginLDAP(ctx, "owner", "secret", "ua", "127.0.0.1"); err == nil || !strings.Contains(err.Error(), "last tenant owner") {
		t.Fatalf("demoting last tenant owner via LDAP login = %v, want last-owner protection error", err)
	}

	// 4. Removing the sole tenant owner from LDAP directory during SyncLDAP MUST NOT remove the last owner!
	directory.users = directory.users[1:] // remove owner from LDAP
	res, err := service.SyncLDAP(ctx)
	if err != nil {
		t.Fatalf("SyncLDAP with missing sole owner: %v", err)
	}
	if res.Removed != 0 {
		t.Fatalf("SyncLDAP must skip removing the last tenant owner, got Removed=%d", res.Removed)
	}
	var ownerMembership models.Membership
	if err := service.db.First(&ownerMembership, "tenant_id = ? AND user_id = ?", "tenant-a", ownerLogin.Principal.SubjectID).Error; err != nil {
		t.Fatalf("sole tenant owner membership was wrongly deleted by SyncLDAP: %v", err)
	}
	if ownerMembership.Role != "owner" {
		t.Fatalf("sole tenant owner role changed to %q", ownerMembership.Role)
	}
}

func TestSCIMTokenServiceRejectsAPIKeysAndAlignsMembershipAdvisoryLock(t *testing.T) {
	db := openSCIMTestDB(t)
	service, _ := newSCIMTestService(t, db, "", "")
	ctx := context.Background()

	ownerSession := authz.Principal{SubjectID: "owner-a", TenantID: "tenant-a", CredentialType: "session"}
	ownerAPIKey := authz.Principal{SubjectID: "owner-a", TenantID: "tenant-a", CredentialType: "api_key"}

	created, _, err := service.CreateSCIMToken(ctx, ownerSession, CreateSCIMTokenInput{Name: "IdP"})
	if err != nil {
		t.Fatalf("session CreateSCIMToken: %v", err)
	}
	if _, _, err := service.CreateSCIMToken(ctx, ownerAPIKey, CreateSCIMTokenInput{Name: "APIKey Attempt"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("api_key CreateSCIMToken = %v, want ErrForbidden", err)
	}
	if _, err := service.ListSCIMTokens(ctx, ownerAPIKey); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("api_key ListSCIMTokens = %v, want ErrForbidden", err)
	}
	if err := service.RevokeSCIMToken(ctx, ownerAPIKey, created.ID); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("api_key RevokeSCIMToken = %v, want ErrForbidden", err)
	}

	// Verify lockSCIMTenantTx acquires "membership:<tenantID>" matching authz/ldap/accessreview.
	state := &fakeSCIMPGState{}
	sqlDB := sql.OpenDB(&fakeSCIMPGConnector{state: state})
	defer sqlDB.Close()
	pgDB, err := gorm.Open(postgres.New(postgres.Config{
		Conn:                 sqlDB,
		PreferSimpleProtocol: true,
	}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open fake pg: %v", err)
	}
	if err := lockSCIMTenantTx(pgDB, "tenant-a"); err != nil {
		t.Fatalf("lockSCIMTenantTx: %v", err)
	}
	if len(state.lockKeys) != 1 || state.lockKeys[0] != "membership:tenant-a" {
		t.Fatalf("lockSCIMTenantTx lock keys = %v, want [membership:tenant-a]", state.lockKeys)
	}
}

func TestAuthenticateAndAPIKeyThrottleLastActivityWrites(t *testing.T) {
	db := openIdentityDB(t)
	seedIdentityDB(t, db)
	service := newIdentityAuthService(t, db, nil)
	ctx := context.Background()

	// 1. Session Authenticate: fresh login sets LastSeenAt; immediate Authenticate must skip UPDATE.
	sessRes, err := service.LoginDevelopment(ctx, "owner-a", "tenant-a", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("LoginDevelopment: %v", err)
	}
	recentSeen := time.Now().Add(-10 * time.Second).UTC().Truncate(time.Second)
	if err := db.Model(&models.AuthSession{}).Where("id = ?", sessRes.Principal.CredentialID).
		Update("last_seen_at", recentSeen).Error; err != nil {
		t.Fatalf("seed recent last_seen_at: %v", err)
	}
	if _, err := service.Authenticate(ctx, sessRes.Token); err != nil {
		t.Fatalf("Authenticate recent: %v", err)
	}
	var sess models.AuthSession
	if err := db.First(&sess, "id = ?", sessRes.Principal.CredentialID).Error; err != nil {
		t.Fatalf("reload session: %v", err)
	}
	if !sess.LastSeenAt.UTC().Equal(recentSeen) {
		t.Fatalf("expected Authenticate within 1m to skip last_seen_at write: got %v, want %v", sess.LastSeenAt, recentSeen)
	}
	// Backdate last_seen_at older than 1 minute -> Authenticate must refresh it.
	staleSeen := time.Now().Add(-2 * time.Minute).UTC().Truncate(time.Second)
	if err := db.Model(&models.AuthSession{}).Where("id = ?", sessRes.Principal.CredentialID).
		Update("last_seen_at", staleSeen).Error; err != nil {
		t.Fatalf("backdate last_seen_at: %v", err)
	}
	if _, err := service.Authenticate(ctx, sessRes.Token); err != nil {
		t.Fatalf("Authenticate stale: %v", err)
	}
	if err := db.First(&sess, "id = ?", sessRes.Principal.CredentialID).Error; err != nil {
		t.Fatalf("reload stale session: %v", err)
	}
	if !sess.LastSeenAt.After(staleSeen.Add(time.Minute)) {
		t.Fatalf("expected Authenticate after 1m to refresh last_seen_at: got %v, stale %v", sess.LastSeenAt, staleSeen)
	}

	// 2. APIKey AuthenticateAPIKey: nil LastUsedAt writes immediately, within 1m skips, >1m refreshes.
	view, rawKey, err := service.CreateAPIKey(ctx, authzPrincipal("owner-a", "tenant-a"), CreateAPIKeyInput{Name: "throttle-key"})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if _, err := service.AuthenticateAPIKey(ctx, rawKey); err != nil {
		t.Fatalf("first AuthenticateAPIKey: %v", err)
	}
	var keyRow models.APIKey
	if err := db.First(&keyRow, "id = ?", view.ID).Error; err != nil || keyRow.LastUsedAt == nil {
		t.Fatalf("expected first AuthenticateAPIKey to populate last_used_at, got %+v err=%v", keyRow, err)
	}
	recentUsed := time.Now().Add(-15 * time.Second).UTC().Truncate(time.Second)
	if err := db.Model(&models.APIKey{}).Where("id = ?", view.ID).Update("last_used_at", &recentUsed).Error; err != nil {
		t.Fatalf("seed recent last_used_at: %v", err)
	}
	if _, err := service.AuthenticateAPIKey(ctx, rawKey); err != nil {
		t.Fatalf("second AuthenticateAPIKey: %v", err)
	}
	if err := db.First(&keyRow, "id = ?", view.ID).Error; err != nil || keyRow.LastUsedAt == nil || !keyRow.LastUsedAt.UTC().Equal(recentUsed) {
		t.Fatalf("expected AuthenticateAPIKey within 1m to skip last_used_at write: got %v, want %v", keyRow.LastUsedAt, recentUsed)
	}
	staleUsed := time.Now().Add(-2 * time.Minute).UTC().Truncate(time.Second)
	if err := db.Model(&models.APIKey{}).Where("id = ?", view.ID).Update("last_used_at", &staleUsed).Error; err != nil {
		t.Fatalf("backdate last_used_at: %v", err)
	}
	if _, err := service.AuthenticateAPIKey(ctx, rawKey); err != nil {
		t.Fatalf("third AuthenticateAPIKey: %v", err)
	}
	if err := db.First(&keyRow, "id = ?", view.ID).Error; err != nil || keyRow.LastUsedAt == nil || !keyRow.LastUsedAt.After(staleUsed.Add(time.Minute)) {
		t.Fatalf("expected AuthenticateAPIKey after 1m to refresh last_used_at: got %v, stale %v", keyRow.LastUsedAt, staleUsed)
	}
}

func TestDepartmentUnbindClearsExternalSourcesAndAllUnboundSyncPrunesStale(t *testing.T) {
	db := openSCIMTestDB(t)
	if err := db.AutoMigrate(&models.Department{}, &models.DepartmentMember{}); err != nil {
		t.Fatalf("migrate departments: %v", err)
	}
	service, _ := newSCIMTestService(t, db, "", "")
	ctx := context.Background()
	owner := authz.Principal{SubjectID: "owner-a", TenantID: "tenant-a", CredentialType: "session"}
	now := time.Now().UTC()

	for _, uid := range []string{"u-manual", "u-scim", "u-oidc", "u-ldap"} {
		_ = db.Create(&models.User{ID: uid, Email: uid + "@a.test", DisplayName: uid, CreatedAt: now, UpdatedAt: now}).Error
		_ = db.Create(&models.Membership{TenantID: "tenant-a", UserID: uid, Role: "member", CreatedAt: now, UpdatedAt: now}).Error
	}

	dept, err := service.CreateDepartment(ctx, owner, DepartmentCreateInput{
		Name: "Risk", ExternalGroupKey: "risk-group",
	})
	if err != nil {
		t.Fatalf("CreateDepartment: %v", err)
	}
	for _, row := range []models.DepartmentMember{
		{TenantID: "tenant-a", DepartmentID: dept.ID, UserID: "u-manual", Source: models.DepartmentSourceManual, CreatedAt: now},
		{TenantID: "tenant-a", DepartmentID: dept.ID, UserID: "u-scim", Source: models.DepartmentSourceSCIM, CreatedAt: now},
		{TenantID: "tenant-a", DepartmentID: dept.ID, UserID: "u-oidc", Source: models.DepartmentSourceOIDC, CreatedAt: now},
		{TenantID: "tenant-a", DepartmentID: dept.ID, UserID: "u-ldap", Source: models.DepartmentSourceLDAP, CreatedAt: now},
	} {
		if err := db.Create(&row).Error; err != nil {
			t.Fatalf("seed dept member %s: %v", row.UserID, err)
		}
	}

	// Clearing external_group_key must delete scim, oidc, and ldap memberships while preserving manual.
	emptyKey := ""
	if _, err := service.UpdateDepartment(ctx, owner, dept.ID, DepartmentUpdateInput{ExternalGroupKey: &emptyKey}); err != nil {
		t.Fatalf("UpdateDepartment clear external_group_key: %v", err)
	}
	var remaining []models.DepartmentMember
	if err := db.Where("tenant_id = ? AND department_id = ?", "tenant-a", dept.ID).Find(&remaining).Error; err != nil {
		t.Fatalf("load remaining dept members: %v", err)
	}
	if len(remaining) != 1 || remaining[0].UserID != "u-manual" || remaining[0].Source != models.DepartmentSourceManual {
		t.Fatalf("expected only manual member preserved after unbind, got %+v", remaining)
	}

	// Even when ZERO departments in the tenant have external_group_key set, syncUserDepartmentsFromGroups
	// must prune stale oidc/ldap rows while preserving manual rows.
	if err := db.Create(&models.DepartmentMember{
		TenantID: "tenant-a", DepartmentID: dept.ID, UserID: "u-oidc", Source: models.DepartmentSourceOIDC, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed stale oidc member: %v", err)
	}
	if err := db.Create(&models.DepartmentMember{
		TenantID: "tenant-a", DepartmentID: dept.ID, UserID: "u-ldap", Source: models.DepartmentSourceLDAP, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed stale ldap member: %v", err)
	}
	if err := service.syncUserDepartmentsFromGroups(ctx, "tenant-a", "u-oidc", []string{"risk-group"}, models.DepartmentSourceOIDC); err != nil {
		t.Fatalf("syncUserDepartmentsFromGroups oidc: %v", err)
	}
	if err := service.syncUserDepartmentsFromGroups(ctx, "tenant-a", "u-ldap", []string{"cn=risk-group,ou=groups,dc=corp"}, models.DepartmentSourceLDAP); err != nil {
		t.Fatalf("syncUserDepartmentsFromGroups ldap: %v", err)
	}
	remaining = nil
	if err := db.Where("tenant_id = ? AND department_id = ?", "tenant-a", dept.ID).Find(&remaining).Error; err != nil {
		t.Fatalf("load dept members after unbound sync: %v", err)
	}
	if len(remaining) != 1 || remaining[0].UserID != "u-manual" {
		t.Fatalf("expected stale oidc/ldap rows pruned when all departments unbound, got %+v", remaining)
	}
}

func TestSCIMSiblingGroupDeleteAndUpdateRetainsSharedDepartmentMembers(t *testing.T) {
	db := openSCIMTestDB(t)
	if err := db.AutoMigrate(&models.Department{}, &models.DepartmentMember{}); err != nil {
		t.Fatalf("migrate departments: %v", err)
	}
	service, _ := newSCIMTestService(t, db, "", "")
	ctx := context.Background()
	owner := authz.Principal{SubjectID: "owner-a", TenantID: "tenant-a", CredentialType: "session"}
	scimPrincipal := SCIMPrincipal{TenantID: "tenant-a", ActorID: "owner-a", TokenID: "tok-1"}

	dept, err := service.CreateDepartment(ctx, owner, DepartmentCreateInput{
		Name: "Engineering", ExternalGroupKey: "eng-key",
	})
	if err != nil {
		t.Fatalf("CreateDepartment: %v", err)
	}
	activeTrue := true
	mkUser := func(name string) string {
		u, err := service.CreateSCIMUser(ctx, scimPrincipal, SCIMUserInput{
			UserName: name + "@a.test", DisplayName: name, Active: &activeTrue,
		})
		if err != nil {
			t.Fatalf("CreateSCIMUser %s: %v", name, err)
		}
		return u.ID
	}
	alice := mkUser("alice")
	bob := mkUser("bob")
	carol := mkUser("carol")

	// Two sibling SCIM groups both match dept ("eng-key"):
	// g1 via displayName="eng-key", g2 via externalId="eng-key".
	g1, err := service.CreateSCIMGroup(ctx, scimPrincipal, SCIMGroupInput{
		DisplayName: "eng-key", MemberIDs: []string{alice, bob},
	})
	if err != nil {
		t.Fatalf("CreateSCIMGroup g1: %v", err)
	}
	g2, err := service.CreateSCIMGroup(ctx, scimPrincipal, SCIMGroupInput{
		DisplayName: "Engineering Alias", ExternalID: "eng-key", MemberIDs: []string{bob, carol},
	})
	if err != nil {
		t.Fatalf("CreateSCIMGroup g2: %v", err)
	}

	memberSet := func() map[string]bool {
		var rows []models.DepartmentMember
		if err := db.Where("tenant_id = ? AND department_id = ?", "tenant-a", dept.ID).Find(&rows).Error; err != nil {
			t.Fatalf("load dept members: %v", err)
		}
		out := map[string]bool{}
		for _, r := range rows {
			out[r.UserID] = true
		}
		return out
	}

	// Updating g1 to remove bob (who still belongs via g2) must retain bob in dept while keeping alice & carol.
	if _, err := service.ReplaceSCIMGroup(ctx, scimPrincipal, g1.ID, SCIMGroupInput{
		DisplayName: "eng-key", MemberIDs: []string{alice},
	}); err != nil {
		t.Fatalf("ReplaceSCIMGroup g1: %v", err)
	}
	got := memberSet()
	if !got[alice] || !got[bob] || !got[carol] {
		t.Fatalf("updating g1 stripped bob who still belongs via sibling g2: %+v", got)
	}

	// Deleting g1 must remove alice (only in g1) while retaining bob & carol (still in sibling g2).
	if err := service.DeleteSCIMGroup(ctx, scimPrincipal, g1.ID); err != nil {
		t.Fatalf("DeleteSCIMGroup g1: %v", err)
	}
	got = memberSet()
	if got[alice] || !got[bob] || !got[carol] {
		t.Fatalf("deleting g1 must remove alice and keep sibling g2 members bob & carol, got %+v", got)
	}

	// Deleting the final matching group g2 removes bob & carol cleanly.
	if err := service.DeleteSCIMGroup(ctx, scimPrincipal, g2.ID); err != nil {
		t.Fatalf("DeleteSCIMGroup g2: %v", err)
	}
	if got := memberSet(); len(got) != 0 {
		t.Fatalf("deleting final matching group should leave 0 scim dept members, got %+v", got)
	}
}

func TestOIDCLastOwnerProtectionAndUnmappedLoginRevokesAPIKeys(t *testing.T) {
	db := openIdentityDB(t)
	seedIdentityDB(t, db)
	ctx := context.Background()

	bumps := 0
	service := newIdentityAuthService(t, db, func(opts *AuthOptions) {
		opts.OIDC = OIDCOptions{
			Enabled:       true,
			Issuer:        "https://idp.example.test",
			ClientID:      "client-1",
			ClientSecret:  "secret",
			RedirectURL:   "http://localhost/callback",
			TenantClaim:   "tenant_id",
			EmailClaim:    "email",
			NameClaim:     "name",
			GroupRoleMap:  "owners=owner;viewers=viewer",
			AutoProvision: false,
		}
	})
	service.SetAuthorizationChangedHook(func(context.Context, string) error {
		bumps++
		return nil
	})

	// Seed an active session and active API keys for owner-a (sole owner of tenant-a) and another user.
	ownerSession, err := service.LoginDevelopment(ctx, "owner-a", "tenant-a", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("LoginDevelopment owner-a: %v", err)
	}
	ownerKeyView, ownerRawKey, err := service.CreateAPIKey(ctx, authzPrincipal("owner-a", "tenant-a"), CreateAPIKeyInput{Name: "owner-api-key"})
	if err != nil {
		t.Fatalf("CreateAPIKey owner-a: %v", err)
	}
	otherKeyView, otherRawKey, err := service.CreateAPIKey(ctx, authzPrincipal("owner-a", "tenant-a"), CreateAPIKeyInput{Name: "other-tenant-key"})
	if err != nil {
		t.Fatalf("CreateAPIKey other: %v", err)
	}
	// Move second key to tenant-42 to verify tenant isolation of revocation.
	if err := db.Model(&models.APIKey{}).Where("id = ?", otherKeyView.ID).Update("tenant_id", "tenant-42").Error; err != nil {
		t.Fatalf("move key to tenant-42: %v", err)
	}
	// Link owner-a to OIDC subject.
	if err := db.Model(&models.User{}).Where("id = ?", "owner-a").
		Updates(map[string]any{"oidc_issuer": "https://idp.example.test", "oidc_subject": "sub-owner-a"}).Error; err != nil {
		t.Fatalf("link owner-a oidc: %v", err)
	}

	// 1. Sole tenant owner cannot be demoted via OIDC group role mapping -> ErrConflict, no session revoked, no revision bump.
	_, _, err = service.resolveOIDCUserWithMetadata(ctx, OIDCIdentity{
		Issuer: "https://idp.example.test", Subject: "sub-owner-a", Email: "owner@a.test", EmailVerified: true,
		TenantID: "tenant-a", Groups: []string{"viewers"},
	}, "ua", "127.0.0.1")
	if !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("sole owner OIDC demotion = %v, want ErrConflict", err)
	}
	var m models.Membership
	if err := db.First(&m, "tenant_id = ? AND user_id = ?", "tenant-a", "owner-a").Error; err != nil || m.Role != "owner" {
		t.Fatalf("sole owner role changed unexpectedly: %+v err=%v", m, err)
	}
	if _, err := service.Authenticate(ctx, ownerSession.Token); err != nil {
		t.Fatalf("sole owner session must remain active after rejected demotion: %v", err)
	}
	if bumps != 0 {
		t.Fatalf("rejected demotion must not bump authorization revision, got %d", bumps)
	}

	// 2. Live-role race check: if live role in DB already matches nextRole, syncOIDCMembershipRole returns changed=false.
	staleCopy := models.Membership{TenantID: "tenant-a", UserID: "owner-a", Role: "admin"}
	changed, err := service.syncOIDCMembershipRole(ctx, &staleCopy, "owner", "ua", "127.0.0.1")
	if err != nil || changed || staleCopy.Role != "owner" {
		t.Fatalf("syncOIDCMembershipRole matching live role = (changed=%v, role=%q, err=%v), want (false, owner, nil)", changed, staleCopy.Role, err)
	}

	// 3. Unmapped OIDC login must revoke active tenant-a sessions AND active tenant-a API keys while keeping tenant-42 key intact.
	_, _, err = service.resolveOIDCUserWithMetadata(ctx, OIDCIdentity{
		Issuer: "https://idp.example.test", Subject: "sub-owner-a", Email: "owner@a.test", EmailVerified: true,
		TenantID: "tenant-a", Groups: []string{"unmapped-group"},
	}, "ua", "127.0.0.1")
	if !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("unmapped OIDC login = %v, want ErrForbidden", err)
	}
	if _, err := service.Authenticate(ctx, ownerSession.Token); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("session must be revoked after unmapped OIDC login, got %v", err)
	}
	if _, err := service.AuthenticateAPIKey(ctx, ownerRawKey); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("API key must be revoked after unmapped OIDC login, got %v", err)
	}
	var keyRow models.APIKey
	if err := db.First(&keyRow, "id = ?", ownerKeyView.ID).Error; err != nil || keyRow.RevokedAt == nil {
		t.Fatalf("expected owner-a tenant-a API key revoked_at set, got %+v err=%v", keyRow, err)
	}
	var otherKeyRow models.APIKey
	if err := db.First(&otherKeyRow, "id = ?", otherKeyView.ID).Error; err != nil || otherKeyRow.RevokedAt != nil {
		t.Fatalf("expected tenant-42 API key preserved, got %+v err=%v", otherKeyRow, err)
	}
	_ = otherRawKey
}
