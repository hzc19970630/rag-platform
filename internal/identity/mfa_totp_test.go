package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/redis/go-redis/v9"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestTOTP_RFC6238AppendixBVectors(t *testing.T) {
	// RFC 6238 Appendix B test vectors (X = 30, T0 = 0, 8 digits).
	secretSHA1 := []byte("12345678901234567890")
	secretSHA256 := []byte("12345678901234567890123456789012")
	secretSHA512 := []byte("1234567890123456789012345678901234567890123456789012345678901234")

	cases := []struct {
		name     string
		hashFunc func() hash.Hash
		secret   []byte
		unixTime int64
		want8    string
	}{
		{"sha1-59", sha1.New, secretSHA1, 59, "94287082"},
		{"sha1-1111111109", sha1.New, secretSHA1, 1111111109, "07081804"},
		{"sha1-1111111111", sha1.New, secretSHA1, 1111111111, "14050471"},
		{"sha1-1234567890", sha1.New, secretSHA1, 1234567890, "89005924"},
		{"sha1-2000000000", sha1.New, secretSHA1, 2000000000, "69279037"},
		{"sha1-20000000000", sha1.New, secretSHA1, 20000000000, "65353130"},
		{"sha256-59", sha256.New, secretSHA256, 59, "46119246"},
		{"sha256-1111111109", sha256.New, secretSHA256, 1111111109, "68084774"},
		{"sha256-1234567890", sha256.New, secretSHA256, 1234567890, "91819424"},
		{"sha512-59", sha512.New, secretSHA512, 59, "90693936"},
		{"sha512-1111111109", sha512.New, secretSHA512, 1111111109, "25091201"},
		{"sha512-20000000000", sha512.New, secretSHA512, 20000000000, "47863826"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			step := tc.unixTime / 30
			got8 := generateTOTPWithHash(tc.hashFunc, tc.secret, step, 8)
			if got8 != tc.want8 {
				t.Fatalf("TOTP8(t=%d) = %q, want %q", tc.unixTime, got8, tc.want8)
			}
			if tc.name[:4] == "sha1" {
				got6 := generateTOTPCode(tc.secret, step)
				want6 := tc.want8[2:]
				if got6 != want6 {
					t.Fatalf("TOTP6(t=%d) = %q, want %q", tc.unixTime, got6, want6)
				}
				matchedStep, ok := verifyTOTP(tc.secret, want6, time.Unix(tc.unixTime, 0), 0)
				if !ok || matchedStep != step {
					t.Fatalf("verifyTOTP(t=%d, %q) = (%d, %v), want (%d, true)", tc.unixTime, want6, matchedStep, ok, step)
				}
			}
		})
	}
}

func TestVerifyTOTPWindowReplayAndValidation(t *testing.T) {
	secret := []byte("12345678901234567890")
	baseTime := time.Unix(1700000010, 0)
	baseStep := baseTime.Unix() / 30

	// Adjacent -1, 0, +1 steps accepted.
	for _, offset := range []int64{-1, 0, 1} {
		code := generateTOTPCode(secret, baseStep+offset)
		matchedStep, ok := verifyTOTP(secret, code, baseTime, 0)
		if !ok || matchedStep != baseStep+offset {
			t.Fatalf("offset %d: verifyTOTP = (%d, %v), want (%d, true)", offset, matchedStep, ok, baseStep+offset)
		}
	}

	// Drift -2 and +2 rejected.
	for _, offset := range []int64{-2, 2} {
		code := generateTOTPCode(secret, baseStep+offset)
		if _, ok := verifyTOTP(secret, code, baseTime, 0); ok {
			t.Fatalf("offset %d should be rejected", offset)
		}
	}

	// Monotonic replay guard: step <= lastUsedStep rejected, step > lastUsedStep accepted.
	code0 := generateTOTPCode(secret, baseStep)
	if _, ok := verifyTOTP(secret, code0, baseTime, baseStep); ok {
		t.Fatal("replaying step == lastUsedStep must fail")
	}
	codePrev := generateTOTPCode(secret, baseStep-1)
	if _, ok := verifyTOTP(secret, codePrev, baseTime, baseStep); ok {
		t.Fatal("replaying step < lastUsedStep must fail")
	}
	codeNext := generateTOTPCode(secret, baseStep+1)
	if matchedStep, ok := verifyTOTP(secret, codeNext, baseTime, baseStep); !ok || matchedStep != baseStep+1 {
		t.Fatalf("step > lastUsedStep must pass, got (%d, %v)", matchedStep, ok)
	}

	// Malformed codes and empty secret rejected.
	for _, bad := range []string{"", "12345", "1234567", "12345a", " 12345", "12-345"} {
		if _, ok := verifyTOTP(secret, bad, baseTime, 0); ok {
			t.Fatalf("malformed code %q should be rejected", bad)
		}
	}
	if _, ok := verifyTOTP(nil, code0, baseTime, 0); ok {
		t.Fatal("empty secret should be rejected")
	}
}

func TestTOTPSecretOTPAuthURIAndRecoveryCodes(t *testing.T) {
	raw, b32, err := generateTOTPSecret()
	if err != nil {
		t.Fatalf("generateTOTPSecret: %v", err)
	}
	if len(raw) != 20 || len(b32) != 32 || strings.Contains(b32, "=") {
		t.Fatalf("unexpected secret len=%d b32=%q", len(raw), b32)
	}
	decoded, err := decodeTOTPSecret(b32)
	if err != nil || string(decoded) != string(raw) {
		t.Fatalf("decodeTOTPSecret round-trip failed: err=%v", err)
	}

	uri := buildOTPAuthURI("RAG Platform & Co", "admin+ops@bank.test", b32)
	parsed, err := url.Parse(uri)
	if err != nil {
		t.Fatalf("parse otpauth URI %q: %v", uri, err)
	}
	if parsed.Scheme != "otpauth" || parsed.Host != "totp" {
		t.Fatalf("unexpected URI scheme/host: %s", uri)
	}
	q := parsed.Query()
	if q.Get("secret") != b32 || q.Get("issuer") != "RAG Platform & Co" || q.Get("algorithm") != "SHA1" || q.Get("digits") != "6" || q.Get("period") != "30" {
		t.Fatalf("unexpected otpauth query params: %v", q)
	}

	// Recovery codes: 10 unique XXXX-XXXX codes with unambiguous alphabet and per-code salts.
	pepper := []byte("test-pepper")
	plain, entries, err := generateRecoveryCodes(pepper)
	if err != nil {
		t.Fatalf("generateRecoveryCodes: %v", err)
	}
	if len(plain) != 10 || len(entries) != 10 {
		t.Fatalf("got %d plain / %d entries, want 10", len(plain), len(entries))
	}
	salts := map[string]bool{}
	for i, code := range plain {
		if len(code) != 9 || code[4] != '-' {
			t.Fatalf("code %d has bad format %q", i, code)
		}
		if strings.ContainsAny(code, "01IO") {
			t.Fatalf("code %d contains ambiguous character: %q", i, code)
		}
		if len(entries[i].Salt) != 32 || len(entries[i].Hash) != 64 {
			t.Fatalf("entry %d has bad salt/hash lengths: %+v", i, entries[i])
		}
		if salts[entries[i].Salt] {
			t.Fatalf("duplicate salt detected on entry %d", i)
		}
		salts[entries[i].Salt] = true
	}

	// Normalized verify (lowercase, no hyphen, extra spaces) succeeds once, fails second time.
	first := plain[0]
	normalizedVariant := "  " + strings.ToLower(strings.ReplaceAll(first, "-", " ")) + "  "
	rem, ok := consumeRecoveryCode(entries, normalizedVariant, pepper)
	if !ok || len(rem) != 9 {
		t.Fatalf("consumeRecoveryCode(%q) = (%d remaining, %v), want (9, true)", normalizedVariant, len(rem), ok)
	}
	if rem2, ok := consumeRecoveryCode(rem, first, pepper); ok || len(rem2) != 9 {
		t.Fatalf("reusing consumed recovery code must fail, got (%d, %v)", len(rem2), ok)
	}
	if _, ok := consumeRecoveryCode(rem, "AAAA-BBBB", pepper); ok {
		t.Fatal("wrong recovery code must fail")
	}
}

