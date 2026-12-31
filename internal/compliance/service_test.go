package compliance

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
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
	"github.com/redis/go-redis/v9"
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

func TestRotateCredentialsRotatesUserMFASecretsScopedToTenantMembers(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.Connector{}, &models.ModelProvider{},
		&models.AuditLog{}, &models.AuditChainHead{}, &models.AuditChainCheckpoint{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	persistence.InstallAuditChainCallbacks(db)

	now := time.Now().UTC()
	k1, k2 := randomKey(t), randomKey(t)
	oldCipher, err := secrets.NewCipher(k1)
	if err != nil {
		t.Fatalf("old cipher: %v", err)
	}
	newCipher, err := secrets.NewKeyring("k2:"+k2, k1, "k2")
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}

	activePlain := []byte("01234567890123456789")
	pendingPlain := []byte("abcdefghij0123456789")
	otherPlain := []byte("other-tenant-secret!")
	activeOld, _ := oldCipher.Encrypt(activePlain)
	pendingOld, _ := oldCipher.Encrypt(pendingPlain)
	otherOld, _ := oldCipher.Encrypt(otherPlain)

	db.Create(&models.Tenant{ID: "t-mfa-rot", Name: "MFA Corp", CreatedAt: now})
	db.Create(&models.Tenant{ID: "t-other", Name: "Other Corp", CreatedAt: now})
	db.Create(&models.User{
		ID: "u-owner", Email: "owner@mfa.test", DisplayName: "Owner",
		MFAEnabled: true, MFATOTPSecretCipher: activeOld, MFATOTPPendingCipher: pendingOld,
		CreatedAt: now, UpdatedAt: now,
	})
	db.Create(&models.User{
		ID: "u-other", Email: "other@other.test", DisplayName: "Other",
		MFAEnabled: true, MFATOTPSecretCipher: otherOld,
		CreatedAt: now, UpdatedAt: now,
	})
	db.Create(&models.Membership{TenantID: "t-mfa-rot", UserID: "u-owner", Role: "owner", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-other", UserID: "u-other", Role: "owner", CreatedAt: now})

	svc := NewService(Options{DB: db, Cipher: newCipher})
	owner := authz.Principal{TenantID: "t-mfa-rot", SubjectID: "u-owner", CredentialType: "session"}

	report, err := svc.RotateCredentials(context.Background(), owner)
	if err != nil {
		t.Fatalf("RotateCredentials: %v", err)
	}
	if report.RotatedMFASecrets != 2 || report.SkippedAlreadyFresh != 0 {
		t.Fatalf("expected 2 rotated MFA secrets, got %+v", report)
	}

	var rotatedOwner, untouchedOther models.User
	db.First(&rotatedOwner, "id = ?", "u-owner")
	db.First(&untouchedOther, "id = ?", "u-other")
	if rotatedOwner.MFATOTPSecretCipher == activeOld || newCipher.NeedsRotation(rotatedOwner.MFATOTPSecretCipher) {
		t.Fatalf("active MFA secret was not rotated: %q", rotatedOwner.MFATOTPSecretCipher)
	}
	if rotatedOwner.MFATOTPPendingCipher == pendingOld || newCipher.NeedsRotation(rotatedOwner.MFATOTPPendingCipher) {
		t.Fatalf("pending MFA secret was not rotated: %q", rotatedOwner.MFATOTPPendingCipher)
	}
	gotActive, err := newCipher.DecryptContext(context.Background(), rotatedOwner.MFATOTPSecretCipher)
	if err != nil || string(gotActive) != string(activePlain) {
		t.Fatalf("decrypted rotated active secret mismatch: err=%v", err)
	}
	gotPending, err := newCipher.DecryptContext(context.Background(), rotatedOwner.MFATOTPPendingCipher)
	if err != nil || string(gotPending) != string(pendingPlain) {
		t.Fatalf("decrypted rotated pending secret mismatch: err=%v", err)
	}
	if untouchedOther.MFATOTPSecretCipher != otherOld {
		t.Fatalf("non-member user's MFA secret must not be rotated by another tenant")
	}

	// Second pass skips both fresh MFA ciphertexts.
	report2, err := svc.RotateCredentials(context.Background(), owner)
	if err != nil || report2.RotatedMFASecrets != 0 || report2.SkippedAlreadyFresh != 2 {
		t.Fatalf("expected second rotation to skip 2 fresh MFA ciphertexts, got %+v %v", report2, err)
	}

	// Verify JSON marshaling exposes rotatedMfaSecrets accurately.
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal rotation report: %v", err)
	}
	if !strings.Contains(string(encoded), `"rotatedMfaSecrets":2`) {
		t.Fatalf("expected rotatedMfaSecrets:2 in JSON report, got %s", string(encoded))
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

type fakeEgressPubSubSub struct {
	mu   sync.Mutex
	conn net.Conn
}

func (s *fakeEgressPubSubSub) write(payload string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.conn.Write([]byte(payload))
}

func startFakeEgressRedisPubSub(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake redis: %v", err)
	}
	var mu sync.Mutex
	subs := map[string]map[*fakeEgressPubSubSub]struct{}{}
	var conns []net.Conn
	var wg sync.WaitGroup

	stop := func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	}
	t.Cleanup(stop)

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			sub := &fakeEgressPubSubSub{conn: conn}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()

			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					mu.Lock()
					for _, set := range subs {
						delete(set, sub)
					}
					mu.Unlock()
					_ = conn.Close()
				}()
				r := bufio.NewReader(conn)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if !strings.HasPrefix(line, "*") {
						continue
					}
					argc, err := strconv.Atoi(strings.TrimSpace(line[1:]))
					if err != nil {
						return
					}
					args := make([]string, 0, argc)
					for i := 0; i < argc; i++ {
						hdr, err := r.ReadString('\n')
						if err != nil {
							return
						}
						size, err := strconv.Atoi(strings.TrimSpace(hdr[1:]))
						if err != nil {
							return
						}
						buf := make([]byte, size+2)
						if _, err := io.ReadFull(r, buf); err != nil {
							return
						}
						args = append(args, string(buf[:size]))
					}
					if len(args) == 0 {
						continue
					}
					switch strings.ToUpper(args[0]) {
					case "HELLO":
						sub.write("-ERR unknown command 'HELLO'\r\n")
					case "PING":
						sub.write("+PONG\r\n")
					case "SUBSCRIBE":
						for idx, ch := range args[1:] {
							mu.Lock()
							if subs[ch] == nil {
								subs[ch] = map[*fakeEgressPubSubSub]struct{}{}
							}
							subs[ch][sub] = struct{}{}
							mu.Unlock()
							sub.write(fmt.Sprintf("*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, idx+1))
						}
					case "PUBLISH":
						if len(args) < 3 {
							sub.write(":0\r\n")
							continue
						}
						ch, payload := args[1], args[2]
						mu.Lock()
						targets := make([]*fakeEgressPubSubSub, 0, len(subs[ch]))
						for target := range subs[ch] {
							targets = append(targets, target)
						}
						mu.Unlock()
						frame := fmt.Sprintf("*3\r\n$7\r\nmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(ch), ch, len(payload), payload)
						for _, target := range targets {
							target.write(frame)
						}
						sub.write(fmt.Sprintf(":%d\r\n", len(targets)))
					default:
						sub.write("+OK\r\n")
					}
				}
			}()
		}
	}()
	return ln.Addr().String(), stop
}

