package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/compliance"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/contracts/vectorindex"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/dlp"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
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
