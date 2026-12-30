package identity

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

func openSCIMTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := openIdentityDB(t)
	if err := db.AutoMigrate(
		&models.SCIMToken{},
		&models.SCIMUser{},
		&models.SCIMGroup{},
		&models.SCIMGroupMember{},
		&models.KnowledgeBaseMember{},
		&models.Folder{},
		&models.FolderACLEntry{},
	); err != nil {
		t.Fatalf("migrate scim tables: %v", err)
	}
	seedIdentityDB(t, db)
	if err := db.Create(&models.Tenant{ID: "tenant-b", Name: "Tenant B"}).Error; err != nil {
		t.Fatalf("seed tenant-b: %v", err)
	}
	if err := db.Create(&models.User{ID: "owner-b", Email: "owner-b@example.test", DisplayName: "Owner B"}).Error; err != nil {
		t.Fatalf("seed owner-b: %v", err)
	}
	if err := db.Create(&models.Membership{TenantID: "tenant-b", UserID: "owner-b", Role: "owner"}).Error; err != nil {
		t.Fatalf("seed owner-b membership: %v", err)
	}
	return db
}

func newSCIMTestService(t *testing.T, db *gorm.DB, groupRoleMap, defaultRole string) (*Service, *int) {
	t.Helper()
	bumps := 0
	service := newIdentityAuthService(t, db, func(opts *AuthOptions) {
		opts.SCIM = SCIMOptions{
			Enabled:      true,
			GroupRoleMap: groupRoleMap,
			DefaultRole:  defaultRole,
		}
	})
	service.SetAuthorizationChangedHook(func(_ context.Context, _ string) error {
		bumps++
		return nil
	})
	return service, &bumps
}

func boolPtr(v bool) *bool { return &v }

func TestSCIMTokenLifecycleAndAuthorization(t *testing.T) {
	db := openSCIMTestDB(t)
	service, _ := newSCIMTestService(t, db, "", "")
	ctx := context.Background()

	// Viewer cannot create, list, or revoke SCIM tokens.
	if _, _, err := service.CreateSCIMToken(ctx, authzPrincipal("viewer-a", "tenant-a"), CreateSCIMTokenInput{Name: "Denied"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("viewer create err = %v, want forbidden", err)
	}
	if _, err := service.ListSCIMTokens(ctx, authzPrincipal("viewer-a", "tenant-a")); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("viewer list err = %v, want forbidden", err)
	}
	if err := service.RevokeSCIMToken(ctx, authzPrincipal("viewer-a", "tenant-a"), "sct-1"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("viewer revoke err = %v, want forbidden", err)
	}

	// Input validation.
	if _, _, err := service.CreateSCIMToken(ctx, authzPrincipal("owner-a", "tenant-a"), CreateSCIMTokenInput{Name: "   "}); err == nil {
		t.Fatal("expected blank name to fail")
	}
	past := time.Now().Add(-time.Hour)
	if _, _, err := service.CreateSCIMToken(ctx, authzPrincipal("owner-a", "tenant-a"), CreateSCIMTokenInput{Name: "Past", ExpiresAt: &past}); err == nil {
		t.Fatal("expected past expiresAt to fail")
	}

	// Create and authenticate valid SCIM token.
	future := time.Now().Add(time.Hour)
	view, raw, err := service.CreateSCIMToken(ctx, authzPrincipal("owner-a", "tenant-a"), CreateSCIMTokenInput{Name: "Okta Prod", ExpiresAt: &future})
	if err != nil {
		t.Fatalf("CreateSCIMToken: %v", err)
	}
	if view.ID == "" || view.TokenPrefix == "" || raw == "" {
		t.Fatalf("unexpected token result: %+v raw=%q", view, raw)
	}
	principal, err := service.AuthenticateSCIMToken(ctx, raw)
	if err != nil {
		t.Fatalf("AuthenticateSCIMToken: %v", err)
	}
	if principal.TenantID != "tenant-a" || principal.TokenID != view.ID || principal.ActorID != "owner-a" {
		t.Fatalf("principal = %+v", principal)
	}

	// Regular API keys or random tokens are rejected.
	if _, err := service.AuthenticateSCIMToken(ctx, "rk_1234_secret"); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("api key on scim auth = %v, want unauthenticated", err)
	}
	if _, err := service.AuthenticateSCIMToken(ctx, view.TokenPrefix+"_wrongsecret"); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("wrong secret on scim auth = %v, want unauthenticated", err)
	}

	// List shows lastUsedAt populated.
	listed, err := service.ListSCIMTokens(ctx, authzPrincipal("owner-a", "tenant-a"))
	if err != nil || len(listed) != 1 || listed[0].LastUsedAt == nil {
		t.Fatalf("ListSCIMTokens = %+v err=%v", listed, err)
	}

	// Revoke stops authentication immediately.
	if err := service.RevokeSCIMToken(ctx, authzPrincipal("owner-a", "tenant-a"), view.ID); err != nil {
		t.Fatalf("RevokeSCIMToken: %v", err)
	}
	if _, err := service.AuthenticateSCIMToken(ctx, raw); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("revoked token auth = %v, want unauthenticated", err)
	}
	if err := service.RevokeSCIMToken(ctx, authzPrincipal("owner-a", "tenant-a"), view.ID); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("double revoke err = %v, want not found", err)
	}
}

