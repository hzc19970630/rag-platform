package compliance

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/dlp"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func randomKey(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

func TestComplianceRotationAndEgressNarrowing(t *testing.T) {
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
	db.Create(&models.Tenant{ID: "t-1", Name: "FinCorp", CreatedAt: now})
	db.Create(&models.User{ID: "u-owner", Email: "owner@fin.test", DisplayName: "Owner", CreatedAt: now})
	db.Create(&models.User{ID: "u-admin", Email: "admin@fin.test", DisplayName: "Admin", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-1", UserID: "u-owner", Role: "owner", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-1", UserID: "u-admin", Role: "admin", CreatedAt: now})

	k1, k2 := randomKey(t), randomKey(t)
	oldCipher, _ := secrets.NewCipher(k1)
	newCipher, _ := secrets.NewKeyring("k2:"+k2, k1, "k2")

	connEnc, _ := oldCipher.Encrypt([]byte(`{"token":"old-conn"}`))
	provEnc, _ := oldCipher.Encrypt([]byte("sk-provider-secret"))
	db.Create(&models.Connector{
		ID: "conn-1", TenantID: "t-1", KnowledgeBaseID: "kb-1", Name: "c1", Type: "http_manifest",
		CredentialRef: connEnc, Enabled: true, CreatedBy: "u-owner", CreatedAt: now, UpdatedAt: now,
	})
	db.Create(&models.ModelProvider{
		ID: "mp-1", TenantID: "t-1", Name: "p1", Kind: "openai_compatible", BaseURL: "https://dashscope.aliyuncs.com/v1",
		APIKeyCipher: provEnc, Enabled: true, CreatedAt: now, UpdatedAt: now,
	})

	authSvc, _ := authz.NewService(authz.NewPostgresStores(db))
	dlpSvc := dlp.NewService(db, nil)
	baseEgress, _ := egress.NewPolicy(egress.Config{
		Mode:      egress.ModeEnforce,
		Allowlist: []string{"*.aliyuncs.com", "api.openai.com"},
	})
	svc := NewService(Options{
		DB:            db,
		Cipher:        newCipher,
		Authorization: authSvc,
		DLP:           dlpSvc,
		BaseEgress:    baseEgress,
		S3SSEMode:     "s3",
	})

	ctx := context.Background()
	owner := authz.Principal{TenantID: "t-1", SubjectID: "u-owner", CredentialType: "session"}
	admin := authz.Principal{TenantID: "t-1", SubjectID: "u-admin", CredentialType: "session"}

	// Admin cannot rotate KMS credentials (owner-only).
	if _, err := svc.RotateCredentials(ctx, admin); err == nil {
		t.Fatalf("expected admin rotation to be forbidden")
	}
	report, err := svc.RotateCredentials(ctx, owner)
	if err != nil {
		t.Fatalf("RotateCredentials: %v", err)
	}
	if report.RotatedConnectors != 1 || report.RotatedProviders != 1 || report.KeyID != "k2" {
		t.Fatalf("unexpected rotation report: %+v", report)
	}
	// Second pass skips already-fresh envelopes.
	report2, err := svc.RotateCredentials(ctx, owner)
	if err != nil || report2.RotatedConnectors != 0 || report2.RotatedProviders != 0 || report2.SkippedAlreadyFresh != 2 {
		t.Fatalf("expected second rotation to skip 2 fresh envelopes, got %+v %v", report2, err)
	}

	// Tenant egress narrowing intersects with deployment baseline.
	_, err = svc.UpsertEgressPolicy(ctx, admin, EgressPolicyInput{
		Enabled:      true,
		AllowedHosts: []string{"dashscope.aliyuncs.com", "evil.attacker.com"},
		RequireHTTPS: true,
	})
	if err != nil {
		t.Fatalf("UpsertEgressPolicy: %v", err)
	}
	dAllow, err := svc.CheckEgress(ctx, admin, "https://dashscope.aliyuncs.com/v1")
	if err != nil || !dAllow.Allowed {
		t.Fatalf("expected intersection host allowed, got %+v %v", dAllow, err)
	}
	dDenyNarrow, err := svc.CheckEgress(ctx, admin, "https://api.openai.com/v1")
	if err != nil || dDenyNarrow.Allowed {
		t.Fatalf("expected host outside tenant allowlist denied, got %+v %v", dDenyNarrow, err)
	}
	dDenyWiden, err := svc.CheckEgress(ctx, admin, "https://evil.attacker.com/v1")
	if err != nil || dDenyWiden.Allowed {
		t.Fatalf("expected tenant widening attempt denied, got %+v %v", dDenyWiden, err)
	}

	// Resolve returns intersected policy for tenant context.
	resolved, err := svc.Resolve(tenantdb.WithTenant(ctx, "t-1"))
	if err != nil || resolved.ValidateURL("https://evil.attacker.com/v1").Allowed {
		t.Fatalf("expected resolved policy to enforce intersection")
	}

	// Status aggregates all compliance surfaces.
	status, err := svc.Status(ctx, admin)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !status.KMSHealthy || status.S3SSEMode != "s3" || status.EgressMode != egress.ModeEnforce {
		t.Fatalf("unexpected compliance status: %+v", status)
	}
	// GetEgressPolicy & RecordEgressDecision audit logging.
	egView, err := svc.GetEgressPolicy(ctx, admin)
	if err != nil || !egView.TenantEnabled || len(egView.TenantAllowedHosts) != 2 {
		t.Fatalf("GetEgressPolicy: %+v %v", egView, err)
	}
	svc.RecordEgressDecision(tenantdb.WithTenant(ctx, "t-1"), "https://evil.attacker.com/v1", egress.Decision{
		Allowed: false, Mode: egress.ModeEnforce, Host: "evil.attacker.com", Reason: "blocked",
	})
	svc.RecordEgressDecision(tenantdb.WithTenant(ctx, "t-1"), "https://audit.example.com/v1", egress.Decision{
		Allowed: true, Audited: true, Mode: egress.ModeAudit, Host: "audit.example.com", Reason: "audited",
	})
	if svc.DLP() != dlpSvc {
		t.Fatalf("expected DLP accessor to return dlp service")
	}

	// API keys owned by tenant owner must be rejected across all compliance routes.
	ownerAPIKey := authz.Principal{TenantID: "t-1", SubjectID: "u-owner", CredentialType: "api_key", Capabilities: []string{"knowledge_base:read", "knowledge_base:write"}}
	if _, err := svc.Status(ctx, ownerAPIKey); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("api_key Status = %v, want ErrForbidden", err)
	}
	if _, err := svc.RotateCredentials(ctx, ownerAPIKey); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("api_key RotateCredentials = %v, want ErrForbidden", err)
	}
	if _, err := svc.GetEgressPolicy(ctx, ownerAPIKey); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("api_key GetEgressPolicy = %v, want ErrForbidden", err)
	}
	if _, err := svc.UpsertEgressPolicy(ctx, ownerAPIKey, EgressPolicyInput{Enabled: true}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("api_key UpsertEgressPolicy = %v, want ErrForbidden", err)
	}
	if _, err := svc.CheckEgress(ctx, ownerAPIKey, "https://dashscope.aliyuncs.com/v1"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("api_key CheckEgress = %v, want ErrForbidden", err)
	}

	// Status with nil Cipher must not panic and reports healthy local defaults.
	nilCipherSvc := NewService(Options{
		DB:            db,
		Cipher:        nil,
		Authorization: authSvc,
		DLP:           dlpSvc,
		BaseEgress:    baseEgress,
	})
	nilStatus, err := nilCipherSvc.Status(ctx, admin)
	if err != nil {
		t.Fatalf("nil-cipher Status: %v", err)
	}
	if nilStatus.KMSProvider != secrets.KMSProviderLocal || nilStatus.KMSKeyID != "" || !nilStatus.KMSHealthy {
		t.Fatalf("unexpected nil-cipher Status: %+v", nilStatus)
	}
}

