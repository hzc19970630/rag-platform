package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/agenttools"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/confighealth"
	"github.com/hzc19970630/rag-platform/internal/configpreview"
	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/contracts/projectioncache"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/datasource"
	"github.com/hzc19970630/rag-platform/internal/embeddingmigration"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/knowledgebase"
	"github.com/hzc19970630/rag-platform/internal/knowledgeprojection"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/ops"
	"github.com/hzc19970630/rag-platform/internal/platform/docreader"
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
	"github.com/hzc19970630/rag-platform/internal/quality"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"github.com/hzc19970630/rag-platform/internal/tenant"
	"github.com/hzc19970630/rag-platform/internal/tenantconfig"
	"github.com/hzc19970630/rag-platform/internal/toolruntime"
	"gorm.io/gorm"
)

type Application struct {
	DB *gorm.DB
	// MaintenanceDB bypasses row-level security for pre-tenant work: login and
	// API-key resolution in the API, and, in enforce mode, every worker job.
	// It is the same handle as DB unless the process runs with RLS enforced.
	MaintenanceDB *gorm.DB
	Identity      *identity.Service
	Authorization *authz.Service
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
	Embeddings    *embeddingmigration.Service
	Quality       *quality.Service
	Presets       *presets.Resolver
	Prompts       *prompts.Registry
	Ops           *ops.Service
	Tenant        *tenant.Service
	TenantConfig  *tenantconfig.Service
	ConfigHealth  *confighealth.Service
	ConfigPreview *configpreview.Service
	Objects       *storage.S3Store
	Queue         *queue.Publisher
	Docreader     *docreader.Client
	Limiter       ratelimit.Limiter
	// Chatter is the deployment chat adapter with tenant-provider routing. The
	// worker uses it for vision OCR of rendered pages.
	Chatter model.Chatter
}

