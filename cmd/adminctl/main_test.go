package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openAdminctlTestDB(t *testing.T) *gorm.DB {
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
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	return db
}

func TestAdminctlBootstrapResetAndStatus(t *testing.T) {
	ctx := context.Background()
	db := openAdminctlTestDB(t)

	// Missing password mode flag fails cleanly.
	var out, errOut bytes.Buffer
	if err := run(ctx, db, 12, []string{"bootstrap", "--tenant-id", "t1", "--tenant-name", "Org", "--email", "admin@org.test"}, strings.NewReader(""), &out, &errOut); err == nil {
		t.Fatal("expected error when neither --password-stdin nor --generate-password is given")
	}

	// Bootstrap via --password-stdin with --json.
	out.Reset()
	errOut.Reset()
	if err := run(ctx, db, 12, []string{
		"bootstrap", "--tenant-id", "t1", "--tenant-name", "Bank Org",
		"--email", "admin@bank.test", "--password-stdin", "--json",
	}, strings.NewReader("StrongInit#2026!\n"), &out, &errOut); err != nil {
		t.Fatalf("bootstrap failed: %v (%s)", err, errOut.String())
	}
	var bootResp struct {
		identity.BootstrapLocalAdminResult
		InitialPassword string `json:"initialPassword"`
	}
	if err := json.Unmarshal(out.Bytes(), &bootResp); err != nil {
		t.Fatalf("decode bootstrap json: %v (%s)", err, out.String())
	}
	if bootResp.TenantID != "t1" || bootResp.Email != "admin@bank.test" || !bootResp.MustChangePassword || bootResp.InitialPassword != "" {
		t.Fatalf("unexpected bootstrap output: %+v", bootResp)
	}

	// Status reports the local admin without exposing password hashes.
	out.Reset()
	if err := run(ctx, db, 12, []string{"status"}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("status failed: %v", err)
	}
	if !strings.Contains(out.String(), "admin@bank.test") || strings.Contains(out.String(), "$argon2id$") {
		t.Fatalf("unexpected status output: %q", out.String())
	}

	// Reset password with --generate-password --json prints one-time strong password.
	out.Reset()
	if err := run(ctx, db, 12, []string{
		"reset-password", "--email", "admin@bank.test", "--generate-password", "--json",
	}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("reset-password failed: %v", err)
	}
	var resetResp struct {
		identity.LocalAdminInfo
		InitialPassword string `json:"initialPassword"`
	}
	if err := json.Unmarshal(out.Bytes(), &resetResp); err != nil {
		t.Fatalf("decode reset json: %v", err)
	}
	if len(resetResp.InitialPassword) < 12 || !resetResp.MustChangePassword {
		t.Fatalf("unexpected reset response: %+v", resetResp)
	}

	// Status --json returns structured array without password hashes.
	out.Reset()
	if err := run(ctx, db, 12, []string{"status", "--json"}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("status --json failed: %v", err)
	}
	var listed []identity.LocalAdminInfo
	if err := json.Unmarshal(out.Bytes(), &listed); err != nil || len(listed) != 1 || listed[0].Email != "admin@bank.test" {
		t.Fatalf("unexpected status json: %v (%s)", err, out.String())
	}

	// Human-readable bootstrap --generate-password and reset-password paths.
	out.Reset()
	if err := run(ctx, db, 12, []string{
		"bootstrap", "--tenant-id", "t2", "--tenant-name", "Clinic Org",
		"--email", "owner@clinic.test", "--generate-password",
	}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("bootstrap human failed: %v", err)
	}
	if !strings.Contains(out.String(), "initial_password:") {
		t.Fatalf("expected initial_password in human output: %q", out.String())
	}
	out.Reset()
	if err := run(ctx, db, 12, []string{
		"reset-password", "--email", "owner@clinic.test", "--generate-password",
	}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("reset human failed: %v", err)
	}
	if !strings.Contains(out.String(), "temporary_password:") {
		t.Fatalf("expected temporary_password in human output: %q", out.String())
	}

	// Error & edge paths: empty args, unknown command, conflicting flags, empty stdin, empty status.
	for _, tc := range []struct {
		args  []string
		stdin string
	}{
		{args: nil},
		{args: []string{"unknown"}},
		{args: []string{"bootstrap", "--tenant-id", "t1", "--email", "a@b.test", "--password-stdin", "--generate-password"}},
		{args: []string{"bootstrap", "--tenant-id", "t1", "--email", "a@b.test", "--password-stdin"}, stdin: "\n"},
		{args: []string{"reset-password", "--email", "missing@bank.test", "--generate-password"}},
	} {
		out.Reset()
		errOut.Reset()
		if err := run(ctx, db, 12, tc.args, strings.NewReader(tc.stdin), &out, &errOut); err == nil {
			t.Fatalf("expected error for args %v", tc.args)
		}
	}

	// High configured minPasswordLen (>20) is honoured by --generate-password.
	out.Reset()
	if err := run(ctx, db, 28, []string{
		"reset-password", "--email", "owner@clinic.test", "--generate-password", "--json",
	}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("reset with minPasswordLen=28 failed: %v", err)
	}
	var longResetResp struct {
		InitialPassword string `json:"initialPassword"`
	}
	if err := json.Unmarshal(out.Bytes(), &longResetResp); err != nil || len(longResetResp.InitialPassword) < 28 {
		t.Fatalf("expected generated password >= 28 chars, err=%v got len=%d", err, len(longResetResp.InitialPassword))
	}

	emptyDB := openAdminctlTestDB(t)
	defer closeDB(emptyDB)
	out.Reset()
	if err := run(ctx, emptyDB, 12, []string{"status"}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("empty status failed: %v", err)
	}
	if !strings.Contains(out.String(), "No auth_source=local administrators") {
		t.Fatalf("unexpected empty status output: %q", out.String())
	}
}

