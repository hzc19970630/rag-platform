package app

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/compliance"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/contracts/vectorindex"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/dlp"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/knowledgebase"
	"github.com/hzc19970630/rag-platform/internal/knowledgeprojection/relation"
	"github.com/hzc19970630/rag-platform/internal/knowledgeprojection/wiki"
	"github.com/hzc19970630/rag-platform/internal/legalhold"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/evidenceindex"
	"github.com/hzc19970630/rag-platform/internal/platform/llm"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/prompts"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type pingStubLimiter struct {
	ratelimit.Limiter
	pingErr error
}

func (p pingStubLimiter) Ping(context.Context) error {
	return p.pingErr
}

func TestApplicationReadinessAndRedisReady(t *testing.T) {
	if got := (*Application)(nil).RedisReady(context.Background()); got != "" {
		t.Fatalf("nil Application RedisReady = %q, want empty", got)
	}

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}

	application := &Application{
		DB:      db,
		Limiter: pingStubLimiter{Limiter: ratelimit.New(10)},
	}
	dbStatus, objStatus := application.Readiness(context.Background())
	if dbStatus != "ok" || objStatus != "unreachable" {
		t.Fatalf("Readiness(sqlite, nil objects) = (%q, %q), want (\"ok\", \"unreachable\")", dbStatus, objStatus)
	}
	if got := application.RedisReady(context.Background()); got != "ok" {
		t.Fatalf("RedisReady(healthy) = %q, want ok", got)
	}

	application.Limiter = pingStubLimiter{Limiter: ratelimit.New(10), pingErr: errors.New("connection refused")}
	if got := application.RedisReady(context.Background()); got != "unreachable" {
		t.Fatalf("RedisReady(down) = %q, want unreachable", got)
	}

	_ = time.Second
	cfg := config.Config{
		RedisAddr:             "redis:6379",
		RedisPassword:         "pass",
		RedisSentinelAddrs:    []string{"s1:26379", "s2:26379"},
		RedisSentinelMaster:   "rag-primary",
		RedisSentinelPassword: "spass",
	}
	qOpts := QueueRedisOptions(cfg)
	if qOpts.SentinelMaster != "rag-primary" || len(qOpts.SentinelAddrs) != 2 || qOpts.SentinelPassword != "spass" {
		t.Fatalf("unexpected queueRedisOptions: %+v", qOpts)
	}
	aOpts := authzRedisOptions(cfg)
	if aOpts.SentinelMaster != "rag-primary" || len(aOpts.SentinelAddrs) != 2 || aOpts.SentinelPassword != "spass" {
		t.Fatalf("unexpected authzRedisOptions: %+v", aOpts)
	}
	rOpts := rateLimitRedisOptions(cfg)
	if rOpts.SentinelMaster != "rag-primary" || len(rOpts.SentinelAddrs) != 2 || rOpts.SentinelPassword != "spass" {
		t.Fatalf("unexpected rateLimitRedisOptions: %+v", rOpts)
	}
	dOpts := dlpRedisOptions(cfg)
	if dOpts.SentinelMaster != "rag-primary" || len(dOpts.SentinelAddrs) != 2 || dOpts.SentinelPassword != "spass" {
		t.Fatalf("unexpected dlpRedisOptions: %+v", dOpts)
	}
}