// Role selects the process wiring. The API runs tenant requests on the
// non-bypass role and keeps a maintenance handle for authentication; the worker
// owns cross-tenant sweeps and runs entirely on the maintenance role.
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
	pool := persistence.PoolOptions{
		MaxOpenConns:    cfg.DatabaseMaxOpenConns,
		MaxIdleConns:    cfg.DatabaseMaxIdleConns,
		ConnMaxLifetime: time.Duration(cfg.DatabaseConnMaxLifetimeSeconds) * time.Second,
	}
	enforced := tenantdb.CurrentRLSMode() == tenantdb.RLSModeEnforce
	runtimeURL := cfg.DatabaseURL
	if enforced && role == RoleWorker {
		// Worker jobs (outbox fanout, reconcile, retention) are cross-tenant by
		// design; strict policies would hide the rows they exist to process.
		runtimeURL = cfg.MaintenanceDatabaseURL
	}
	database, err := persistence.Open(runtimeURL, pool)
	if err != nil {
		return nil, err
	}
	maintenance := database
	closeAll := func() {
		closeDatabase(database)
		if maintenance != database {
			closeDatabase(maintenance)
		}
	}
	if enforced {
		if role == RoleAPI {
			if err := tenantdb.VerifyRuntimeRole(context.Background(), database); err != nil {
				closeAll()
				return nil, err
			}
			maintenance, err = persistence.Open(cfg.MaintenanceDatabaseURL, pool)
			if err != nil {
				closeAll()
				return nil, err
			}
			if err := tenantdb.VerifyMaintenanceRole(context.Background(), maintenance); err != nil {
				closeAll()
				return nil, err
			}
			// Enforce tenant RLS per database operation (via short operation
			// transactions or explicit InTx blocks) so requests never pin pooled
			// connections and recall channels run concurrently.
			tenantdb.InstallRequestTxCallbacks(database)
		} else if err := tenantdb.VerifyMaintenanceRole(context.Background(), database); err != nil {
			closeAll()
			return nil, err
		}
	}
	authorization, err := authz.NewService(authz.NewPostgresStores(database))
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("initialize authorization: %w", err)
	}
	if err := authorization.StartInvalidationWithOptions(context.Background(), authzRedisOptions(cfg)); err != nil {
		closeAll()
		return nil, err
	}
	// Resolve the embedder before the knowledge-base service so a knowledge
	// base's binding is written from the adapter that will actually serve it.
	embedder, err := NewEmbedder(cfg)
	if err != nil {
		_ = authorization.Close()
		closeAll()
		return nil, err
	}
	presetCatalog, err := presets.LoadBuiltin()
	if err != nil {
		_ = authorization.Close()
		closeAll()
		return nil, err
	}
	presetResolver := presets.NewResolver(presetCatalog, presets.NewStore(database))
	identityService, err := identity.NewService(maintenance, identityOptions(cfg.Auth))
	if err != nil {
		_ = authorization.Close()
		closeAll()
		return nil, fmt.Errorf("initialize identity: %w", err)
	}
	binding := knowledgebase.EmbeddingBinding{Model: embedder.Name(), Dimension: embedder.Dimension()}
	if _, err := knowledgebase.BackfillEmbeddingBinding(context.Background(), maintenance, binding); err != nil {
		_ = authorization.Close()
		closeAll()
		return nil, err
	}
	knowledgeBaseService := knowledgebase.NewService(database, authorization, binding)
	knowledgeBaseService.SetPresetCatalog(presetResolver)
	deployment := tenantconfig.Deployment{
		Retrieval: cfg.RetrievalTier(),
		Chunking:  cfg.ChunkingTier(),
		Chunk: tenantconfig.ChunkPolicy{
			Size: cfg.Chunk.Size, Overlap: cfg.Chunk.Overlap, MinSize: cfg.Chunk.MinSize, Markers: cfg.Chunk.Markers,
		},
	}
	tenantConfigService := tenantconfig.NewService(database, authorization, deployment)
	configPreviewService := configpreview.NewService(configpreview.Options{
		DB: database, Authz: authorization, Deployment: deployment,
		EmbeddingModel: embedder.Name(), EmbeddingDimension: embedder.Dimension(),
	})
	knowledgeBaseService.SetTenantParamsResolver(tenantConfigService)
	objects, err := storage.NewS3(cfg.S3Endpoint, cfg.S3PublicEndpoint, cfg.S3AccessKey, cfg.S3SecretKey, cfg.S3Region, cfg.S3Bucket, cfg.S3UseTLS, cfg.S3ForcePathStyle, cfg.MaxFileBytes)
	if err != nil {
		closeAll()
		return nil, err
	}
	if err := objects.EnsureBucket(context.Background()); err != nil {
		closeAll()
		return nil, err
	}
	publisher := queue.NewPublisherWithOptions(QueueRedisOptions(cfg))
	reader, err := docreader.New(cfg.DocreaderAddr)
	if err != nil {
		_ = publisher.Close()
		closeAll()
		return nil, err
	}
	indexWriter := evidenceindex.New(database)
	quotaResolver := tenantquota.NewResolver(database, tenantquota.Limits{
		MaxDocuments:       int64(cfg.Limits.TenantMaxDocuments),
		MaxStorageBytes:    cfg.Limits.TenantMaxStorageBytes,
		ChatRequestsPerDay: int64(cfg.Limits.TenantChatRequestsPerDay),
	})
	ingestionService := ingestion.NewService(database, authorization, objects, publisher, cfg.MaxFileBytes, cfg.Limits.DocumentRetentionDays, ingestion.Quota{MaxDocuments: int64(cfg.Limits.TenantMaxDocuments), MaxStorageBytes: cfg.Limits.TenantMaxStorageBytes})
	ingestionService.SetEmbedder(embedder)
	ingestionService.SetIndexWriter(indexWriter)
	ingestionService.SetIndexingBudget(cfg.Embedding.TPMBudget, cfg.Embedding.CharsPerToken)
	ingestionService.SetMetrics(recorder)
	ingestionService.SetQuotaResolver(quotaResolver)
	ingestionService.SetPageRenderer(reader)
	var tables *tablehouse.Client
	if strings.TrimSpace(cfg.TablehouseURL) != "" {
		tables, err = tablehouse.New(cfg.TablehouseURL, time.Duration(cfg.TablehouseQueryTimeoutSec)*time.Second)
		if err != nil {
			_ = reader.Close()
			_ = publisher.Close()
			closeAll()
			return nil, err
		}
		ingestionService.SetTablehouse(tables)
		ingestionService.SetTablehousePrefix(cfg.TablehousePrefix)
	}
	knowledgeBaseService.SetUploadAborter(ingestionService)
	ingestionService.SetUploadSupport(ingestion.UploadSupport{
		Multipart:          objects,
		Direct:             cfg.S3PublicEndpoint != "",
		PartSize:           cfg.UploadPartSizeBytes,
		PresignTTL:         time.Duration(cfg.UploadPresignTTLSeconds) * time.Second,
		SessionTTL:         time.Duration(cfg.UploadSessionTTLSeconds) * time.Second,
		MaxActivePerTenant: cfg.UploadMaxActivePerTenant,
		MaxActivePerKB:     cfg.UploadMaxActivePerKB,
	})
	credentialCipher, err := secrets.NewKeyring(cfg.Connector.EncryptionKeys, cfg.Connector.EncryptionKey, cfg.Connector.ActiveKeyID)
	if err != nil {
		_ = reader.Close()
		_ = publisher.Close()
		closeAll()
		return nil, fmt.Errorf("initialize connector credentials: %w", err)
	}
	dataSourceService := datasource.NewService(database, authorization, credentialCipher, ingestionService, datasource.FetchOptions{
		AllowPrivateNetworks:     cfg.Connector.AllowPrivateNetworks,
		Timeout:                  time.Duration(cfg.Connector.RequestTimeoutSec) * time.Second,
		MaxManifestBytes:         cfg.Connector.MaxManifestBytes,
		MaxFileBytes:             cfg.MaxFileBytes,
		DefaultRequestsPerSecond: cfg.Connector.DefaultRatePerSecond,
	}, 0)

	// M3 online query path: prompt templates, the generation adapter, hybrid
	// retrieval and the conversation service.
	registry, err := prompts.Load(cfg.PromptTemplateDir)
	if err != nil {
		_ = reader.Close()
		_ = publisher.Close()
		closeAll()
		return nil, fmt.Errorf("load prompt templates: %w", err)
	}
	chatter, err := NewChatter(cfg)
	if err != nil {
		_ = reader.Close()
		_ = publisher.Close()
		closeAll()
		return nil, err
	}
	reranker, err := NewReranker(cfg)
	if err != nil {
		_ = reader.Close()
		_ = publisher.Close()
		closeAll()
		return nil, err
	}
	modelCatalog, err := newModelRegistry(database, cfg, chatter.Name(), reranker.Name(), embedder.Name(), probeOf(chatter), probeOf(reranker), probeOf(embedder), credentialCipher)
	if err != nil {
		_ = reader.Close()
		_ = publisher.Close()
		closeAll()
		return nil, err
	}
	embeddingResolver := newEmbeddingRouter(embedder, modelCatalog, cfg)
	ingestionService.SetEmbeddingResolver(embeddingResolver)
	indexManager := vector.NewManager(database)
	embeddingMigrations, err := embeddingmigration.NewService(embeddingmigration.Options{
		DB: database, Authz: authorization, Models: modelCatalog, EmbedderFactory: embeddingResolver,
		Writer:    variantWriter{writer: indexWriter},
		Indexer:   embeddingIndexEnsurer{manager: indexManager, lockTimeout: time.Duration(cfg.Embedding.IndexLockTimeoutSec) * time.Second, statementTimeout: time.Duration(cfg.Embedding.IndexStatementTimeoutSec) * time.Second},
		Publisher: publisher, BatchSize: 256,
	})
	if err != nil {
		_ = reader.Close()
		_ = publisher.Close()
		closeAll()
		return nil, err
	}
	configHealthService := confighealth.NewService(confighealth.Options{
		DB: database, AppEnv: cfg.AppEnv, EmbeddingDimension: cfg.Embedding.Dimension,
		RerankSource: cfg.Rerank.Source, BackupDir: cfg.BackupDir, BackupMaxAgeHours: cfg.BackupMaxAgeHours,
		LicenseExpiresAt: cfg.LicenseExpiresAt, RetrievalConfigFile: cfg.RetrievalConfigFile, RetrievalFileHash: cfg.RetrievalFileHash,
		Models: modelCatalog, Embedder: embedder,
		CheckIndexes: func(ctx context.Context) (confighealth.IndexReport, error) {
			report, err := indexManager.CheckChunksIndexes(ctx)
			if err != nil {
				return confighealth.IndexReport{}, err
			}
			result := confighealth.IndexReport{Indexes: make([]confighealth.IndexStatus, 0, len(report.Indexes))}
			for _, status := range report.Indexes {
				result.Indexes = append(result.Indexes, confighealth.IndexStatus{Name: status.Name, Dimension: status.Dimension, Valid: status.Valid})
			}
			for _, bucket := range report.DimensionHistogram {
				result.DimensionHistogram = append(result.DimensionHistogram, confighealth.DimensionCount{Dimension: bucket.Dimension, Count: bucket.Count})
			}
			// Search reads the variant table, so its indexes are part of the
			// same health contract. A pre-0031 database errors; that is reported
			// by the migration itself, not by hiding the chunks indexes.
			if variant, err := indexManager.CheckChunkEmbeddingIndexes(ctx); err == nil {
				for _, status := range variant.Indexes {
					result.Indexes = append(result.Indexes, confighealth.IndexStatus{Name: status.Name, Dimension: status.Dimension, Valid: status.Valid})
				}
				result.DimensionHistogram = result.DimensionHistogram[:0]
				for _, bucket := range variant.DimensionHistogram {
					result.DimensionHistogram = append(result.DimensionHistogram, confighealth.DimensionCount{Dimension: bucket.Dimension, Count: bucket.Count})
				}
			}
			return result, nil
		},
		IndexDimension: func(ctx context.Context) (int, bool, error) {
			return indexManager.ChunksIndexDimension(ctx)
		},
	})
	// A knowledge-base binding selects a tenant provider; every other caller
	// (projections, titles, the worker) keeps the deployment adapter.
	routedChatter := newRoutingChatter(chatter, modelCatalog)
	routedReranker := newRoutingReranker(reranker, modelCatalog)
	var visionResolver func(context.Context, string) (string, error)
	if modelCatalog != nil {
		visionResolver = modelCatalog.ResolveVisionModel
	}
	ingestionService.SetOCR(ingestion.NewVisionOCRTranscriber(ingestion.VisionOCRTranscriberOptions{
		DB:            database,
		Chatter:       routedChatter,
		Model:         strings.TrimSpace(cfg.Chat.OCRVisionModel),
		ModelResolver: visionResolver,
		PageTimeout:   time.Duration(cfg.Chat.OCRPageTimeoutSec) * time.Second,
	}))
	ingestionService.SetTableAskSQLOptions(ingestion.TableAskSQLOptions{
		Chat: routedChatter, Models: modelCatalog,
		RenderPrompt: func(schema, question string) (string, error) {
			return registry.Render(prompts.TableQueryPlan, map[string]string{"schema": schema, "question": question})
		},
	})
	knowledgeBaseService.SetModelCatalog(modelCatalog)
	wikiGenerator, err := knowledgeprojection.NewGenerator(chatter, registry)
	if err != nil {
		_ = reader.Close()
		_ = publisher.Close()
		closeAll()
		return nil, err
	}
	relationExtractor, err := knowledgeprojection.NewExtractor(chatter, registry)
	if err != nil {
		_ = reader.Close()
		_ = publisher.Close()
		closeAll()
		return nil, err
	}
	relationExtractor.SetCharBudget(cfg.Projection.RelationCharsPerCall)
	var generationCache projectioncache.Cache
	if cfg.Projection.IncrementalEnabled {
		generationCache = pgprojectioncache.New(database)
	}
	projectionService := knowledgeprojection.NewService(knowledgeprojection.Options{
		DB: database, Authz: authorization, Embedder: embedder, Resolver: embeddingResolver, Generator: wikiGenerator, Extractor: relationExtractor,
		Publisher: publisher, Timeout: time.Duration(cfg.TaskTimeoutSeconds) * time.Second,
		UnitTimeout:  time.Duration(cfg.Projection.UnitTimeoutSec) * time.Second,
		UnitChunks:   cfg.Projection.UnitChunks,
		Store:        pgrelationstore.New(database),
		Evidence:     evidencestore.New(database),
		Cache:        generationCache,
		Metrics:      recorder,
		BatchQuiet:   time.Duration(cfg.Projection.BatchQuietSeconds) * time.Second,
		BatchMaxWait: time.Duration(cfg.Projection.BatchMaxWaitSeconds) * time.Second,
	})
	knowledgeBaseService.SetProjectionLifecycle(projectionService)
	ingestionService.SetProjectionInvalidator(projectionService)
	var queryRewriter retrieval.Rewriter
	if cfg.Chat.QueryRewriteEnabled {
		queryRewriter = conversation.NewQueryRewriter(chatter, registry, time.Duration(cfg.Chat.QueryRewriteTimeoutSec)*time.Second, recorder)
	}
	retrievalService := retrieval.NewService(retrieval.Options{
		DB: database, Keyword: search.NewBM25Searcher(database), Vector: vector.NewSearcherWithMetrics(database, recorder),
		Embedder: embedder, EmbeddingResolver: embeddingResolver, Expander: search.NewChunkExpander(database), Reranker: routedReranker,
		Authz: authorization, Defaults: retrievalDefaults(cfg.Retrieval), Join: projectionService, Planner: retrieval.AdaptivePlanner{Join: projectionService},
		Channels: []retrieval.RecallChannel{projectionService.WikiChannel(), projectionService.RelationChannel()},
		Rewriter: queryRewriter, Metrics: recorder, RerankModels: modelCatalog, TenantParams: tenantConfigService,
	})
	qualityService := quality.NewService(database)
	qualityService.SetMetrics(recorder)
	tenantConfigService.SetQualityGate(qualityService)
	knowledgeBaseService.SetQualityGate(qualityService)
	toolRegistry := agenttools.NewRegistry()
	if err := registerBuiltinTools(toolRegistry, ingestionService, retrievalService); err != nil {
		return nil, fmt.Errorf("register built-in tools: %w", err)
	}
	toolRuntime := toolruntime.New(database, toolRegistry, cfg.Chat.ToolsEnabled)
	conversationService := conversation.NewService(conversation.Options{
		Stores: conversation.NewPostgresStores(database), Authz: authorization, Retrieval: retrievalService, Chat: routedChatter, Models: modelCatalog,
		Prompts: registry, Timeout: time.Duration(cfg.Chat.TimeoutSec) * time.Second,
		ChatRequestsPerDay: cfg.Limits.TenantChatRequestsPerDay,
		QuotaResolver:      quotaResolver,
		HistoryTurns:       cfg.Chat.HistoryTurns,
		HistoryTokenLimit:  cfg.Chat.HistoryTokenLimit,
		Metrics:            recorder,
		AnswerPublisher:    publisher,
		AsyncEnabled:       cfg.Answer.AsyncEnabled,
		AnswerLease:        time.Duration(cfg.Answer.LeaseSeconds) * time.Second,
		ToolRuntime:        toolRuntime,
		TableFallback:      tableFallback{tables: ingestionService},
		ToolMaxRounds:      cfg.Chat.ToolMaxRounds,
		ToolMaxCalls:       cfg.Chat.ToolMaxCalls,
		ToolTimeout:        time.Duration(cfg.Chat.ToolTimeoutSec) * time.Second,
	})
	var limiter ratelimit.Limiter = ratelimit.New(cfg.Limits.RateLimitPerMinute)
	if role == RoleAPI && strings.EqualFold(cfg.Limits.RateLimitBackend, "redis") && cfg.RedisTargetConfigured() {
		redisLimiter, err := ratelimit.NewRedisFromOptions(context.Background(), rateLimitRedisOptions(cfg), cfg.Limits.RateLimitPerMinute, slog.Default())
		if err != nil {
			if reader != nil {
				_ = reader.Close()
			}
			_ = publisher.Close()
			_ = authorization.Close()
			closeAll()
			return nil, err
		}
		limiter = redisLimiter
	}
	return &Application{DB: database, MaintenanceDB: maintenance, Identity: identityService, Authorization: authorization, KnowledgeBase: knowledgeBaseService, Ingestion: ingestionService, Index: indexWriter, Tablehouse: tables, DataSources: dataSourceService, Projection: projectionService, Secrets: credentialCipher, Tasks: ingestion.NewTaskInspector(database, publisher), Retrieval: retrievalService, Conversation: conversationService, Models: modelCatalog, Tools: toolRuntime, Embedding: embeddingResolver, Embeddings: embeddingMigrations, Quality: qualityService, Presets: presetResolver, Prompts: registry, Ops: ops.NewService(ops.NewPostgresStore(database)), Tenant: tenant.NewService(database, authorization, quotaResolver), TenantConfig: tenantConfigService, ConfigHealth: configHealthService, ConfigPreview: configPreviewService, Objects: objects, Queue: publisher, Docreader: reader, Limiter: limiter, Chatter: routedChatter}, nil
}

func closeDatabase(database *gorm.DB) {
	if database == nil {
		return
	}
	sqlDB, err := database.DB()
	if err == nil {
		_ = sqlDB.Close()
	}
}

func (a *Application) Close() error {
	if a == nil {
		return nil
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
	if a.DB == nil {
		return nil
	}
	sqlDB, err := a.DB.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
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
