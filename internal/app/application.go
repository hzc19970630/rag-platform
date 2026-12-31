package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/accessreview"
	"github.com/hzc19970630/rag-platform/internal/agenttools"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/compliance"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/confighealth"
	"github.com/hzc19970630/rag-platform/internal/configpreview"
	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/contracts/projectioncache"
	"github.com/hzc19970630/rag-platform/internal/contracts/vectorindex"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/datasource"
	"github.com/hzc19970630/rag-platform/internal/dlp"
	"github.com/hzc19970630/rag-platform/internal/embeddingmigration"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/knowledgebase"
	"github.com/hzc19970630/rag-platform/internal/knowledgeprojection"
	"github.com/hzc19970630/rag-platform/internal/legalhold"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/ops"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/docreader"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/evidenceindex"
	"github.com/hzc19970630/rag-platform/internal/platform/evidencestore"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	pgprojectioncache "github.com/hzc19970630/rag-platform/internal/platform/projectioncache"
	"github.com/hzc19970630/rag-platform/internal/platform/queue"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	pgrelationstore "github.com/hzc19970630/rag-platform/internal/platform/relationstore"
	"github.com/hzc19970630/rag-platform/internal/platform/search"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
	"github.com/hzc19970630/rag-platform/internal/platform/storage"
	"github.com/hzc19970630/rag-platform/internal/platform/tablehouse"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantquota"
	"github.com/hzc19970630/rag-platform/internal/platform/vector"
	"github.com/hzc19970630/rag-platform/internal/presets"
	"github.com/hzc19970630/rag-platform/internal/prompts"
	"github.com/hzc19970630/rag-platform/internal/provenance"
	"github.com/hzc19970630/rag-platform/internal/quality"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"github.com/hzc19970630/rag-platform/internal/tenant"
	"github.com/hzc19970630/rag-platform/internal/tenantconfig"
	"github.com/hzc19970630/rag-platform/internal/toolruntime"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

type Application struct {
	DB *gorm.DB
	// MaintenanceDB bypasses row-level security strictly for pre-tenant auth
	// (login / API-key resolution) and cross-tenant worker maintenance sweeps
	// (outbox fanout, retention, reconcile). Tenant-scoped requests and worker
	// tasks execute on DB (the NOBYPASSRLS runtime role in enforce mode).
	// It is the same handle as DB unless the process runs with RLS enforced.
	MaintenanceDB *gorm.DB
	Identity      *identity.Service
	Authorization *authz.Service
	AccessReview  *accessreview.Service
	LegalHold     *legalhold.Service
	Compliance    *compliance.Service
	DLP           *dlp.Service
	Provenance    *provenance.Service
	KnowledgeBase *knowledgebase.Service
	Ingestion     *ingestion.Service
	Index         ingestion.EvidenceIndexWriter
	// Tablehouse is nil when TABLEHOUSE_URL is unset; table queries then
	// return not_ready and parsing keeps its block-only behavior.
	Tablehouse   *tablehouse.Client
	DataSources  *datasource.Service
	Projection   *knowledgeprojection.Service
	Secrets      *secrets.Cipher
	Tasks        *ingestion.TaskInspector
	Retrieval    *retrieval.Service
	Conversation *conversation.Service
	Models       *modelregistry.Registry
	// Tools owns the shared tool registry and the KB-level enablement policy.
	Tools *toolruntime.Runtime
	// Embedding resolves the exact vector space and adapter for a knowledge
	// base. Ingestion, retrieval and projection share this resolver.
	Embedding embedding.Resolver
	// Embeddings owns the managed vector-space migration state machine.
	Embeddings     *embeddingmigration.Service
	Quality        *quality.Service
	Presets        *presets.Resolver
	Prompts        *prompts.Registry
	Ops            *ops.Service
	Tenant         *tenant.Service
	TenantConfig   *tenantconfig.Service
	ConfigHealth   *confighealth.Service
	ConfigPreview  *configpreview.Service
	Objects        *storage.S3Store
	GuardedObjects ingestion.ObjectStore
	Queue          *queue.Publisher
	Docreader      DocumentReader
	Limiter        ratelimit.Limiter
	// Chatter is the deployment chat adapter with tenant-provider routing. The
	// worker uses it for vision OCR of rendered pages.
	Chatter model.Chatter
	closers *closerStack
}

type closerStack struct {
	closers []func() error
}

func (s *closerStack) add(fn func() error) {
	if fn != nil {
		s.closers = append(s.closers, fn)
	}
}