func startMinimalPubSubRedis(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake redis: %v", err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				reader := bufio.NewReader(c)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimSpace(line)
					if !strings.HasPrefix(line, "*") {
						continue
					}
					var argc int
					_, _ = fmt.Sscanf(line, "*%d", &argc)
					args := make([]string, 0, argc)
					for i := 0; i < argc; i++ {
						if _, err := reader.ReadString('\n'); err != nil {
							return
						}
						arg, err := reader.ReadString('\n')
						if err != nil {
							return
						}
						args = append(args, strings.TrimSpace(arg))
					}
					if len(args) == 0 {
						continue
					}
					cmd := strings.ToUpper(args[0])
					switch cmd {
					case "PING":
						_, _ = c.Write([]byte("+PONG\r\n"))
					case "HELLO":
						_, _ = c.Write([]byte("-ERR unknown command\r\n"))
					case "CLIENT":
						_, _ = c.Write([]byte("+OK\r\n"))
					case "SUBSCRIBE":
						for i, ch := range args[1:] {
							_, _ = fmt.Fprintf(c, "*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, i+1)
						}
					case "UNSUBSCRIBE":
						ch := ""
						if len(args) > 1 {
							ch = args[1]
						}
						_, _ = fmt.Fprintf(c, "*3\r\n$11\r\nunsubscribe\r\n$%d\r\n%s\r\n:0\r\n", len(ch), ch)
					case "QUIT":
						_, _ = c.Write([]byte("+OK\r\n"))
						return
					default:
						_, _ = c.Write([]byte("+OK\r\n"))
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

func TestWirePolicyInvalidation(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	dlpSvc := dlp.NewService(db, nil)
	compSvc := compliance.NewService(compliance.Options{DB: db, DLP: dlpSvc})

	// 1. Unconfigured Redis is a clean no-op.
	emptyStack := &closerStack{}
	if client, runtimeCtx, err := wirePolicyInvalidation(context.Background(), config.Config{}, dlpSvc, compSvc, emptyStack); err != nil || client != nil || runtimeCtx != nil {
		t.Fatalf("wirePolicyInvalidation(empty) = (%v, %v, %v), want (nil, nil, nil)", client, runtimeCtx, err)
	}
	if len(emptyStack.closers) != 0 {
		t.Fatalf("expected 0 closers when Redis unconfigured, got %d", len(emptyStack.closers))
	}

	// 2. Unreachable Redis reports error cleanly.
	failCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, _, err := wirePolicyInvalidation(failCtx, config.Config{RedisAddr: "127.0.0.1:1"}, dlpSvc, compSvc, &closerStack{}); err == nil {
		t.Fatal("wirePolicyInvalidation(unreachable) = nil, want error")
	}

	// 3. Live Redis wires DLP, Compliance, and shared answer-cancel Pub/Sub subscribers with LIFO stop hooks.
	addr, stop := startMinimalPubSubRedis(t)
	defer stop()
	liveStack := &closerStack{}
	pubsubClient, pubsubCtx, err := wirePolicyInvalidation(context.Background(), config.Config{RedisAddr: addr}, dlpSvc, compSvc, liveStack)
	if err != nil || pubsubClient == nil || pubsubCtx == nil {
		t.Fatalf("wirePolicyInvalidation(live) = (%v, %v, %v)", pubsubClient, pubsubCtx, err)
	}
	if len(liveStack.closers) != 4 {
		t.Fatalf("expected 4 closers (client, runtimeCtx, dlpSub, complianceSub), got %d", len(liveStack.closers))
	}
	convSvc := &conversation.Service{}
	convSvc.SetCancelClient(pubsubClient)
	if err := convSvc.StartCancelSubscriber(pubsubCtx); err != nil {
		t.Fatalf("conversation.StartCancelSubscriber: %v", err)
	}
	liveStack.add(func() error { convSvc.StopCancelSubscriber(); return nil })
	if err := liveStack.closeAll(); err != nil {
		t.Fatalf("liveStack.closeAll() = %v", err)
	}
}

func TestCloserStackClosesInLIFOOrder(t *testing.T) {
	var closed []string
	stack := &closerStack{}
	stack.add(func() error { closed = append(closed, "first"); return nil })
	stack.add(func() error { closed = append(closed, "second"); return errors.New("boom") })
	stack.add(func() error { closed = append(closed, "third"); return nil })

	err := stack.closeAll()
	if err == nil || err.Error() != "boom" {
		t.Fatalf("closeAll() error = %v, want boom", err)
	}
	if len(closed) != 3 || closed[0] != "third" || closed[1] != "second" || closed[2] != "first" {
		t.Fatalf("close order = %v, want [third second first]", closed)
	}
	if err := stack.closeAll(); err != nil {
		t.Fatalf("second closeAll() error = %v, want nil", err)
	}
}

func TestIdentityOptionsMapsOIDCRoleSettings(t *testing.T) {
	authCfg := config.AuthConfig{
		OIDC: config.OIDCConfig{
			Enabled:       true,
			Issuer:        "https://idp.example.com/realms/rag",
			ClientID:      "rag-platform",
			GroupClaims:   []string{"groups", "realm_access.roles"},
			DefaultRole:   "viewer",
			GroupRoleMap:  "rag-admins=admin;rag-viewers=viewer",
			AutoProvision: true,
			DefaultTenant: "tenant-a",
		},
		SCIM: config.SCIMConfig{
			Enabled:      true,
			GroupRoleMap: "Eng-Admins=admin;Staff=member",
			DefaultRole:  "viewer",
		},
	}
	opts := identityOptions(authCfg)
	if len(opts.OIDC.GroupClaims) != 2 || opts.OIDC.GroupClaims[1] != "realm_access.roles" {
		t.Fatalf("OIDC.GroupClaims = %#v", opts.OIDC.GroupClaims)
	}
	if opts.OIDC.DefaultRole != "viewer" || opts.OIDC.GroupRoleMap != "rag-admins=admin;rag-viewers=viewer" {
		t.Fatalf("OIDC role options = %+v", opts.OIDC)
	}
	if !opts.SCIM.Enabled || opts.SCIM.GroupRoleMap != "Eng-Admins=admin;Staff=member" || opts.SCIM.DefaultRole != "viewer" {
		t.Fatalf("SCIM options = %+v", opts.SCIM)
	}

	ldapOpts := identityOptions(config.AuthConfig{LDAP: config.LDAPConfig{AllowInsecure: true}})
	if !ldapOpts.LDAP.AllowInsecure {
		t.Fatal("identityOptions must forward LDAP.AllowInsecure")
	}

	mfaOpts := identityOptions(config.AuthConfig{
		MFA: config.MFAConfig{
			Issuer:              "Enterprise RAG",
			ChallengeTTLSeconds: 180,
		},
		LocalAdmin: config.LocalAdminConfig{
			Enabled:            true,
			MFARequired:        true,
			RateLimitPerMinute: 10,
			PasswordMinLength:  16,
		},
	})
	if mfaOpts.MFA.Issuer != "Enterprise RAG" || mfaOpts.MFA.ChallengeTTLSeconds != 180 {
		t.Fatalf("identityOptions MFA = %+v", mfaOpts.MFA)
	}
	if !mfaOpts.LocalAdmin.Enabled || !mfaOpts.LocalAdmin.MFARequired || mfaOpts.LocalAdmin.RateLimitPerMinute != 10 || mfaOpts.LocalAdmin.PasswordMinLength != 16 {
		t.Fatalf("identityOptions LocalAdmin = %+v", mfaOpts.LocalAdmin)
	}
}

func TestWarnDisabledShadowRLSTriggers(t *testing.T) {
	prevMode := tenantdb.CurrentRLSMode()
	t.Cleanup(func() {
		_ = tenantdb.ConfigureRLSMode(string(prevMode))
	})

	if err := tenantdb.ConfigureRLSMode("shadow"); err != nil {
		t.Fatalf("configure shadow mode: %v", err)
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	warnDisabledShadowRLSTriggersWithCounter(context.Background(), nil, log, func(context.Context, *gorm.DB) (int64, error) {
		return 76, nil
	})
	out := buf.String()
	for _, want := range []string{"rls_shadow_triggers_disabled", "disabled_triggers=76", "TENANT_RLS_MODE=enforce", "./scripts/m13_rls_mode.sh shadow"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected warning output to contain %q, got %q", want, out)
		}
	}

	buf.Reset()
	warnDisabledShadowRLSTriggersWithCounter(context.Background(), nil, log, func(context.Context, *gorm.DB) (int64, error) {
		return 0, nil
	})
	if buf.Len() != 0 {
		t.Fatalf("expected no warning when 0 triggers disabled, got %q", buf.String())
	}

	if err := tenantdb.ConfigureRLSMode("enforce"); err != nil {
		t.Fatalf("configure enforce mode: %v", err)
	}
	called := false
	warnDisabledShadowRLSTriggersWithCounter(context.Background(), nil, log, func(context.Context, *gorm.DB) (int64, error) {
		called = true
		return 76, nil
	})
	if called || buf.Len() != 0 {
		t.Fatalf("expected no counter call or warning in enforce mode (called=%v, out=%q)", called, buf.String())
	}
}

func TestDLPRuntimeAdapterOutputDLPActive(t *testing.T) {
	if active, err := (dlpRuntimeAdapter{}).OutputDLPActive(context.Background(), "tenant-1", "kb-1"); err != nil || active {
		t.Fatalf("nil service OutputDLPActive = (%v, %v), want (false, nil)", active, err)
	}

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.KnowledgeBase{}, &models.DLPPolicy{}, &models.AuditLog{},
	); err != nil {
		t.Fatalf("migrate dlp tables: %v", err)
	}
	now := time.Now().UTC()
	db.Create(&models.Tenant{ID: "tenant-1", Name: "T1", CreatedAt: now})
	db.Create(&models.User{ID: "admin-1", Email: "admin@t1.test", DisplayName: "Admin", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "tenant-1", UserID: "admin-1", Role: "admin", CreatedAt: now})
	for _, kbID := range []string{"kb-1", "kb-2", "kb-3", "kb-4"} {
		db.Create(&models.KnowledgeBase{ID: kbID, TenantID: "tenant-1", OwnerID: "admin-1", Name: kbID, CreatedAt: now, UpdatedAt: now})
	}

	dlpSvc := dlp.NewService(db, nil)
	adapter := newDLPRuntimeAdapter(db, dlpSvc)
	ctx := context.Background()
	admin := authz.Principal{TenantID: "tenant-1", SubjectID: "admin-1"}

	// No policies configured: delta streaming is safe.
	if active, err := adapter.OutputDLPActive(ctx, "tenant-1", "kb-1"); err != nil || active {
		t.Fatalf("no policy OutputDLPActive = (%v, %v), want (false, nil)", active, err)
	}

	// Enabling KB-specific output DLP via UpsertPolicy invalidates cache immediately (zero 30s staleness).
	if _, err := dlpSvc.UpsertPolicy(ctx, admin, dlp.UpsertInput{
		KnowledgeBaseID: "kb-1", Enabled: true, Mode: dlp.ModeMask, ApplyOnOutput: true,
	}); err != nil {
		t.Fatalf("upsert kb-1 dlp policy: %v", err)
	}
	if active, err := adapter.OutputDLPActive(ctx, "tenant-1", "kb-1"); err != nil || !active {
		t.Fatalf("enabled kb-1 policy OutputDLPActive = (%v, %v), want (true, nil)", active, err)
	}
	// kb-2 has no override and no tenant default -> inactive (does NOT bleed from kb-1!).
	if active, err := adapter.OutputDLPActive(ctx, "tenant-1", "kb-2"); err != nil || active {
		t.Fatalf("kb-2 OutputDLPActive = (%v, %v), want (false, nil)", active, err)
	}

	// Tenant default with ApplyOnOutput=false must still return false for kb-3.
	if _, err := dlpSvc.UpsertPolicy(ctx, admin, dlp.UpsertInput{
		Enabled: true, Mode: dlp.ModeMask, ApplyOnIngest: true, ApplyOnOutput: false,
	}); err != nil {
		t.Fatalf("upsert tenant dlp policy: %v", err)
	}
	if active, err := adapter.OutputDLPActive(ctx, "tenant-1", "kb-3"); err != nil || active {
		t.Fatalf("kb-3 with ApplyOnOutput=false = (%v, %v), want (false, nil)", active, err)
	}

	// Enabling ApplyOnOutput on tenant default immediately activates kb-3 while kb-4 override disables output.
	if _, err := dlpSvc.UpsertPolicy(ctx, admin, dlp.UpsertInput{
		Enabled: true, Mode: dlp.ModeMask, ApplyOnIngest: true, ApplyOnOutput: true,
	}); err != nil {
		t.Fatalf("enable tenant ApplyOnOutput: %v", err)
	}
	if _, err := dlpSvc.UpsertPolicy(ctx, admin, dlp.UpsertInput{
		KnowledgeBaseID: "kb-4", Enabled: true, Mode: dlp.ModeMask, ApplyOnOutput: false,
	}); err != nil {
		t.Fatalf("upsert kb-4 override: %v", err)
	}
	if active, err := adapter.OutputDLPActive(ctx, "tenant-1", "kb-3"); err != nil || !active {
		t.Fatalf("kb-3 after immediate tenant enable = (%v, %v), want (true, nil)", active, err)
	}
	if active, err := adapter.OutputDLPActive(ctx, "tenant-1", "kb-4"); err != nil || active {
		t.Fatalf("kb-4 override ApplyOnOutput=false = (%v, %v), want (false, nil)", active, err)
	}

	// DB errors fail closed (true, err).
	if err := db.Exec("DROP TABLE dlp_policies").Error; err != nil {
		t.Fatalf("drop dlp_policies: %v", err)
	}
	if active, err := adapter.OutputDLPActive(ctx, "tenant-1", "kb-uncached"); err == nil || !active {
		t.Fatalf("DB error OutputDLPActive = (%v, %v), want fail-closed (true, err)", active, err)
	}
}

func TestBuildAuditChainSignerAndKMSRotationOptions(t *testing.T) {
	// 1. Audit chain signer rotation: verify entry signed with old HMAC key and test AllowUnkeyedLegacy toggle.
	oldSigner := persistence.NewAuditChainSigner("old-hmac-key-2025", "hmac-v1")
	entryOld := models.AuditLog{
		TenantID: "t1", ChainSeq: 1, PrevHash: persistence.GenesisAuditHash,
		ActorID: "u1", Action: "login", ResourceType: "session", ResourceID: "s1", Allowed: true,
		CreatedAt: time.Now().UTC(),
	}
	entryOld.EntryHash, entryOld.HashAlg, entryOld.HashKID = oldSigner.Sign(entryOld)

	unkeyedSigner := persistence.NewAuditChainSigner("", "")
	entryLegacy := models.AuditLog{
		TenantID: "t1", ChainSeq: 1, PrevHash: persistence.GenesisAuditHash,
		ActorID: "u1", Action: "login", ResourceType: "session", ResourceID: "s0", Allowed: true,
		CreatedAt: time.Now().UTC(),
	}
	entryLegacy.EntryHash, entryLegacy.HashAlg, entryLegacy.HashKID = unkeyedSigner.Sign(entryLegacy)

	compCfg := config.ComplianceConfig{
		AuditHMACKey:                 "new-hmac-key-2026",
		AuditHMACKID:                 "hmac-v2",
		AuditHMACVerifyKeys:          "hmac-v1=old-hmac-key-2025",
		AuditChainAllowUnkeyedLegacy: false,
	}
	optsStrict, err := buildAuditChainSignerOptions(compCfg, cryptoagile.ProfileStandard, nil)
	if err != nil {
		t.Fatalf("buildAuditChainSignerOptions(strict): %v", err)
	}
	strictSigner := persistence.NewAuditChainSignerWithOptions(optsStrict)
	if ok, reason := strictSigner.VerifyEntry(entryOld); !ok {
		t.Fatalf("rotated signer failed to verify pre-rotation HMAC entry: %s", reason)
	}
	if ok, reason := strictSigner.VerifyEntry(entryLegacy); ok || reason != "alg_downgrade_rejected" {
		t.Fatalf("strict signer must reject unkeyed legacy row, got ok=%v reason=%q", ok, reason)
	}

	compCfg.AuditChainAllowUnkeyedLegacy = true
	optsLegacy, err := buildAuditChainSignerOptions(compCfg, cryptoagile.ProfileStandard, nil)
	if err != nil {
		t.Fatalf("buildAuditChainSignerOptions(legacy): %v", err)
	}
	legacySigner := persistence.NewAuditChainSignerWithOptions(optsLegacy)
	if ok, reason := legacySigner.VerifyEntry(entryLegacy); !ok {
		t.Fatalf("allow-legacy signer failed to verify legacy sha256 entry: %s", reason)
	}

	// 2. KMS rotation options: SM2 previous signers unwrap DEK wrapped by rotated-out key.
	_, prevPriv, _, err := cryptoagile.GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair prev: %v", err)
	}
	_, curPriv, _, err := cryptoagile.GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair cur: %v", err)
	}
	prevSigner, err := cryptoagile.NewSM2Signer(cryptoagile.SM2Config{KeyID: "sm2-v1", PrivateKey: prevPriv})
	if err != nil {
		t.Fatalf("prev sm2 signer: %v", err)
	}
	curSigner, err := cryptoagile.NewSM2Signer(cryptoagile.SM2Config{KeyID: "sm2-v2", PrivateKey: curPriv})
	if err != nil {
		t.Fatalf("cur sm2 signer: %v", err)
	}
	prevMgr, err := secrets.NewKeyManager(secrets.KMSOptions{Provider: secrets.KMSProviderSM2, SM2Signer: prevSigner})
	if err != nil {
		t.Fatalf("prev sm2 kms: %v", err)
	}
	dek := []byte("0123456789abcdef")
	aad := []byte("v3-sm4:sm2")
	wrapped, wrappedKID, err := prevMgr.WrapKey(context.Background(), dek, aad)
	if err != nil {
		t.Fatalf("WrapKey(prev): %v", err)
	}

	sm2KMSOpts, err := buildKMSOptions(config.ComplianceConfig{
		KMSProvider:           secrets.KMSProviderSM2,
		CryptoSM2PreviousKeys: "sm2-v1=" + prevPriv,
		KMSTimeoutSec:         5,
		KMSDEKCacheSec:        60,
	}, curSigner)
	if err != nil {
		t.Fatalf("buildKMSOptions(sm2): %v", err)
	}
	curMgr, err := secrets.NewKeyManager(sm2KMSOpts)
	if err != nil {
		t.Fatalf("NewKeyManager(sm2): %v", err)
	}
	unwrapped, err := curMgr.UnwrapKey(context.Background(), wrapped, wrappedKID, aad)
	if err != nil || string(unwrapped) != string(dek) {
		t.Fatalf("rotated SM2 KMS failed to unwrap previous-key DEK: got %q err=%v", string(unwrapped), err)
	}

	// Vault and HTTP KMS rotation options map VaultDerived, VaultAllowedKeys, and HTTPAllowedKeys.
	vaultOpts, err := buildKMSOptions(config.ComplianceConfig{
		KMSProvider:         secrets.KMSProviderVault,
		KMSVaultAddr:        "https://vault.example:8200",
		KMSVaultToken:       "tok",
		KMSVaultMount:       "transit",
		KMSVaultKey:         "kek-v2",
		KMSVaultDerived:     true,
		KMSVaultAllowedKeys: []string{"kek-v1"},
		KMSTimeoutSec:       5,
	}, nil)
	if err != nil {
		t.Fatalf("buildKMSOptions(vault): %v", err)
	}
	if !vaultOpts.VaultDerived || len(vaultOpts.VaultAllowedKeys) != 1 || vaultOpts.VaultAllowedKeys[0] != "kek-v1" {
		t.Fatalf("unexpected vault KMS options: %+v", vaultOpts)
	}
	if _, err := secrets.NewKeyManager(vaultOpts); err != nil {
		t.Fatalf("NewKeyManager(vault): %v", err)
	}

	httpOpts, err := buildKMSOptions(config.ComplianceConfig{
		KMSProvider:        secrets.KMSProviderHTTP,
		KMSHTTPEndpoint:    "https://kms.example:8443",
		KMSKeyID:           "http-v2",
		KMSHTTPAllowedKeys: []string{"http-v1"},
		KMSTimeoutSec:      5,
	}, nil)
	if err != nil {
		t.Fatalf("buildKMSOptions(http): %v", err)
	}
	if len(httpOpts.HTTPAllowedKeys) != 1 || httpOpts.HTTPAllowedKeys[0] != "http-v1" {
		t.Fatalf("unexpected http KMS options: %+v", httpOpts)
	}
	if _, err := secrets.NewKeyManager(httpOpts); err != nil {
		t.Fatalf("NewKeyManager(http): %v", err)
	}
}