func TestAdminctlSealsAuditRowsWithConfiguredHMACAndSM3Signer(t *testing.T) {
	t.Cleanup(func() {
		cryptoagile.SetDefaultProfile(cryptoagile.ProfileStandard)
		persistence.ConfigureAuditChainSigner("", "")
	})

	// Invalid profile or verify-keys configuration must fail closed.
	if err := configureAuditCrypto(config.ComplianceConfig{CryptoProfile: "invalid-profile"}); err == nil {
		t.Fatal("expected invalid CryptoProfile to fail")
	}
	if err := configureAuditCrypto(config.ComplianceConfig{
		CryptoProfile:       "standard",
		AuditHMACVerifyKeys: "broken-no-equals",
	}); err == nil {
		t.Fatal("expected invalid AuditHMACVerifyKeys to fail")
	}

	// 1. Standard profile with HMAC-SHA256: bootstrap + reset-password must seal
	//    every audit row with hmac-sha256 (never unkeyed sha256) and pass VerifyEntry.
	if err := configureAuditCrypto(config.ComplianceConfig{
		CryptoProfile: "standard",
		AuditHMACKey:  "prod-hmac-secret-key-2026",
		AuditHMACKID:  "hmac-prod-v1",
	}); err != nil {
		t.Fatalf("configureAuditCrypto(standard hmac): %v", err)
	}
	db := openAdminctlTestDB(t)
	defer closeDB(db)
	if err := db.AutoMigrate(&models.AuditChainHead{}); err != nil {
		t.Fatalf("automigrate audit_chain_heads: %v", err)
	}
	persistence.InstallAuditChainCallbacks(db)

	var out, errOut bytes.Buffer
	ctx := context.Background()
	if err := run(ctx, db, 12, []string{
		"bootstrap", "--tenant-id", "t-hmac", "--tenant-name", "HMAC Org",
		"--email", "owner@hmac.test", "--password-stdin",
	}, strings.NewReader("StrongInit#2026!\n"), &out, &errOut); err != nil {
		t.Fatalf("bootstrap under hmac: %v (%s)", err, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if err := run(ctx, db, 12, []string{
		"reset-password", "--email", "owner@hmac.test", "--generate-password",
	}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("reset-password under hmac: %v (%s)", err, errOut.String())
	}

	var hmacRows []models.AuditLog
	if err := db.Where("tenant_id = ?", "t-hmac").Order("chain_seq ASC").Find(&hmacRows).Error; err != nil {
		t.Fatalf("load hmac audit rows: %v", err)
	}
	if len(hmacRows) != 2 {
		t.Fatalf("expected 2 audit rows, got %d", len(hmacRows))
	}
	signer := persistence.DefaultAuditChainSigner()
	for i, row := range hmacRows {
		if row.HashAlg != persistence.AuditHashAlgHMACSHA256 || row.HashKID != "hmac-prod-v1" || row.ChainSeq != int64(i+1) {
			t.Fatalf("row %d sealed with wrong alg/kid/seq: alg=%q kid=%q seq=%d", i, row.HashAlg, row.HashKID, row.ChainSeq)
		}
		if ok, reason := signer.VerifyEntry(row); !ok {
			t.Fatalf("row %d failed strict VerifyEntry: %s", i, reason)
		}
	}
	if hmacRows[1].PrevHash != hmacRows[0].EntryHash {
		t.Fatalf("chain link broken: row1.PrevHash=%q != row0.EntryHash=%q", hmacRows[1].PrevHash, hmacRows[0].EntryHash)
	}

	// 2. SM profile with HMAC-SM3 + SM2 signer: audit rows must seal with hmac-sm3.
	_, privHex, _, err := cryptoagile.GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair: %v", err)
	}
	if err := configureAuditCrypto(config.ComplianceConfig{
		CryptoProfile:       "sm",
		AuditHMACKey:        "prod-sm3-hmac-secret-2026",
		AuditHMACKID:        "hmac-sm3-v1",
		CryptoSM2KeyID:      "sm2-v1",
		CryptoSM2PrivateKey: privHex,
	}); err != nil {
		t.Fatalf("configureAuditCrypto(sm): %v", err)
	}
	smSigner := persistence.DefaultAuditChainSigner()
	if !smSigner.SM2SigningEnabled() || cryptoagile.DefaultProfile() != cryptoagile.ProfileSM {
		t.Fatalf("expected ProfileSM + SM2SigningEnabled, got profile=%q sm2=%v", cryptoagile.DefaultProfile(), smSigner.SM2SigningEnabled())
	}

	smDB := openAdminctlTestDB(t)
	defer closeDB(smDB)
	if err := smDB.AutoMigrate(&models.AuditChainHead{}); err != nil {
		t.Fatalf("automigrate sm audit_chain_heads: %v", err)
	}
	persistence.InstallAuditChainCallbacks(smDB)
	out.Reset()
	errOut.Reset()
	if err := run(ctx, smDB, 12, []string{
		"bootstrap", "--tenant-id", "t-sm", "--tenant-name", "SM Org",
		"--email", "owner@sm.test", "--generate-password",
	}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("bootstrap under sm: %v (%s)", err, errOut.String())
	}
	var smRows []models.AuditLog
	if err := smDB.Where("tenant_id = ?", "t-sm").Order("chain_seq ASC").Find(&smRows).Error; err != nil {
		t.Fatalf("load sm audit rows: %v", err)
	}
	if len(smRows) != 1 || smRows[0].HashAlg != persistence.AuditHashAlgHMACSM3 || smRows[0].HashKID != "hmac-sm3-v1" {
		t.Fatalf("unexpected sm audit rows: %+v", smRows)
	}
	if ok, reason := smSigner.VerifyEntry(smRows[0]); !ok {
		t.Fatalf("sm audit row failed strict VerifyEntry: %s", reason)
	}
}

func TestAdminctlResetMFAAndStatusMFAEnabled(t *testing.T) {
	ctx := context.Background()
	db := openAdminctlTestDB(t)
	defer closeDB(db)

	var out, errOut bytes.Buffer
	if err := run(ctx, db, 12, []string{
		"bootstrap", "--tenant-id", "t-mfa", "--tenant-name", "MFA Org",
		"--email", "owner@mfa.test", "--password-stdin", "--json",
	}, strings.NewReader("StrongInit#2026!\n"), &out, &errOut); err != nil {
		t.Fatalf("bootstrap: %v (%s)", err, errOut.String())
	}
	var bootResp identity.BootstrapLocalAdminResult
	if err := json.Unmarshal(out.Bytes(), &bootResp); err != nil {
		t.Fatalf("decode bootstrap: %v", err)
	}

	// Mark MFA enabled and create an active AuthSession directly to simulate enrolled admin.
	enrolledAt := db.NowFunc().UTC()
	if err := db.Model(&models.User{}).Where("id = ?", bootResp.UserID).Updates(map[string]any{
		"mfa_enabled":              true,
		"mfa_totp_secret_cipher":   "v2:k1:ciphertext",
		"mfa_totp_pending_cipher":  "v2:k1:pending",
		"mfa_recovery_code_hashes": `[{"salt":"aa","hash":"bb"}]`,
		"mfa_enrolled_at":          &enrolledAt,
		"mfa_last_totp_step":       int64(42),
	}).Error; err != nil {
		t.Fatalf("seed mfa columns: %v", err)
	}
	if err := db.Create(&models.AuthSession{
		ID: "ses-mfa-1", UserID: bootResp.UserID, TenantID: "t-mfa", TokenID: "tok-mfa-1",
		ExpiresAt: enrolledAt.Add(3600 * 1e9), LastSeenAt: enrolledAt, CreatedAt: enrolledAt, UpdatedAt: enrolledAt,
	}).Error; err != nil {
		t.Fatalf("seed session: %v", err)
	}

	// Status human & JSON both include mfa_enabled / mfaEnabled=true.
	out.Reset()
	errOut.Reset()
	if err := run(ctx, db, 12, []string{"status"}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("status human: %v", err)
	}
	if !strings.Contains(out.String(), "mfa_enabled=true") {
		t.Fatalf("expected mfa_enabled=true in status output, got %q", out.String())
	}
	out.Reset()
	if err := run(ctx, db, 12, []string{"status", "--json"}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("status --json: %v", err)
	}
	var listed []identity.LocalAdminInfo
	if err := json.Unmarshal(out.Bytes(), &listed); err != nil || len(listed) != 1 || !listed[0].MFAEnabled {
		t.Fatalf("expected mfaEnabled=true in status json, got %v (%s)", err, out.String())
	}

	// reset-mfa with mismatched --tenant-id fails without modifying MFA state.
	out.Reset()
	errOut.Reset()
	if err := run(ctx, db, 12, []string{"reset-mfa", "--email", "owner@mfa.test", "--tenant-id", "wrong-org"}, strings.NewReader(""), &out, &errOut); err == nil {
		t.Fatal("expected reset-mfa with wrong tenant-id to fail")
	}

	// reset-mfa --email ... --tenant-id t-mfa --json clears MFA, revokes sessions, logs audit.
	out.Reset()
	errOut.Reset()
	if err := run(ctx, db, 12, []string{"reset-mfa", "--email", "owner@mfa.test", "--tenant-id", "t-mfa", "--json"}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("reset-mfa --json: %v (%s)", err, errOut.String())
	}
	var resetInfo identity.LocalAdminInfo
	if err := json.Unmarshal(out.Bytes(), &resetInfo); err != nil || resetInfo.MFAEnabled || resetInfo.Email != "owner@mfa.test" {
		t.Fatalf("unexpected reset-mfa json: %v (%s)", err, out.String())
	}

	var session models.AuthSession
	if err := db.First(&session, "id = ?", "ses-mfa-1").Error; err != nil || session.RevokedAt == nil {
		t.Fatalf("expected active session to be revoked, got %+v err=%v", session, err)
	}
	var auditCount int64
	db.Model(&models.AuditLog{}).Where("tenant_id = ? AND action = ?", "t-mfa", "local_admin_mfa_reset").Count(&auditCount)
	if auditCount != 1 {
		t.Fatalf("expected 1 local_admin_mfa_reset audit row, got %d", auditCount)
	}

	// Human-readable reset-mfa and updated status reflect mfa_enabled=false.
	out.Reset()
	if err := run(ctx, db, 12, []string{"reset-mfa", "--email", "owner@mfa.test"}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("reset-mfa human: %v", err)
	}
	if !strings.Contains(out.String(), "mfa_enabled=false") {
		t.Fatalf("unexpected reset-mfa human output: %q", out.String())
	}
	out.Reset()
	if err := run(ctx, db, 12, []string{"status"}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("status after reset: %v", err)
	}
	if !strings.Contains(out.String(), "mfa_enabled=false") {
		t.Fatalf("expected mfa_enabled=false in status output after reset, got %q", out.String())
	}
}

func TestAdminctlProductionValidationRequiresAuditKey(t *testing.T) {
	baseEnv := map[string]string{
		"APP_ENV":            "production",
		"TENANT_RLS_MODE":    "enforce",
		"DATABASE_URL":       "postgres://rag_app:app-secret@localhost:5432/rag",
		"ADMIN_DATABASE_URL": "postgres://rag_platform:owner-secret@localhost:5432/rag",
	}
	lookup := func(env map[string]string) config.Lookup {
		return func(key string) (string, bool) {
			v, ok := env[key]
			return v, ok
		}
	}
	if err := config.LoadFrom(lookup(baseEnv)).Validate("adminctl"); err == nil || !strings.Contains(err.Error(), "AUDIT_HMAC_KEY") {
		t.Fatalf("production adminctl without audit key must fail closed, got %v", err)
	}
	// CRYPTO_SM2_PRIVATE_KEY alone must NOT bypass AUDIT_HMAC_KEY in production.
	_, sm2PrivHex, sm2PubHex, err := cryptoagile.GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair: %v", err)
	}
	for _, profile := range []string{"standard", "sm"} {
		sm2Only := map[string]string{}
		for k, v := range baseEnv {
			sm2Only[k] = v
		}
		sm2Only["CRYPTO_PROFILE"] = profile
		sm2Only["CRYPTO_SM2_PRIVATE_KEY"] = sm2PrivHex
		sm2Only["CRYPTO_SM2_PUBLIC_KEY"] = sm2PubHex
		if err := config.LoadFrom(lookup(sm2Only)).Validate("adminctl"); err == nil || !strings.Contains(err.Error(), "AUDIT_HMAC_KEY") {
			t.Fatalf("production adminctl (%s) with only CRYPTO_SM2_PRIVATE_KEY must fail closed, got %v", profile, err)
		}
	}
	withHMAC := map[string]string{}
	for k, v := range baseEnv {
		withHMAC[k] = v
	}
	withHMAC["AUDIT_HMAC_KEY"] = "prod-audit-hmac-secret-2026"
	if err := config.LoadFrom(lookup(withHMAC)).Validate("adminctl"); err != nil {
		t.Fatalf("production adminctl with AUDIT_HMAC_KEY rejected: %v", err)
	}
	withSMAndHMAC := map[string]string{}
	for k, v := range withHMAC {
		withSMAndHMAC[k] = v
	}
	withSMAndHMAC["CRYPTO_PROFILE"] = "sm"
	withSMAndHMAC["CRYPTO_SM2_PRIVATE_KEY"] = sm2PrivHex
	withSMAndHMAC["CRYPTO_SM2_PUBLIC_KEY"] = sm2PubHex
	if err := config.LoadFrom(lookup(withSMAndHMAC)).Validate("adminctl"); err != nil {
		t.Fatalf("production adminctl (sm) with SM2 + AUDIT_HMAC_KEY rejected: %v", err)
	}
}