func TestSCIMUserAndGroupRoleSyncDeactivationAndOffboarding(t *testing.T) {
	db := openSCIMTestDB(t)
	service, bumps := newSCIMTestService(t, db, "Eng-Admins=admin;All-Staff=member;Auditors=viewer", "")
	ctx := context.Background()

	_, rawToken, err := service.CreateSCIMToken(ctx, authzPrincipal("owner-a", "tenant-a"), CreateSCIMTokenInput{Name: "IdP"})
	if err != nil {
		t.Fatalf("CreateSCIMToken: %v", err)
	}
	scimP, err := service.AuthenticateSCIMToken(ctx, rawToken)
	if err != nil {
		t.Fatalf("AuthenticateSCIMToken: %v", err)
	}

	// 1. Create active user with no mapped group and empty SCIM_DEFAULT_ROLE -> fail-closed (no membership yet).
	alice, err := service.CreateSCIMUser(ctx, scimP, SCIMUserInput{
		ExternalID:  "okta-alice",
		UserName:    "alice@corp.test",
		Email:       "alice@corp.test",
		DisplayName: "Alice Corp",
		GivenName:   "Alice",
		FamilyName:  "Corp",
		Active:      boolPtr(true),
	})
	if err != nil {
		t.Fatalf("CreateSCIMUser alice: %v", err)
	}
	var membershipCount int64
	db.Model(&models.Membership{}).Where("tenant_id = ? AND user_id = ?", "tenant-a", alice.ID).Count(&membershipCount)
	if membershipCount != 0 {
		t.Fatalf("expected fail-closed 0 memberships before group assignment, got %d", membershipCount)
	}

	// Uniqueness check on duplicate userName and externalId.
	if _, err := service.CreateSCIMUser(ctx, scimP, SCIMUserInput{UserName: "ALICE@corp.test"}); err == nil {
		t.Fatal("expected duplicate userName conflict")
	} else {
		var scimErr *SCIMError
		if !errors.As(err, &scimErr) || scimErr.Status != http.StatusConflict || scimErr.SCIMType != "uniqueness" {
			t.Fatalf("dup userName err = %v, want 409 uniqueness", err)
		}
	}
	if _, err := service.CreateSCIMUser(ctx, scimP, SCIMUserInput{UserName: "other@corp.test", ExternalID: "okta-alice"}); err == nil {
		t.Fatal("expected duplicate externalId conflict")
	}

	// 2. Push two groups: Auditors (viewer) and Eng-Admins (admin). Highest privilege (admin) must win.
	auditors, err := service.CreateSCIMGroup(ctx, scimP, SCIMGroupInput{
		ExternalID:  "grp-aud",
		DisplayName: "Auditors",
		MemberIDs:   []string{alice.ID},
	})
	if err != nil {
		t.Fatalf("CreateSCIMGroup Auditors: %v", err)
	}
	admins, err := service.CreateSCIMGroup(ctx, scimP, SCIMGroupInput{
		ExternalID:  "grp-adm",
		DisplayName: "Eng-Admins",
		MemberIDs:   []string{alice.ID},
	})
	if err != nil {
		t.Fatalf("CreateSCIMGroup Eng-Admins: %v", err)
	}
	var membership models.Membership
	if err := db.Where("tenant_id = ? AND user_id = ?", "tenant-a", alice.ID).First(&membership).Error; err != nil {
		t.Fatalf("load alice membership: %v", err)
	}
	if membership.Role != "admin" {
		t.Fatalf("alice role = %q, want admin", membership.Role)
	}
	if *bumps < 2 {
		t.Fatalf("expected authorization revision bumps >= 2, got %d", *bumps)
	}

	// Alice logs in and creates an API key + gets a KB member and Folder ACL row.
	session, err := service.LoginDevelopment(ctx, alice.ID, "tenant-a", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("alice login: %v", err)
	}
	_, aliceAPIKey, err := service.CreateAPIKey(ctx, authzPrincipal(alice.ID, "tenant-a"), CreateAPIKeyInput{Name: "Alice Key"})
	if err != nil {
		t.Fatalf("alice CreateAPIKey: %v", err)
	}
	if err := db.Create(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-a", UserID: alice.ID, Role: "editor"}).Error; err != nil {
		t.Fatalf("seed kb member: %v", err)
	}
	if err := db.Create(&models.FolderACLEntry{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: "fld-1", UserID: alice.ID, Role: "editor"}).Error; err != nil {
		t.Fatalf("seed folder acl: %v", err)
	}

	// 3. Remove Alice from Eng-Admins via RFC 7644 valuePath PATCH -> downgraded to viewer AND active session revoked!
	if _, err := service.PatchSCIMGroup(ctx, scimP, admins.ID, []SCIMPatchOp{
		{Op: "Remove", Path: `members[value eq "` + alice.ID + `"]`},
	}); err != nil {
		t.Fatalf("PatchSCIMGroup remove: %v", err)
	}
	if err := db.Where("tenant_id = ? AND user_id = ?", "tenant-a", alice.ID).First(&membership).Error; err != nil {
		t.Fatalf("reload alice membership: %v", err)
	}
	if membership.Role != "viewer" {
		t.Fatalf("alice downgraded role = %q, want viewer", membership.Role)
	}
	if _, err := service.Authenticate(ctx, session.Token); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("downgraded session auth = %v, want unauthenticated", err)
	}

	// 4. Re-login as viewer, then deactivate Alice via Okta-style pathless PATCH (and Entra string "False" check on second user).
	session2, err := service.LoginDevelopment(ctx, alice.ID, "tenant-a", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("alice relogin: %v", err)
	}
	deactivated, err := service.PatchSCIMUser(ctx, scimP, alice.ID, []SCIMPatchOp{
		{Op: "replace", Value: json.RawMessage(`{"active": false, "displayName": "Alice Departed"}`)},
	})
	if err != nil {
		t.Fatalf("PatchSCIMUser deactivate: %v", err)
	}
	if deactivated.Active {
		t.Fatal("expected alice active=false")
	}
	// Session, API key, membership, KB member, and Folder ACL must all be revoked/removed.
	if _, err := service.Authenticate(ctx, session2.Token); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("deactivated session auth = %v, want unauthenticated", err)
	}
	if _, err := service.AuthenticateAPIKey(ctx, aliceAPIKey); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("deactivated api key auth = %v, want unauthenticated", err)
	}
	db.Model(&models.Membership{}).Where("tenant_id = ? AND user_id = ?", "tenant-a", alice.ID).Count(&membershipCount)
	if membershipCount != 0 {
		t.Fatalf("expected 0 memberships after deactivation, got %d", membershipCount)
	}
	var kbMemberCount, folderACLCount int64
	db.Model(&models.KnowledgeBaseMember{}).Where("user_id = ?", alice.ID).Count(&kbMemberCount)
	db.Model(&models.FolderACLEntry{}).Where("tenant_id = ? AND user_id = ?", "tenant-a", alice.ID).Count(&folderACLCount)
	if kbMemberCount != 0 || folderACLCount != 0 {
		t.Fatalf("expected kb/folder ACL cleanup after deactivation, got kb=%d folder=%d", kbMemberCount, folderACLCount)
	}

	// 5. Deactivated user cannot be resurrected by OIDC or LDAP auto-provision.
	oidcSvc := newIdentityAuthService(t, db, func(opts *AuthOptions) {
		opts.OIDC = OIDCOptions{Enabled: true, Issuer: "https://idp.test", AutoProvision: true, DefaultTenant: "tenant-a", DefaultRole: "member"}
		opts.LDAP = LDAPOptions{Enabled: true, TenantID: "tenant-a", AutoProvision: true, DefaultRole: "member"}
	})
	if _, _, err := oidcSvc.resolveOIDCUser(ctx, OIDCIdentity{Issuer: "https://idp.test", Subject: "sub-alice", Email: "alice@corp.test", EmailVerified: true, TenantID: "tenant-a"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("OIDC login for SCIM-deactivated user = %v, want forbidden", err)
	}
	if _, _, err := oidcSvc.resolveLDAPUser(ctx, LDAPIdentity{DN: "uid=alice,dc=corp", Username: "alice", Email: "alice@corp.test", TenantID: "tenant-a"}, "member"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("LDAP login for SCIM-deactivated user = %v, want forbidden", err)
	}

	// 6. Deactivation cleared SCIM group memberships fail-closed. Reactivate Alice via
	//    Entra-style string "True" PATCH and re-assign Auditors -> regains viewer role!
	var groupMemberCount int64
	db.Model(&models.SCIMGroupMember{}).Where("tenant_id = ? AND user_id = ?", "tenant-a", alice.ID).Count(&groupMemberCount)
	if groupMemberCount != 0 {
		t.Fatalf("expected 0 scim_group_members after deactivation, got %d", groupMemberCount)
	}
	reactivated, err := service.PatchSCIMUser(ctx, scimP, alice.ID, []SCIMPatchOp{
		{Op: "Replace", Path: "active", Value: json.RawMessage(`"True"`)},
	})
	if err != nil {
		t.Fatalf("PatchSCIMUser reactivate: %v", err)
	}
	if !reactivated.Active {
		t.Fatal("expected alice active=true after reactivation")
	}
	if _, err := service.PatchSCIMGroup(ctx, scimP, auditors.ID, []SCIMPatchOp{
		{Op: "add", Path: "members", Value: json.RawMessage(`[{"value":"` + alice.ID + `"}]`)},
	}); err != nil {
		t.Fatalf("re-add alice to Auditors after reactivation: %v", err)
	}
	if err := db.Where("tenant_id = ? AND user_id = ?", "tenant-a", alice.ID).First(&membership).Error; err != nil {
		t.Fatalf("expected restored membership after reactivation and group assignment: %v", err)
	}
	if membership.Role != "viewer" {
		t.Fatalf("restored role = %q, want viewer", membership.Role)
	}

	// 7. Delete Auditors group -> Alice loses last mapped group -> membership removed.
	if err := service.DeleteSCIMGroup(ctx, scimP, auditors.ID); err != nil {
		t.Fatalf("DeleteSCIMGroup: %v", err)
	}
	db.Model(&models.Membership{}).Where("tenant_id = ? AND user_id = ?", "tenant-a", alice.ID).Count(&membershipCount)
	if membershipCount != 0 {
		t.Fatalf("expected 0 memberships after deleting last mapped group, got %d", membershipCount)
	}

	// 8. Delete user removes SCIM user record cleanly.
	if err := service.DeleteSCIMUser(ctx, scimP, alice.ID); err != nil {
		t.Fatalf("DeleteSCIMUser: %v", err)
	}
	if _, err := service.GetSCIMUser(ctx, scimP, alice.ID); err == nil {
		t.Fatal("expected deleted user to return 404")
	}

	// 9. Verify audit trail recorded all key lifecycle events.
	var actions []string
	if err := db.Model(&models.AuditLog{}).Where("tenant_id = ?", "tenant-a").Pluck("action", &actions).Error; err != nil {
		t.Fatalf("query audit logs: %v", err)
	}
	wantActions := map[string]bool{
		"scim_user_created":     false,
		"scim_group_created":    false,
		"scim_group_updated":    false,
		"scim_user_deactivated": false,
		"scim_user_updated":     false,
		"scim_group_deleted":    false,
		"scim_user_deleted":     false,
	}
	for _, action := range actions {
		if _, ok := wantActions[action]; ok {
			wantActions[action] = true
		}
	}
	for action, seen := range wantActions {
		if !seen {
			t.Errorf("missing expected audit action %q (got %v)", action, actions)
		}
	}
}