func TestMergeIndexReportsPreservesLegacyChunksHistogramWhenVariantEmpty(t *testing.T) {
	chunks := vectorindex.CheckReport{
		Indexes:            []vectorindex.IndexStatus{{Name: "idx_chunks_emb", Dimension: 1024, Valid: true}},
		DimensionHistogram: []vectorindex.DimensionCount{{Dimension: 1024, Count: 42}},
	}
	emptyVariant := vectorindex.EmbeddingIndexReport{
		Indexes:            []vectorindex.IndexStatus{{Name: "idx_chunk_embeddings_1024", Dimension: 1024, Valid: true}},
		DimensionHistogram: nil,
	}
	merged := mergeIndexReports(chunks, emptyVariant, nil)
	if len(merged.Indexes) != 2 {
		t.Fatalf("merged indexes = %d, want 2", len(merged.Indexes))
	}
	if len(merged.DimensionHistogram) != 1 || merged.DimensionHistogram[0].Dimension != 1024 || merged.DimensionHistogram[0].Count != 42 {
		t.Fatalf("empty variant histogram wiped legacy chunks histogram: %+v", merged.DimensionHistogram)
	}

	populatedVariant := vectorindex.EmbeddingIndexReport{
		Indexes:            []vectorindex.IndexStatus{{Name: "idx_chunk_embeddings_1536", Dimension: 1536, Valid: true}},
		DimensionHistogram: []vectorindex.DimensionCount{{Dimension: 1536, Count: 99}},
	}
	mergedPopulated := mergeIndexReports(chunks, populatedVariant, nil)
	if len(mergedPopulated.DimensionHistogram) != 1 || mergedPopulated.DimensionHistogram[0].Dimension != 1536 || mergedPopulated.DimensionHistogram[0].Count != 99 {
		t.Fatalf("populated variant histogram should replace legacy histogram, got %+v", mergedPopulated.DimensionHistogram)
	}
}