type blockingEgressInvalidationBus struct {
	calls atomic.Int32
}

func (b *blockingEgressInvalidationBus) Publish(ctx context.Context, _ string) error {
	b.calls.Add(1)
	<-ctx.Done()
	return ctx.Err()
}

func TestEgressCrossReplicaPubSubInvalidationAndOutageIsolation(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s_%d?mode=memory&cache=shared", t.Name(), time.Now().UnixNano())), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.AuditLog{}, &models.TenantEgressPolicy{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Now().UTC()
	db.Create(&models.Tenant{ID: "t-1", Name: "FinCorp", CreatedAt: now})
	db.Create(&models.User{ID: "u-admin", Email: "admin@fin.test", DisplayName: "Admin", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-1", UserID: "u-admin", Role: "admin", CreatedAt: now})

	baseEgress, err := egress.NewPolicy(egress.Config{
		Mode:      egress.ModeEnforce,
		Allowlist: []string{"api.openai.com", "dashscope.aliyuncs.com"},
	})
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}

	addr, stopBroker := startFakeEgressRedisPubSub(t)
	defer stopBroker()

	if inv, err := NewRedisInvalidatorWithOptions(context.Background(), RedisInvalidationOptions{}, ""); err != nil || inv != nil {
		t.Fatalf("empty options = (%v, %v), want (nil, nil)", inv, err)
	}
	if _, err := NewRedisInvalidatorWithOptions(context.Background(), RedisInvalidationOptions{
		SentinelAddrs:  []string{"127.0.0.1:1"},
		SentinelMaster: "rag-primary",
	}, ""); err == nil {
		t.Fatal("expected unreachable sentinel to error")
	}

	pubInv, err := NewRedisInvalidatorWithOptions(context.Background(), RedisInvalidationOptions{Addr: addr}, "")
	if err != nil || pubInv == nil || pubInv.Channel() != InvalidationChannel {
		t.Fatalf("NewRedisInvalidatorWithOptions live = (%v, %v)", pubInv, err)
	}
	defer pubInv.Close()

	subClient, err := NewRedisClient(context.Background(), RedisInvalidationOptions{Addr: addr})
	if err != nil || subClient == nil {
		t.Fatalf("NewRedisClient live = (%v, %v)", subClient, err)
	}
	defer subClient.Close()

	replicaA := NewService(Options{DB: db, BaseEgress: baseEgress})
	replicaB := NewService(Options{DB: db, BaseEgress: baseEgress})
	replicaA.SetInvalidationBus(pubInv)
	replicaB.SetInvalidationClient(subClient)

	subCtx, cancelSub := context.WithCancel(context.Background())
	defer cancelSub()
	if err := replicaB.StartInvalidationSubscriber(subCtx); err != nil {
		t.Fatalf("StartInvalidationSubscriber: %v", err)
	}

	ctx := context.Background()
	tenantCtx := tenantdb.WithTenant(ctx, "t-1")
	admin := authz.Principal{TenantID: "t-1", SubjectID: "u-admin", CredentialType: "session"}

	// Prime replicaB's 30s egress cache: api.openai.com is initially allowed by baseEgress.
	pol, err := replicaB.Resolve(tenantCtx)
	if err != nil || !pol.ValidateURL("https://api.openai.com/v1").Allowed {
		t.Fatalf("expected api.openai.com allowed initially on replicaB: pol=%v err=%v", pol, err)
	}

	// Narrow egress policy on replicaA to dashscope.aliyuncs.com only -> broadcasts invalidation!
	if _, err := replicaA.UpsertEgressPolicy(ctx, admin, EgressPolicyInput{
		Enabled:      true,
		AllowedHosts: []string{"dashscope.aliyuncs.com"},
		RequireHTTPS: true,
	}); err != nil {
		t.Fatalf("replicaA UpsertEgressPolicy: %v", err)
	}

	// replicaB must evict its cached policy and block api.openai.com immediately.
	deadline := time.Now().Add(2 * time.Second)
	for {
		resolved, err := replicaB.Resolve(tenantCtx)
		if err != nil {
			t.Fatalf("replicaB Resolve: %v", err)
		}
		if !resolved.ValidateURL("https://api.openai.com/v1").Allowed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("replicaB did not invalidate egress cache after replicaA UpsertEgressPolicy")
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Concurrent Resolve + UpsertEgressPolicy + Pub/Sub invalidation under -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _ = replicaB.Resolve(tenantCtx)
			}
		}()
	}
	for j := 0; j < 5; j++ {
		_, _ = replicaA.UpsertEgressPolicy(ctx, admin, EgressPolicyInput{
			Enabled:      j%2 == 0,
			AllowedHosts: []string{"dashscope.aliyuncs.com"},
			RequireHTTPS: true,
		})
	}
	wg.Wait()

	// Cancel context and confirm subscriber exits cleanly.
	cancelSub()
	replicaB.StopInvalidationSubscriber()

	// Blocking/unreachable bus must never block or fail UpsertEgressPolicy (200ms timeout).
	bus := &blockingEgressInvalidationBus{}
	replicaA.SetInvalidationBus(bus)
	started := time.Now()
	if _, err := replicaA.UpsertEgressPolicy(ctx, admin, EgressPolicyInput{
		Enabled:      true,
		AllowedHosts: []string{"dashscope.aliyuncs.com"},
	}); err != nil {
		t.Fatalf("UpsertEgressPolicy must succeed when invalidation bus times out: %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("UpsertEgressPolicy blocked too long on slow invalidation bus: %v", elapsed)
	}
	if bus.calls.Load() != 1 {
		t.Fatalf("expected 1 publish attempt on blocking bus, got %d", bus.calls.Load())
	}

	replicaB.SetInvalidationClient(nil)
	if err := replicaB.StartInvalidationSubscriber(context.Background()); err != nil {
		t.Fatalf("StartInvalidationSubscriber(nil client) = %v, want nil", err)
	}
	replicaB.SetInvalidationClient(redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 50 * time.Millisecond, MaxRetries: 0}))
	failCtx, cancelFail := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancelFail()
	if err := replicaB.StartInvalidationSubscriber(failCtx); err == nil {
		t.Fatal("expected StartInvalidationSubscriber on unreachable client to fail")
	}
}