func TestMFAServiceLifecycleCipherEncryptionAndResetLocalAdminMFA(t *testing.T) {
	ctx := context.Background()
	db := openLocalAdminTestDB(t)

	boot, err := BootstrapLocalAdmin(ctx, db, BootstrapLocalAdminInput{
		TenantID: "t-mfa", TenantName: "MFA Org", Email: "mfa-owner@bank.test", Password: "InitPassword#2026!",
	})
	if err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}
	if err := db.Create(&models.User{
		ID: "u-external", Email: "ext@bank.test", DisplayName: "External User", AuthSource: models.AuthSourceExternal,
	}).Error; err != nil {
		t.Fatalf("create external user: %v", err)
	}
	if err := db.Create(&models.Membership{TenantID: "t-mfa", UserID: "u-external", Role: "member"}).Error; err != nil {
		t.Fatalf("create external membership: %v", err)
	}

	// Build a real secrets.Cipher and wire via SetSecretCipher.
	rawKey := make([]byte, 32)
	_, _ = rand.Read(rawKey)
	kmsCipher, err := secrets.NewCipher(base64.StdEncoding.EncodeToString(rawKey))
	if err != nil {
		t.Fatalf("secrets.NewCipher: %v", err)
	}

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	svc, err := NewService(db, AuthOptions{
		SessionTTLSeconds: 3600,
		JWTIssuer:         "rag-platform",
		JWTAudience:       "rag-platform-api",
		SigningKeys:       []string{"k1:local-admin-test-signing-key-32-chars-minimum"},
		ActiveKeyID:       "k1",
		APIKeyPepper:      "mfa-test-pepper",
		MFA:               MFAOptions{Issuer: "FinBank RAG", ChallengeTTLSeconds: 300},
		LocalAdmin:        LocalAdminOptions{Enabled: true, MFARequired: true, RateLimitPerMinute: 10, PasswordMinLength: 12},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	svc.SetSecretCipher(kmsCipher)
	svc.SetClock(func() time.Time { return now })

	// Login -> initial session has MustChangePassword=true AND MFASetupRequired=true.
	login1, err := svc.LoginLocal(ctx, "mfa-owner@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("LoginLocal: %v", err)
	}
	if login1.MFARequired || !login1.Principal.MustChangePassword || !login1.Principal.MFASetupRequired {
		t.Fatalf("unexpected initial login principal: %+v", login1.Principal)
	}
	// Refresh is blocked by MustChangePassword first.
	if _, _, err := svc.Refresh(ctx, login1.Token); !errors.Is(err, apperror.ErrPasswordChangeRequired) {
		t.Fatalf("Refresh while MustChangePassword = %v, want ErrPasswordChangeRequired", err)
	}

	// Change password -> MustChangePassword clears, MFASetupRequired remains true.
	rotated, err := svc.ChangeLocalPassword(ctx, login1.Principal, "InitPassword#2026!", "RotatedStrong#2026!", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("ChangeLocalPassword: %v", err)
	}
	if rotated.Principal.MustChangePassword || !rotated.Principal.MFASetupRequired {
		t.Fatalf("expected MFASetupRequired=true after password change, got %+v", rotated.Principal)
	}
	// Refresh is now blocked by MFASetupRequired.
	if _, _, err := svc.Refresh(ctx, rotated.Token); !errors.Is(err, apperror.ErrMFASetupRequired) {
		t.Fatalf("Refresh while MFASetupRequired = %v, want ErrMFASetupRequired", err)
	}

	// BeginMFASetup encrypts secret at rest (ciphertext != plaintext).
	setup, err := svc.BeginMFASetup(ctx, rotated.Principal)
	if err != nil {
		t.Fatalf("BeginMFASetup: %v", err)
	}
	if setup.Issuer != "FinBank RAG" || setup.AccountName != "mfa-owner@bank.test" || !strings.HasPrefix(setup.OtpauthURI, "otpauth://totp/") {
		t.Fatalf("unexpected setup view: %+v", setup)
	}
	var dbUser models.User
	if err := db.First(&dbUser, "id = ?", boot.UserID).Error; err != nil {
		t.Fatalf("load user after setup: %v", err)
	}
	if dbUser.MFATOTPPendingCipher == "" || strings.Contains(dbUser.MFATOTPPendingCipher, setup.Secret) || !strings.HasPrefix(dbUser.MFATOTPPendingCipher, "v2:") {
		t.Fatalf("pending cipher must be encrypted v2 envelope without plaintext secret, got %q", dbUser.MFATOTPPendingCipher)
	}

	secretBytes, err := decodeTOTPSecret(setup.Secret)
	if err != nil {
		t.Fatalf("decode setup secret: %v", err)
	}

	// Bad code rejected on ConfirmMFASetup.
	if _, err := svc.ConfirmMFASetup(ctx, rotated.Principal, "000000"); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("ConfirmMFASetup bad code = %v, want ErrUnauthenticated", err)
	}

	// Valid TOTP confirms setup and returns 10 recovery codes; DB stores only salted hashes.
	confirmCode := generateTOTPCode(secretBytes, now.Unix()/30)
	confirmed, err := svc.ConfirmMFASetup(ctx, rotated.Principal, confirmCode)
	if err != nil {
		t.Fatalf("ConfirmMFASetup: %v", err)
	}
	if !confirmed.Enabled || confirmed.EnrolledAt == nil || len(confirmed.RecoveryCodes) != 10 || confirmed.RecoveryCodesRemaining != 10 {
		t.Fatalf("unexpected confirm view: %+v", confirmed)
	}
	if err := db.First(&dbUser, "id = ?", boot.UserID).Error; err != nil {
		t.Fatalf("load user after confirm: %v", err)
	}
	if !dbUser.MFAEnabled || dbUser.MFATOTPPendingCipher != "" || dbUser.MFATOTPSecretCipher == "" || strings.Contains(dbUser.MFATOTPSecretCipher, setup.Secret) {
		t.Fatalf("unexpected DB state after confirm: enabled=%v pending=%q secret=%q", dbUser.MFAEnabled, dbUser.MFATOTPPendingCipher, dbUser.MFATOTPSecretCipher)
	}
	for _, rc := range confirmed.RecoveryCodes {
		if strings.Contains(dbUser.MFARecoveryCodeHashes, rc) || strings.Contains(dbUser.MFARecoveryCodeHashes, normalizeRecoveryCode(rc)) {
			t.Fatalf("plaintext recovery code %q leaked into DB column", rc)
		}
	}

	// Now Authenticate & Refresh succeed without MFASetupRequired.
	authed, err := svc.Authenticate(ctx, rotated.Token)
	if err != nil || !authed.MFAEnabled || authed.MFASetupRequired {
		t.Fatalf("Authenticate after MFA confirm = (%+v, %v)", authed, err)
	}
	if _, _, err := svc.Refresh(ctx, rotated.Token); err != nil {
		t.Fatalf("Refresh after MFA confirm failed: %v", err)
	}

	// Local login with MFA enabled returns challenge token and creates NO AuthSession.
	var sessionsBefore int64
	db.Model(&models.AuthSession{}).Count(&sessionsBefore)
	challengeRes, err := svc.LoginLocal(ctx, "mfa-owner@bank.test", "RotatedStrong#2026!", "", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("LoginLocal with MFA: %v", err)
	}
	if !challengeRes.MFARequired || challengeRes.Token != "" || challengeRes.MFAChallengeToken == "" || challengeRes.MFAChallengeExpiresAt == nil {
		t.Fatalf("expected MFA challenge result, got %+v", challengeRes)
	}
	var sessionsAfterChallenge int64
	db.Model(&models.AuthSession{}).Count(&sessionsAfterChallenge)
	if sessionsAfterChallenge != sessionsBefore {
		t.Fatalf("MFA challenge must not create an AuthSession (before=%d after=%d)", sessionsBefore, sessionsAfterChallenge)
	}
	// Challenge token cannot authenticate directly.
	if _, err := svc.Authenticate(ctx, challengeRes.MFAChallengeToken); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("Authenticate with challenge token = %v, want ErrUnauthenticated", err)
	}

	// Replaying the enrollment TOTP code in the same step fails (monotonic replay guard).
	if _, err := svc.VerifyMFAChallenge(ctx, challengeRes.MFAChallengeToken, confirmCode, "ua", "127.0.0.1"); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("replayed TOTP code on verify = %v, want ErrUnauthenticated", err)
	}

	// Advance clock by 30s -> valid TOTP completes login and creates session.
	now = now.Add(30 * time.Second)
	verifyCode := generateTOTPCode(secretBytes, now.Unix()/30)
	verified, err := svc.VerifyMFAChallenge(ctx, challengeRes.MFAChallengeToken, verifyCode, "ua", "127.0.0.1")
	if err != nil || verified.Token == "" || verified.MFARequired || !verified.Principal.MFAEnabled {
		t.Fatalf("VerifyMFAChallenge = (%+v, %v)", verified, err)
	}

	// Replaying the same challenge token (even with a newer valid code) fails because jti is consumed.
	now = now.Add(30 * time.Second)
	laterCode := generateTOTPCode(secretBytes, now.Unix()/30)
	if _, err := svc.VerifyMFAChallenge(ctx, challengeRes.MFAChallengeToken, laterCode, "ua", "127.0.0.1"); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("reusing consumed challenge token = %v, want ErrUnauthenticated", err)
	}

	// Recovery code login works once and fails on second attempt.
	challenge2, err := svc.LoginLocal(ctx, "mfa-owner@bank.test", "RotatedStrong#2026!", "", "ua", "127.0.0.1")
	if err != nil || !challenge2.MFARequired {
		t.Fatalf("second LoginLocal: %+v, %v", challenge2, err)
	}
	rcSession, err := svc.VerifyMFAChallenge(ctx, challenge2.MFAChallengeToken, confirmed.RecoveryCodes[0], "ua", "127.0.0.1")
	if err != nil || rcSession.Token == "" {
		t.Fatalf("VerifyMFAChallenge with recovery code: %+v, %v", rcSession, err)
	}
	statusAfterRC, err := svc.GetMFAStatus(ctx, rcSession.Principal)
	if err != nil || !statusAfterRC.Enabled || statusAfterRC.RecoveryCodesRemaining != 9 || !statusAfterRC.Required {
		t.Fatalf("GetMFAStatus after recovery code = (%+v, %v)", statusAfterRC, err)
	}

	challenge3, err := svc.LoginLocal(ctx, "mfa-owner@bank.test", "RotatedStrong#2026!", "", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("third LoginLocal: %v", err)
	}
	if _, err := svc.VerifyMFAChallenge(ctx, challenge3.MFAChallengeToken, confirmed.RecoveryCodes[0], "ua", "127.0.0.1"); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("reusing consumed recovery code = %v, want ErrUnauthenticated", err)
	}

	// ResetLocalAdminMFA rejects mismatched tenant and external users, then resets local admin MFA and revokes active sessions.
	if _, err := ResetLocalAdminMFA(ctx, db, "mfa-owner@bank.test", "wrong-tenant"); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("ResetLocalAdminMFA wrong tenant = %v, want ErrNotFound", err)
	}
	if _, err := ResetLocalAdminMFA(ctx, db, "ext@bank.test", ""); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("ResetLocalAdminMFA external user = %v, want ErrNotFound", err)
	}
	resetInfo, err := ResetLocalAdminMFA(ctx, db, "mfa-owner@bank.test", "t-mfa")
	if err != nil || resetInfo.MFAEnabled || resetInfo.MFAEnrolledAt != nil {
		t.Fatalf("ResetLocalAdminMFA = (%+v, %v)", resetInfo, err)
	}
	if _, err := svc.Authenticate(ctx, rcSession.Token); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("session must be revoked after ResetLocalAdminMFA, got %v", err)
	}
	var resetUser models.User
	if err := db.First(&resetUser, "id = ?", boot.UserID).Error; err != nil {
		t.Fatalf("reload user after reset: %v", err)
	}
	if resetUser.MFAEnabled || resetUser.MFATOTPSecretCipher != "" || resetUser.MFATOTPPendingCipher != "" || resetUser.MFARecoveryCodeHashes != "[]" || resetUser.MFAEnrolledAt != nil || resetUser.MFALastTOTPStep != 0 {
		t.Fatalf("ResetLocalAdminMFA left residual MFA columns: %+v", resetUser)
	}
	var resetAudits int64
	db.Model(&models.AuditLog{}).Where("tenant_id = ? AND action = ?", "t-mfa", "local_admin_mfa_reset").Count(&resetAudits)
	if resetAudits != 1 {
		t.Fatalf("expected 1 local_admin_mfa_reset audit row, got %d", resetAudits)
	}
}

func TestLDAPMFAChallengeAndExternalDisableWithoutPassword(t *testing.T) {
	ctx := context.Background()
	svc := newLDAPTestService(t, &fakeLDAP{
		users: []LDAPIdentity{{
			DN: "uid=alice,ou=people,dc=example,dc=com", Username: "alice",
			Email: "alice@example.com", Name: "Alice", TenantID: "tenant-a", Groups: []string{"cn=staff"},
		}},
		roles: map[string]string{"cn=staff": "member"},
	})
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	svc.SetClock(func() time.Time { return now })

	// First LDAP login (no MFA) issues session immediately.
	initial, err := svc.LoginLDAP(ctx, "alice", "secret", "ua", "127.0.0.1")
	if err != nil || initial.MFARequired || initial.Token == "" {
		t.Fatalf("initial LoginLDAP = (%+v, %v)", initial, err)
	}
	// Enroll MFA using fallback AES-256-GCM cipher (SetSecretCipher not called).
	setup, err := svc.BeginMFASetup(ctx, initial.Principal)
	if err != nil {
		t.Fatalf("BeginMFASetup: %v", err)
	}
	secretBytes, err := decodeTOTPSecret(setup.Secret)
	if err != nil {
		t.Fatalf("decode secret: %v", err)
	}
	if _, err := svc.ConfirmMFASetup(ctx, initial.Principal, generateTOTPCode(secretBytes, now.Unix()/30)); err != nil {
		t.Fatalf("ConfirmMFASetup: %v", err)
	}

	// Subsequent LDAP login returns MFA challenge with no session token.
	chal, err := svc.LoginLDAP(ctx, "alice", "secret", "ua", "127.0.0.1")
	if err != nil || !chal.MFARequired || chal.Token != "" || chal.MFAChallengeToken == "" {
		t.Fatalf("LDAP login with MFA = (%+v, %v)", chal, err)
	}
	now = now.Add(30 * time.Second)
	verified, err := svc.VerifyMFAChallenge(ctx, chal.MFAChallengeToken, generateTOTPCode(secretBytes, now.Unix()/30), "ua", "127.0.0.1")
	if err != nil || verified.Token == "" || !verified.Principal.MFAEnabled {
		t.Fatalf("VerifyMFAChallenge for LDAP = (%+v, %v)", verified, err)
	}

	// External (LDAP) user can disable MFA with just a valid TOTP code (no currentPassword required).
	now = now.Add(30 * time.Second)
	status, err := svc.DisableMFA(ctx, verified.Principal, generateTOTPCode(secretBytes, now.Unix()/30), "")
	if err != nil || status.Enabled || status.Required {
		t.Fatalf("DisableMFA for LDAP user = (%+v, %v)", status, err)
	}
	// Ensure fallback cipher never leaks plaintext into DB.
	var stored models.User
	if err := svc.db.First(&stored, "id = ?", verified.User.ID).Error; err != nil {
		t.Fatalf("reload ldap user: %v", err)
	}
	if stored.MFAEnabled || stored.MFATOTPSecretCipher != "" {
		t.Fatalf("expected cleared MFA state after disable, got %+v", stored)
	}
	// Ensure API key principal cannot access MFA status or setup.
	apiKeyPrincipal := authz.Principal{
		SubjectID: verified.User.ID, TenantID: "tenant-a", CredentialType: "api_key",
	}
	if _, err := svc.GetMFAStatus(ctx, apiKeyPrincipal); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("api_key GetMFAStatus = %v, want ErrForbidden", err)
	}
	if _, err := svc.BeginMFASetup(ctx, apiKeyPrincipal); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("api_key BeginMFASetup = %v, want ErrForbidden", err)
	}
}