func TestSCIMIncrementalAndFullSyncEquivalence(t *testing.T) {
	// Run identical user+group state transitions through incremental PATCH in tenant-a
	// and full PUT replacement in tenant-b, and verify the resulting directory & role state match.
	db := openSCIMTestDB(t)
	service, _ := newSCIMTestService(t, db, "Editors=admin;Readers=viewer", "viewer")
	ctx := context.Background()

	_, tokA, _ := service.CreateSCIMToken(ctx, authzPrincipal("owner-a", "tenant-a"), CreateSCIMTokenInput{Name: "A"})
	_, tokB, _ := service.CreateSCIMToken(ctx, authzPrincipal("owner-b", "tenant-b"), CreateSCIMTokenInput{Name: "B"})
	pA, _ := service.AuthenticateSCIMToken(ctx, tokA)
	pB, _ := service.AuthenticateSCIMToken(ctx, tokB)

	// Tenant A: create initial state then apply incremental PATCH operations.
	uA, err := service.CreateSCIMUser(ctx, pA, SCIMUserInput{ExternalID: "e1", UserName: "bob-a@corp.test", DisplayName: "Bob Old", Active: boolPtr(true)})
	if err != nil {
		t.Fatalf("create uA: %v", err)
	}
	gA, err := service.CreateSCIMGroup(ctx, pA, SCIMGroupInput{ExternalID: "g1", DisplayName: "Readers", MemberIDs: []string{uA.ID}})
	if err != nil {
		t.Fatalf("create gA: %v", err)
	}
	uA, err = service.PatchSCIMUser(ctx, pA, uA.ID, []SCIMPatchOp{
		{Op: "replace", Path: "displayName", Value: json.RawMessage(`"Bob Final"`)},
		{Op: "replace", Path: "name.givenName", Value: json.RawMessage(`"Bob"`)},
		{Op: "replace", Path: "name.familyName", Value: json.RawMessage(`"Final"`)},
		{Op: "replace", Path: `emails[type eq "work"].value`, Value: json.RawMessage(`"bob-final-a@corp.test"`)},
	})
	if err != nil {
		t.Fatalf("patch uA: %v", err)
	}
	gA, err = service.PatchSCIMGroup(ctx, pA, gA.ID, []SCIMPatchOp{
		{Op: "replace", Path: "displayName", Value: json.RawMessage(`"Editors"`)},
	})
	if err != nil {
		t.Fatalf("patch gA: %v", err)
	}

	// Tenant B: create initial state then apply full PUT replacements.
	uB, err := service.CreateSCIMUser(ctx, pB, SCIMUserInput{ExternalID: "e1", UserName: "bob-b@corp.test", DisplayName: "Bob Old", Active: boolPtr(true)})
	if err != nil {
		t.Fatalf("create uB: %v", err)
	}
	gB, err := service.CreateSCIMGroup(ctx, pB, SCIMGroupInput{ExternalID: "g1", DisplayName: "Readers", MemberIDs: []string{uB.ID}})
	if err != nil {
		t.Fatalf("create gB: %v", err)
	}
	uB, err = service.ReplaceSCIMUser(ctx, pB, uB.ID, SCIMUserInput{
		ExternalID:  "e1",
		UserName:    "bob-b@corp.test",
		Email:       "bob-final-b@corp.test",
		DisplayName: "Bob Final",
		GivenName:   "Bob",
		FamilyName:  "Final",
		Active:      boolPtr(true),
	})
	if err != nil {
		t.Fatalf("replace uB: %v", err)
	}
	gB, err = service.ReplaceSCIMGroup(ctx, pB, gB.ID, SCIMGroupInput{
		ExternalID:  "g1",
		DisplayName: "Editors",
		MemberIDs:   []string{uB.ID},
	})
	if err != nil {
		t.Fatalf("replace gB: %v", err)
	}

	var mA, mB models.Membership
	if err := db.Where("tenant_id = ? AND user_id = ?", "tenant-a", uA.ID).First(&mA).Error; err != nil {
		t.Fatalf("load mA: %v", err)
	}
	if err := db.Where("tenant_id = ? AND user_id = ?", "tenant-b", uB.ID).First(&mB).Error; err != nil {
		t.Fatalf("load mB: %v", err)
	}
	if mA.Role != "admin" || mB.Role != "admin" {
		t.Fatalf("roles diverged: incremental=%q full=%q", mA.Role, mB.Role)
	}
	if uA.DisplayName != uB.DisplayName || uA.GivenName != uB.GivenName || uA.FamilyName != uB.FamilyName || uA.Active != uB.Active {
		t.Fatalf("user fields diverged: A=%+v B=%+v", uA, uB)
	}
	if gA.DisplayName != gB.DisplayName || len(gA.Members) != len(gB.Members) {
		t.Fatalf("group state diverged: A=%+v B=%+v", gA, gB)
	}
}