func TestRotateCredentialsMigratesFallbackMFASecretsAndErrorsWithoutDecryptor(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.Connector{}, &models.ModelProvider{},
		&models.AuditLog{}, &models.AuditChainHead{}, &models.AuditChainCheckpoint{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	persistence.InstallAuditChainCallbacks(db)

	now := time.Now().UTC()
	k2 := randomKey(t)
	activeCipher, err := secrets.NewKeyring("k2:"+k2, "", "k2")
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}

	v1Ciphertext := "mfa-fallback-v1:legacy-v1-payload"
	v2Ciphertext := "mfa-fallback-v2:k1:legacy-v2-payload"
	v1Plain := []byte("11111111112222222222")
	v2Plain := []byte("33333333334444444444")

	db.Create(&models.Tenant{ID: "t-fb", Name: "Fallback Corp", CreatedAt: now})
	db.Create(&models.User{
		ID: "u-owner", Email: "owner@fb.test", DisplayName: "Owner",
		MFAEnabled: true, MFATOTPSecretCipher: v1Ciphertext, MFATOTPPendingCipher: v2Ciphertext,
		CreatedAt: now, UpdatedAt: now,
	})
	db.Create(&models.Membership{TenantID: "t-fb", UserID: "u-owner", Role: "owner", CreatedAt: now})

	svc := NewService(Options{DB: db, Cipher: activeCipher})
	owner := authz.Principal{TenantID: "t-fb", SubjectID: "u-owner", CredentialType: "session"}

	// 1. Without fallback decryptor wired, RotateCredentials must fail explicitly without corrupting rows.
	if _, err := svc.RotateCredentials(context.Background(), owner); err == nil || !strings.Contains(err.Error(), "fallback mfa decryptor") {
		t.Fatalf("RotateCredentials without fallback decryptor = %v, want explicit decryptor error", err)
	}
	var unchanged models.User
	db.First(&unchanged, "id = ?", "u-owner")
	if unchanged.MFATOTPSecretCipher != v1Ciphertext || unchanged.MFATOTPPendingCipher != v2Ciphertext {
		t.Fatalf("failed rotation must not alter stored fallback ciphertexts: %+v", unchanged)
	}

	// 2. Wire fallback decryptor -> both mfa-fallback-v1 and mfa-fallback-v2 rotate into active cipher!
	svc.SetMFAFallbackDecryptor(func(_ context.Context, ciphertext string) ([]byte, error) {
		switch ciphertext {
		case v1Ciphertext:
			return append([]byte(nil), v1Plain...), nil
		case v2Ciphertext:
			return append([]byte(nil), v2Plain...), nil
		default:
			return nil, fmt.Errorf("unexpected fallback ciphertext %q", ciphertext)
		}
	})
	report, err := svc.RotateCredentials(context.Background(), owner)
	if err != nil {
		t.Fatalf("RotateCredentials with fallback decryptor: %v", err)
	}
	if report.RotatedMFASecrets != 2 || report.SkippedAlreadyFresh != 0 {
		t.Fatalf("unexpected fallback rotation report: %+v", report)
	}

	var rotated models.User
	db.First(&rotated, "id = ?", "u-owner")
	if !strings.HasPrefix(rotated.MFATOTPSecretCipher, "v2:k2:") || !strings.HasPrefix(rotated.MFATOTPPendingCipher, "v2:k2:") {
		t.Fatalf("expected rotated v2:k2: envelopes, got secret=%q pending=%q", rotated.MFATOTPSecretCipher, rotated.MFATOTPPendingCipher)
	}
	gotActive, err := activeCipher.DecryptContext(context.Background(), rotated.MFATOTPSecretCipher)
	if err != nil || string(gotActive) != string(v1Plain) {
		t.Fatalf("decrypted migrated v1 secret mismatch: %q err=%v", gotActive, err)
	}
	gotPending, err := activeCipher.DecryptContext(context.Background(), rotated.MFATOTPPendingCipher)
	if err != nil || string(gotPending) != string(v2Plain) {
		t.Fatalf("decrypted migrated v2 secret mismatch: %q err=%v", gotPending, err)
	}

	// Second pass skips both fresh envelopes.
	report2, err := svc.RotateCredentials(context.Background(), owner)
	if err != nil || report2.RotatedMFASecrets != 0 || report2.SkippedAlreadyFresh != 2 {
		t.Fatalf("second rotation pass = (%+v, %v), want 0 rotated / 2 skipped", report2, err)
	}
}

