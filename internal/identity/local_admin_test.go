package identity

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openLocalAdminTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{},
		&models.User{},
		&models.Membership{},
		&models.AuthSession{},
		&models.AuditLog{},
		&models.AuthorizationRevision{},
		&models.SCIMUser{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	return db
}

func newLocalAdminService(t *testing.T, db *gorm.DB, enabled bool) *Service {
	t.Helper()
	svc, err := NewService(db, AuthOptions{
		SessionTTLSeconds: 3600,
		JWTIssuer:         "rag-platform",
		JWTAudience:       "rag-platform-api",
		SigningKeys:       []string{"k1:local-admin-test-signing-key-32-chars-minimum"},
		ActiveKeyID:       "k1",
		APIKeyPepper:      "local-admin-test-pepper",
		LocalAdmin: LocalAdminOptions{
			Enabled:            enabled,
			RateLimitPerMinute: 5,
			PasswordMinLength:  12,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

func TestPasswordHashStrengthAndGenerator(t *testing.T) {
	generated, err := GenerateLocalPassword(20)
	if err != nil {
		t.Fatalf("GenerateLocalPassword: %v", err)
	}
	if len(generated) != 20 {
		t.Fatalf("len = %d, want 20", len(generated))
	}
	if err := ValidateLocalPassword(generated, 12); err != nil {
		t.Fatalf("generated password failed validation: %v", err)
	}
	for _, weak := range []string{
		"Short1!a",
		"alllowercasepassword",
		"ALLUPPERCASE1234",
		"onlylower12345678",
		"has\x00nullByte!1Aa",
		strings.Repeat("Aa1!", 40),
	} {
		if err := ValidateLocalPassword(weak, 12); err == nil {
			t.Fatalf("expected weak password %q to be rejected", weak)
		}
	}

	hash, err := HashLocalPassword("InitAdmin#2026!")
	if err != nil {
		t.Fatalf("HashLocalPassword: %v", err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$") {
		t.Fatalf("unexpected hash format: %q", hash)
	}
	if !VerifyPasswordHash(hash, "InitAdmin#2026!") {
		t.Fatal("VerifyPasswordHash rejected valid password")
	}
	if VerifyPasswordHash(hash, "WrongAdmin#2026!") {
		t.Fatal("VerifyPasswordHash accepted wrong password")
	}
	if VerifyPasswordHash("not-a-valid-hash", "InitAdmin#2026!") {
		t.Fatal("VerifyPasswordHash accepted malformed hash")
	}
	if VerifyPasswordHash(getDummyLocalAdminHash(), "InitAdmin#2026!") {
		t.Fatal("dummy hash must never match caller password")
	}
}

func TestLocalAdminBootstrapLoginForceChangeAndKillSwitch(t *testing.T) {
	ctx := context.Background()
	db := openLocalAdminTestDB(t)

	// Seed an external IdP user to ensure IdP isolation in both directions.
	if err := db.Create(&models.Tenant{ID: "t-idp", Name: "IdP Org"}).Error; err != nil {
		t.Fatalf("create idp tenant: %v", err)
	}
	if err := db.Create(&models.User{
		ID: "u-idp", Email: "idp@bank.test", DisplayName: "IdP User",
		AuthSource: models.AuthSourceExternal, OIDCIssuer: "https://idp.test", OIDCSubject: "sub-1",
	}).Error; err != nil {
		t.Fatalf("create idp user: %v", err)
	}
	if err := db.Create(&models.Membership{TenantID: "t-idp", UserID: "u-idp", Role: "owner"}).Error; err != nil {
		t.Fatalf("create idp membership: %v", err)
	}

	// Bootstrap local admin fails if email belongs to external IdP user.
	if _, err := BootstrapLocalAdmin(ctx, db, BootstrapLocalAdminInput{
		TenantID: "t-local", TenantName: "Local Bank", Email: "idp@bank.test", Password: "InitPassword#2026!",
	}); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("expected conflict for external email, got: %v", err)
	}

	// Valid bootstrap creates tenant + local owner with must_change_password=true.
	boot, err := BootstrapLocalAdmin(ctx, db, BootstrapLocalAdminInput{
		TenantID: "t-local", TenantName: "Local Bank", Email: "Admin@Bank.Local",
		DisplayName: "Break Glass Owner", Password: "InitPassword#2026!",
	})
	if err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}
	if !boot.TenantCreated || boot.Email != "admin@bank.local" || boot.AuthSource != models.AuthSourceLocal || !boot.MustChangePassword || boot.Role != "owner" {
		t.Fatalf("unexpected bootstrap result: %+v", boot)
	}

	// Duplicate bootstrap for same email fails with conflict.
	if _, err := BootstrapLocalAdmin(ctx, db, BootstrapLocalAdminInput{
		TenantID: "t-local", Email: "admin@bank.local", Password: "InitPassword#2026!",
	}); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("expected conflict on duplicate local admin, got: %v", err)
	}

	// Status lists only auth_source='local' users.
	listed, err := ListLocalAdmins(ctx, db)
	if err != nil || len(listed) != 1 || listed[0].Email != "admin@bank.local" || len(listed[0].Memberships) != 1 {
		t.Fatalf("ListLocalAdmins = %+v, %v", listed, err)
	}

	// Disabled service returns ErrNotFound on LoginLocal & ChangeLocalPassword.
	disabledSvc := newLocalAdminService(t, db, false)
	if _, err := disabledSvc.LoginLocal(ctx, "admin@bank.local", "InitPassword#2026!", "", "ua", "127.0.0.1"); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("disabled LoginLocal = %v, want ErrNotFound", err)
	}

	enabledSvc := newLocalAdminService(t, db, true)

	// External IdP user cannot log in via LoginLocal.
	if _, err := enabledSvc.LoginLocal(ctx, "idp@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1"); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("external user LoginLocal = %v, want ErrUnauthenticated", err)
	}

	// Wrong password fails and records denied local_admin_login audit.
	if _, err := enabledSvc.LoginLocal(ctx, "admin@bank.local", "WrongPassword#2026!", "", "ua", "10.0.0.2"); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("wrong password LoginLocal = %v, want ErrUnauthenticated", err)
	}

	// Correct initial password logs in with mustChangePassword=true.
	sessionRes, err := enabledSvc.LoginLocal(ctx, "admin@bank.local", "InitPassword#2026!", "", "ua-browser", "10.0.0.2")
	if err != nil {
		t.Fatalf("LoginLocal: %v", err)
	}
	if !sessionRes.Principal.MustChangePassword || sessionRes.Principal.AuthSource != models.AuthSourceLocal {
		t.Fatalf("expected mustChangePassword=true & local authSource, got %+v", sessionRes.Principal)
	}

	// Authenticate reflects mustChangePassword=true, Refresh is blocked until changed.
	principal, err := enabledSvc.Authenticate(ctx, sessionRes.Token)
	if err != nil || !principal.MustChangePassword || principal.AuthSource != models.AuthSourceLocal {
		t.Fatalf("Authenticate = %+v, %v", principal, err)
	}
	if _, _, err := enabledSvc.Refresh(ctx, sessionRes.Token); !errors.Is(err, apperror.ErrPasswordChangeRequired) {
		t.Fatalf("Refresh while mustChangePassword=true = %v, want ErrPasswordChangeRequired", err)
	}

	// Kill switch: when LOCAL_ADMIN_LOGIN_ENABLED=false, existing local session is rejected immediately.
	if _, err := disabledSvc.Authenticate(ctx, sessionRes.Token); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("disabled Authenticate on local session = %v, want ErrUnauthenticated", err)
	}

	// Reusing the same password or weak password is rejected.
	if _, err := enabledSvc.ChangeLocalPassword(ctx, principal, "InitPassword#2026!", "InitPassword#2026!", "ua", "10.0.0.2"); err == nil {
		t.Fatal("expected same password change to fail")
	}
	if _, err := enabledSvc.ChangeLocalPassword(ctx, principal, "InitPassword#2026!", "weak", "ua", "10.0.0.2"); err == nil {
		t.Fatal("expected weak password change to fail")
	}

	// Valid password change clears mustChangePassword, rotates session, and revokes prior token.
	rotated, err := enabledSvc.ChangeLocalPassword(ctx, principal, "InitPassword#2026!", "RotatedStrong#2026!", "ua-browser", "10.0.0.2")
	if err != nil {
		t.Fatalf("ChangeLocalPassword: %v", err)
	}
	if rotated.Principal.MustChangePassword || rotated.Token == sessionRes.Token {
		t.Fatalf("expected rotated unlocked session, got %+v", rotated.Principal)
	}
	if _, err := enabledSvc.Authenticate(ctx, sessionRes.Token); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("old token must be revoked after password change, got: %v", err)
	}
	unlocked, err := enabledSvc.Authenticate(ctx, rotated.Token)
	if err != nil || unlocked.MustChangePassword {
		t.Fatalf("rotated token should authenticate cleanly without mustChangePassword, got %+v, %v", unlocked, err)
	}
	if _, _, err := enabledSvc.Refresh(ctx, rotated.Token); err != nil {
		t.Fatalf("Refresh after password change failed: %v", err)
	}

	// OIDC email lookup must never link onto a local admin account.
	oidcUser, linkedByEmail, err := enabledSvc.lookupOIDCUser(ctx, OIDCIdentity{
		Issuer: "https://idp.test", Subject: "sub-attacker", Email: "admin@bank.local", EmailVerified: true,
	})
	if err != nil || oidcUser.ID != "" || linkedByEmail {
		t.Fatalf("OIDC lookup must ignore auth_source=local accounts, got user=%+v linked=%v err=%v", oidcUser, linkedByEmail, err)
	}
	// SCIM global user lookup must never bind onto or overwrite a local admin account.
	scimUser, err := findOrCreateGlobalUserForSCIMTx(db, SCIMUserInput{
		UserName:    "admin@bank.local",
		Email:       "admin@bank.local",
		DisplayName: "SCIM Shadow",
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("findOrCreateGlobalUserForSCIMTx failed: %v", err)
	}
	if scimUser.ID == boot.UserID || scimUser.AuthSource != models.AuthSourceExternal {
		t.Fatalf("SCIM must not attach to auth_source=local user %s; got %+v", boot.UserID, scimUser)
	}

	// CLI reset-password revokes active session and sets must_change_password=true again.
	resetInfo, err := ResetLocalAdminPassword(ctx, db, "admin@bank.local", "ResetStrong#2027!", 12)
	if err != nil || !resetInfo.MustChangePassword {
		t.Fatalf("ResetLocalAdminPassword = %+v, %v", resetInfo, err)
	}
	if _, err := enabledSvc.Authenticate(ctx, rotated.Token); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("active session must be revoked by reset-password, got: %v", err)
	}
	// Reset refuses external IdP users.
	if _, err := ResetLocalAdminPassword(ctx, db, "idp@bank.test", "ResetStrong#2027!", 12); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("reset-password on external user = %v, want ErrNotFound", err)
	}

	// Verify audit trail contains bootstrap, denied login, allowed login, password change, and reset.
	var audits []models.AuditLog
	if err := db.Where("tenant_id = ?", "t-local").Order("id").Find(&audits).Error; err != nil {
		t.Fatalf("load audits: %v", err)
	}
	seen := map[string]int{}
	for _, row := range audits {
		key := row.Action
		if !row.Allowed {
			key += ":denied"
		}
		seen[key]++
	}
	for _, required := range []string{
		"local_admin_bootstrapped",
		"local_admin_login:denied",
		"local_admin_login",
		"local_admin_password_changed",
		"local_admin_password_reset",
	} {
		if seen[required] == 0 {
			t.Fatalf("missing expected audit %q; got counts %+v", required, seen)
		}
	}

	// Verify external sessions remain valid even when LOCAL_ADMIN_LOGIN_ENABLED=false.
	idpRes, err := disabledSvc.createSession(ctx, models.User{ID: "u-idp", AuthSource: models.AuthSourceExternal}, models.Membership{TenantID: "t-idp", UserID: "u-idp", Role: "owner"}, "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("create idp session: %v", err)
	}
	idpPrincipal, err := disabledSvc.Authenticate(ctx, idpRes.Token)
	if err != nil || idpPrincipal.SubjectID != "u-idp" || idpPrincipal.MustChangePassword {
		t.Fatalf("IdP session must stay unaffected when local login disabled: %+v, %v", idpPrincipal, err)
	}
	// External session cannot call ChangeLocalPassword.
	if _, err := enabledSvc.ChangeLocalPassword(ctx, idpPrincipal, "InitPassword#2026!", "AnotherStrong#2026!", "ua", "127.0.0.1"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("external user ChangeLocalPassword = %v, want ErrForbidden", err)
	}
	_ = time.Now()
}