func TestSCIMCrossTenantIsolationAndLastOwnerGuard(t *testing.T) {
	db := openSCIMTestDB(t)
	service, _ := newSCIMTestService(t, db, "Owners=owner;Staff=member", "member")
	ctx := context.Background()

	_, tokA, _ := service.CreateSCIMToken(ctx, authzPrincipal("owner-a", "tenant-a"), CreateSCIMTokenInput{Name: "A"})
	_, tokB, _ := service.CreateSCIMToken(ctx, authzPrincipal("owner-b", "tenant-b"), CreateSCIMTokenInput{Name: "B"})
	pA, _ := service.AuthenticateSCIMToken(ctx, tokA)
	pB, _ := service.AuthenticateSCIMToken(ctx, tokB)

	userB, err := service.CreateSCIMUser(ctx, pB, SCIMUserInput{UserName: "only-b@corp.test", Active: boolPtr(true)})
	if err != nil {
		t.Fatalf("create userB: %v", err)
	}
	groupB, err := service.CreateSCIMGroup(ctx, pB, SCIMGroupInput{DisplayName: "Team-B", MemberIDs: []string{userB.ID}})
	if err != nil {
		t.Fatalf("create groupB: %v", err)
	}

	// Tenant A cannot read, patch, delete Tenant B's user or group, nor attach Tenant B's user to Tenant A's group.
	if _, err := service.GetSCIMUser(ctx, pA, userB.ID); err == nil {
		t.Fatal("tenant-a must not see tenant-b user")
	}
	if _, err := service.PatchSCIMUser(ctx, pA, userB.ID, []SCIMPatchOp{{Op: "replace", Path: "active", Value: json.RawMessage("false")}}); err == nil {
		t.Fatal("tenant-a must not patch tenant-b user")
	}
	if err := service.DeleteSCIMUser(ctx, pA, userB.ID); err == nil {
		t.Fatal("tenant-a must not delete tenant-b user")
	}
	if _, err := service.GetSCIMGroup(ctx, pA, groupB.ID); err == nil {
		t.Fatal("tenant-a must not see tenant-b group")
	}
	if _, err := service.CreateSCIMGroup(ctx, pA, SCIMGroupInput{DisplayName: "Injected", MemberIDs: []string{userB.ID}}); err == nil {
		t.Fatal("tenant-a must not add tenant-b user into tenant-a group")
	}

	// Shared global user across two tenants: Tenant B updating its SCIM user must not
	// overwrite the shared global users.email/display_name visible to Tenant A.
	sharedA, err := service.CreateSCIMUser(ctx, pA, SCIMUserInput{UserName: "shared@corp.test", Email: "shared@corp.test", DisplayName: "Shared A", Active: boolPtr(true)})
	if err != nil {
		t.Fatalf("create sharedA: %v", err)
	}
	sharedB, err := service.CreateSCIMUser(ctx, pB, SCIMUserInput{UserName: "shared@corp.test", Email: "shared@corp.test", DisplayName: "Shared B", Active: boolPtr(true)})
	if err != nil {
		t.Fatalf("create sharedB: %v", err)
	}
	if sharedA.ID != sharedB.ID {
		t.Fatalf("expected shared email to link same user id: %s != %s", sharedA.ID, sharedB.ID)
	}
	updatedB, err := service.PatchSCIMUser(ctx, pB, sharedB.ID, []SCIMPatchOp{
		{Op: "replace", Value: json.RawMessage(`{"displayName":"Hijacked","emails":[{"value":"hijacked@corp.test","primary":true}]}`)},
	})
	if err != nil || updatedB.DisplayName != "Hijacked" || updatedB.Email != "hijacked@corp.test" {
		t.Fatalf("patch sharedB = %+v err=%v", updatedB, err)
	}
	var globalUser models.User
	if err := db.First(&globalUser, "id = ?", sharedA.ID).Error; err != nil {
		t.Fatalf("load global shared user: %v", err)
	}
	if globalUser.Email != "shared@corp.test" || globalUser.DisplayName != "Shared A" {
		t.Fatalf("tenant-b SCIM update mutated shared global user: %+v", globalUser)
	}

	// Last-owner guard: link owner-a into SCIM and verify deactivation/deletion fails closed.
	ownerSCIM, err := service.CreateSCIMUser(ctx, pA, SCIMUserInput{UserName: "owner-a@example.test", Email: "owner-a@example.test", Active: boolPtr(true)})
	if err == nil {
		t.Fatalf("expected creating SCIM user for sole owner without owner group to fail demotion, got %+v", ownerSCIM)
	}
	// Put owner-a into an Owners group by linking via a separate service without default demotion, or test with owner-a already in Owners.
	svcOwnerOnly, _ := newSCIMTestService(t, db, "Owners=owner", "owner")
	ownerSCIM, err = svcOwnerOnly.CreateSCIMUser(ctx, pA, SCIMUserInput{UserName: "owner-a@example.test", Email: "owner-a@example.test", Active: boolPtr(true)})
	if err != nil {
		t.Fatalf("create owner scim user: %v", err)
	}
	if _, err := svcOwnerOnly.PatchSCIMUser(ctx, pA, ownerSCIM.ID, []SCIMPatchOp{{Op: "replace", Path: "active", Value: json.RawMessage("false")}}); err == nil {
		t.Fatal("expected deactivating the last tenant owner to fail")
	}
	if err := svcOwnerOnly.DeleteSCIMUser(ctx, pA, ownerSCIM.ID); err == nil {
		t.Fatal("expected deleting the last tenant owner to fail")
	}
}