type fakeMFARedisEntry struct {
	val    string
	ttl    time.Duration
	expiry time.Time
}

type fakeMFARedis struct {
	mu      sync.Mutex
	entries map[string]fakeMFARedisEntry
	nowFunc func() time.Time
	failErr error
	incrErr error
}

func newFakeMFARedis(nowFunc func() time.Time) *fakeMFARedis {
	return &fakeMFARedis{
		entries: make(map[string]fakeMFARedisEntry),
		nowFunc: nowFunc,
	}
}

func (r *fakeMFARedis) now() time.Time {
	if r.nowFunc != nil {
		return r.nowFunc()
	}
	return time.Now()
}

func (r *fakeMFARedis) getActiveLocked(key string) (fakeMFARedisEntry, bool) {
	entry, ok := r.entries[key]
	if !ok {
		return fakeMFARedisEntry{}, false
	}
	if !entry.expiry.IsZero() && !r.now().Before(entry.expiry) {
		delete(r.entries, key)
		return fakeMFARedisEntry{}, false
	}
	return entry, true
}

func (r *fakeMFARedis) Exists(_ context.Context, keys ...string) *redis.IntCmd {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failErr != nil {
		return redis.NewIntResult(0, r.failErr)
	}
	var count int64
	for _, k := range keys {
		if _, ok := r.getActiveLocked(k); ok {
			count++
		}
	}
	return redis.NewIntResult(count, nil)
}

func (r *fakeMFARedis) SetNX(_ context.Context, key string, value any, expiration time.Duration) *redis.BoolCmd {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failErr != nil {
		return redis.NewBoolResult(false, r.failErr)
	}
	if _, exists := r.getActiveLocked(key); exists {
		return redis.NewBoolResult(false, nil)
	}
	var exp time.Time
	if expiration > 0 {
		exp = r.now().Add(expiration)
	}
	r.entries[key] = fakeMFARedisEntry{val: fmt.Sprint(value), ttl: expiration, expiry: exp}
	return redis.NewBoolResult(true, nil)
}

func (r *fakeMFARedis) Set(_ context.Context, key string, value any, expiration time.Duration) *redis.StatusCmd {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failErr != nil {
		return redis.NewStatusResult("", r.failErr)
	}
	var exp time.Time
	if expiration > 0 {
		exp = r.now().Add(expiration)
	}
	r.entries[key] = fakeMFARedisEntry{val: fmt.Sprint(value), ttl: expiration, expiry: exp}
	return redis.NewStatusResult("OK", nil)
}

func (r *fakeMFARedis) Del(_ context.Context, keys ...string) *redis.IntCmd {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failErr != nil {
		return redis.NewIntResult(0, r.failErr)
	}
	var removed int64
	for _, k := range keys {
		if _, ok := r.getActiveLocked(k); ok {
			delete(r.entries, k)
			removed++
		}
	}
	return redis.NewIntResult(removed, nil)
}

func (r *fakeMFARedis) Incr(_ context.Context, key string) *redis.IntCmd {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failErr != nil {
		return redis.NewIntResult(0, r.failErr)
	}
	if r.incrErr != nil {
		return redis.NewIntResult(0, r.incrErr)
	}
	var next int64 = 1
	var expiry time.Time
	var ttl time.Duration
	if entry, ok := r.getActiveLocked(key); ok {
		var cur int64
		_, _ = fmt.Sscan(entry.val, &cur)
		next = cur + 1
		expiry = entry.expiry
		ttl = entry.ttl
	}
	r.entries[key] = fakeMFARedisEntry{val: fmt.Sprintf("%d", next), ttl: ttl, expiry: expiry}
	return redis.NewIntResult(next, nil)
}

func (r *fakeMFARedis) Expire(_ context.Context, key string, expiration time.Duration) *redis.BoolCmd {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failErr != nil {
		return redis.NewBoolResult(false, r.failErr)
	}
	entry, ok := r.getActiveLocked(key)
	if !ok {
		return redis.NewBoolResult(false, nil)
	}
	entry.ttl = expiration
	entry.expiry = r.now().Add(expiration)
	r.entries[key] = entry
	return redis.NewBoolResult(true, nil)
}

type hookSecretCipher struct {
	inner     SecretCipher
	onDecrypt func()
}

func (h *hookSecretCipher) EncryptContext(ctx context.Context, plaintext []byte) (string, error) {
	return h.inner.EncryptContext(ctx, plaintext)
}

func (h *hookSecretCipher) DecryptContext(ctx context.Context, encoded string) ([]byte, error) {
	plain, err := h.inner.DecryptContext(ctx, encoded)
	if err == nil && h.onDecrypt != nil {
		h.onDecrypt()
	}
	return plain, err
}

