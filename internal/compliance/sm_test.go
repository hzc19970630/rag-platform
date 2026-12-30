package compliance

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/dlp"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestComplianceSMProfileRotationAndZeroKeyLeakage(t *testing.T) {
	t.Cleanup(func() {
		cryptoagile.SetDefaultProfile(cryptoagile.ProfileStandard)
		persistence.ConfigureAuditChainSigner("", "")
	})

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.AuthorizationRevision{}, &models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Folder{}, &models.FolderACLEntry{},
		&models.Connector{}, &models.ModelProvider{},
		&models.AuditLog{}, &models.AuditChainHead{}, &models.AuditChainCheckpoint{},
		&models.DLPPolicy{}, &models.TenantEgressPolicy{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	persistence.InstallAuditChainCallbacks(db)

	now := time.Now().UTC()
	db.Create(&models.Tenant{ID: "t-sm", Name: "BankSM", CreatedAt: now})
	db.Create(&models.User{ID: "u-owner", Email: "owner@banksm.test", DisplayName: "Owner", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-sm", UserID: "u-owner", Role: "owner", CreatedAt: now})

	// Seed historical AES-256-GCM encrypted credentials under standard profile.
	legacyKey := randomKey(t)
	stdCipher, err := secrets.NewCipher(legacyKey)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	connAES, _ := stdCipher.Encrypt([]byte(`{"token":"conn-secret-sm"}`))
	provAES, _ := stdCipher.Encrypt([]byte("sk-provider-sm-secret"))
	db.Create(&models.Connector{
		ID: "conn-sm-1", TenantID: "t-sm", KnowledgeBaseID: "kb-1", Name: "c1", Type: "http_manifest",
		CredentialRef: connAES, Enabled: true, CreatedBy: "u-owner", CreatedAt: now, UpdatedAt: now,
	})
	db.Create(&models.ModelProvider{
		ID: "mp-sm-1", TenantID: "t-sm", Name: "p1", Kind: "openai_compatible", BaseURL: "https://llm.internal/v1",
		APIKeyCipher: provAES, Enabled: true, CreatedAt: now, UpdatedAt: now,
	})

	// Switch to CRYPTO_PROFILE=sm + KMS_PROVIDER=sm2 + SM2 signing + HMAC-SM3 audit chain.
	_, sm2PrivHex, _, err := cryptoagile.GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair: %v", err)
	}
	sm2Signer, err := cryptoagile.NewSM2Signer(cryptoagile.SM2Config{
		KeyID:      "sm2-bank-v1",
		PrivateKey: sm2PrivHex,
	})
	if err != nil {
		t.Fatalf("NewSM2Signer: %v", err)
	}
	cryptoagile.SetDefaultProfile(cryptoagile.ProfileSM)
	hmacSecret := "bank-gm-hmac-secret-do-not-leak"
	auditSigner := persistence.ConfigureAuditChainSignerWithOptions(persistence.AuditChainSignerOptions{
		Profile:   cryptoagile.ProfileSM,
		HMACKey:   hmacSecret,
		HMACKID:   "hmac-sm3-v1",
		SM2Signer: sm2Signer,
	})

	km, err := secrets.NewKeyManager(secrets.KMSOptions{
		Provider:  secrets.KMSProviderSM2,
		SM2Signer: sm2Signer,
	})
	if err != nil {
		t.Fatalf("NewKeyManager(sm2): %v", err)
	}
	smCipher, err := secrets.NewKeyringWithOptions(secrets.KeyringOptions{
		LegacyKey:   legacyKey,
		KMS:         km,
		DEKCacheTTL: time.Minute,
		Profile:     cryptoagile.ProfileSM,
	})
	if err != nil {
		t.Fatalf("NewKeyringWithOptions(sm): %v", err)
	}

	authSvc, _ := authz.NewService(authz.NewPostgresStores(db))
	dlpSvc := dlp.NewService(db, nil)
	baseEgress, _ := egress.NewPolicy(egress.Config{Mode: egress.ModeOff})
	svc := NewService(Options{
		DB:                      db,
		Cipher:                  smCipher,
		Authorization:           authSvc,
		DLP:                     dlpSvc,
		BaseEgress:              baseEgress,
		CryptoProfile:           "sm",
		S3SSEMode:               "sm4",
		ObjectCipher:            "sm4-gcm-v1",
		SM2SigningEnabled:       true,
		SM2KeyID:                sm2Signer.KeyID(),
		SM2PublicKeyFingerprint: sm2Signer.PublicKeyFingerprint(),
	})

	ctx := context.Background()
	owner := authz.Principal{TenantID: "t-sm", SubjectID: "u-owner", CredentialType: "session"}

	// Rotate legacy AES credentials to v3-sm4:sm2: envelopes in a single O(n) pass.
	report, err := svc.RotateCredentials(ctx, owner)
	if err != nil {
		t.Fatalf("RotateCredentials: %v", err)
	}
	if report.Provider != "sm2" || report.KeyID != "sm2-bank-v1" || report.RotatedConnectors != 1 || report.RotatedProviders != 1 {
		t.Fatalf("unexpected rotation report: %+v", report)
	}

	var rotatedConn models.Connector
	db.First(&rotatedConn, "id = ?", "conn-sm-1")
	if !strings.HasPrefix(rotatedConn.CredentialRef, "v3-sm4:sm2:sm2-bank-v1:") {
		t.Fatalf("connector not rotated to v3-sm4:sm2: got %q", rotatedConn.CredentialRef)
	}
	if plain, err := smCipher.DecryptContext(ctx, rotatedConn.CredentialRef); err != nil || string(plain) != `{"token":"conn-secret-sm"}` {
		t.Fatalf("rotated connector decrypt failed: err=%v plain=%q", err, plain)
	}

	var rotatedProv models.ModelProvider
	db.First(&rotatedProv, "id = ?", "mp-sm-1")
	if !strings.HasPrefix(rotatedProv.APIKeyCipher, "v3-sm4:sm2:sm2-bank-v1:") {
		t.Fatalf("provider not rotated to v3-sm4:sm2: got %q", rotatedProv.APIKeyCipher)
	}

	// Verify compliance status reports SM posture, valid SM2 head signature, and ZERO key leakage.
	status, err := svc.Status(ctx, owner)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.CryptoProfile != "sm" || status.CredentialCipher != "sm4-gcm" || status.ObjectCipher != "sm4-gcm-v1" || !status.SM2SigningEnabled {
		t.Fatalf("unexpected SM status: %+v", status)
	}
	if status.AuditChain.Algorithm != "hmac-sm3" || status.AuditChain.HeadSignatureAlg != "sm2-sm3" || status.AuditChain.HeadSignature == "" {
		t.Fatalf("unexpected SM audit chain summary: %+v", status.AuditChain)
	}
	if !auditSigner.VerifyChainHead("t-sm", status.AuditChain.LastSeq, status.AuditChain.LastHash, status.AuditChain.HeadSignature, status.AuditChain.HeadSignatureKeyID) {
		t.Fatalf("SM2 head signature in ComplianceStatus failed verification")
	}

	rawJSON, _ := json.Marshal(status)
	body := string(rawJSON)
	for _, secret := range []string{sm2PrivHex, hmacSecret, legacyKey, "conn-secret-sm", "sk-provider-sm-secret"} {
		if strings.Contains(body, secret) {
			t.Fatalf("ComplianceStatus leaked secret %q", secret)
		}
	}
}