func startGatedEgressRedisPubSub(t *testing.T) (boundAddr string, dropSubscribers func(), setOutage func(bool), stop func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake redis: %v", err)
	}
	var mu sync.Mutex
	outage := false
	subs := map[string]map[*fakeEgressPubSubSub]struct{}{}
	conns := map[net.Conn]struct{}{}
	var wg sync.WaitGroup

	dropSubscribers = func() {
		mu.Lock()
		var toClose []net.Conn
		for _, set := range subs {
			for s := range set {
				toClose = append(toClose, s.conn)
			}
		}
		mu.Unlock()
		for _, c := range toClose {
			_ = c.Close()
		}
	}
	setOutage = func(down bool) {
		mu.Lock()
		outage = down
		var toClose []net.Conn
		if down {
			for c := range conns {
				toClose = append(toClose, c)
			}
			clear(conns)
			clear(subs)
		}
		mu.Unlock()
		for _, c := range toClose {
			_ = c.Close()
		}
	}
	var stopOnce sync.Once
	stop = func() {
		stopOnce.Do(func() {
			_ = ln.Close()
			mu.Lock()
			toClose := make([]net.Conn, 0, len(conns))
			for c := range conns {
				toClose = append(toClose, c)
			}
			clear(conns)
			clear(subs)
			mu.Unlock()
			for _, c := range toClose {
				_ = c.Close()
			}
			wg.Wait()
		})
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if outage {
				mu.Unlock()
				_ = conn.Close()
				continue
			}
			conns[conn] = struct{}{}
			mu.Unlock()
			sub := &fakeEgressPubSubSub{conn: conn}

			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					mu.Lock()
					delete(conns, conn)
					for _, set := range subs {
						delete(set, sub)
					}
					mu.Unlock()
					_ = conn.Close()
				}()
				r := bufio.NewReader(conn)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if !strings.HasPrefix(line, "*") {
						continue
					}
					argc, err := strconv.Atoi(strings.TrimSpace(line[1:]))
					if err != nil {
						return
					}
					args := make([]string, 0, argc)
					for i := 0; i < argc; i++ {
						hdr, err := r.ReadString('\n')
						if err != nil {
							return
						}
						size, err := strconv.Atoi(strings.TrimSpace(hdr[1:]))
						if err != nil {
							return
						}
						buf := make([]byte, size+2)
						if _, err := io.ReadFull(r, buf); err != nil {
							return
						}
						args = append(args, string(buf[:size]))
					}
					if len(args) == 0 {
						continue
					}
					switch strings.ToUpper(args[0]) {
					case "HELLO":
						sub.write("-ERR unknown command 'HELLO'\r\n")
					case "PING":
						sub.write("+PONG\r\n")
					case "SUBSCRIBE":
						for idx, ch := range args[1:] {
							mu.Lock()
							if subs[ch] == nil {
								subs[ch] = map[*fakeEgressPubSubSub]struct{}{}
							}
							subs[ch][sub] = struct{}{}
							mu.Unlock()
							sub.write(fmt.Sprintf("*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, idx+1))
						}
					case "PUBLISH":
						if len(args) < 3 {
							sub.write(":0\r\n")
							continue
						}
						ch, payload := args[1], args[2]
						mu.Lock()
						targets := make([]*fakeEgressPubSubSub, 0, len(subs[ch]))
						for target := range subs[ch] {
							targets = append(targets, target)
						}
						mu.Unlock()
						frame := fmt.Sprintf("*3\r\n$7\r\nmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(ch), ch, len(payload), payload)
						for _, target := range targets {
							target.write(frame)
						}
						sub.write(fmt.Sprintf(":%d\r\n", len(targets)))
					default:
						sub.write("+OK\r\n")
					}
				}
			}()
		}
	}()
	return ln.Addr().String(), dropSubscribers, setOutage, stop
}