func TestRotateCredentialsRunsKMSOutsideDBTxWithOptimisticCompare(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db handle: %v", err)
	}
	// Single-connection SQLite guarantees that any DB write executed while an
	// external KMS HTTP call is in flight would deadlock if RotateCredentials
	// held an open DB transaction across KMS calls.
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.Connector{}, &models.ModelProvider{},
		&models.AuditLog{}, &models.AuditChainHead{}, &models.AuditChainCheckpoint{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	persistence.InstallAuditChainCallbacks(db)

	now := time.Now().UTC()
	db.Create(&models.Tenant{ID: "t-cas", Name: "CAS Corp", CreatedAt: now})
	db.Create(&models.User{ID: "u-owner", Email: "owner@cas.test", DisplayName: "Owner", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-cas", UserID: "u-owner", Role: "owner", CreatedAt: now})

	legacyKey := randomKey(t)
	oldCipher, _ := secrets.NewCipher(legacyKey)
	connOld, _ := oldCipher.Encrypt([]byte(`{"token":"old-conn"}`))
	provOld, _ := oldCipher.Encrypt([]byte("old-provider-key"))
	concurrentFresh := "v3:http:kms-v2:Y29uY3VycmVudA:ZGF0YQ"

	db.Create(&models.Connector{
		ID: "conn-cas", TenantID: "t-cas", KnowledgeBaseID: "kb-1", Name: "c1", Type: "http_manifest",
		CredentialRef: connOld, Enabled: true, CreatedBy: "u-owner", CreatedAt: now, UpdatedAt: now,
	})
	db.Create(&models.ModelProvider{
		ID: "mp-cas", TenantID: "t-cas", Name: "p1", Kind: "openai_compatible", BaseURL: "https://api.example.com/v1",
		APIKeyCipher: provOld, Enabled: true, CreatedAt: now, UpdatedAt: now,
	})

	var concurrentUpdateRan atomic.Bool
	kmsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
		case "/wrap":
			var req struct {
				Plaintext string `json:"plaintext"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			// On the first /wrap call (connector rotation), execute a DB write on
			// the single-connection DB to prove NO DB transaction is held during KMS I/O,
			// and simulate a concurrent credential update to test optimistic compare!
			if concurrentUpdateRan.CompareAndSwap(false, true) {
				if err := db.Model(&models.Connector{}).Where("id = ?", "conn-cas").
					Update("credential_ref", concurrentFresh).Error; err != nil {
					t.Errorf("concurrent DB update during KMS /wrap failed: %v", err)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"ciphertext": base64.StdEncoding.EncodeToString([]byte("wrapped:" + req.Plaintext)),
				"keyId":      "kms-v2",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer kmsServer.Close()

	km, err := secrets.NewKeyManager(secrets.KMSOptions{
		Provider:     secrets.KMSProviderHTTP,
		HTTPEndpoint: kmsServer.URL,
		KeyID:        "kms-v2",
		Timeout:      2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewKeyManager: %v", err)
	}
	cipher, err := secrets.NewKeyringWithKMS("", legacyKey, "", km, time.Minute)
	if err != nil {
		t.Fatalf("NewKeyringWithKMS: %v", err)
	}
	svc := NewService(Options{DB: db, Cipher: cipher})

	report, err := svc.RotateCredentials(context.Background(), authz.Principal{
		TenantID: "t-cas", SubjectID: "u-owner", CredentialType: "session",
	})
	if err != nil {
		t.Fatalf("RotateCredentials: %v", err)
	}
	if !concurrentUpdateRan.Load() {
		t.Fatal("expected concurrent DB update callback to execute during KMS /wrap")
	}
	// Connector was concurrently modified -> optimistic compare skipped overwriting it (RotatedConnectors == 0);
	// ModelProvider was untouched -> rotated cleanly (RotatedProviders == 1).
	if report.RotatedConnectors != 0 || report.RotatedProviders != 1 {
		t.Fatalf("unexpected rotation report with concurrent update: %+v", report)
	}
	var connAfter models.Connector
	if err := db.First(&connAfter, "id = ?", "conn-cas").Error; err != nil {
		t.Fatalf("reload connector: %v", err)
	}
	if connAfter.CredentialRef != concurrentFresh {
		t.Fatalf("optimistic compare failed: concurrent update overwritten with %q", connAfter.CredentialRef)
	}
	var provAfter models.ModelProvider
	if err := db.First(&provAfter, "id = ?", "mp-cas").Error; err != nil {
		t.Fatalf("reload provider: %v", err)
	}
	if provAfter.APIKeyCipher == provOld || cipher.NeedsRotation(provAfter.APIKeyCipher) {
		t.Fatalf("expected untouched provider to rotate cleanly, got %q", provAfter.APIKeyCipher)
	}
}