func (s *closerStack) closeAll() error {
	var firstErr error
	for i := len(s.closers) - 1; i >= 0; i-- {
		if err := s.closers[i](); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.closers = nil
	return firstErr
}

// startupTimeout bounds blocking dependency checks during process boot so a
// hung PostgreSQL, MinIO or Redis fails fast instead of hanging pods forever.
const startupTimeout = 30 * time.Second

// Role selects the process wiring. Both the API and the worker run
// tenant-scoped work on the non-bypass runtime role (rag_app) under RLS enforce
// mode and keep a bounded maintenance handle (rag_maintenance) strictly for
// pre-tenant auth and cross-tenant maintenance sweeps.
type Role string

const (
	RoleAPI    Role = "api"
	RoleWorker Role = "worker"
)

// Readiness reports the live state of the database and the object store for
// /readyz. TCP reachability alone is not enough: a stopped PostgreSQL still
// accepts connections until it fails the handshake, and a missing bucket makes
// every upload fail while MinIO itself is healthy.
func checkDatabaseReady(ctx context.Context, db *gorm.DB) string {
	if db == nil {
		return "unreachable"
	}
	if db.Dialector != nil && db.Dialector.Name() == "postgres" {
		var inRecovery bool
		if err := db.WithContext(ctx).Raw("SELECT pg_is_in_recovery()").Scan(&inRecovery).Error; err == nil {
			if inRecovery {
				return "read_only"
			}
			return "ok"
		}
		return "unreachable"
	}
	if sqlDB, err := db.DB(); err == nil {
		if err := sqlDB.PingContext(ctx); err == nil {
			return "ok"
		}
	}
	return "unreachable"
}

func (a *Application) Readiness(ctx context.Context) (string, string) {
	database := checkDatabaseReady(ctx, a.DB)
	if database == "ok" && a.MaintenanceDB != nil && a.MaintenanceDB != a.DB {
		if maintStatus := checkDatabaseReady(ctx, a.MaintenanceDB); maintStatus != "ok" {
			database = maintStatus
		}
	}
	objects := "unreachable"
	if a.Objects != nil {
		if err := a.Objects.Ready(ctx); err == nil {
			objects = "ok"
		}
	}
	return database, objects
}

// RedisReady verifies live connectivity to the active Redis/Valkey primary via
// the rate-limiter or authorization invalidation client.
func (a *Application) RedisReady(ctx context.Context) string {
	if a == nil {
		return ""
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pingCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	status := ""
	if pinger, ok := a.Limiter.(interface{ Ping(context.Context) error }); ok && a.Limiter != nil {
		if err := pinger.Ping(pingCtx); err != nil {
			return "unreachable"
		}
		status = "ok"
	}
	if a.Authorization != nil {
		if authStatus := a.Authorization.RedisReady(pingCtx); authStatus != "" {
			if authStatus != "ok" {
				return authStatus
			}
			status = "ok"
		}
	}
	return status
}

type infraDeps struct {
	authorization            *authz.Service
	embedder                 ingestion.Embedder
	chatter                  model.Chatter
	reranker                 retrieval.Reranker
	routedChatter            model.Chatter
	routedReranker           retrieval.Reranker
	presetResolver           *presets.Resolver
	identity                 *identity.Service
	objects                  *storage.S3Store
	publisher                *queue.Publisher
	reader                   DocumentReader
	tables                   *tablehouse.Client
	credentialCipher         *secrets.Cipher
	prompts                  *prompts.Registry
	modelCatalog             *modelregistry.Registry
	embeddingResolver        *embeddingRouter
	indexWriter              evidenceIndexStore
	keywordSearcher          retrieval.KeywordSearcher
	knowledgeKeywordSearcher knowledgeprojection.KnowledgeKeywordSearcher
	knowledgeIndexWriter     knowledgeprojection.KnowledgeIndexWriter
	openSearch               *search.OpenSearchSearcher
	indexManager             *vector.Manager
	quotaResolver            *tenantquota.Resolver
	limiter                  ratelimit.Limiter
	dlpService               *dlp.Service
	complianceService        *compliance.Service
	pubsubClient             redis.UniversalClient
	pubsubCtx                context.Context
	egressGuard              *egress.Guard
	cryptoProfile            cryptoagile.Profile
	sm2Signer                *cryptoagile.SM2Signer
}

// Open builds the process-wide object graph. The metrics recorder is supplied
// by the command so the API, worker and the dedicated /metrics listener share
// one registry instead of reaching for a package-level default.
func Open(cfg config.Config, recorder metrics.Recorder, role Role) (*Application, error) {
	if recorder == nil {
		recorder = metrics.Nop{}
	}
	if err := tenantdb.ConfigureRLSMode(cfg.TenantRLSMode); err != nil {
		return nil, err
	}
	cryptoProfile, err := cryptoagile.NormalizeProfile(cfg.Compliance.CryptoProfile)
	if err != nil {
		return nil, err
	}
	if cryptoProfile.IsSM() {
		if err := cryptoagile.SelfTest(); err != nil {
			return nil, fmt.Errorf("gm cryptographic self-test: %w", err)
		}
	}
	cryptoagile.SetDefaultProfile(cryptoProfile)
	sm2Signer, err := cryptoagile.NewSM2Signer(cryptoagile.SM2Config{
		KeyID:      cfg.Compliance.CryptoSM2KeyID,
		PrivateKey: cfg.Compliance.CryptoSM2PrivateKey,
		PublicKey:  cfg.Compliance.CryptoSM2PublicKey,
		VerifyKeys: cfg.Compliance.CryptoSM2VerifyKeys,
	})
	if err != nil {
		return nil, fmt.Errorf("initialize sm2 signer: %w", err)
	}
	auditSignerOpts, err := buildAuditChainSignerOptions(cfg.Compliance, cryptoProfile, sm2Signer)
	if err != nil {
		return nil, err
	}
	persistence.ConfigureAuditChainSignerWithOptions(auditSignerOpts)
	stack := &closerStack{}
	armed := true
	defer func() {
		if armed {
			_ = stack.closeAll()
		}
	}()

	startupCtx, cancelStartup := context.WithTimeout(context.Background(), startupTimeout)
	defer cancelStartup()

	database, maintenance, err := openDatabases(startupCtx, cfg, role, stack)
	if err != nil {
		return nil, err
	}
	infra, err := openInfraDeps(startupCtx, cfg, recorder, role, database, maintenance, cryptoProfile, sm2Signer, stack)
	if err != nil {
		return nil, err
	}
	application, err := buildApplication(cfg, recorder, database, maintenance, infra, stack)
	if err != nil {
		return nil, err
	}
	armed = false
	return application, nil
}

func maintenancePoolOptions(pool persistence.PoolOptions, role Role) persistence.PoolOptions {
	capOpen := 10
	capIdle := 4
	if role == RoleWorker {
		capOpen = 6
		capIdle = 2
	}
	maxOpen := pool.MaxOpenConns
	if maxOpen <= 0 || maxOpen > capOpen {
		maxOpen = capOpen
	}
	maxIdle := pool.MaxIdleConns
	if maxIdle <= 0 || maxIdle > capIdle {
		maxIdle = capIdle
	}
	if maxIdle > maxOpen {
		maxIdle = maxOpen
	}
	return persistence.PoolOptions{
		MaxOpenConns:    maxOpen,
		MaxIdleConns:    maxIdle,
		ConnMaxLifetime: pool.ConnMaxLifetime,
	}
}

func openDatabases(startupCtx context.Context, cfg config.Config, role Role, stack *closerStack) (*gorm.DB, *gorm.DB, error) {
	pool := persistence.PoolOptions{
		MaxOpenConns:    cfg.DatabaseMaxOpenConns,
		MaxIdleConns:    cfg.DatabaseMaxIdleConns,
		ConnMaxLifetime: time.Duration(cfg.DatabaseConnMaxLifetimeSeconds) * time.Second,
	}
	enforced := tenantdb.CurrentRLSMode() == tenantdb.RLSModeEnforce
	database, err := persistence.Open(cfg.DatabaseURL, pool)
	if err != nil {
		return nil, nil, err
	}
	stack.add(func() error { return closeDatabaseErr(database) })

	maintenance := database
	if enforced {
		if err := tenantdb.VerifyRuntimeRole(startupCtx, database); err != nil {
			return nil, nil, err
		}
		maintenance, err = persistence.Open(cfg.MaintenanceDatabaseURL, maintenancePoolOptions(pool, role))
		if err != nil {
			return nil, nil, err
		}
		stack.add(func() error { return closeDatabaseErr(maintenance) })
		if err := tenantdb.VerifyMaintenanceRole(startupCtx, maintenance); err != nil {
			return nil, nil, err
		}
		// Enforce tenant RLS per database operation (via short operation
		// transactions or explicit InTx blocks) in both API and worker so
		// neither process pins pooled connections and tenant isolation holds
		// end-to-end across async tasks.
		tenantdb.InstallRequestTxCallbacks(database)
	} else {
		warnDisabledShadowRLSTriggers(startupCtx, database, slog.Default())
	}
	return database, maintenance, nil
}

func countDisabledShadowRLSTriggers(ctx context.Context, db *gorm.DB) (int64, error) {
	if db == nil || db.Dialector == nil || db.Dialector.Name() != "postgres" {
		return 0, nil
	}
	var disabled int64
	if err := db.WithContext(ctx).Raw(`
SELECT COUNT(*)
FROM pg_trigger t
JOIN pg_class c ON c.oid = t.tgrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'public'
  AND t.tgname = 'rls_shadow_write'
  AND NOT t.tgisinternal
  AND t.tgenabled = 'D'`).Scan(&disabled).Error; err != nil {
		return 0, err
	}
	return disabled, nil
}

func warnDisabledShadowRLSTriggers(ctx context.Context, db *gorm.DB, logger *slog.Logger) {
	warnDisabledShadowRLSTriggersWithCounter(ctx, db, logger, countDisabledShadowRLSTriggers)
}

func warnDisabledShadowRLSTriggersWithCounter(ctx context.Context, db *gorm.DB, logger *slog.Logger, counter func(context.Context, *gorm.DB) (int64, error)) {
	if tenantdb.CurrentRLSMode() != tenantdb.RLSModeShadow || counter == nil {
		return
	}
	disabled, err := counter(ctx, db)
	if err != nil || disabled <= 0 {
		return
	}
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn("rls_shadow_triggers_disabled",
		"disabled_triggers", disabled,
		"tenant_rls_mode", "shadow",
		"detail", "migration 0065 disabled rls_shadow_write shadow triggers by default; shadow mode will not audit cross-tenant writes",
		"remediation", "switch to TENANT_RLS_MODE=enforce or explicitly run ./scripts/m13_rls_mode.sh shadow",
	)
}

func openInfraDeps(startupCtx context.Context, cfg config.Config, recorder metrics.Recorder, role Role, database, maintenance *gorm.DB, cryptoProfile cryptoagile.Profile, sm2Signer *cryptoagile.SM2Signer, stack *closerStack) (*infraDeps, error) {
	authorization, err := authz.NewService(authz.NewPostgresStoresWithMaintenance(database, maintenance))
	if err != nil {
		return nil, fmt.Errorf("initialize authorization: %w", err)
	}
	stack.add(authorization.Close)
	if err := authorization.StartInvalidationWithOptions(startupCtx, authzRedisOptions(cfg)); err != nil {
		return nil, err
	}
	kmsOpts, err := buildKMSOptions(cfg.Compliance, sm2Signer)
	if err != nil {
		return nil, err
	}
	kmsOpts.RequireTLS = cfg.AppEnv == "production"
	kmsManager, err := secrets.NewKeyManager(kmsOpts)
	if err != nil {
		return nil, fmt.Errorf("initialize kms key manager: %w", err)
	}
	credentialCipher, err := secrets.NewKeyringWithOptions(secrets.KeyringOptions{
		EntriesCSV:  cfg.Connector.EncryptionKeys,
		LegacyKey:   cfg.Connector.EncryptionKey,
		ActiveKeyID: cfg.Connector.ActiveKeyID,
		KMS:         kmsManager,
		DEKCacheTTL: time.Duration(cfg.Compliance.KMSDEKCacheSec) * time.Second,
		Profile:     cryptoProfile,
	})
	if err != nil {
		return nil, fmt.Errorf("initialize connector credentials: %w", err)
	}
	baseEgress, err := egress.NewPolicy(egress.Config{
		Mode:           cfg.Compliance.ModelEgressMode,
		Allowlist:      cfg.Compliance.ModelEgressAllowlist,
		DenyPrivateIPs: cfg.Compliance.ModelEgressDenyPrivateIPs,
		RequireHTTPS:   cfg.Compliance.ModelEgressRequireHTTPS,
	})
	if err != nil {
		return nil, fmt.Errorf("initialize model egress policy: %w", err)
	}
	dlpService := dlp.NewService(database, recorder)
	var s3Cipher *secrets.Cipher
	if cryptoProfile.IsSM() || cfg.Compliance.S3SSEMode == storage.SSEModeSM4 {
		s3Cipher = credentialCipher
	}
	objects, err := storage.NewS3WithSSE(cfg.S3Endpoint, cfg.S3PublicEndpoint, cfg.S3AccessKey, cfg.S3SecretKey, cfg.S3Region, cfg.S3Bucket, cfg.S3UseTLS, cfg.S3ForcePathStyle, cfg.MaxFileBytes, storage.SSEOptions{
		Mode:                cfg.Compliance.S3SSEMode,
		KMSKeyID:            cfg.Compliance.S3SSEKMSKeyID,
		Cipher:              s3Cipher,
		UseWorkloadIdentity: cfg.S3UseWorkloadIdentity,
	})
	if err != nil {
		return nil, err
	}
	sm2SignEnabled := cryptoProfile.IsSM() && sm2Signer != nil && sm2Signer.CanSign()
	sm2KeyID := ""
	sm2Fingerprint := ""
	if sm2Signer != nil {
		sm2KeyID = sm2Signer.KeyID()
		sm2Fingerprint = sm2Signer.PublicKeyFingerprint()
	}
	complianceService := compliance.NewService(compliance.Options{
		DB:                      database,
		Cipher:                  credentialCipher,
		Authorization:           authorization,
		DLP:                     dlpService,
		BaseEgress:              baseEgress,
		CryptoProfile:           string(cryptoProfile),
		S3SSEMode:               objects.SSEMode(),
		S3SSEKMSKeyID:           cfg.Compliance.S3SSEKMSKeyID,
		ObjectCipher:            objects.ObjectCipher(),
		SM2SigningEnabled:       sm2SignEnabled,
		SM2KeyID:                sm2KeyID,
		SM2PublicKeyFingerprint: sm2Fingerprint,
		Metrics:                 recorder,
	})
	pubsubClient, pubsubCtx, err := wirePolicyInvalidation(startupCtx, cfg, dlpService, complianceService, stack)
	if err != nil {
		return nil, err
	}
	egressGuard := egress.NewGuard(baseEgress, complianceService, complianceService.RecordEgressDecision)
	egress.SetDefaultGuard(egressGuard)
	validateEgress := func(ctx context.Context, rawURL string) error {
		_, err := egressGuard.ValidateURL(ctx, rawURL)
		return err
	}

	// Resolve the embedder before the knowledge-base service so a knowledge
	// base's binding is written from the adapter that will actually serve it.
	embedder, err := NewEmbedder(cfg)
	if err != nil {
		return nil, err
	}
	presetCatalog, err := presets.LoadBuiltin()
	if err != nil {
		return nil, err
	}
	presetResolver := presets.NewResolver(presetCatalog, presets.NewStore(database))
	identityService, err := identity.NewService(maintenance, identityOptions(cfg.Auth))
	if err != nil {
		return nil, fmt.Errorf("initialize identity: %w", err)
	}
	identityService.SetSecretCipher(credentialCipher)
	identityService.SetMFARecoveryPeppers(cfg.Auth.MFARecoveryPepper, cfg.Auth.MFARecoveryPreviousPeppers)
	complianceService.SetMFAFallbackDecryptor(identityService.DecryptMFAFallbackSecret)
	if pubsubClient != nil {
		identityService.SetRedisClient(pubsubClient)
	}
	if database != nil {
		identityService.SetRuntimeDB(database)
	}
	identityService.SetAuthorizationChangedHook(authorization.BumpRevision)
	binding := knowledgebase.EmbeddingBinding{Model: embedder.Name(), Dimension: embedder.Dimension()}
	if _, err := knowledgebase.BackfillEmbeddingBinding(startupCtx, maintenance, binding); err != nil {
		return nil, err
	}
	if err := objects.EnsureBucket(startupCtx); err != nil {
		return nil, err
	}
	publisher := queue.NewPublisherWithOptions(QueueRedisOptions(cfg))
	stack.add(publisher.Close)
	localReader, err := docreader.New(cfg.DocreaderAddr)
	if err != nil {
		return nil, err
	}
	reader, err := buildDocumentReader(cfg, localReader, egressGuard)
	if err != nil {
		_ = localReader.Close()
		return nil, err
	}
	stack.add(reader.Close)
	searchDeps, err := buildKeywordSearchers(cfg.Search, database, egressGuard)
	if err != nil {
		return nil, err
	}
	if mw, ok := searchDeps.index.(*evidenceindex.MultiWriter); ok {
		mw.SetMaintenanceDB(maintenance)
	}
	if searchDeps.openSearch != nil {
		stack.add(searchDeps.openSearch.Close)
		if err := ensureOpenSearchIndexes(startupCtx, searchDeps); err != nil {
			return nil, err
		}
	}

	var tables *tablehouse.Client
	if strings.TrimSpace(cfg.TablehouseURL) != "" {
		tables, err = tablehouse.New(cfg.TablehouseURL, time.Duration(cfg.TablehouseQueryTimeoutSec)*time.Second)
		if err != nil {
			return nil, err
		}
		if cfg.TablehouseAuthToken != "" {
			tables.WithAuthToken(cfg.TablehouseAuthToken)
		}
		stack.add(tables.Close)
	}
	registry, err := prompts.Load(cfg.PromptTemplateDir)
	if err != nil {
		return nil, fmt.Errorf("load prompt templates: %w", err)
	}
	chatter, err := NewChatter(cfg)
	if err != nil {
		return nil, err
	}
	reranker, err := NewReranker(cfg)
	if err != nil {
		return nil, err
	}
	modelCatalog, err := newModelRegistry(database, cfg, chatter.Name(), reranker.Name(), embedder.Name(), probeOf(chatter), probeOf(reranker), probeOf(embedder), credentialCipher, recorder, validateEgress)
	if err != nil {
		return nil, err
	}
	modelCatalog.SetMaintenanceDB(maintenance)
	if pubsubClient != nil {
		modelCatalog.SetBudgetStore(modelregistry.NewRedisBudgetStore(pubsubClient, ""))
	}
	routedChatter := newRoutingChatter(chatter, modelCatalog, time.Duration(cfg.Chat.TimeoutSec)*time.Second)
	stack.add(routedChatter.Close)
	routedReranker := newRoutingReranker(reranker, modelCatalog, time.Duration(cfg.Rerank.TimeoutSec)*time.Second)
	if closer, ok := routedReranker.(io.Closer); ok {
		stack.add(closer.Close)
	} else {
		stack.add(func() error { closeEvictedAdapter(routedReranker); return nil })
	}
	embeddingResolver := newEmbeddingRouter(embedder, modelCatalog, cfg)
	stack.add(embeddingResolver.Close)
	var limiter ratelimit.Limiter = ratelimit.New(cfg.Limits.RateLimitPerMinute)
	if role == RoleAPI && strings.EqualFold(cfg.Limits.RateLimitBackend, "redis") && cfg.RedisTargetConfigured() {
		redisLimiter, err := ratelimit.NewRedisFromOptions(startupCtx, rateLimitRedisOptions(cfg), cfg.Limits.RateLimitPerMinute, slog.Default())
		if err != nil {
			return nil, err
		}
		if closer, ok := any(redisLimiter).(io.Closer); ok && redisLimiter != nil {
			stack.add(closer.Close)
		}
		limiter = redisLimiter
	}

	return &infraDeps{
		authorization:            authorization,
		embedder:                 embedder,
		chatter:                  chatter,
		reranker:                 reranker,
		routedChatter:            routedChatter,
		routedReranker:           routedReranker,
		presetResolver:           presetResolver,
		identity:                 identityService,
		objects:                  objects,
		publisher:                publisher,
		reader:                   reader,
		tables:                   tables,
		credentialCipher:         credentialCipher,
		prompts:                  registry,
		modelCatalog:             modelCatalog,
		embeddingResolver:        embeddingResolver,
		indexWriter:              searchDeps.index,
		keywordSearcher:          searchDeps.keyword,
		knowledgeKeywordSearcher: searchDeps.knowledge,
		knowledgeIndexWriter:     searchDeps.knowledgeWriter,
		openSearch:               searchDeps.openSearch,
		indexManager:             vector.NewManager(maintenance),
		quotaResolver: tenantquota.NewResolver(database, tenantquota.Limits{
			MaxDocuments:       int64(cfg.Limits.TenantMaxDocuments),
			MaxStorageBytes:    cfg.Limits.TenantMaxStorageBytes,
			ChatRequestsPerDay: int64(cfg.Limits.TenantChatRequestsPerDay),
		}),
		limiter:           limiter,
		dlpService:        dlpService,
		complianceService: complianceService,
		pubsubClient:      pubsubClient,
		pubsubCtx:         pubsubCtx,
		egressGuard:       egressGuard,
		cryptoProfile:     cryptoProfile,
		sm2Signer:         sm2Signer,
	}, nil
}

func buildApplication(cfg config.Config, recorder metrics.Recorder, database, maintenance *gorm.DB, infra *infraDeps, stack *closerStack) (*Application, error) {
	deployment := tenantconfig.Deployment{
		Retrieval: cfg.RetrievalTier(),
		Chunking:  cfg.ChunkingTier(),
		Chunk: tenantconfig.ChunkPolicy{
			Strategy: cfg.Chunk.Strategy, Size: cfg.Chunk.Size, Overlap: cfg.Chunk.Overlap, MinSize: cfg.Chunk.MinSize, Markers: cfg.Chunk.Markers,
		},
	}
	tenantConfigService := tenantconfig.NewService(database, infra.authorization, deployment)
	configPreviewService := configpreview.NewService(configpreview.Options{
		DB: database, Authz: infra.authorization, Deployment: deployment,
		EmbeddingModel: infra.embedder.Name(), EmbeddingDimension: infra.embedder.Dimension(),
	})

	var visionResolver func(context.Context, string) (string, error)
	var visionChainResolver func(context.Context, string, string) (modelregistry.VisionRoutePlan, error)
	if infra.modelCatalog != nil {
		visionResolver = infra.modelCatalog.ResolveVisionModel
		visionChainResolver = infra.modelCatalog.ResolveVisionChain
	}
	uploadSupport := ingestion.UploadSupport{
		Multipart:          infra.objects,
		Direct:             cfg.S3PublicEndpoint != "" && infra.objects.SSEMode() != storage.SSEModeSM4,
		PartSize:           cfg.UploadPartSizeBytes,
		PresignTTL:         time.Duration(cfg.UploadPresignTTLSeconds) * time.Second,
		SessionTTL:         time.Duration(cfg.UploadSessionTTLSeconds) * time.Second,
		MaxActivePerTenant: cfg.UploadMaxActivePerTenant,
		MaxActivePerKB:     cfg.UploadMaxActivePerKB,
	}
	tableAskSQL := ingestion.TableAskSQLOptions{
		Chat: infra.routedChatter,
		RenderPrompt: func(schema, question string) (string, error) {
			return infra.prompts.Render(prompts.TableQueryPlan, map[string]string{"schema": schema, "question": question})
		},
	}
	if infra.modelCatalog != nil {
		tableAskSQL.Models = infra.modelCatalog
		tableAskSQL.Governance = infra.modelCatalog
	}
	accessReviewService := accessreview.NewService(database, infra.authorization)
	downloadSigningKey, downloadVerifyKeys := legalHoldDownloadSigningKeys(cfg)
	legalHoldService, err := legalhold.NewServiceChecked(database, infra.authorization, infra.objects, infra.publisher, legalhold.Options{
		DownloadSigningKey:                downloadSigningKey,
		DownloadVerifyKeys:                downloadVerifyKeys,
		RequireExplicitDownloadSigningKey: cfg.AppEnv == "production",
		DownloadTTL:                       time.Duration(cfg.Limits.EDiscoveryDownloadTTLSeconds) * time.Second,
		ExportTTL:                         time.Duration(cfg.Limits.EDiscoveryExportTTLHours) * time.Hour,
		DefaultRetDays:                    cfg.Limits.DocumentRetentionDays,
	})
	if err != nil {
		return nil, fmt.Errorf("initialize legal hold: %w", err)
	}
	legalHoldService.SetMaintenanceDB(maintenance)
	guardedObjects := legalhold.NewGuardedObjectStore(infra.objects, legalHoldService)

	ocrOpts := ingestion.VisionOCRTranscriberOptions{
		DB:                database,
		Chatter:           infra.routedChatter,
		Model:             strings.TrimSpace(cfg.Chat.OCRVisionModel),
		ModelResolver:     visionResolver,
		ChainResolver:     visionChainResolver,
		OfflineRecognizer: infra.reader,
		OfflineEngine:     cfg.Chat.OCROfflineEngine,
		OfflineLanguages:  cfg.Chat.OCROfflineLanguages,
		PageTimeout:       time.Duration(cfg.Chat.OCRPageTimeoutSec) * time.Second,
	}
	if infra.modelCatalog != nil {
		ocrOpts.Governance = infra.modelCatalog
	}

	ingestionService := ingestion.NewServiceWithOptions(ingestion.ServiceOptions{
		DB:                database,
		Authz:             infra.authorization,
		Objects:           guardedObjects,
		Publisher:         infra.publisher,
		MaxBytes:          cfg.MaxFileBytes,
		RetentionDays:     cfg.Limits.DocumentRetentionDays,
		Quota:             ingestion.Quota{MaxDocuments: int64(cfg.Limits.TenantMaxDocuments), MaxStorageBytes: cfg.Limits.TenantMaxStorageBytes},
		QuotaResolver:     infra.quotaResolver,
		Embedder:          infra.embedder,
		EmbeddingResolver: infra.embeddingResolver,
		IndexWriter:       infra.indexWriter,
		EmbeddingTPM:      cfg.Embedding.TPMBudget,
		CharsPerToken:     cfg.Embedding.CharsPerToken,
		Metrics:           recorder,
		Tablehouse:        infra.tables,
		TablehousePrefix:  cfg.TablehousePrefix,
		TableAskSQL:       &tableAskSQL,
		PageRenderer:      infra.reader,
		OCR:               ingestion.NewVisionOCRTranscriber(ocrOpts),
		Uploads:           &uploadSupport,
	})

	ingestionService.SetMaintenanceDB(maintenance)
	ingestionService.SetLegalHoldGuard(legalHoldIngestionAdapter{holds: legalHoldService})
	ingestionService.SetDLPProcessor(NewDLPProcessor(infra.dlpService))
	binding := knowledgebase.EmbeddingBinding{Model: infra.embedder.Name(), Dimension: infra.embedder.Dimension()}
	knowledgeBaseService := knowledgebase.NewService(database, infra.authorization, binding)
	knowledgeBaseService.SetPresetCatalog(infra.presetResolver)
	knowledgeBaseService.SetTenantParamsResolver(tenantConfigService)
	knowledgeBaseService.SetUploadAborter(ingestionService)
	knowledgeBaseService.SetModelCatalog(infra.modelCatalog)
	knowledgeBaseService.SetLegalHoldChecker(legalHoldKBAdapter{holds: legalHoldService})
	if infra.openSearch != nil {
		knowledgeBaseService.SetSearchIndexCleaner(infra.openSearch)
	}

	if _, err := datasource.LoadExternalPlugins(datasource.PluginLoadOptions{
		PluginDir:   cfg.Connector.PluginDir,
		PluginsJSON: cfg.Connector.PluginsJSON,
	}); err != nil {
		return nil, fmt.Errorf("load external connector plugins: %w", err)
	}

	dataSourceService := datasource.NewService(database, infra.authorization, infra.credentialCipher, ingestionService, datasource.FetchOptions{
		AllowPrivateNetworks:     cfg.Connector.AllowPrivateNetworks,
		Timeout:                  time.Duration(cfg.Connector.RequestTimeoutSec) * time.Second,
		MaxManifestBytes:         cfg.Connector.MaxManifestBytes,
		MaxFileBytes:             cfg.MaxFileBytes,
		DefaultRequestsPerSecond: cfg.Connector.DefaultRatePerSecond,
	}, 0)
	dataSourceService.SetMaintenanceDB(maintenance)

	embeddingMigrations, err := embeddingmigration.NewService(embeddingmigration.Options{
		DB: database, Authz: infra.authorization, Models: infra.modelCatalog, EmbedderFactory: infra.embeddingResolver,
		Writer:    variantWriter{writer: infra.indexWriter},
		Indexer:   embeddingIndexEnsurer{manager: infra.indexManager, lockTimeout: time.Duration(cfg.Embedding.IndexLockTimeoutSec) * time.Second, statementTimeout: time.Duration(cfg.Embedding.IndexStatementTimeoutSec) * time.Second},
		Publisher: infra.publisher, BatchSize: 256,
	})
	if err != nil {
		return nil, err
	}
	embeddingMigrations.SetMaintenanceDB(maintenance)
	configHealthService := newConfigHealthService(cfg, database, infra)

	// A knowledge-base binding selects a tenant provider; every other caller
	// (projections, titles, the worker) keeps the deployment adapter.
	projectionService, err := openProjectionService(cfg, recorder, database, maintenance, infra)
	if err != nil {
		return nil, err
	}
	if infra.knowledgeKeywordSearcher != nil {
		projectionService.SetKeywordSearcher(infra.knowledgeKeywordSearcher)
	}
	if infra.knowledgeIndexWriter != nil {
		projectionService.SetKnowledgeIndexWriter(infra.knowledgeIndexWriter)
	}
	knowledgeBaseService.SetProjectionLifecycle(projectionService)
	ingestionService.SetProjectionInvalidator(projectionService)

	var queryRewriter retrieval.Rewriter
	if cfg.Chat.QueryRewriteEnabled {
		rw := conversation.NewQueryRewriter(infra.routedChatter, infra.prompts, time.Duration(cfg.Chat.QueryRewriteTimeoutSec)*time.Second, recorder)
		if infra.modelCatalog != nil {
			rw.SetGovernance(infra.modelCatalog)
		}
		queryRewriter = rw
	}
	retrievalOpts := retrieval.Options{
		DB: database, Keyword: infra.keywordSearcher, Vector: vector.NewSearcherWithMetrics(database, recorder),
		Embedder: infra.embedder, EmbeddingResolver: infra.embeddingResolver, Expander: search.NewChunkExpander(database), Reranker: infra.routedReranker,
		Authz: infra.authorization, Defaults: retrievalDefaults(cfg.Retrieval), Join: projectionService, Planner: retrieval.AdaptivePlanner{Join: projectionService},
		Channels: []retrieval.RecallChannel{projectionService.WikiChannel(), projectionService.RelationChannel()},
		Rewriter: queryRewriter, Metrics: recorder, TenantParams: tenantConfigService,
	}
	if infra.modelCatalog != nil {
		retrievalOpts.RerankModels = infra.modelCatalog
	}
	retrievalService := retrieval.NewService(retrievalOpts)
	dlpGuard := newDLPRuntimeAdapter(database, infra.dlpService)
	retrievalService.SetDLPGuard(dlpGuard)
	qualityService := quality.NewService(database)
	qualityService.SetMetrics(recorder)
	tenantConfigService.SetQualityGate(qualityService)
	knowledgeBaseService.SetQualityGate(qualityService)
	configPreviewService.SetQualityGate(qualityService)

	toolRegistry := agenttools.NewRegistry()
	if err := registerBuiltinTools(toolRegistry, ingestionService, retrievalService); err != nil {
		return nil, fmt.Errorf("register built-in tools: %w", err)
	}
	toolRuntime := toolruntime.New(database, toolRegistry, cfg.Chat.ToolsEnabled)
	conversationOpts := conversation.Options{
		Stores: conversation.NewPostgresStoresWithMaintenance(database, maintenance), Authz: infra.authorization, Retrieval: retrievalService, Chat: infra.routedChatter,
		Prompts: infra.prompts, Timeout: time.Duration(cfg.Chat.TimeoutSec) * time.Second,
		ChatRequestsPerDay: cfg.Limits.TenantChatRequestsPerDay,
		QuotaResolver:      infra.quotaResolver,
		HistoryTurns:       cfg.Chat.HistoryTurns,
		HistoryTokenLimit:  cfg.Chat.HistoryTokenLimit,
		Metrics:            recorder,
		AnswerPublisher:    infra.publisher,
		AsyncEnabled:       cfg.Answer.AsyncEnabled,
		AnswerLease:        time.Duration(cfg.Answer.LeaseSeconds) * time.Second,
		ToolRuntime:        toolRuntime,
		TableFallback:      tableFallback{tables: ingestionService},
		ToolMaxRounds:      cfg.Chat.ToolMaxRounds,
		ToolMaxCalls:       cfg.Chat.ToolMaxCalls,
		ToolTimeout:        time.Duration(cfg.Chat.ToolTimeoutSec) * time.Second,
	}
	if infra.modelCatalog != nil {
		conversationOpts.Models = infra.modelCatalog
	}
	conversationService := conversation.NewService(conversationOpts)

	conversationService.SetDLPGuard(dlpGuard)
	conversationService.SetLegalHoldGuard(legalHoldConversationAdapter{holds: legalHoldService})
	if infra.pubsubClient != nil {
		conversationService.SetCancelClient(infra.pubsubClient)
		if err := conversationService.StartCancelSubscriber(infra.pubsubCtx); err != nil {
			return nil, err
		}
		if stack != nil {
			stack.add(func() error { conversationService.StopCancelSubscriber(); return nil })
		}
	}

	opsStore := ops.NewPostgresStore(database)
	opsStore.SetMaintenanceDB(maintenance)

	return &Application{
		DB: database, MaintenanceDB: maintenance, Identity: infra.identity, Authorization: infra.authorization,
		AccessReview: accessReviewService, LegalHold: legalHoldService, Compliance: infra.complianceService, DLP: infra.dlpService,
		Provenance:    provenance.NewService(database, infra.authorization),
		KnowledgeBase: knowledgeBaseService, Ingestion: ingestionService, Index: infra.indexWriter, Tablehouse: infra.tables,
		DataSources: dataSourceService, Projection: projectionService, Secrets: infra.credentialCipher,
		Tasks: ingestion.NewTaskInspector(database, infra.publisher), Retrieval: retrievalService,
		Conversation: conversationService, Models: infra.modelCatalog, Tools: toolRuntime,
		Embedding: infra.embeddingResolver, Embeddings: embeddingMigrations, Quality: qualityService,
		Presets: infra.presetResolver, Prompts: infra.prompts, Ops: ops.NewService(opsStore),
		Tenant: tenant.NewService(database, infra.authorization, infra.quotaResolver), TenantConfig: tenantConfigService,
		ConfigHealth: configHealthService, ConfigPreview: configPreviewService, Objects: infra.objects, GuardedObjects: guardedObjects,
		Queue: infra.publisher, Docreader: infra.reader, Limiter: infra.limiter, Chatter: infra.routedChatter,
		closers: stack,
	}, nil
}

func newConfigHealthService(cfg config.Config, database *gorm.DB, infra *infraDeps) *confighealth.Service {
	return confighealth.NewService(confighealth.Options{
		DB: database, AppEnv: cfg.AppEnv, EmbeddingDimension: cfg.Embedding.Dimension,
		RerankSource: cfg.Rerank.Source, BackupDir: cfg.BackupDir, BackupMaxAgeHours: cfg.BackupMaxAgeHours,
		LicenseExpiresAt: cfg.LicenseExpiresAt, RetrievalConfigFile: cfg.RetrievalConfigFile, RetrievalFileHash: cfg.RetrievalFileHash,
		Models: infra.modelCatalog, Embedder: infra.embedder,
		CheckIndexes: func(ctx context.Context) (confighealth.IndexReport, error) {
			report, err := infra.indexManager.CheckChunksIndexes(ctx)
			if err != nil {
				return confighealth.IndexReport{}, err
			}
			// Search reads the variant table, so its indexes are part of the
			// same health contract. A pre-0031 database errors; that is reported
			// by the migration itself, not by hiding the chunks indexes.
			variant, variantErr := infra.indexManager.CheckChunkEmbeddingIndexes(ctx)
			return mergeIndexReports(report, variant, variantErr), nil
		},
		IndexDimension: func(ctx context.Context) (int, bool, error) {
			return infra.indexManager.ChunksIndexDimension(ctx)
		},
		CryptoProfile:            string(infra.cryptoProfile),
		LocalAdminLoginEnabled:   cfg.Auth.LocalAdmin.Enabled,
		LocalAdminMFARequired:    cfg.Auth.LocalAdmin.MFARequired,
		IDPEnabled:               cfg.Auth.OIDC.Enabled || cfg.Auth.LDAP.Enabled,
		ExternalConnectorPlugins: datasource.ExternalPluginTypes(),
		SearchBackend:            cfg.Search.NormalizedBackend(),
		ExternalParserProvider:   cfg.ExternalParser.NormalizedProvider(),
		CredentialCipher:         infra.credentialCipher.CipherAlgorithm(),
		ObjectCipher:             infra.objects.ObjectCipher(),
		SM2SigningEnabled:        infra.cryptoProfile.IsSM() && infra.sm2Signer != nil && infra.sm2Signer.CanSign(),
		SM2KeyID: func() string {
			if infra.sm2Signer != nil {
				return infra.sm2Signer.KeyID()
			}
			return ""
		}(),
		SM2PublicKeyFingerprint: func() string {
			if infra.sm2Signer != nil {
				return infra.sm2Signer.PublicKeyFingerprint()
			}
			return ""
		}(),
		KMSProvider:     cfg.Compliance.KMSProvider,
		KMSKeyID:        cfg.Compliance.KMSKeyID,
		CheckKMSReady:   infra.credentialCipher.Ready,
		S3SSEMode:       infra.objects.SSEMode(),
		ModelEgressMode: cfg.Compliance.ModelEgressMode,
		AuditHMACSet:    strings.TrimSpace(cfg.Compliance.AuditHMACKey) != "",
		CheckAuditChain: func(ctx context.Context, tenantID string) (int64, *bool, error) {
			summary, err := infra.authorization.AuditChainStatus(ctx, tenantID)
			if err != nil {
				return 0, nil, err
			}
			return summary.LastSeq, summary.LastVerifiedValid, nil
		},
	})
}

func mergeIndexReports(chunks vectorindex.CheckReport, variant vectorindex.EmbeddingIndexReport, variantErr error) confighealth.IndexReport {
	result := confighealth.IndexReport{Indexes: make([]confighealth.IndexStatus, 0, len(chunks.Indexes)+len(variant.Indexes))}
	for _, status := range chunks.Indexes {
		result.Indexes = append(result.Indexes, confighealth.IndexStatus{Name: status.Name, Dimension: status.Dimension, Valid: status.Valid})
	}
	for _, bucket := range chunks.DimensionHistogram {
		result.DimensionHistogram = append(result.DimensionHistogram, confighealth.DimensionCount{Dimension: bucket.Dimension, Count: bucket.Count})
	}
	if variantErr == nil {
		for _, status := range variant.Indexes {
			result.Indexes = append(result.Indexes, confighealth.IndexStatus{Name: status.Name, Dimension: status.Dimension, Valid: status.Valid})
		}
		if len(variant.DimensionHistogram) > 0 {
			result.DimensionHistogram = make([]confighealth.DimensionCount, 0, len(variant.DimensionHistogram))
			for _, bucket := range variant.DimensionHistogram {
				result.DimensionHistogram = append(result.DimensionHistogram, confighealth.DimensionCount{Dimension: bucket.Dimension, Count: bucket.Count})
			}
		}
	}
	return result
}

func openProjectionService(cfg config.Config, recorder metrics.Recorder, database, maintenance *gorm.DB, infra *infraDeps) (*knowledgeprojection.Service, error) {
	chatter := infra.routedChatter
	if chatter == nil {
		chatter = infra.chatter
	}
	wikiGenerator, err := knowledgeprojection.NewGenerator(chatter, infra.prompts)
	if err != nil {
		return nil, err
	}
	if infra.modelCatalog != nil {
		wikiGenerator.SetGovernance(infra.modelCatalog)
	}
	relationExtractor, err := knowledgeprojection.NewExtractor(chatter, infra.prompts)
	if err != nil {
		return nil, err
	}
	if infra.modelCatalog != nil {
		relationExtractor.SetGovernance(infra.modelCatalog)
	}
	relationExtractor.SetCharBudget(cfg.Projection.RelationCharsPerCall)
	var generationCache projectioncache.Cache
	if cfg.Projection.IncrementalEnabled {
		pgCache := pgprojectioncache.New(database)
		pgCache.SetMaintenanceDB(maintenance)
		generationCache = pgCache
	}
	relStore := pgrelationstore.New(database)
	relStore.SetMaintenanceDB(maintenance)
	svc := knowledgeprojection.NewService(knowledgeprojection.Options{
		DB: database, Authz: infra.authorization, Embedder: infra.embedder, Resolver: infra.embeddingResolver,
		Generator: wikiGenerator, Extractor: relationExtractor, Publisher: infra.publisher,
		Timeout:      time.Duration(cfg.TaskTimeoutSeconds) * time.Second,
		UnitTimeout:  time.Duration(cfg.Projection.UnitTimeoutSec) * time.Second,
		UnitChunks:   cfg.Projection.UnitChunks,
		Store:        relStore,
		Evidence:     evidencestore.New(database),
		Cache:        generationCache,
		Metrics:      recorder,
		BatchQuiet:   time.Duration(cfg.Projection.BatchQuietSeconds) * time.Second,
		BatchMaxWait: time.Duration(cfg.Projection.BatchMaxWaitSeconds) * time.Second,
	})
	svc.SetMaintenanceDB(maintenance)
	return svc, nil
}

func legalHoldDownloadSigningKeys(cfg config.Config) (string, []string) {
	if cfg.AppEnv == "production" && !cfg.Auth.SigningKeysExplicit {
		return "", nil
	}
	return activeSigningSecret(cfg.Auth), allSigningSecrets(cfg.Auth)
}

func closeDatabaseErr(database *gorm.DB) error {
	if database == nil {
		return nil
	}
	sqlDB, err := database.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

func closeDatabase(database *gorm.DB) {
	_ = closeDatabaseErr(database)
}

func (a *Application) Close() error {
	if a == nil {
		return nil
	}
	if a.closers != nil {
		return a.closers.closeAll()
	}
	if a.Docreader != nil {
		_ = a.Docreader.Close()
	}
	if a.Authorization != nil {
		_ = a.Authorization.Close()
	}
	if a.Queue != nil {
		_ = a.Queue.Close()
	}
	if closer, ok := a.Limiter.(io.Closer); ok && a.Limiter != nil {
		_ = closer.Close()
	}
	if a.MaintenanceDB != nil && a.MaintenanceDB != a.DB {
		closeDatabase(a.MaintenanceDB)
	}
	return closeDatabaseErr(a.DB)
}

func rateLimitRedisOptions(cfg config.Config) ratelimit.RedisOptions {
	return ratelimit.RedisOptions{
		Addr:             cfg.RedisAddr,
		Password:         cfg.RedisPassword,
		SentinelAddrs:    cfg.RedisSentinelAddrs,
		SentinelMaster:   cfg.RedisSentinelMaster,
		SentinelPassword: cfg.RedisSentinelPassword,
	}
}

func authzRedisOptions(cfg config.Config) authz.RedisInvalidationOptions {
	return authz.RedisInvalidationOptions{
		Addr:             cfg.RedisAddr,
		Password:         cfg.RedisPassword,
		SentinelAddrs:    cfg.RedisSentinelAddrs,
		SentinelMaster:   cfg.RedisSentinelMaster,
		SentinelPassword: cfg.RedisSentinelPassword,
	}
}

// QueueRedisOptions maps Config into queue.RedisOptions for Sentinel or direct Redis.
func QueueRedisOptions(cfg config.Config) queue.RedisOptions {
	return queue.RedisOptions{
		Addr:             cfg.RedisAddr,
		Password:         cfg.RedisPassword,
		SentinelAddrs:    cfg.RedisSentinelAddrs,
		SentinelMaster:   cfg.RedisSentinelMaster,
		SentinelPassword: cfg.RedisSentinelPassword,
	}
}