func TestEgressPubSubReconnectEvictsCacheAndRecoversAfterOutage(t *testing.T) {
	prevBase, prevMax := invalidationReconnectBaseDelay, invalidationReconnectMaxDelay
	invalidationReconnectBaseDelay = 20 * time.Millisecond
	invalidationReconnectMaxDelay = 100 * time.Millisecond
	t.Cleanup(func() {
		invalidationReconnectBaseDelay = prevBase
		invalidationReconnectMaxDelay = prevMax
	})

	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s_%d?mode=memory&cache=shared", t.Name(), time.Now().UnixNano())), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := db.AutoMigrate(&models.Tenant{}, &models.TenantEgressPolicy{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Now().UTC()
	db.Create(&models.Tenant{ID: "t-reconn", Name: "Reconnect Corp", CreatedAt: now})

	baseEgress, err := egress.NewPolicy(egress.Config{
		Mode:      egress.ModeEnforce,
		Allowlist: []string{"api.openai.com", "dashscope.aliyuncs.com"},
	})
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}

	addr, dropSubs, setOutage, stopBroker := startGatedEgressRedisPubSub(t)
	t.Cleanup(stopBroker)

	subClient, err := NewRedisClient(context.Background(), RedisInvalidationOptions{Addr: addr})
	if err != nil || subClient == nil {
		t.Fatalf("NewRedisClient: %v", err)
	}
	defer subClient.Close()

	svc := NewService(Options{DB: db, BaseEgress: baseEgress})
	svc.SetInvalidationClient(subClient)

	subCtx, cancelSub := context.WithCancel(context.Background())
	defer cancelSub()
	if err := svc.StartInvalidationSubscriber(subCtx); err != nil {
		t.Fatalf("StartInvalidationSubscriber: %v", err)
	}
	defer svc.StopInvalidationSubscriber()

	tenantCtx := tenantdb.WithTenant(context.Background(), "t-reconn")

	// 1. Prime cache: api.openai.com is allowed initially.
	pol, err := svc.Resolve(tenantCtx)
	if err != nil || !pol.ValidateURL("https://api.openai.com/v1").Allowed {
		t.Fatalf("expected api.openai.com initially allowed, err=%v", err)
	}

	// 2. Mutate DB directly without publishing (simulating missed PUBLISH during network drop),
	//    then forcibly drop subscriber connection so go-redis reconnects and emits *redis.Subscription.
	if err := db.Create(&models.TenantEgressPolicy{
		TenantID: "t-reconn", Enabled: true, AllowedHosts: `["dashscope.aliyuncs.com"]`,
		RequireHTTPS: true, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed egress policy: %v", err)
	}
	dropSubs()

	deadline := time.Now().Add(3 * time.Second)
	for {
		resolved, err := svc.Resolve(tenantCtx)
		if err != nil {
			t.Fatalf("Resolve after reconnect: %v", err)
		}
		if !resolved.ValidateURL("https://api.openai.com/v1").Allowed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("egress cache was not evicted upon Pub/Sub *redis.Subscription reconnect event")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 3. Full broker outage & recovery through stable TCP gate (never releases OS port)
	//    -> subscriber reconnects and handles subsequent PUBLISH.
	setOutage(true)
	time.Sleep(80 * time.Millisecond)
	setOutage(false)

	// Update DB to allow api.openai.com again, then publish invalidation after broker returns.
	db.Model(&models.TenantEgressPolicy{}).Where("tenant_id = ?", "t-reconn").Update("enabled", false)
	pubClient, err := NewRedisClient(context.Background(), RedisInvalidationOptions{Addr: addr})
	if err != nil {
		t.Fatalf("pubClient after restart: %v", err)
	}
	defer pubClient.Close()
	pubInv := NewRedisInvalidator(pubClient, InvalidationChannel)

	deadline = time.Now().Add(4 * time.Second)
	for {
		_ = pubInv.Publish(context.Background(), "t-reconn")
		resolved, err := svc.Resolve(tenantCtx)
		if err != nil {
			t.Fatalf("Resolve after broker restart: %v", err)
		}
		if resolved.ValidateURL("https://api.openai.com/v1").Allowed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("egress subscriber failed to recover after broker outage and restart")
		}
		time.Sleep(40 * time.Millisecond)
	}
}