func TestSCIMFilterParserAndQueries(t *testing.T) {
	db := openSCIMTestDB(t)
	service, _ := newSCIMTestService(t, db, "", "viewer")
	ctx := context.Background()

	_, tokA, _ := service.CreateSCIMToken(ctx, authzPrincipal("owner-a", "tenant-a"), CreateSCIMTokenInput{Name: "A"})
	pA, _ := service.AuthenticateSCIMToken(ctx, tokA)

	_, err := service.CreateSCIMUser(ctx, pA, SCIMUserInput{
		ExternalID: "ext-100", UserName: "carol@corp.test", Email: "carol@corp.test",
		DisplayName: "Carol Eng", GivenName: "Carol", FamilyName: "Eng", Active: boolPtr(true),
	})
	if err != nil {
		t.Fatalf("create carol: %v", err)
	}
	_, err = service.CreateSCIMUser(ctx, pA, SCIMUserInput{
		ExternalID: "ext-200", UserName: "dave@corp.test", Email: "dave@corp.test",
		DisplayName: "Dave Ops", GivenName: "Dave", FamilyName: "Ops", Active: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("create dave: %v", err)
	}

	cases := []struct {
		filter string
		want   int
	}{
		{`userName eq "CAROL@corp.test"`, 1},
		{`externalId eq "ext-200"`, 1},
		{`emails[type eq "work"].value co "corp.test" and active eq true`, 1},
		{`(displayName sw "Carol" or displayName ew "Ops")`, 2},
		{`externalId pr and active ne false`, 1},
	}
	for _, tc := range cases {
		list, err := service.ListSCIMUsers(ctx, pA, tc.filter, 1, 50, true)
		if err != nil {
			t.Fatalf("filter %q failed: %v", tc.filter, err)
		}
		if list.TotalResults != tc.want || len(list.Resources) != tc.want {
			t.Fatalf("filter %q = %d/%d, want %d", tc.filter, list.TotalResults, len(list.Resources), tc.want)
		}
	}

	// Count=0 returns accurate totalResults with empty slice.
	zeroPage, err := service.ListSCIMUsers(ctx, pA, "", 1, 0, true)
	if err != nil || zeroPage.TotalResults != 2 || len(zeroPage.Resources) != 0 {
		t.Fatalf("count=0 page = %+v err=%v", zeroPage, err)
	}

	// Invalid filters fail cleanly with 400 invalidFilter.
	for _, bad := range []string{
		`password eq "123"`,
		`userName gt "a"`,
		`userName eq "unterminated`,
		`active eq "notabool"`,
		`active co "true"`,
		`userName eq "a" extra`,
		`(userName eq "a"`,
		`emails[type eq "work" eq "a"`,
		`(((((((((userName eq "a")))))))))`,
		`userName`,
		`"literal" eq "a"`,
	} {
		if _, err := service.ListSCIMUsers(ctx, pA, bad, 1, 50, true); err == nil {
			t.Errorf("expected invalid filter %q to fail", bad)
		} else {
			var scimErr *SCIMError
			if !errors.As(err, &scimErr) || scimErr.Status != http.StatusBadRequest || scimErr.SCIMType != "invalidFilter" {
				t.Errorf("bad filter %q err = %v, want 400 invalidFilter", bad, err)
			}
		}
	}

	// Exact/case-sensitive externalId operators + boolean pr/ne.
	for _, tc := range []struct {
		filter string
		want   int
	}{
		{`externalId ne "ext-100"`, 1},
		{`externalId co "200"`, 1},
		{`externalId sw "ext-"`, 2},
		{`externalId ew "100"`, 1},
		{`active pr`, 2},
		{`urn:ietf:params:scim:schemas:core:2.0:User:userName eq "carol@corp.test"`, 1},
	} {
		list, err := service.ListSCIMUsers(ctx, pA, tc.filter, 1, 50, true)
		if err != nil || list.TotalResults != tc.want {
			t.Fatalf("filter %q = %+v err=%v, want %d", tc.filter, list, err, tc.want)
		}
	}
}

func TestSCIMPatchEdgeCasesAndGroupOperations(t *testing.T) {
	db := openSCIMTestDB(t)
	service, _ := newSCIMTestService(t, db, "Eng=admin;Ops=member", "")
	ctx := context.Background()

	// Disabled SCIM rejects token authentication with NotFound.
	disabledSvc := newIdentityAuthService(t, db, nil)
	if _, err := disabledSvc.AuthenticateSCIMToken(ctx, "scim_1234_secret"); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("disabled SCIM auth = %v, want ErrNotFound", err)
	}

	// Expired token is rejected.
	_, tokA, err := service.CreateSCIMToken(ctx, authzPrincipal("owner-a", "tenant-a"), CreateSCIMTokenInput{Name: "A"})
	if err != nil {
		t.Fatalf("CreateSCIMToken: %v", err)
	}
	pA, err := service.AuthenticateSCIMToken(ctx, tokA)
	if err != nil {
		t.Fatalf("AuthenticateSCIMToken: %v", err)
	}
	expiredAt := time.Now().Add(-time.Minute)
	if err := db.Create(&models.SCIMToken{
		ID: "sct-expired", TenantID: "tenant-a", CreatedBy: "owner-a", Name: "Expired",
		TokenPrefix: "scim_exp12345", TokenHash: service.hashAPIKey("scim_exp12345_secret"), ExpiresAt: &expiredAt,
	}).Error; err != nil {
		t.Fatalf("seed expired token: %v", err)
	}
	if _, err := service.AuthenticateSCIMToken(ctx, "scim_exp12345_secret"); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("expired token auth = %v, want unauthenticated", err)
	}

	u1, err := service.CreateSCIMUser(ctx, pA, SCIMUserInput{UserName: "frank", Active: boolPtr(true)})
	if err != nil {
		t.Fatalf("create frank: %v", err)
	}
	u2, err := service.CreateSCIMUser(ctx, pA, SCIMUserInput{UserName: "grace@corp.test", Active: boolPtr(true)})
	if err != nil {
		t.Fatalf("create grace: %v", err)
	}

	// Exercise user PATCH variations: name object, formatted, emails array/object, remove optional fields, unknown extension attr.
	u1, err = service.PatchSCIMUser(ctx, pA, u1.ID, []SCIMPatchOp{
		{Op: "replace", Path: "externalId", Value: json.RawMessage(`"ext-frank"`)},
		{Op: "replace", Path: "name", Value: json.RawMessage(`{"givenName":"Frank","familyName":"Lin","formatted":"Frank Lin"}`)},
		{Op: "replace", Path: "emails", Value: json.RawMessage(`[{"value":"alt@corp.test"},{"value":"frank@corp.test","primary":true}]`)},
		{Op: "replace", Path: "urn:ietf:params:scim:schemas:extension:enterprise:2.0:User:department", Value: json.RawMessage(`"R&D"`)},
	})
	if err != nil || u1.Email != "frank@corp.test" || u1.GivenName != "Frank" || u1.ExternalID != "ext-frank" {
		t.Fatalf("user patch 1 = %+v err=%v", u1, err)
	}
	u1, err = service.PatchSCIMUser(ctx, pA, u1.ID, []SCIMPatchOp{
		{Op: "remove", Path: "externalId"},
		{Op: "remove", Path: "displayName"},
		{Op: "remove", Path: "name.givenName"},
		{Op: "remove", Path: "name.familyName"},
		{Op: "replace", Path: "name.formatted", Value: json.RawMessage(`"Frankie"`)},
		{Op: "replace", Path: "emails", Value: json.RawMessage(`{"value":"frankie@corp.test"}`)},
	})
	if err != nil || u1.ExternalID != "" || u1.Email != "frankie@corp.test" || u1.DisplayName != "Frankie" {
		t.Fatalf("user patch 2 = %+v err=%v", u1, err)
	}

	// User PATCH negative cases.
	for _, badOps := range [][]SCIMPatchOp{
		nil,
		{{Op: "merge", Path: "displayName", Value: json.RawMessage(`"x"`)}},
		{{Op: "remove"}},
		{{Op: "replace", Value: json.RawMessage(`"not-an-object"`)}},
		{{Op: "remove", Path: "active"}},
		{{Op: "remove", Path: "userName"}},
		{{Op: "replace", Path: "active", Value: json.RawMessage(`123`)}},
		{{Op: "replace", Path: "userName", Value: json.RawMessage(`""`)}},
		{{Op: "replace", Path: "emails", Value: json.RawMessage(`123`)}},
		{{Op: "replace", Path: "name", Value: json.RawMessage(`"bad"`)}},
	} {
		if _, err := service.PatchSCIMUser(ctx, pA, u1.ID, badOps); err == nil {
			t.Errorf("expected bad user patch %+v to fail", badOps)
		}
	}

	// Group creation uniqueness + all PATCH ops (add, replace, remove array, remove all, pathless, displayName/externalId).
	g1, err := service.CreateSCIMGroup(ctx, pA, SCIMGroupInput{ExternalID: "g-ext-1", DisplayName: "Ops", MemberIDs: []string{u1.ID}})
	if err != nil {
		t.Fatalf("create group Ops: %v", err)
	}
	if _, err := service.CreateSCIMGroup(ctx, pA, SCIMGroupInput{DisplayName: "ops"}); err == nil {
		t.Fatal("expected duplicate group displayName 409")
	}
	if _, err := service.CreateSCIMGroup(ctx, pA, SCIMGroupInput{DisplayName: "Other", ExternalID: "g-ext-1"}); err == nil {
		t.Fatal("expected duplicate group externalId 409")
	}

	g1, err = service.PatchSCIMGroup(ctx, pA, g1.ID, []SCIMPatchOp{
		{Op: "add", Path: "members", Value: json.RawMessage(`{"value":"` + u2.ID + `"}`)},
		{Op: "replace", Path: "externalId", Value: json.RawMessage(`"g-ext-2"`)},
	})
	if err != nil || len(g1.Members) != 2 || g1.ExternalID != "g-ext-2" {
		t.Fatalf("group patch add = %+v err=%v", g1, err)
	}
	g1, err = service.PatchSCIMGroup(ctx, pA, g1.ID, []SCIMPatchOp{
		{Op: "remove", Path: "members", Value: json.RawMessage(`[{"value":"` + u1.ID + `"}]`)},
		{Op: "remove", Path: "externalId"},
	})
	if err != nil || len(g1.Members) != 1 || g1.Members[0].Value != u2.ID || g1.ExternalID != "" {
		t.Fatalf("group patch remove array = %+v err=%v", g1, err)
	}
	g1, err = service.PatchSCIMGroup(ctx, pA, g1.ID, []SCIMPatchOp{
		{Op: "replace", Value: json.RawMessage(`{"displayName":"Eng","members":[{"value":"` + u1.ID + `"}]}`)},
	})
	if err != nil || g1.DisplayName != "Eng" || len(g1.Members) != 1 || g1.Members[0].Value != u1.ID {
		t.Fatalf("group pathless replace = %+v err=%v", g1, err)
	}
	g1, err = service.PatchSCIMGroup(ctx, pA, g1.ID, []SCIMPatchOp{
		{Op: "remove", Path: "members"},
	})
	if err != nil || len(g1.Members) != 0 {
		t.Fatalf("group remove all members = %+v err=%v", g1, err)
	}
	if list, err := service.ListSCIMGroups(ctx, pA, `displayName eq "Eng"`, 1, 0, true); err != nil || list.TotalResults != 1 || len(list.Resources) != 0 {
		t.Fatalf("group list count=0 = %+v err=%v", list, err)
	}

	// Group PATCH negative cases.
	for _, badOps := range [][]SCIMPatchOp{
		nil,
		{{Op: "unknown", Path: "displayName", Value: json.RawMessage(`"x"`)}},
		{{Op: "remove"}},
		{{Op: "remove", Path: "displayName"}},
		{{Op: "replace", Path: "displayName", Value: json.RawMessage(`""`)}},
		{{Op: "add", Path: "members", Value: json.RawMessage(`123`)}},
	} {
		if _, err := service.PatchSCIMGroup(ctx, pA, g1.ID, badOps); err == nil {
			t.Errorf("expected bad group patch %+v to fail", badOps)
		}
	}
}