func TestMaintenancePoolOptionsCapsWorkerAndAPI(t *testing.T) {
	base := persistence.PoolOptions{MaxOpenConns: 20, MaxIdleConns: 10, ConnMaxLifetime: 30 * time.Minute}
	workerPool := maintenancePoolOptions(base, RoleWorker)
	if workerPool.MaxOpenConns != 6 || workerPool.MaxIdleConns != 2 || workerPool.ConnMaxLifetime != base.ConnMaxLifetime {
		t.Fatalf("unexpected worker maintenance pool: %+v", workerPool)
	}
	apiPool := maintenancePoolOptions(base, RoleAPI)
	if apiPool.MaxOpenConns != 10 || apiPool.MaxIdleConns != 4 || apiPool.ConnMaxLifetime != base.ConnMaxLifetime {
		t.Fatalf("unexpected api maintenance pool: %+v", apiPool)
	}
	small := persistence.PoolOptions{MaxOpenConns: 3, MaxIdleConns: 3}
	cappedSmall := maintenancePoolOptions(small, RoleWorker)
	if cappedSmall.MaxOpenConns != 3 || cappedSmall.MaxIdleConns != 2 {
		t.Fatalf("unexpected small maintenance pool: %+v", cappedSmall)
	}
}

func TestCompositionRootWirings(t *testing.T) {
	// 1. P1-6c: legalHoldDownloadSigningKeys fails closed in production unless keys were explicitly configured.
	t.Run("legalHoldDownloadSigningKeys fails closed in production without explicit keys", func(t *testing.T) {
		prodImplicit := config.Config{
			AppEnv: "production",
			Auth: config.AuthConfig{
				SigningKeys:         []string{"dev:dev-default-secret"},
				ActiveKeyID:         "dev",
				SigningKeysExplicit: false,
			},
		}
		active, all := legalHoldDownloadSigningKeys(prodImplicit)
		if active != "" || len(all) != 0 {
			t.Fatalf("production implicit signing keys = (%q, %v), want empty", active, all)
		}
		if _, err := legalhold.NewServiceChecked(nil, nil, nil, nil, legalhold.Options{
			DownloadSigningKey:                active,
			DownloadVerifyKeys:                all,
			RequireExplicitDownloadSigningKey: true,
		}); err == nil {
			t.Fatal("legalhold.NewServiceChecked must fail closed in production without explicit signing keys")
		}

		prodExplicit := prodImplicit
		prodExplicit.Auth.SigningKeys = []string{"prod1:prod-explicit-secret-0123456789abcdef"}
		prodExplicit.Auth.ActiveKeyID = "prod1"
		prodExplicit.Auth.SigningKeysExplicit = true
		active, all = legalHoldDownloadSigningKeys(prodExplicit)
		if active != "prod-explicit-secret-0123456789abcdef" || len(all) != 1 || all[0] != active {
			t.Fatalf("production explicit signing keys = (%q, %v), want explicit key", active, all)
		}

		devImplicit := prodImplicit
		devImplicit.AppEnv = "development"
		active, all = legalHoldDownloadSigningKeys(devImplicit)
		if active != "dev-default-secret" || len(all) != 1 {
			t.Fatalf("development signing keys = (%q, %v), want dev secret", active, all)
		}
	})

	// 2. End-to-end buildApplication & openProjectionService wiring verification.
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sqlite handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.AuthorizationRevision{}, &models.AuditLog{},
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{}, &models.Folder{}, &models.FolderACLEntry{},
		&models.Document{}, &models.DocumentVersion{}, &models.Chunk{}, &models.UploadSession{},
		&models.Conversation{}, &models.Message{}, &models.MessageCitation{}, &models.StreamEvent{}, &models.AnswerJob{},
		&models.LegalHold{}, &models.RetentionPolicy{}, &models.EDiscoveryExport{},
		&models.DLPPolicy{}, &models.ModelProvider{}, &models.ModelCatalogEntry{}, &models.ModelBudgetPolicy{}, &models.ModelUsageEvent{},
		&models.WikiPage{}, &models.WikiPageVersion{}, &models.WikiPageSource{}, &models.KnowledgeIndexRecord{},
		&models.GraphSnapshot{}, &models.GraphEntity{}, &models.GraphRelation{}, &models.GraphRelationSource{},
		&models.ProjectionRun{}, &models.ProjectionUnit{}, &models.ProjectionStageRun{}, &models.KnowledgeProjectionState{},
		&models.ProjectionChange{}, &models.WikiGeneration{}, &models.WikiGenerationPage{}, &models.ProjectionGenerationCache{},
		&models.RetrievalEvalRun{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	maintDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open maint sqlite: %v", err)
	}

	var osDeleteCalls atomic.Int32
	osServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "_delete_by_query") {
			osDeleteCalls.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"acknowledged":true,"deleted":1}`))
	}))
	defer osServer.Close()

	searchDeps, err := buildKeywordSearchers(config.SearchConfig{
		Backend:               "opensearch",
		OpenSearchEndpoints:   []string{osServer.URL},
		OpenSearchIndexPrefix: "test-chunks",
		OpenSearchTimeoutSec:  2,
	}, db, nil)
	if err != nil {
		t.Fatalf("buildKeywordSearchers(opensearch): %v", err)
	}
	mw, ok := searchDeps.index.(*evidenceindex.MultiWriter)
	if !ok {
		t.Fatalf("searchDeps.index = %T, want *evidenceindex.MultiWriter", searchDeps.index)
	}
	mw.SetMaintenanceDB(maintDB)
	if got := reflect.ValueOf(mw).Elem().FieldByName("maintenanceDB").Pointer(); got != reflect.ValueOf(maintDB).Pointer() {
		t.Fatal("MultiWriter.SetMaintenanceDB did not retain maintenance handle")
	}

	authzSvc, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz.NewService: %v", err)
	}
	promptReg, err := prompts.Load("../../config/prompt_templates")
	if err != nil {
		t.Fatalf("prompts.Load: %v", err)
	}
	embedder := ingestion.NewLocalEmbedder(64)
	chatter := llm.NewLocalChatter()
	catalog, err := modelregistry.New(db, modelregistry.Options{})
	if err != nil {
		t.Fatalf("modelregistry.New: %v", err)
	}
	cfg := config.Config{
		AppEnv: "production",
		Auth: config.AuthConfig{
			SigningKeys:         []string{"prod1:prod-explicit-secret-0123456789abcdef"},
			ActiveKeyID:         "prod1",
			SigningKeysExplicit: true,
		},
		Chat: config.ChatConfig{
			QueryRewriteEnabled:    true,
			QueryRewriteTimeoutSec: 5,
			TimeoutSec:             10,
			ToolMaxRounds:          2,
			ToolMaxCalls:           4,
			ToolTimeoutSec:         5,
		},
		Retrieval: config.RetrievalConfig{
			TopK: 5, EmbeddingTopK: 5, KeywordTopK: 5,
			ContextTokenLimit: 2000, RRFK: 60, ExpansionScoreFactor: 0.5,
		},
		Chunk: config.ChunkConfig{Strategy: "token_aware", Size: 500, Overlap: 50, MinSize: 50},
		Limits: config.LimitsConfig{
			EDiscoveryDownloadTTLSeconds: 300,
			EDiscoveryExportTTLHours:     24,
			DocumentRetentionDays:        30,
		},
	}
	infra := &infraDeps{
		authorization:            authzSvc,
		embedder:                 embedder,
		chatter:                  chatter,
		routedChatter:            chatter,
		prompts:                  promptReg,
		modelCatalog:             catalog,
		indexWriter:              searchDeps.index,
		keywordSearcher:          searchDeps.keyword,
		knowledgeKeywordSearcher: searchDeps.knowledge,
		knowledgeIndexWriter:     searchDeps.knowledgeWriter,
		openSearch:               searchDeps.openSearch,
		dlpService:               dlp.NewService(db, observability.New()),
	}

	// Verify production fail-closed inside buildApplication when SigningKeysExplicit == false.
	badCfg := cfg
	badCfg.Auth.SigningKeysExplicit = false
	if _, err := buildApplication(badCfg, observability.New(), db, maintDB, infra, &closerStack{}); err == nil {
		t.Fatal("buildApplication must fail closed in production when Auth.SigningKeysExplicit is false")
	}

	// Verify full buildApplication succeeds when explicit keys are provided.
	appInstance, err := buildApplication(cfg, observability.New(), db, maintDB, infra, &closerStack{})
	if err != nil {
		t.Fatalf("buildApplication: %v", err)
	}

	// Verify ConfigPreview quality gate is wired to the shared qualityService.
	previewQuality := reflect.ValueOf(appInstance.ConfigPreview).Elem().FieldByName("quality")
	if previewQuality.IsNil() || previewQuality.Elem().Pointer() != reflect.ValueOf(appInstance.Quality).Pointer() {
		t.Fatal("ConfigPreview.quality must be wired to shared Quality service")
	}

	// Verify newConfigHealthService forwards LocalAdminMFARequired.
	mfaCfg := cfg
	mfaCfg.Auth.LocalAdmin.Enabled = true
	mfaCfg.Auth.LocalAdmin.MFARequired = true
	healthSvc := newConfigHealthService(mfaCfg, db, infra)
	healthOpts := reflect.ValueOf(healthSvc).Elem().FieldByName("options")
	if !healthOpts.FieldByName("LocalAdminLoginEnabled").Bool() || !healthOpts.FieldByName("LocalAdminMFARequired").Bool() {
		t.Fatal("newConfigHealthService must forward LocalAdminLoginEnabled and LocalAdminMFARequired")
	}

	// Verify P1-15b: queryRewriter, wikiGenerator, and relationExtractor all have governance wired to infra.modelCatalog.
	rewriterField := reflect.ValueOf(appInstance.Retrieval).Elem().FieldByName("rewriter")
	if rewriterField.IsNil() {
		t.Fatal("Retrieval.rewriter must be wired when QueryRewriteEnabled is true")
	}
	rwGov := rewriterField.Elem().Elem().FieldByName("governance")
	if rwGov.IsNil() || rwGov.Elem().Pointer() != reflect.ValueOf(catalog).Pointer() {
		t.Fatalf("queryRewriter.governance not wired to modelCatalog")
	}

	projVal := reflect.ValueOf(appInstance.Projection).Elem()
	wikiGov := projVal.FieldByName("generator").Elem().FieldByName("governance")
	if wikiGov.IsNil() || wikiGov.Elem().Pointer() != reflect.ValueOf(catalog).Pointer() {
		t.Fatalf("wikiGenerator.governance not wired to modelCatalog")
	}
	relGov := projVal.FieldByName("relation").Elem().FieldByName("governance")
	if relGov.IsNil() || relGov.Elem().Pointer() != reflect.ValueOf(catalog).Pointer() {
		t.Fatalf("relationExtractor.governance not wired to modelCatalog")
	}

	// Verify P1-12a: knowledgeBaseService.SetSearchIndexCleaner(infra.openSearch) cleans OpenSearch on KB Delete.
	now := time.Now().UTC()
	principal := authz.Principal{TenantID: "tenant-a", SubjectID: "owner-a", CredentialType: "dev"}
	_ = db.Create(&models.Membership{TenantID: "tenant-a", UserID: "owner-a", Role: "owner", CreatedAt: now, UpdatedAt: now}).Error
	kbDel, err := appInstance.KnowledgeBase.Create(context.Background(), principal, knowledgebase.CreateInput{Name: "KB Delete OS"})
	if err != nil {
		t.Fatalf("create KB: %v", err)
	}
	if err := appInstance.KnowledgeBase.Delete(context.Background(), principal, kbDel.ID); err != nil {
		t.Fatalf("delete KB: %v", err)
	}
	if osDeleteCalls.Load() == 0 {
		t.Fatal("KnowledgeBase.Delete did not invoke wired OpenSearch SearchIndexCleaner")
	}

	// Verify P1-2b: conversationService.SetLegalHoldGuard blocks deleting conversations citing held documents.
	kbHold, err := appInstance.KnowledgeBase.Create(context.Background(), principal, knowledgebase.CreateInput{Name: "KB Hold"})
	if err != nil {
		t.Fatalf("create KB Hold: %v", err)
	}
	_ = db.Create(&models.Document{
		ID: "doc-held-app", TenantID: "tenant-a", KnowledgeBaseID: kbHold.ID, OwnerID: "owner-a",
		Filename: "held.md", LatestVersionID: "ver-held-app", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now,
	}).Error
	_ = db.Create(&models.LegalHold{
		ID: "lh-app-1", TenantID: "tenant-a", ScopeType: legalhold.ScopeDocument, ScopeID: "doc-held-app",
		CaseNumber: "CASE-APP-1", Reason: "litigation", CreatedBy: "owner-a", StartsAt: now.Add(-time.Minute),
		Status: "ACTIVE", CreatedAt: now, UpdatedAt: now,
	}).Error
	conv, err := appInstance.Conversation.CreateConversation(context.Background(), principal, conversation.CreateConversationInput{
		KnowledgeBaseID: kbHold.ID, Title: "held-conv",
	})
	if err != nil {
		t.Fatalf("create held conv: %v", err)
	}
	verID, chunkID := "ver-held-app", "chunk-held-app"
	_ = db.Create(&models.Message{
		ID: "msg-held-app", TenantID: "tenant-a", KnowledgeBaseID: kbHold.ID, ConversationID: conv.ID,
		UserID: "owner-a", RequestID: "req-held-app", Role: conversation.MessageRoleAssistant,
		Content: "cited [1]", Status: conversation.MessageStatusCompleted, CreatedAt: now, UpdatedAt: now,
	}).Error
	_ = db.Create(&models.MessageCitation{
		ID: "cit-held-app", MessageID: "msg-held-app", TenantID: "tenant-a", KnowledgeBaseID: kbHold.ID,
		DocumentID: "doc-held-app", DocumentVersionID: &verID, ChunkID: &chunkID,
		CitationIndex: 1, Rank: 1, CreatedAt: now,
	}).Error

	if err := appInstance.Conversation.DeleteConversation(context.Background(), principal, conv.ID); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("DeleteConversation with active legal hold = %v, want ErrLegalHoldActive", err)
	}

	// Verify Low #9: nil receiver guards on SetGovernance and untyped-nil interfaces
	// when infra.modelCatalog is nil.
	var nilWikiGen *wiki.Generator
	var nilRelExt *relation.Extractor
	nilWikiGen.SetGovernance(catalog)
	nilRelExt.SetGovernance(catalog)

	infraNilCatalog := *infra
	infraNilCatalog.modelCatalog = nil
	appNilCatalog, err := buildApplication(cfg, observability.New(), db, maintDB, &infraNilCatalog, &closerStack{})
	if err != nil {
		t.Fatalf("buildApplication(nil modelCatalog): %v", err)
	}
	if modelsField := reflect.ValueOf(appNilCatalog.Conversation).Elem().FieldByName("models"); !modelsField.IsNil() {
		t.Fatal("Conversation.models must remain untyped nil when modelCatalog is nil")
	}
	if rerankModelsField := reflect.ValueOf(appNilCatalog.Retrieval).Elem().FieldByName("rerankModels"); !rerankModelsField.IsNil() {
		t.Fatal("Retrieval.rerankModels must remain untyped nil when modelCatalog is nil")
	}
}