func TestConfirmMFASetupRevokesOtherSessionsAndReEncryptsWithActiveKey(t *testing.T) {
	ctx := context.Background()
	db := openLocalAdminTestDB(t)

	boot, err := BootstrapLocalAdmin(ctx, db, BootstrapLocalAdminInput{
		TenantID: "t-mfa-1", TenantName: "MFA Org 1", Email: "multi-session@bank.test", Password: "InitPassword#2026!",
	})
	if err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}
	if err := db.Create(&models.Tenant{ID: "t-mfa-2", Name: "MFA Org 2", Quota: "{}", RetrievalConfig: "{}", ChunkingConfig: "{}"}).Error; err != nil {
		t.Fatalf("create second tenant: %v", err)
	}
	if err := db.Create(&models.Membership{TenantID: "t-mfa-2", UserID: boot.UserID, Role: "owner"}).Error; err != nil {
		t.Fatalf("create second membership: %v", err)
	}

	k1Raw := make([]byte, 32)
	k2Raw := make([]byte, 32)
	_, _ = rand.Read(k1Raw)
	_, _ = rand.Read(k2Raw)
	k1 := base64.StdEncoding.EncodeToString(k1Raw)
	k2 := base64.StdEncoding.EncodeToString(k2Raw)
	cipherK1, err := secrets.NewKeyring("k1:"+k1, "", "k1")
	if err != nil {
		t.Fatalf("NewKeyring k1: %v", err)
	}
	cipherK2, err := secrets.NewKeyring("k1:"+k1+",k2:"+k2, "", "k2")
	if err != nil {
		t.Fatalf("NewKeyring k2: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
	svc, err := NewService(db, AuthOptions{
		SessionTTLSeconds: 3600,
		JWTIssuer:         "rag-platform",
		JWTAudience:       "rag-platform-api",
		SigningKeys:       []string{"k1:local-admin-test-signing-key-32-chars-minimum"},
		ActiveKeyID:       "k1",
		APIKeyPepper:      "mfa-test-pepper",
		LocalAdmin:        LocalAdminOptions{Enabled: true, MFARequired: false, RateLimitPerMinute: 10, PasswordMinLength: 12},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	svc.SetClock(func() time.Time { return now })
	svc.SetSecretCipher(cipherK1)

	sessA, err := svc.LoginLocal(ctx, "multi-session@bank.test", "InitPassword#2026!", "t-mfa-1", "ua-a", "10.0.0.1")
	if err != nil {
		t.Fatalf("LoginLocal sessA: %v", err)
	}
	sessB, err := svc.LoginLocal(ctx, "multi-session@bank.test", "InitPassword#2026!", "t-mfa-1", "ua-b", "10.0.0.2")
	if err != nil {
		t.Fatalf("LoginLocal sessB: %v", err)
	}
	sessC, err := svc.LoginLocal(ctx, "multi-session@bank.test", "InitPassword#2026!", "t-mfa-2", "ua-c", "10.0.0.3")
	if err != nil {
		t.Fatalf("LoginLocal sessC: %v", err)
	}

	// Begin setup while k1 is active.
	setup, err := svc.BeginMFASetup(ctx, sessB.Principal)
	if err != nil {
		t.Fatalf("BeginMFASetup: %v", err)
	}
	var beforeConfirm models.User
	if err := db.First(&beforeConfirm, "id = ?", boot.UserID).Error; err != nil {
		t.Fatalf("load pending user: %v", err)
	}
	if !strings.HasPrefix(beforeConfirm.MFATOTPPendingCipher, "v2:k1:") {
		t.Fatalf("pending cipher = %q, want v2:k1: prefix", beforeConfirm.MFATOTPPendingCipher)
	}

	// Rotate active cipher to k2 before ConfirmMFASetup.
	svc.SetSecretCipher(cipherK2)
	secretBytes, err := decodeTOTPSecret(setup.Secret)
	if err != nil {
		t.Fatalf("decode secret: %v", err)
	}
	if _, err := svc.ConfirmMFASetup(ctx, sessB.Principal, generateTOTPCode(secretBytes, now.Unix()/30)); err != nil {
		t.Fatalf("ConfirmMFASetup: %v", err)
	}

	// Active secret must be re-encrypted under active key k2.
	var afterConfirm models.User
	if err := db.First(&afterConfirm, "id = ?", boot.UserID).Error; err != nil {
		t.Fatalf("load confirmed user: %v", err)
	}
	if !strings.HasPrefix(afterConfirm.MFATOTPSecretCipher, "v2:k2:") {
		t.Fatalf("confirmed secret cipher = %q, want re-encrypted v2:k2: prefix", afterConfirm.MFATOTPSecretCipher)
	}

	// Session A (same tenant) and Session C (other tenant) must be revoked immediately; Session B stays valid.
	if _, err := svc.Authenticate(ctx, sessA.Token); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("Session A after ConfirmMFASetup = %v, want ErrUnauthenticated", err)
	}
	if _, err := svc.Authenticate(ctx, sessC.Token); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("Session C (other tenant) after ConfirmMFASetup = %v, want ErrUnauthenticated", err)
	}
	authedB, err := svc.Authenticate(ctx, sessB.Token)
	if err != nil || !authedB.MFAEnabled || authedB.CredentialID != sessB.Principal.CredentialID {
		t.Fatalf("Session B must remain valid after ConfirmMFASetup, got (%+v, %v)", authedB, err)
	}
}

func TestUserBeforeCreatePreservesRecoveryCodesOnPartialStructUpdates(t *testing.T) {
	db := openLocalAdminTestDB(t)
	user := models.User{ID: "u-partial", Email: "partial@bank.test", DisplayName: "Initial Name"}
	if err := db.Create(&user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	if user.MFARecoveryCodeHashes != "[]" {
		t.Fatalf("BeforeCreate default MFARecoveryCodeHashes = %q, want []", user.MFARecoveryCodeHashes)
	}

	savedHashes := `[{"salt":"0123456789abcdef0123456789abcdef","hash":"abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"}]`
	if err := db.Model(&models.User{}).Where("id = ?", user.ID).Update("mfa_recovery_code_hashes", savedHashes).Error; err != nil {
		t.Fatalf("set recovery code hashes: %v", err)
	}

	// Partial struct update with zero-value MFARecoveryCodeHashes must NOT wipe mfa_recovery_code_hashes.
	if err := db.Model(&models.User{}).Where("id = ?", user.ID).Updates(models.User{DisplayName: "Updated Name"}).Error; err != nil {
		t.Fatalf("partial struct update: %v", err)
	}

	var reloaded models.User
	if err := db.First(&reloaded, "id = ?", user.ID).Error; err != nil {
		t.Fatalf("reload user: %v", err)
	}
	if reloaded.DisplayName != "Updated Name" {
		t.Fatalf("DisplayName = %q, want Updated Name", reloaded.DisplayName)
	}
	if reloaded.MFARecoveryCodeHashes != savedHashes {
		t.Fatalf("partial struct update overwrote mfa_recovery_code_hashes: got %q, want %q", reloaded.MFARecoveryCodeHashes, savedHashes)
	}
}

func TestFallbackMFACipherMultiKidV2LegacyV1AndSecretCipherTransition(t *testing.T) {
	ctx := context.Background()
	keysV1 := map[string][]byte{"k1": []byte("first-signing-key-32-chars-minimum")}
	c1, err := newFallbackMFACipher(keysV1, "k1")
	if err != nil {
		t.Fatalf("newFallbackMFACipher k1: %v", err)
	}
	plain := []byte("01234567890123456789")
	ctV2K1, err := c1.EncryptContext(ctx, plain)
	if err != nil {
		t.Fatalf("EncryptContext k1: %v", err)
	}
	if !strings.HasPrefix(ctV2K1, "mfa-fallback-v2:k1:") {
		t.Fatalf("unexpected v2 ciphertext prefix: %q", ctV2K1)
	}

	// Craft legacy v1 ciphertext (no kid, nil AAD) sealed with k1.
	nonce := make([]byte, c1.aeads["k1"].NonceSize())
	_, _ = rand.Read(nonce)
	legacyV1K1 := mfaFallbackCipherV1Prefix + base64.RawStdEncoding.EncodeToString(c1.aeads["k1"].Seal(nonce, nonce, plain, nil))

	// Rotate signing keyring to active k2 while retaining k1.
	keysV2 := map[string][]byte{
		"k1": []byte("first-signing-key-32-chars-minimum"),
		"k2": []byte("second-signing-key-32-chars-minimum"),
	}
	c2, err := newFallbackMFACipher(keysV2, "k2")
	if err != nil {
		t.Fatalf("newFallbackMFACipher k2: %v", err)
	}
	ctV2K2, err := c2.EncryptContext(ctx, plain)
	if err != nil {
		t.Fatalf("EncryptContext k2: %v", err)
	}
	if !strings.HasPrefix(ctV2K2, "mfa-fallback-v2:k2:") {
		t.Fatalf("unexpected rotated v2 ciphertext prefix: %q", ctV2K2)
	}
	for name, ct := range map[string]string{
		"v2-k1":     ctV2K1,
		"v2-k2":     ctV2K2,
		"legacy-v1": legacyV1K1,
	} {
		got, decErr := c2.DecryptContext(ctx, ct)
		if decErr != nil || string(got) != string(plain) {
			t.Fatalf("decrypt %s = (%q, %v), want %q", name, got, decErr, plain)
		}
	}
	// AAD kid mismatch (relabeled k1 ciphertext as k2) must fail authentication.
	tamperedAAD := strings.Replace(ctV2K1, "mfa-fallback-v2:k1:", "mfa-fallback-v2:k2:", 1)
	if _, err := c2.DecryptContext(ctx, tamperedAAD); err == nil {
		t.Fatal("relabeled kid AAD mismatch must fail decryption")
	}

	// End-to-end transition: enroll under fallback cipher, then attach KMS SetSecretCipher -> decryption must still work!
	db := openLocalAdminTestDB(t)
	if _, err := BootstrapLocalAdmin(ctx, db, BootstrapLocalAdminInput{
		TenantID: "t-trans", TenantName: "Trans Org", Email: "trans@bank.test", Password: "InitPassword#2026!",
	}); err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
	svc, err := NewService(db, AuthOptions{
		SessionTTLSeconds: 3600,
		JWTIssuer:         "rag-platform",
		JWTAudience:       "rag-platform-api",
		SigningKeys:       []string{"k1:first-signing-key-32-chars-minimum", "k2:second-signing-key-32-chars-minimum"},
		ActiveKeyID:       "k2",
		APIKeyPepper:      "mfa-test-pepper",
		LocalAdmin:        LocalAdminOptions{Enabled: true, RateLimitPerMinute: 10, PasswordMinLength: 12},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	svc.SetClock(func() time.Time { return now })

	login1, err := svc.LoginLocal(ctx, "trans@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("LoginLocal: %v", err)
	}
	setup, err := svc.BeginMFASetup(ctx, login1.Principal)
	if err != nil {
		t.Fatalf("BeginMFASetup fallback: %v", err)
	}
	secBytes, _ := decodeTOTPSecret(setup.Secret)
	if _, err := svc.ConfirmMFASetup(ctx, login1.Principal, generateTOTPCode(secBytes, now.Unix()/30)); err != nil {
		t.Fatalf("ConfirmMFASetup fallback: %v", err)
	}

	// Now wire SetSecretCipher (KMS/keyring): existing fallback ciphertext must still decrypt on VerifyMFAChallenge & DisableMFA!
	rawKey := make([]byte, 32)
	_, _ = rand.Read(rawKey)
	kmsCipher, err := secrets.NewCipher(base64.StdEncoding.EncodeToString(rawKey))
	if err != nil {
		t.Fatalf("secrets.NewCipher: %v", err)
	}
	svc.SetSecretCipher(kmsCipher)

	chal, err := svc.LoginLocal(ctx, "trans@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if err != nil || !chal.MFARequired {
		t.Fatalf("LoginLocal after SetSecretCipher = (%+v, %v)", chal, err)
	}
	now = now.Add(30 * time.Second)
	verified, err := svc.VerifyMFAChallenge(ctx, chal.MFAChallengeToken, generateTOTPCode(secBytes, now.Unix()/30), "ua", "127.0.0.1")
	if err != nil || verified.Token == "" {
		t.Fatalf("VerifyMFAChallenge on fallback secret after SetSecretCipher = (%+v, %v)", verified, err)
	}
	now = now.Add(30 * time.Second)
	if _, err := svc.DisableMFA(ctx, verified.Principal, generateTOTPCode(secBytes, now.Unix()/30), "InitPassword#2026!"); err != nil {
		t.Fatalf("DisableMFA on fallback secret after SetSecretCipher: %v", err)
	}
}

func TestMFAChallengeRedisCrossReplicaSingleUseRollbackAndFailureCap(t *testing.T) {
	ctx := context.Background()
	db := openLocalAdminTestDB(t)
	boot, err := BootstrapLocalAdmin(ctx, db, BootstrapLocalAdminInput{
		TenantID: "t-redis", TenantName: "Redis Org", Email: "redis-mfa@bank.test", Password: "InitPassword#2026!",
	})
	if err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
	fakeRedis := newFakeMFARedis(func() time.Time { return now })
	opts := AuthOptions{
		SessionTTLSeconds: 3600,
		JWTIssuer:         "rag-platform",
		JWTAudience:       "rag-platform-api",
		SigningKeys:       []string{"k1:local-admin-test-signing-key-32-chars-minimum"},
		ActiveKeyID:       "k1",
		APIKeyPepper:      "mfa-test-pepper",
		MFA:               MFAOptions{Issuer: "FinBank", ChallengeTTLSeconds: 300},
		LocalAdmin:        LocalAdminOptions{Enabled: true, RateLimitPerMinute: 30, PasswordMinLength: 12},
	}
	replicaA, err := NewService(db, opts)
	if err != nil {
		t.Fatalf("replicaA: %v", err)
	}
	replicaB, err := NewService(db, opts)
	if err != nil {
		t.Fatalf("replicaB: %v", err)
	}
	replicaA.SetClock(func() time.Time { return now })
	replicaB.SetClock(func() time.Time { return now })
	replicaA.SetRedisClient(fakeRedis)
	replicaB.SetRedisClient(fakeRedis)

	login1, err := replicaA.LoginLocal(ctx, "redis-mfa@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("LoginLocal: %v", err)
	}
	setup, err := replicaA.BeginMFASetup(ctx, login1.Principal)
	if err != nil {
		t.Fatalf("BeginMFASetup: %v", err)
	}
	secretBytes, _ := decodeTOTPSecret(setup.Secret)
	if _, err := replicaA.ConfirmMFASetup(ctx, login1.Principal, generateTOTPCode(secretBytes, now.Unix()/30)); err != nil {
		t.Fatalf("ConfirmMFASetup: %v", err)
	}

	// 1. Cross-replica single-use jti enforcement via Redis SET NX.
	chal1, err := replicaA.LoginLocal(ctx, "redis-mfa@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if err != nil || !chal1.MFARequired {
		t.Fatalf("chal1: %+v %v", chal1, err)
	}
	now = now.Add(30 * time.Second)
	if _, err := replicaA.VerifyMFAChallenge(ctx, chal1.MFAChallengeToken, generateTOTPCode(secretBytes, now.Unix()/30), "ua", "127.0.0.1"); err != nil {
		t.Fatalf("replicaA VerifyMFAChallenge: %v", err)
	}
	now = now.Add(30 * time.Second)
	if _, err := replicaB.VerifyMFAChallenge(ctx, chal1.MFAChallengeToken, generateTOTPCode(secretBytes, now.Unix()/30), "ua", "127.0.0.1"); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("replicaB replay of consumed jti = %v, want ErrUnauthenticated", err)
	}

	// 2. DB transaction rollback releases consumed Redis jti so legitimate retry succeeds.
	chal2, err := replicaA.LoginLocal(ctx, "redis-mfa@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("chal2: %v", err)
	}
	claims2, _ := replicaA.signer.verifyMFAChallenge(chal2.MFAChallengeToken)
	failOnce := true
	cbName := "test_mfa_rollback_once"
	if err := db.Callback().Create().Before("gorm:create").Register(cbName, func(tx *gorm.DB) {
		if failOnce && tx.Statement != nil && tx.Statement.Table == "auth_sessions" {
			failOnce = false
			_ = tx.AddError(errors.New("simulated db commit failure"))
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	now = now.Add(30 * time.Second)
	if _, err := replicaA.VerifyMFAChallenge(ctx, chal2.MFAChallengeToken, generateTOTPCode(secretBytes, now.Unix()/30), "ua", "127.0.0.1"); err == nil {
		t.Fatal("expected simulated DB failure to fail VerifyMFAChallenge")
	}
	_ = db.Callback().Create().Remove(cbName)
	if fakeRedis.Exists(ctx, mfaRedisJTIKeyPrefix+claims2.TokenID).Val() != 0 {
		t.Fatal("Redis jti key must be released via DEL when DB transaction rolls back")
	}
	if _, err := replicaB.VerifyMFAChallenge(ctx, chal2.MFAChallengeToken, generateTOTPCode(secretBytes, now.Unix()/30), "ua", "127.0.0.1"); err != nil {
		t.Fatalf("retry after rollback must succeed, got %v", err)
	}

	// 3. Per-jti failure cap (5 attempts) burns jti across replicas.
	chal3, err := replicaA.LoginLocal(ctx, "redis-mfa@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("chal3: %v", err)
	}
	claims3, _ := replicaA.signer.verifyMFAChallenge(chal3.MFAChallengeToken)
	for i := 1; i <= 4; i++ {
		target := replicaA
		if i%2 == 0 {
			target = replicaB
		}
		if _, err := target.VerifyMFAChallenge(ctx, chal3.MFAChallengeToken, "000000", "ua", "127.0.0.1"); !errors.Is(err, apperror.ErrUnauthenticated) {
			t.Fatalf("attempt %d = %v, want ErrUnauthenticated", i, err)
		}
		if replicaA.IsMFAChallengeTerminal(ctx, chal3.MFAChallengeToken) {
			t.Fatalf("challenge must remain retryable after %d failures", i)
		}
	}
	// 5th failure burns jti permanently.
	if _, err := replicaB.VerifyMFAChallenge(ctx, chal3.MFAChallengeToken, "000000", "ua", "127.0.0.1"); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("5th failure = %v, want ErrUnauthenticated", err)
	}
	if !replicaA.IsMFAChallengeTerminal(ctx, chal3.MFAChallengeToken) {
		t.Fatal("challenge must be burned after 5 failed attempts")
	}
	if fakeRedis.Exists(ctx, mfaRedisJTIKeyPrefix+claims3.TokenID).Val() != 1 {
		t.Fatal("expected burned mfa:jti key in Redis")
	}
	// 6th attempt with a VALID TOTP code must still be rejected.
	now = now.Add(30 * time.Second)
	if _, err := replicaA.VerifyMFAChallenge(ctx, chal3.MFAChallengeToken, generateTOTPCode(secretBytes, now.Unix()/30), "ua", "127.0.0.1"); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("valid TOTP on burned challenge = %v, want ErrUnauthenticated", err)
	}

	// 4. Redis outage fails closed.
	chal4, err := replicaA.LoginLocal(ctx, "redis-mfa@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("chal4: %v", err)
	}
	fakeRedis.failErr = errors.New("redis connection refused")
	now = now.Add(30 * time.Second)
	if _, err := replicaA.VerifyMFAChallenge(ctx, chal4.MFAChallengeToken, generateTOTPCode(secretBytes, now.Unix()/30), "ua", "127.0.0.1"); err == nil {
		t.Fatal("VerifyMFAChallenge must fail closed when Redis errors")
	}
	fakeRedis.failErr = nil
	_ = boot
}

func TestMFAChallengeInMemoryFailureCapAndFailClosedCapacity(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	store := &mfaChallengeStore{
		consumed:   make(map[string]time.Time),
		failures:   make(map[string]mfaFailureEntry),
		maxEntries: 3,
	}

	// Fill 3 unexpired jtis.
	for i := 1; i <= 3; i++ {
		jti := fmt.Sprintf("jti-%d", i)
		ok, err := store.tryConsume(ctx, jti, now.Add(5*time.Minute), now)
		if err != nil || !ok {
			t.Fatalf("tryConsume %s = (%v, %v), want (true, nil)", jti, ok, err)
		}
	}
	// 4th unexpired jti MUST fail closed and MUST NOT evict jti-1..jti-3.
	if ok, err := store.tryConsume(ctx, "jti-4", now.Add(5*time.Minute), now); err != nil || ok {
		t.Fatalf("tryConsume at capacity = (%v, %v), want (false, nil)", ok, err)
	}
	if !store.isAtCapacity(now) {
		t.Fatal("expected store.isAtCapacity to report true")
	}
	for i := 1; i <= 3; i++ {
		jti := fmt.Sprintf("jti-%d", i)
		consumed, err := store.isConsumed(ctx, jti, now)
		if err != nil || !consumed {
			t.Fatalf("unexpired %s was evicted!", jti)
		}
	}

	// Once expired, pruning frees capacity and accepts new jtis.
	afterExpiry := now.Add(6 * time.Minute)
	if store.isAtCapacity(afterExpiry) {
		t.Fatal("expected expired entries to be pruned")
	}
	if ok, err := store.tryConsume(ctx, "jti-after", afterExpiry.Add(5*time.Minute), afterExpiry); err != nil || !ok {
		t.Fatalf("tryConsume after expiry = (%v, %v), want (true, nil)", ok, err)
	}

	// In-memory 5-failure cap burns jti.
	for i := 1; i <= 4; i++ {
		burned, err := store.recordFailure(ctx, "jti-fail", afterExpiry.Add(5*time.Minute), afterExpiry)
		if err != nil || burned {
			t.Fatalf("failure %d = (%v, %v), want (false, nil)", i, burned, err)
		}
	}
	burned, err := store.recordFailure(ctx, "jti-fail", afterExpiry.Add(5*time.Minute), afterExpiry)
	if err != nil || !burned {
		t.Fatalf("5th failure = (%v, %v), want (true, nil)", burned, err)
	}
	if consumed, _ := store.isConsumed(ctx, "jti-fail", afterExpiry); !consumed {
		t.Fatal("jti-fail must be burned after 5th failure")
	}
}

func TestMFAChallengeRejectedAfterSameSecondPasswordUpdateOrMFAReEnroll(t *testing.T) {
	ctx := context.Background()
	db := openLocalAdminTestDB(t)
	if _, err := BootstrapLocalAdmin(ctx, db, BootstrapLocalAdminInput{
		TenantID: "t-sec", TenantName: "Sec Org", Email: "sec@bank.test", Password: "InitPassword#2026!",
	}); err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
	svc, err := NewService(db, AuthOptions{
		SessionTTLSeconds: 3600,
		JWTIssuer:         "rag-platform",
		JWTAudience:       "rag-platform-api",
		SigningKeys:       []string{"k1:local-admin-test-signing-key-32-chars-minimum"},
		ActiveKeyID:       "k1",
		APIKeyPepper:      "mfa-test-pepper",
		LocalAdmin:        LocalAdminOptions{Enabled: true, RateLimitPerMinute: 30, PasswordMinLength: 12},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	svc.SetClock(func() time.Time { return now })

	login1, err := svc.LoginLocal(ctx, "sec@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("LoginLocal: %v", err)
	}
	setup1, err := svc.BeginMFASetup(ctx, login1.Principal)
	if err != nil {
		t.Fatalf("BeginMFASetup: %v", err)
	}
	sec1, _ := decodeTOTPSecret(setup1.Secret)
	if _, err := svc.ConfirmMFASetup(ctx, login1.Principal, generateTOTPCode(sec1, now.Unix()/30)); err != nil {
		t.Fatalf("ConfirmMFASetup: %v", err)
	}

	// 1. Challenge issued at T+100ms, password changed at T+250ms (SAME Unix second!).
	now = now.Add(30*time.Second + 100*time.Millisecond)
	chalBeforePw, err := svc.LoginLocal(ctx, "sec@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if err != nil || !chalBeforePw.MFARequired {
		t.Fatalf("chalBeforePw: %+v %v", chalBeforePw, err)
	}
	now = now.Add(150 * time.Millisecond) // still same Unix second!
	rotated, err := svc.ChangeLocalPassword(ctx, login1.Principal, "InitPassword#2026!", "NewStrongPass#2026!", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("ChangeLocalPassword: %v", err)
	}
	if _, err := svc.VerifyMFAChallenge(ctx, chalBeforePw.MFAChallengeToken, generateTOTPCode(sec1, now.Unix()/30), "ua", "127.0.0.1"); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("challenge issued before same-second password change = %v, want ErrUnauthenticated", err)
	}

	// 2. Challenge issued at T2+100ms, MFA disabled & re-enrolled at T2+300ms (SAME Unix second!).
	now = now.Truncate(time.Second).Add(30*time.Second + 100*time.Millisecond)
	chalBeforeReEnroll, err := svc.LoginLocal(ctx, "sec@bank.test", "NewStrongPass#2026!", "", "ua", "127.0.0.1")
	if err != nil || !chalBeforeReEnroll.MFARequired {
		t.Fatalf("chalBeforeReEnroll: %+v %v", chalBeforeReEnroll, err)
	}
	now = now.Add(100 * time.Millisecond)
	if _, err := svc.DisableMFA(ctx, rotated.Principal, generateTOTPCode(sec1, now.Unix()/30), "NewStrongPass#2026!"); err != nil {
		t.Fatalf("DisableMFA: %v", err)
	}
	setup2, err := svc.BeginMFASetup(ctx, rotated.Principal)
	if err != nil {
		t.Fatalf("BeginMFASetup 2: %v", err)
	}
	sec2, _ := decodeTOTPSecret(setup2.Secret)
	now = now.Add(100 * time.Millisecond) // still same Unix second as chalBeforeReEnroll!
	if _, err := svc.ConfirmMFASetup(ctx, rotated.Principal, generateTOTPCode(sec2, now.Unix()/30)); err != nil {
		t.Fatalf("ConfirmMFASetup 2: %v", err)
	}
	now = now.Add(30 * time.Second)
	if _, err := svc.VerifyMFAChallenge(ctx, chalBeforeReEnroll.MFAChallengeToken, generateTOTPCode(sec2, now.Unix()/30), "ua", "127.0.0.1"); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("challenge issued before same-second MFA re-enrollment = %v, want ErrUnauthenticated", err)
	}
}

func TestMFARowLockingStaleSecretGuardAndPostgresJSONBCAS(t *testing.T) {
	ctx := context.Background()

	// 1. Verify Postgres dialector generates FOR UPDATE and CAST(? AS jsonb).
	pgDryDB, err := gorm.Open(postgres.New(postgres.Config{DSN: "host=localhost"}), &gorm.Config{
		DryRun:               true,
		DisableAutomaticPing: true,
	})
	if err != nil {
		t.Fatalf("open dry-run postgres: %v", err)
	}
	var dummy models.User
	stmt := lockUserRowForUpdate(pgDryDB).Select("id, mfa_totp_secret_cipher").First(&dummy, "id = ?", "u-1").Statement
	sqlStr := stmt.SQL.String()
	if !strings.Contains(sqlStr, "FOR UPDATE") {
		t.Fatalf("expected FOR UPDATE in Postgres locked query, got: %s", sqlStr)
	}
	if cond := recoveryCodeCASCondition(pgDryDB); cond != "mfa_recovery_code_hashes = CAST(? AS jsonb)" {
		t.Fatalf("Postgres recoveryCodeCASCondition = %q, want CAST(? AS jsonb)", cond)
	}

	// 2. Verify SQLite dialector does NOT emit FOR UPDATE and uses plain '='.
	db := openLocalAdminTestDB(t)
	if cond := recoveryCodeCASCondition(db); cond != "mfa_recovery_code_hashes = ?" {
		t.Fatalf("SQLite recoveryCodeCASCondition = %q", cond)
	}

	// 3. Stale-secret TOCTOU defense across VerifyMFAChallenge, DisableMFA, RegenerateMFARecoveryCodes.
	boot, err := BootstrapLocalAdmin(ctx, db, BootstrapLocalAdminInput{
		TenantID: "t-toctou", TenantName: "TOCTOU Org", Email: "toctou@bank.test", Password: "InitPassword#2026!",
	})
	if err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}
	rawKey := make([]byte, 32)
	_, _ = rand.Read(rawKey)
	baseCipher, _ := secrets.NewCipher(base64.StdEncoding.EncodeToString(rawKey))
	var mutateOnDecrypt bool
	hookCipher := &hookSecretCipher{
		inner: baseCipher,
		onDecrypt: func() {
			if mutateOnDecrypt {
				mutateOnDecrypt = false
				_ = db.Model(&models.User{}).Where("id = ?", boot.UserID).
					Update("mfa_totp_secret_cipher", "v2:rotated:concurrently-changed").Error
			}
		},
	}

	now := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
	svc, err := NewService(db, AuthOptions{
		SessionTTLSeconds: 3600,
		JWTIssuer:         "rag-platform",
		JWTAudience:       "rag-platform-api",
		SigningKeys:       []string{"k1:local-admin-test-signing-key-32-chars-minimum"},
		ActiveKeyID:       "k1",
		APIKeyPepper:      "mfa-test-pepper",
		LocalAdmin:        LocalAdminOptions{Enabled: true, RateLimitPerMinute: 30, PasswordMinLength: 12},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	svc.SetClock(func() time.Time { return now })
	svc.SetSecretCipher(hookCipher)

	login1, _ := svc.LoginLocal(ctx, "toctou@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	setup, _ := svc.BeginMFASetup(ctx, login1.Principal)
	secBytes, _ := decodeTOTPSecret(setup.Secret)
	confirmCode := generateTOTPCode(secBytes, now.Unix()/30)
	if _, err := svc.ConfirmMFASetup(ctx, login1.Principal, confirmCode); err != nil {
		t.Fatalf("ConfirmMFASetup: %v", err)
	}

	// DisableMFA must reject replaying the already-used enrollment TOTP step.
	if _, err := svc.DisableMFA(ctx, login1.Principal, confirmCode, "InitPassword#2026!"); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("DisableMFA replayed TOTP step = %v, want ErrUnauthenticated", err)
	}

	var originalCipher string
	db.Model(&models.User{}).Select("mfa_totp_secret_cipher").Where("id = ?", boot.UserID).Scan(&originalCipher)

	// VerifyMFAChallenge rejects with ErrConflict when secret ciphertext mutated between read and tx.
	chal, _ := svc.LoginLocal(ctx, "toctou@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	now = now.Add(30 * time.Second)
	mutateOnDecrypt = true
	if _, err := svc.VerifyMFAChallenge(ctx, chal.MFAChallengeToken, generateTOTPCode(secBytes, now.Unix()/30), "ua", "127.0.0.1"); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("VerifyMFAChallenge with stale secret = %v, want ErrConflict", err)
	}
	// Restore ciphertext and verify RegenerateMFARecoveryCodes and DisableMFA reject stale secret with ErrConflict.
	db.Model(&models.User{}).Where("id = ?", boot.UserID).Update("mfa_totp_secret_cipher", originalCipher)
	mutateOnDecrypt = true
	if _, err := svc.RegenerateMFARecoveryCodes(ctx, login1.Principal, generateTOTPCode(secBytes, now.Unix()/30)); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("RegenerateMFARecoveryCodes with stale secret = %v, want ErrConflict", err)
	}
	db.Model(&models.User{}).Where("id = ?", boot.UserID).Update("mfa_totp_secret_cipher", originalCipher)
	mutateOnDecrypt = true
	if _, err := svc.DisableMFA(ctx, login1.Principal, generateTOTPCode(secBytes, now.Unix()/30), "InitPassword#2026!"); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("DisableMFA with stale secret = %v, want ErrConflict", err)
	}
}

func TestResetLocalAdminMFAAuditsAllTenantsWithGuardTenantReason(t *testing.T) {
	ctx := context.Background()
	db := openLocalAdminTestDB(t)
	boot, err := BootstrapLocalAdmin(ctx, db, BootstrapLocalAdminInput{
		TenantID: "tenant-alpha", TenantName: "Alpha", Email: "cross-tenant@bank.test", Password: "InitPassword#2026!",
	})
	if err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}
	if err := db.Create(&models.Tenant{ID: "tenant-beta", Name: "Beta", Quota: "{}", RetrievalConfig: "{}", ChunkingConfig: "{}"}).Error; err != nil {
		t.Fatalf("create tenant-beta: %v", err)
	}
	if err := db.Create(&models.Membership{TenantID: "tenant-beta", UserID: boot.UserID, Role: "admin"}).Error; err != nil {
		t.Fatalf("create beta membership: %v", err)
	}
	now := time.Now().UTC()
	for _, tid := range []string{"tenant-alpha", "tenant-beta"} {
		if err := db.Create(&models.AuthSession{
			ID: "ses-" + tid, UserID: boot.UserID, TenantID: tid, TokenID: "tok-" + tid,
			ExpiresAt: now.Add(time.Hour), LastSeenAt: now, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed session %s: %v", tid, err)
		}
	}

	if _, err := ResetLocalAdminMFA(ctx, db, "cross-tenant@bank.test", "tenant-alpha"); err != nil {
		t.Fatalf("ResetLocalAdminMFA: %v", err)
	}

	for _, tid := range []string{"tenant-alpha", "tenant-beta"} {
		var sess models.AuthSession
		if err := db.First(&sess, "id = ?", "ses-"+tid).Error; err != nil || sess.RevokedAt == nil {
			t.Fatalf("session in %s must be revoked, got %+v err=%v", tid, sess, err)
		}
		var audit models.AuditLog
		if err := db.Where("tenant_id = ? AND action = ?", tid, "local_admin_mfa_reset").First(&audit).Error; err != nil {
			t.Fatalf("missing local_admin_mfa_reset audit in %s: %v", tid, err)
		}
		wantReason := "cli=adminctl;mfa_enabled=false;guard_tenant=tenant-alpha"
		if audit.Reason != wantReason {
			t.Fatalf("audit reason in %s = %q, want %q", tid, audit.Reason, wantReason)
		}
	}
}

func TestVerifyMFAChallengeFailureCapacityTOCTOUAndRecordFailureFailClosed(t *testing.T) {
	ctx := context.Background()
	db := openLocalAdminTestDB(t)
	boot, err := BootstrapLocalAdmin(ctx, db, BootstrapLocalAdminInput{
		TenantID: "t-hard", TenantName: "Hard Org", Email: "hard@bank.test", Password: "InitPassword#2026!",
	})
	if err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}

	rawKey := make([]byte, 32)
	_, _ = rand.Read(rawKey)
	baseCipher, _ := secrets.NewCipher(base64.StdEncoding.EncodeToString(rawKey))
	var onDecryptAction func()
	hookCipher := &hookSecretCipher{
		inner: baseCipher,
		onDecrypt: func() {
			if onDecryptAction != nil {
				fn := onDecryptAction
				onDecryptAction = nil
				fn()
			}
		},
	}

	now := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
	svc, err := NewService(db, AuthOptions{
		SessionTTLSeconds: 3600,
		JWTIssuer:         "rag-platform",
		JWTAudience:       "rag-platform-api",
		SigningKeys:       []string{"k1:local-admin-test-signing-key-32-chars-minimum"},
		ActiveKeyID:       "k1",
		APIKeyPepper:      "mfa-test-pepper",
		LocalAdmin:        LocalAdminOptions{Enabled: true, RateLimitPerMinute: 30, PasswordMinLength: 12},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	svc.SetClock(func() time.Time { return now })
	svc.SetSecretCipher(hookCipher)

	login1, err := svc.LoginLocal(ctx, "hard@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("LoginLocal: %v", err)
	}
	setup, err := svc.BeginMFASetup(ctx, login1.Principal)
	if err != nil {
		t.Fatalf("BeginMFASetup: %v", err)
	}
	secBytes, _ := decodeTOTPSecret(setup.Secret)
	confirmed, err := svc.ConfirmMFASetup(ctx, login1.Principal, generateTOTPCode(secBytes, now.Unix()/30))
	if err != nil {
		t.Fatalf("ConfirmMFASetup: %v", err)
	}

	// 1. Failure-map capacity cap in isAtCapacity bounds len(c.failures) alongside len(c.consumed).
	memStore := &mfaChallengeStore{
		consumed:   make(map[string]time.Time),
		failures:   make(map[string]mfaFailureEntry),
		maxEntries: 2,
	}
	_, _ = memStore.recordFailure(ctx, "f-1", now.Add(5*time.Minute), now)
	_, _ = memStore.recordFailure(ctx, "f-2", now.Add(5*time.Minute), now)
	if !memStore.isAtCapacity(now) {
		t.Fatal("isAtCapacity must return true when len(c.failures) reaches maxEntries")
	}
	origStore := svc.mfaChallenges
	svc.mfaChallenges = memStore
	if _, err := svc.LoginLocal(ctx, "hard@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1"); !errors.Is(err, apperror.ErrRateLimited) {
		t.Fatalf("beginMFAChallenge with full failures map = %v, want ErrRateLimited", err)
	}
	svc.mfaChallenges = origStore

	// 2. Concurrent challenge consumption rechecked inside FOR UPDATE tx before consuming recovery code.
	chalRace, err := svc.LoginLocal(ctx, "hard@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("chalRace: %v", err)
	}
	claimsRace, _ := svc.signer.verifyMFAChallenge(chalRace.MFAChallengeToken)
	onDecryptAction = func() {
		_, _ = svc.mfaChallenges.tryConsume(ctx, claimsRace.TokenID, claimsRace.ExpiresAt, now)
	}
	if _, err := svc.VerifyMFAChallenge(ctx, chalRace.MFAChallengeToken, confirmed.RecoveryCodes[0], "ua", "127.0.0.1"); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("VerifyMFAChallenge when jti consumed before tx = %v, want ErrUnauthenticated", err)
	}
	// Because isConsumed was rechecked inside the tx before consuming recovery codes, recovery code[0] must remain unconsumed!
	statusAfterRace, err := svc.GetMFAStatus(ctx, login1.Principal)
	if err != nil || statusAfterRace.RecoveryCodesRemaining != 10 {
		t.Fatalf("concurrently burned challenge must not consume recovery code: remaining=%d err=%v", statusAfterRace.RecoveryCodesRemaining, err)
	}

	// 3. Membership role demotion & SCIM deactivation TOCTOU inside FOR UPDATE tx return ErrForbidden and burn challenge.
	chalDemote, err := svc.LoginLocal(ctx, "hard@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("chalDemote: %v", err)
	}
	now = now.Add(30 * time.Second)
	onDecryptAction = func() {
		_ = db.Model(&models.Membership{}).Where("tenant_id = ? AND user_id = ?", "t-hard", boot.UserID).Update("role", "viewer").Error
	}
	if _, err := svc.VerifyMFAChallenge(ctx, chalDemote.MFAChallengeToken, generateTOTPCode(secBytes, now.Unix()/30), "ua", "127.0.0.1"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("VerifyMFAChallenge after concurrent local-admin demotion = %v, want ErrForbidden", err)
	}
	if !svc.IsMFAChallengeTerminal(ctx, chalDemote.MFAChallengeToken) {
		t.Fatal("challenge must be burned after membership demotion TOCTOU")
	}
	// Restore owner role, then test SCIM deactivation TOCTOU.
	db.Model(&models.Membership{}).Where("tenant_id = ? AND user_id = ?", "t-hard", boot.UserID).Update("role", "owner")
	chalSCIM, err := svc.LoginLocal(ctx, "hard@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("chalSCIM: %v", err)
	}
	now = now.Add(30 * time.Second)
	onDecryptAction = func() {
		_ = db.Create(&models.SCIMUser{
			TenantID: "t-hard", UserID: boot.UserID, UserName: "hard@bank.test", Email: "hard@bank.test", Active: false,
		}).Error
	}
	if _, err := svc.VerifyMFAChallenge(ctx, chalSCIM.MFAChallengeToken, generateTOTPCode(secBytes, now.Unix()/30), "ua", "127.0.0.1"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("VerifyMFAChallenge after concurrent SCIM deactivation = %v, want ErrForbidden", err)
	}
	db.Where("user_id = ?", boot.UserID).Delete(&models.SCIMUser{})

	// 4. recordFailure Redis outage must NOT be silently discarded (fails closed with non-Unauthenticated error).
	fakeRedis := newFakeMFARedis(func() time.Time { return now })
	svc.SetRedisClient(fakeRedis)
	chalFailTrack, err := svc.LoginLocal(ctx, "hard@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("chalFailTrack: %v", err)
	}
	fakeRedis.incrErr = errors.New("redis incr timeout")
	_, verifyErr := svc.VerifyMFAChallenge(ctx, chalFailTrack.MFAChallengeToken, "000000", "ua", "127.0.0.1")
	if verifyErr == nil || errors.Is(verifyErr, apperror.ErrUnauthenticated) || !strings.Contains(verifyErr.Error(), "record mfa challenge failure") {
		t.Fatalf("recordFailure Redis outage = %v, want wrapped failure-tracking error (not silent ErrUnauthenticated)", verifyErr)
	}
	fakeRedis.incrErr = nil
}

func TestMFARecoveryPepperRotationAndDecryptMFAFallbackSecret(t *testing.T) {
	ctx := context.Background()
	db := openLocalAdminTestDB(t)
	if _, err := BootstrapLocalAdmin(ctx, db, BootstrapLocalAdminInput{
		TenantID: "t-pep", TenantName: "Pepper Org", Email: "pep@bank.test", Password: "InitPassword#2026!",
	}); err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
	svc, err := NewService(db, AuthOptions{
		SessionTTLSeconds: 3600,
		JWTIssuer:         "rag-platform",
		JWTAudience:       "rag-platform-api",
		SigningKeys:       []string{"k1:first-signing-key-32-chars-minimum"},
		ActiveKeyID:       "k1",
		APIKeyPepper:      "legacy-api-pepper",
		LocalAdmin:        LocalAdminOptions{Enabled: true, RateLimitPerMinute: 30, PasswordMinLength: 12},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	svc.SetClock(func() time.Time { return now })

	// Enroll with fallback cipher & default legacy API_KEY_PEPPER.
	login1, err := svc.LoginLocal(ctx, "pep@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("LoginLocal: %v", err)
	}
	setup, err := svc.BeginMFASetup(ctx, login1.Principal)
	if err != nil {
		t.Fatalf("BeginMFASetup: %v", err)
	}
	secBytes, _ := decodeTOTPSecret(setup.Secret)
	confirmed, err := svc.ConfirmMFASetup(ctx, login1.Principal, generateTOTPCode(secBytes, now.Unix()/30))
	if err != nil {
		t.Fatalf("ConfirmMFASetup: %v", err)
	}

	// Capture fallback v2 ciphertext and craft legacy v1 ciphertext, then attach KMS cipher
	// and verify exported DecryptMFAFallbackSecret decrypts both while rejecting non-fallback envelopes.
	var stored models.User
	db.First(&stored, "email = ?", "pep@bank.test")
	if !strings.HasPrefix(stored.MFATOTPSecretCipher, mfaFallbackCipherV2Prefix) {
		t.Fatalf("expected fallback v2 ciphertext, got %q", stored.MFATOTPSecretCipher)
	}
	fbCipher := svc.fallbackCipher.(*fallbackMFACipher)
	nonce := make([]byte, fbCipher.aeads["k1"].NonceSize())
	_, _ = rand.Read(nonce)
	v1Ciphertext := mfaFallbackCipherV1Prefix + base64.RawStdEncoding.EncodeToString(fbCipher.aeads["k1"].Seal(nonce, nonce, secBytes, nil))

	rawKey := make([]byte, 32)
	_, _ = rand.Read(rawKey)
	kmsCipher, _ := secrets.NewCipher(base64.StdEncoding.EncodeToString(rawKey))
	svc.SetSecretCipher(kmsCipher)

	gotV2, err := svc.DecryptMFAFallbackSecret(ctx, stored.MFATOTPSecretCipher)
	if err != nil || string(gotV2) != string(secBytes) {
		t.Fatalf("DecryptMFAFallbackSecret(v2) = (%q, %v)", gotV2, err)
	}
	gotV1, err := svc.DecryptMFAFallbackSecret(ctx, v1Ciphertext)
	if err != nil || string(gotV1) != string(secBytes) {
		t.Fatalf("DecryptMFAFallbackSecret(v1) = (%q, %v)", gotV1, err)
	}
	kmsCT, _ := kmsCipher.EncryptContext(ctx, secBytes)
	if _, err := svc.DecryptMFAFallbackSecret(ctx, kmsCT); err == nil {
		t.Fatal("DecryptMFAFallbackSecret must reject non-fallback KMS ciphertext")
	}

	// Rotate to dedicated MFA_RECOVERY_PEPPER while keeping legacy-api-pepper in previous peppers.
	svc.SetMFARecoveryPeppers("mfa-pepper-v2", []string{"legacy-api-pepper"})

	// Recovery code[0] hashed under legacy-api-pepper MUST still succeed during rotation window.
	chal1, err := svc.LoginLocal(ctx, "pep@bank.test", "InitPassword#2026!", "", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("chal1: %v", err)
	}
	verified1, err := svc.VerifyMFAChallenge(ctx, chal1.MFAChallengeToken, confirmed.RecoveryCodes[0], "ua", "127.0.0.1")
	if err != nil || verified1.Token == "" {
		t.Fatalf("VerifyMFAChallenge with rotated previous pepper = (%+v, %v)", verified1, err)
	}

	// Regenerating codes hashes under active "mfa-pepper-v2".
	now = now.Add(30 * time.Second)
	regen, err := svc.RegenerateMFARecoveryCodes(ctx, verified1.Principal, generateTOTPCode(secBytes, now.Unix()/30))
	if err != nil || len(regen.RecoveryCodes) != 10 {
		t.Fatalf("RegenerateMFARecoveryCodes = (%+v, %v)", regen, err)
	}

	// Retire legacy-api-pepper and rotate active to mfa-pepper-v3 (keeping mfa-pepper-v2 as previous).
	svc.SetMFARecoveryPeppers("mfa-pepper-v3", []string{"mfa-pepper-v2"})

	// Code from regen (hashed with mfa-pepper-v2) works on DisableMFA!
	status, err := svc.DisableMFA(ctx, verified1.Principal, regen.RecoveryCodes[0], "InitPassword#2026!")
	if err != nil || status.Enabled {
		t.Fatalf("DisableMFA with previous mfa-pepper-v2 recovery code = (%+v, %v)", status, err)
	}
}

type fakeForceRLSMFARec struct {
	mu                      sync.Mutex
	tenants                 []string
	memberships             []models.Membership
	existingUserEmails      map[string]models.User
	setConfigIDs            []string
	membershipQueryTenants  []string
	sessionRevokeTenants    []string
	apiKeyRevokeTenants     []string
	auditInsertTenants      []string
	membershipInsertTenants []string
	authRevInsertTenants    []string
	unscopedMembershipReads int
	queries                 []string
}

func (r *fakeForceRLSMFARec) resetRecorded() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setConfigIDs = nil
	r.membershipQueryTenants = nil
	r.sessionRevokeTenants = nil
	r.apiKeyRevokeTenants = nil
	r.auditInsertTenants = nil
	r.membershipInsertTenants = nil
	r.authRevInsertTenants = nil
	r.unscopedMembershipReads = 0
	r.queries = nil
}

type fakeForceRLSMFAConnector struct{ rec *fakeForceRLSMFARec }

func (c *fakeForceRLSMFAConnector) Connect(context.Context) (driver.Conn, error) {
	return &fakeForceRLSMFAConn{rec: c.rec}, nil
}
func (c *fakeForceRLSMFAConnector) Driver() driver.Driver { return &fakeForceRLSMFADriver{rec: c.rec} }

type fakeForceRLSMFADriver struct{ rec *fakeForceRLSMFARec }

func (d *fakeForceRLSMFADriver) Open(string) (driver.Conn, error) {
	return &fakeForceRLSMFAConn{rec: d.rec}, nil
}

type fakeForceRLSMFAConn struct {
	rec             *fakeForceRLSMFARec
	currentTenantID string
}

func (c *fakeForceRLSMFAConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *fakeForceRLSMFAConn) Close() error                        { return nil }
func (c *fakeForceRLSMFAConn) Begin() (driver.Tx, error) {
	c.currentTenantID = ""
	return &fakeForceRLSMFATx{conn: c}, nil
}
func (c *fakeForceRLSMFAConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	c.currentTenantID = ""
	return &fakeForceRLSMFATx{conn: c}, nil
}

func (c *fakeForceRLSMFAConn) enforceRLSWrite(query string) error {
	for _, tc := range []struct {
		pattern string
		record  func(tid string)
	}{
		{`UPDATE "auth_sessions"`, func(tid string) { c.rec.sessionRevokeTenants = append(c.rec.sessionRevokeTenants, tid) }},
		{`UPDATE "api_keys"`, func(tid string) { c.rec.apiKeyRevokeTenants = append(c.rec.apiKeyRevokeTenants, tid) }},
		{`INSERT INTO "audit_logs"`, func(tid string) { c.rec.auditInsertTenants = append(c.rec.auditInsertTenants, tid) }},
		{`INSERT INTO "memberships"`, func(tid string) { c.rec.membershipInsertTenants = append(c.rec.membershipInsertTenants, tid) }},
		{`INSERT INTO "authorization_revisions"`, func(tid string) { c.rec.authRevInsertTenants = append(c.rec.authRevInsertTenants, tid) }},
	} {
		if strings.Contains(query, tc.pattern) {
			if c.currentTenantID == "" {
				return fmt.Errorf("ERROR: new row violates row-level security policy (%s without app.tenant_id)", tc.pattern)
			}
			tc.record(c.currentTenantID)
			return nil
		}
	}
	return nil
}

func (c *fakeForceRLSMFAConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.rec.mu.Lock()
	defer c.rec.mu.Unlock()
	c.rec.queries = append(c.rec.queries, query)
	if strings.Contains(query, "set_config('app.tenant_id'") {
		var tid string
		if len(args) > 0 {
			tid, _ = args[0].Value.(string)
		} else if _, rest, ok := strings.Cut(query, "set_config('app.tenant_id', '"); ok {
			if extracted, _, ok := strings.Cut(rest, "'"); ok {
				tid = extracted
			}
		}
		if tid != "" {
			c.currentTenantID = tid
			c.rec.setConfigIDs = append(c.rec.setConfigIDs, tid)
		}
		return driver.RowsAffected(1), nil
	}
	if err := c.enforceRLSWrite(query); err != nil {
		return nil, err
	}
	return driver.RowsAffected(1), nil
}

func fakeHasNamedArg(args []driver.NamedValue, want string) bool {
	for _, arg := range args {
		if s, ok := arg.Value.(string); ok && s == want {
			return true
		}
	}
	return false
}

func (c *fakeForceRLSMFAConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.rec.mu.Lock()
	defer c.rec.mu.Unlock()
	c.rec.queries = append(c.rec.queries, query)
	if err := c.enforceRLSWrite(query); err != nil {
		return nil, err
	}
	if strings.Contains(query, `FROM "tenants"`) {
		// Non-RLS global table: visible even when app.tenant_id is unset.
		if strings.Contains(query, "WHERE id =") {
			for _, tid := range c.rec.tenants {
				if fakeHasNamedArg(args, tid) || strings.Contains(query, "'"+tid+"'") {
					return &fakeForceRLSMFARows{
						cols: []string{"id", "name"},
						rows: [][]driver.Value{{tid, tid}},
					}, nil
				}
			}
			return &fakeForceRLSMFARows{cols: []string{"id", "name"}}, nil
		}
		rows := make([][]driver.Value, 0, len(c.rec.tenants))
		for _, tid := range c.rec.tenants {
			rows = append(rows, []driver.Value{tid})
		}
		return &fakeForceRLSMFARows{cols: []string{"id"}, rows: rows}, nil
	}
	if strings.Contains(query, `FROM "users"`) {
		var rows [][]driver.Value
		for email, u := range c.rec.existingUserEmails {
			if fakeHasNamedArg(args, email) || fakeHasNamedArg(args, u.ID) ||
				strings.Contains(query, "'"+email+"'") || strings.Contains(query, "'"+u.ID+"'") ||
				(!strings.Contains(query, "LOWER(email) =") && !strings.Contains(query, "WHERE id =")) {
				rows = append(rows, []driver.Value{u.ID, u.Email, u.DisplayName, u.AuthSource})
			}
		}
		return &fakeForceRLSMFARows{
			cols: []string{"id", "email", "display_name", "auth_source"},
			rows: rows,
		}, nil
	}
	if strings.Contains(query, `FROM "memberships"`) {
		// Strict FORCE ROW LEVEL SECURITY enforcement: when app.tenant_id is
		// unset, PostgreSQL returns 0 rows; when set, only rows matching
		// current_setting('app.tenant_id') are visible.
		if c.currentTenantID == "" {
			c.rec.unscopedMembershipReads++
			return &fakeForceRLSMFARows{cols: []string{"tenant_id", "user_id", "role"}}, nil
		}
		c.rec.membershipQueryTenants = append(c.rec.membershipQueryTenants, c.currentTenantID)
		var rows [][]driver.Value
		for _, m := range c.rec.memberships {
			if m.TenantID == c.currentTenantID {
				rows = append(rows, []driver.Value{m.TenantID, m.UserID, m.Role})
			}
		}
		return &fakeForceRLSMFARows{
			cols: []string{"tenant_id", "user_id", "role"},
			rows: rows,
		}, nil
	}
	if strings.Contains(query, "INSERT INTO") {
		return &fakeForceRLSMFARows{cols: []string{"id"}, rows: [][]driver.Value{{int64(1)}}}, nil
	}
	return &fakeForceRLSMFARows{cols: []string{"id"}}, nil
}

type fakeForceRLSMFATx struct {
	conn *fakeForceRLSMFAConn
}

func (t *fakeForceRLSMFATx) Commit() error {
	if t.conn != nil {
		t.conn.currentTenantID = ""
	}
	return nil
}

func (t *fakeForceRLSMFATx) Rollback() error {
	if t.conn != nil {
		t.conn.currentTenantID = ""
	}
	return nil
}

type fakeForceRLSMFARows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (r *fakeForceRLSMFARows) Columns() []string { return r.cols }
func (r *fakeForceRLSMFARows) Close() error      { return nil }
func (r *fakeForceRLSMFARows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

func TestResetLocalAdminMFAUsesTenantInTxUnderForceRLS(t *testing.T) {
	prevMode := tenantdb.CurrentRLSMode()
	if err := tenantdb.ConfigureRLSMode("enforce"); err != nil {
		t.Fatalf("ConfigureRLSMode(enforce): %v", err)
	}
	t.Cleanup(func() { _ = tenantdb.ConfigureRLSMode(string(prevMode)) })

	rec := &fakeForceRLSMFARec{
		tenants: []string{"tenant-alpha", "tenant-beta", "tenant-gamma"},
		memberships: []models.Membership{
			{TenantID: "tenant-alpha", UserID: "usr-1", Role: "owner"},
			{TenantID: "tenant-beta", UserID: "usr-1", Role: "admin"},
		},
		existingUserEmails: map[string]models.User{
			"rls@bank.test": {ID: "usr-1", Email: "rls@bank.test", DisplayName: "Admin", AuthSource: models.AuthSourceLocal},
		},
	}
	sqlDB := sql.OpenDB(&fakeForceRLSMFAConnector{rec: rec})
	sqlDB.SetMaxOpenConns(1)
	defer sqlDB.Close()

	db, err := gorm.Open(postgres.New(postgres.Config{
		Conn:                 sqlDB,
		PreferSimpleProtocol: true,
	}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("open fake pg: %v", err)
	}

	// 1. ResetLocalAdminMFA without tenantFilter: enumerates tenants, queries
	//    memberships per tenant with app.tenant_id set, revokes sessions & audits
	//    only the user's actual tenants (tenant-alpha, tenant-beta).
	info, err := ResetLocalAdminMFA(context.Background(), db, "rls@bank.test", "")
	if err != nil {
		t.Fatalf("ResetLocalAdminMFA(no filter) under enforce RLS: %v", err)
	}
	if info.MFAEnabled || len(info.Memberships) != 2 {
		t.Fatalf("unexpected LocalAdminInfo (no filter): %+v", info)
	}
	if rec.unscopedMembershipReads != 0 {
		t.Fatalf("memberships queried without app.tenant_id: %d times", rec.unscopedMembershipReads)
	}
	if strings.Join(rec.membershipQueryTenants, ",") != "tenant-alpha,tenant-beta,tenant-gamma" {
		t.Fatalf("membership query tenants = %v, want [tenant-alpha tenant-beta tenant-gamma]", rec.membershipQueryTenants)
	}
	if strings.Join(rec.sessionRevokeTenants, ",") != "tenant-alpha,tenant-beta" {
		t.Fatalf("session revoke tenants = %v, want [tenant-alpha tenant-beta]", rec.sessionRevokeTenants)
	}
	if strings.Join(rec.auditInsertTenants, ",") != "tenant-alpha,tenant-beta" {
		t.Fatalf("audit insert tenants = %v, want [tenant-alpha tenant-beta]", rec.auditInsertTenants)
	}

	// 2. ResetLocalAdminMFA with matching tenantFilter: checks tenantFilter inside
	//    tenantdb.InTx first, then loads remaining tenants and revokes/audits all.
	rec.resetRecorded()
	infoFiltered, err := ResetLocalAdminMFA(context.Background(), db, "rls@bank.test", "tenant-alpha")
	if err != nil {
		t.Fatalf("ResetLocalAdminMFA(tenant-alpha) under enforce RLS: %v", err)
	}
	if infoFiltered.MFAEnabled || len(infoFiltered.Memberships) != 2 {
		t.Fatalf("unexpected LocalAdminInfo (tenant-alpha): %+v", infoFiltered)
	}
	if rec.unscopedMembershipReads != 0 {
		t.Fatalf("memberships queried without app.tenant_id: %d times", rec.unscopedMembershipReads)
	}
	if len(rec.membershipQueryTenants) == 0 || rec.membershipQueryTenants[0] != "tenant-alpha" {
		t.Fatalf("expected tenantFilter query first under InTx, got %v", rec.membershipQueryTenants)
	}
	if strings.Join(rec.sessionRevokeTenants, ",") != "tenant-alpha,tenant-beta" || strings.Join(rec.auditInsertTenants, ",") != "tenant-alpha,tenant-beta" {
		t.Fatalf("filtered reset revoke=%v audit=%v, want [tenant-alpha tenant-beta]", rec.sessionRevokeTenants, rec.auditInsertTenants)
	}

	// 3. ResetLocalAdminMFA with non-member tenantFilter: fails fast with ErrNotFound
	//    after checking only tenant-gamma under InTx (no session revokes or audits).
	rec.resetRecorded()
	if _, err := ResetLocalAdminMFA(context.Background(), db, "rls@bank.test", "tenant-gamma"); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("ResetLocalAdminMFA(tenant-gamma) = %v, want ErrNotFound", err)
	}
	if rec.unscopedMembershipReads != 0 || strings.Join(rec.membershipQueryTenants, ",") != "tenant-gamma" {
		t.Fatalf("non-member tenantFilter queries = %v (unscoped=%d), want [tenant-gamma]", rec.membershipQueryTenants, rec.unscopedMembershipReads)
	}
	if len(rec.sessionRevokeTenants) != 0 || len(rec.auditInsertTenants) != 0 {
		t.Fatalf("failed tenantFilter must not revoke sessions or write audits: revokes=%v audits=%v", rec.sessionRevokeTenants, rec.auditInsertTenants)
	}

	// 4. Sibling adminctl ops (BootstrapLocalAdmin, ResetLocalAdminPassword, ListLocalAdmins)
	//    all wrap RLS-protected tables in tenantdb.InTx under FORCE ROW LEVEL SECURITY.
	rec.resetRecorded()
	bootRes, err := BootstrapLocalAdmin(context.Background(), db, BootstrapLocalAdminInput{
		TenantID: "tenant-delta", TenantName: "Delta Org", UserID: "usr-delta",
		Email: "delta@bank.test", Password: "InitPassword#2026!",
	})
	if err != nil {
		t.Fatalf("BootstrapLocalAdmin under enforce RLS: %v", err)
	}
	if bootRes.TenantID != "tenant-delta" ||
		strings.Join(rec.membershipInsertTenants, ",") != "tenant-delta" ||
		strings.Join(rec.authRevInsertTenants, ",") != "tenant-delta" ||
		strings.Join(rec.auditInsertTenants, ",") != "tenant-delta" {
		t.Fatalf("BootstrapLocalAdmin RLS inserts = memberships:%v authRev:%v audit:%v", rec.membershipInsertTenants, rec.authRevInsertTenants, rec.auditInsertTenants)
	}

	rec.resetRecorded()
	pwInfo, err := ResetLocalAdminPassword(context.Background(), db, "rls@bank.test", "RotatedStrong#2027!", 12)
	if err != nil {
		t.Fatalf("ResetLocalAdminPassword under enforce RLS: %v", err)
	}
	if len(pwInfo.Memberships) != 2 || rec.unscopedMembershipReads != 0 {
		t.Fatalf("ResetLocalAdminPassword info=%+v unscoped=%d", pwInfo, rec.unscopedMembershipReads)
	}
	if strings.Join(rec.apiKeyRevokeTenants, ",") != "tenant-alpha,tenant-beta,tenant-gamma" ||
		strings.Join(rec.sessionRevokeTenants, ",") != "tenant-alpha,tenant-beta" ||
		strings.Join(rec.auditInsertTenants, ",") != "tenant-alpha,tenant-beta" {
		t.Fatalf("ResetLocalAdminPassword RLS writes = apiKeys:%v sessions:%v audits:%v", rec.apiKeyRevokeTenants, rec.sessionRevokeTenants, rec.auditInsertTenants)
	}

	rec.resetRecorded()
	listed, err := ListLocalAdmins(context.Background(), db)
	if err != nil {
		t.Fatalf("ListLocalAdmins under enforce RLS: %v", err)
	}
	if len(listed) != 1 || len(listed[0].Memberships) != 2 || rec.unscopedMembershipReads != 0 {
		t.Fatalf("ListLocalAdmins under enforce RLS = %+v (unscoped=%d)", listed, rec.unscopedMembershipReads)
	}
}
