package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hibiken/asynq"
	"github.com/hzc19970630/rag-platform/internal/app"
	"github.com/hzc19970630/rag-platform/internal/buildinfo"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/datasource"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/knowledgeprojection"
	"github.com/hzc19970630/rag-platform/internal/logging"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/outbox"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/queue"
)

func main() {
	if err := runWorker(); err != nil {
		os.Exit(1)
	}
}

func runWorker() error {
	cfg := config.Load()
	logger := logging.New(cfg.LogLevel)
	buildinfo.Log(logger)
	if err := cfg.Validate("worker"); err != nil {
		logger.Error("configuration_invalid", "component", "worker", "error", err)
		return err
	}
	shutdownTracing, err := observability.InitTracing(context.Background(), cfg.OTELExporterEndpoint, cfg.OTELServiceName)
	if err != nil {
		logger.Error("tracing_bootstrap_failed", "component", "worker", "error", err)
		return err
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdownTracing(shutdownCtx)
	}()
	metricsRegistry := observability.New()
	application, err := app.Open(cfg, metricsRegistry, app.RoleWorker)
	if err != nil {
		logger.Error("application_bootstrap_failed", "component", "worker", "error", err)
		return err
	}
	defer application.Close()
	// The worker records ingestion, projection and connector metrics in this
	// process. Without a listener those counters never reach Prometheus, so the
	// same opt-in endpoint as the API is served here as well.
	var metricsServer *http.Server
	if metricsAddr := strings.TrimSpace(cfg.MetricsAddr); metricsAddr != "" {
		metricsServer = &http.Server{
			Addr:              metricsAddr,
			Handler:           observability.HandlerFor(metricsRegistry),
			ReadHeaderTimeout: 5 * time.Second,
			IdleTimeout:       60 * time.Second,
		}
		go func() {
			logger.Info("metrics_listening", "component", "worker", slog.String("address", metricsAddr))
			if err := metricsServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				// Monitoring is auxiliary: a busy metrics port must not stop
				// ingestion or projection work.
				logger.Error("metrics_listener_stopped", "component", "worker", "error", err)
			}
		}()
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.Limits.ShutdownTimeoutSeconds)*time.Second)
			defer cancel()
			_ = metricsServer.Shutdown(shutdownCtx)
		}()
	}
	var healthServer *http.Server
	if healthAddr := strings.TrimSpace(cfg.WorkerHealthAddr); healthAddr != "" {
		healthServer = &http.Server{
			Addr: healthAddr,
			Handler: newWorkerHealthHandler(workerReadinessChecks{
				DatabaseObjects: application.Readiness,
				Redis:           application.RedisReady,
			}),
			ReadHeaderTimeout: 5 * time.Second,
			IdleTimeout:       60 * time.Second,
		}
		go func() {
			logger.Info("worker_health_listening", slog.String("address", healthAddr))
			if err := healthServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("worker_health_listener_stopped", "error", err)
			}
		}()
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.Limits.ShutdownTimeoutSeconds)*time.Second)
			defer cancel()
			_ = healthServer.Shutdown(shutdownCtx)
		}()
	}
	embedder, err := app.NewEmbedder(cfg)
	if err != nil {
		logger.Error("embedding_adapter_invalid", "component", "worker", "error", err)
		return err
	}
	logger.Info("embedding_adapter_ready", "source", cfg.Embedding.Source, "model", cfg.Embedding.Model, "dimension", cfg.Embedding.Dimension)
	chunker, chunkStrategy := buildDefaultChunker(cfg)
	logger.Info("chunking_policy_ready", "strategy", chunkStrategy, "size", cfg.Chunk.Size, "overlap", cfg.Chunk.Overlap, "min_size", cfg.Chunk.MinSize, "markers", len(cfg.Chunk.Markers))
	workerObjects := application.GuardedObjects
	if workerObjects == nil {
		workerObjects = application.Objects
	}
	pipeline := ingestion.NewPipelineWorker(application.DB, workerObjects, application.Docreader, embedder, application.Index, chunker, time.Duration(cfg.TaskTimeoutSeconds)*time.Second)
	if application.LegalHold != nil {
		pipeline.SetLegalHoldGuard(app.NewLegalHoldGuard(application.LegalHold))
	}
	pipeline.SetParseTransport(cfg.StreamChunkBytes, time.Duration(cfg.ParseTimeoutSeconds)*time.Second)
	pipeline.SetEmbeddingBudget(cfg.EmbeddingChunkWarningThreshold, cfg.EmbeddingMaxChunksPerDocument)
	pipeline.SetEmbeddingTimeout(time.Duration(cfg.Embedding.StageTimeoutSec) * time.Second)
	pipeline.SetMetrics(metricsRegistry)
	pipeline.SetChunkingResolver(app.TenantChunkingResolver(application.TenantConfig))
	pipeline.SetEmbeddingResolver(application.Embedding)
	pipeline.SetProjectionTrigger(application.Projection)
	if application.DLP != nil {
		pipeline.SetDLPProcessor(app.NewDLPProcessor(application.DLP))
	}
	if application.Tablehouse != nil {
		pipeline.SetTableMaterializer(application.Tablehouse)
	}
	if application.Chatter != nil || application.Docreader != nil {
		var resolver func(context.Context, string) (string, error)
		var chainResolver func(context.Context, string, string) (modelregistry.VisionRoutePlan, error)
		if application.Models != nil {
			resolver = application.Models.ResolveVisionModel
			chainResolver = application.Models.ResolveVisionChain
		}
		pipeline.SetOCR(
			ingestion.NewVisionOCRTranscriber(ingestion.VisionOCRTranscriberOptions{
				DB:                application.DB,
				Chatter:           application.Chatter,
				Model:             strings.TrimSpace(cfg.Chat.OCRVisionModel),
				ModelResolver:     resolver,
				ChainResolver:     chainResolver,
				Governance:        application.Models,
				OfflineRecognizer: application.Docreader,
				OfflineEngine:     cfg.Chat.OCROfflineEngine,
				OfflineLanguages:  cfg.Chat.OCROfflineLanguages,
				PageTimeout:       time.Duration(cfg.Chat.OCRPageTimeoutSec) * time.Second,
			}),
			time.Duration(cfg.Chat.OCRDocumentTimeoutSec)*time.Second,
		)
		logger.Info("ocr_transcriber_ready",
			"default_model", strings.TrimSpace(cfg.Chat.OCRVisionModel),
			"offline_mode", cfg.Chat.OCROfflineMode,
			"offline_engine", cfg.Chat.OCROfflineEngine,
		)
	}

	rootCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	shutdownTimeout := time.Duration(cfg.Limits.ShutdownTimeoutSeconds) * time.Second

	// Derive background loop context from context.Background() rather than
	// rootCtx so the outbox publishers keep flushing events emitted by
	// in-flight tasks while server.Shutdown() drains.
	bgCtx, cancelBackground := context.WithCancel(context.Background())
	var bgWG sync.WaitGroup
	defer func() {
		drainBackground(cancelBackground, &bgWG, shutdownTimeout, logger)
	}()
	startBG := func(name string, fn func()) {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			backoff := time.Second
			for bgCtx.Err() == nil {
				panicked := false
				func() {
					defer func() {
						if r := recover(); r != nil {
							panicked = true
							logger.Error("worker_bg_panic", "loop", name, "panic", r, "stack", string(debug.Stack()))
						}
					}()
					fn()
				}()
				if !panicked || bgCtx.Err() != nil {
					return
				}
				timer := time.NewTimer(backoff)
				select {
				case <-bgCtx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				backoff *= 2
				if backoff > 30*time.Second {
					backoff = 30 * time.Second
				}
			}
		}()
	}
	outboxDB := application.MaintenanceDB
	if outboxDB == nil {
		outboxDB = application.DB
	}
	startBG("ingestion_outbox", func() {
		ingestion.NewOutboxPublisher(outboxDB, application.Queue, cfg.Limits.OutboxMaxAttempts, cfg.Limits.OutboxBatchSize).WithMetrics(metricsRegistry).Run(bgCtx)
	})
	startBG("datasource_outbox", func() {
		datasource.NewOutboxPublisher(outboxDB, application.Queue, cfg.Limits.OutboxMaxAttempts, cfg.Limits.OutboxBatchSize).WithMetrics(metricsRegistry).Run(bgCtx)
	})
	startBG("projection_outbox", func() {
		knowledgeprojection.NewOutboxPublisher(outboxDB, application.Queue, cfg.Limits.OutboxMaxAttempts, cfg.Limits.OutboxBatchSize).WithMetrics(metricsRegistry).Run(bgCtx)
	})
	startBG("maintenance", func() {
		runMaintenance(bgCtx, application, cfg, logger, metricsRegistry)
	})

	server := asynq.NewServer(queue.AsynqConnOpt(app.QueueRedisOptions(cfg)), asynq.Config{
		Concurrency:     cfg.Limits.WorkerConcurrency,
		ShutdownTimeout: shutdownTimeout,
		// Separate pools keep operator retries and maintenance work from waiting
		// behind a bulk ingestion backlog. The weights are relative.
		Queues: map[string]int{
			queue.QueueIngestion:   10,
			queue.QueueInteractive: 5,
			queue.QueueProjection:  5,
			queue.QueueMaintenance: 1,
		},
		ErrorHandler: asynq.ErrorHandlerFunc(func(ctx context.Context, task *asynq.Task, taskErr error) {
			switch task.Type() {
			case queue.TaskTypeSync:
				recordSyncFailure(logger, application, ctx, task, taskErr)
			case queue.TaskTypeAnswer:
				recordAnswerFailure(logger, application, ctx, task, taskErr)
			case queue.TaskTypeEmbeddingMigration:
				recordEmbeddingMigrationFailure(logger, application, ctx, task, taskErr)
			case queue.TaskTypeEDiscoveryExport:
				recordEDiscoveryExportFailure(logger, application, ctx, task, taskErr)
			default:
				recordDeadLetter(logger, application, ctx, task, taskErr)
			}
		}),
	})
	mux := asynq.NewServeMux()
	newTaskHandlers(pipeline, application, logger, metricsRegistry).register(mux)
	logger.Info("worker_bootstrap_ready", slog.String("redis", strings.Join(cfg.RedisProbeAddrs(), ",")), slog.Int("concurrency", cfg.Limits.WorkerConcurrency))

	if err := server.Start(mux); err != nil {
		logger.Error("worker_stopped", "error", err)
		return err
	}
	<-rootCtx.Done()
	logger.Info("worker_shutting_down")
	shutdownWorkerServer(server.Shutdown, server.Stop, shutdownTimeout, logger)
	return nil
}

func shutdownWorkerServer(shutdown, forceStop func(), timeout time.Duration, logger *slog.Logger) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	done := make(chan struct{})
	go func() {
		shutdown()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		if logger != nil {
			logger.Warn("worker_shutdown_timeout", "timeout_seconds", int(timeout/time.Second))
		}
		if forceStop != nil {
			forceStop()
		}
	}
}

func drainBackground(cancelBackground context.CancelFunc, bgWG *sync.WaitGroup, timeout time.Duration, logger *slog.Logger) {
	if cancelBackground != nil {
		cancelBackground()
	}
	if bgWG == nil {
		return
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	done := make(chan struct{})
	go func() {
		bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		if logger != nil {
			logger.Warn("worker_background_drain_timeout", "timeout_seconds", int(timeout/time.Second))
		}
	}
}

const (
	retentionPurgeInterval    = time.Hour
	retentionPurgeBatchSize   = 1000
	taskHistoryPurgeBatchSize = 200
	retentionPurgeMaxBatches  = 10
	maxMaintenanceTickTimeout = 2 * time.Minute
	maintenanceSubtaskTimeout = 30 * time.Second
)

// buildDefaultChunker defaults to structure- and token-aware chunking unless
// the operator explicitly configured legacy rune-window mode via CHUNK_STRATEGY.
func buildDefaultChunker(cfg config.Config) (ingestion.Chunker, string) {
	strategy := strings.ToLower(strings.TrimSpace(cfg.Chunk.Strategy))
	explicitStrategy := cfg.ChunkEnvKeys != nil && cfg.ChunkEnvKeys["strategy"]
	if strategy == "rune" || (explicitStrategy && strategy == ingestion.StrategyMarkerAwareWindow) {
		c := ingestion.NewRuneChunker(ingestion.RuneChunkerOptions{
			Size:    cfg.Chunk.Size,
			Overlap: cfg.Chunk.Overlap,
			Markers: cfg.Chunk.Markers,
			MinSize: cfg.Chunk.MinSize,
		})
		return c, c.Strategy()
	}
	c := ingestion.NewTokenAwareChunker(ingestion.TokenAwareChunkerOptions{
		ChunkSize:    cfg.Chunk.Size,
		OverlapRunes: cfg.Chunk.Overlap,
		MinRunes:     cfg.Chunk.MinSize,
		Markers:      cfg.Chunk.Markers,
		Strategy:     strategy,
	})
	return c, c.Strategy()
}

func maintenanceTickTimeout(interval time.Duration) time.Duration {
	if interval <= 0 || interval > maxMaintenanceTickTimeout {
		return maxMaintenanceTickTimeout
	}
	return interval
}

func runBoundedMaintenanceTick(ctx context.Context, timeout time.Duration, logger *slog.Logger, fn func(context.Context)) {
	tickCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	fn(tickCtx)
	if errors.Is(tickCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil && logger != nil {
		logger.Warn("maintenance_tick_timeout", "timeout", timeout.String())
	}
}

// purgeInBatches drains at most retentionPurgeMaxBatches batches so a backlog
// shrinks without one long transaction per table.
func purgeInBatches(ctx context.Context, before time.Time, batchSize int, purge func(context.Context, time.Time, int) (int64, error)) (int64, error) {
	var total int64
	for batch := 0; batch < retentionPurgeMaxBatches; batch++ {
		count, err := purge(ctx, before, batchSize)
		if err != nil {
			return total, err
		}
		total += count
		if count < int64(batchSize) {
			break
		}
	}
	return total, nil
}

// runMaintenance performs retention purge and reconciliation on the worker so
// the API request path never pays for it. One replica holds the advisory lock
// for its lifetime and runs every tick; the others skip. If the leader exits,
// PostgreSQL releases the session lock and the next replica takes over on its
// next tick.
func runMaintenance(ctx context.Context, application *app.Application, cfg config.Config, logger *slog.Logger, gauges metrics.Gauge) {
	interval := time.Duration(cfg.Limits.ReconcileIntervalSeconds) * time.Second
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	staleAfter := 5 * time.Minute
	if interval > staleAfter/2 {
		staleAfter = interval
	}
	runner := &maintenanceRunner{application: application, cfg: cfg, logger: logger, staleAfter: staleAfter, gauges: gauges}
	tickTimeout := maintenanceTickTimeout(interval)
	var lock *persistence.SessionLock
	defer func() { lock.Release() }()
	leader := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runBoundedMaintenanceTick(ctx, tickTimeout, logger, func(tickCtx context.Context) {
				runner.collectGauges(tickCtx)
				if !leader {
					acquiredLock, acquired, err := persistence.TrySessionLock(tickCtx, application.DB, maintenanceAdvisoryLockKey)
					if err != nil {
						logger.Error("maintenance_lock_failed", "error", err)
						return
					}
					if !acquired {
						logger.Info("maintenance_lock_skipped")
						return
					}
					lock = acquiredLock
					leader = true
					logger.Info("maintenance_lock_acquired")
				}
				// A database restart closes the lock session and PostgreSQL releases
				// the lock with it; step down so the next tick re-elects a leader.
				if !lock.Healthy(tickCtx) {
					logger.Warn("maintenance_lock_lost")
					lock.Release()
					lock = nil
					leader = false
					return
				}
				runner.tick(tickCtx)
			})
		}
	}
}

// maintenanceAdvisoryLockKey is an arbitrary stable key ("rag_main") shared by
// worker replicas. It must differ from the migration lock.
const maintenanceAdvisoryLockKey int64 = 0x7261675F6D61696E

type maintenanceRunner struct {
	application    *app.Application
	cfg            config.Config
	logger         *slog.Logger
	staleAfter     time.Duration
	subtaskTimeout time.Duration
	gauges         metrics.Gauge

	lastRetentionPurge map[string]time.Time
	lastLDAPSync       time.Time
	projectionCursor   string
}

func (m *maintenanceRunner) runSubtask(parent context.Context, name string, fn func(context.Context)) {
	if parent.Err() != nil {
		return
	}
	timeout := m.subtaskTimeout
	if timeout <= 0 {
		timeout = maintenanceSubtaskTimeout
	}
	subCtx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	fn(subCtx)
	if errors.Is(subCtx.Err(), context.DeadlineExceeded) && parent.Err() == nil && m.logger != nil {
		m.logger.Warn("maintenance_subtask_timeout", "subtask", name, "timeout", timeout.String())
	}
}

type retentionPurgeTarget struct {
	logPrefix string
	batchSize int
	purge     func(context.Context, time.Time, int) (int64, error)
}

type retentionPurgeGroup struct {
	key     string
	days    int
	targets []retentionPurgeTarget
}

// collectGauges publishes deployment-wide backlog as gauges. It runs on every
// replica before leader election because a scrape may target any worker, and
// these values are identical from every process.
func (m *maintenanceRunner) collectGauges(ctx context.Context) {
	if m.gauges == nil {
		return
	}
	if depth, err := m.application.Queue.QueueDepth(ctx); err != nil {
		m.logger.Warn("metrics_queue_depth_failed", "error", err)
	} else {
		for queueName, states := range depth {
			for state, value := range states {
				m.gauges.SetGauge("queue_depth", metrics.Labels("queue", queueName, "state", state), float64(value))
			}
		}
	}
	snapshot, err := m.application.Ops.PlatformSnapshot(ctx, time.Now(), m.cfg.Limits.OutboxMaxAttempts)
	if err != nil {
		m.logger.Warn("metrics_platform_snapshot_failed", "error", err)
		return
	}
	m.gauges.SetGauge("outbox_backlog", nil, float64(snapshot.OutboxBacklog))
	m.gauges.SetGauge("outbox_parked", nil, float64(snapshot.OutboxParked))
	m.gauges.SetGauge("inbox_expired_leases", nil, float64(snapshot.InboxExpiredLeases))
	m.gauges.SetGauge("projection_pending_runs", nil, float64(snapshot.ProjectionPendingRuns))
	m.gauges.SetGauge("projection_lag_seconds", nil, snapshot.ProjectionOldestPendingSeconds)
	if activeSessions, reservedBytes, err := m.application.Ingestion.UploadSessionStats(ctx); err != nil {
		m.logger.Warn("metrics_upload_sessions_failed", "error", err)
	} else {
		m.gauges.SetGauge("upload_sessions_active", nil, float64(activeSessions))
		m.gauges.SetGauge("upload_sessions_reserved_bytes", nil, float64(reservedBytes))
	}
}

func (m *maintenanceRunner) tick(ctx context.Context) {
	application, logger := m.application, m.logger
	m.runSubtask(ctx, "ingestion_purge_expired", func(subCtx context.Context) {
		if purged, err := application.Ingestion.PurgeExpired(subCtx, 50); err != nil {
			logger.Error("maintenance_purge_failed", "error", err)
		} else if purged > 0 {
			logger.Info("maintenance_purge_complete", "purged", purged)
		}
	})
	if application.LegalHold != nil {
		m.runSubtask(ctx, "ediscovery_expire_exports", func(subCtx context.Context) {
			if expiredExports, err := application.LegalHold.ExpireExports(subCtx, 50); err != nil {
				logger.Error("ediscovery_export_expiry_failed", "error", err)
			} else if expiredExports > 0 {
				logger.Info("ediscovery_exports_expired", "exports", expiredExports)
			}
		})
	}
	m.runSubtask(ctx, "upload_session_expire", func(subCtx context.Context) {
		if expiredSessions, err := application.Ingestion.ExpireUploadSessions(subCtx, time.Now(), 50); err != nil {
			logger.Error("upload_session_expiry_failed", "error", err)
		} else if expiredSessions > 0 {
			logger.Warn("upload_sessions_expired", "sessions", expiredSessions)
			if m.gauges != nil {
				m.gauges.SetGauge("upload_sessions_expired_last", nil, float64(expiredSessions))
			}
		}
	})
	m.runSubtask(ctx, "retention_purge", func(subCtx context.Context) {
		m.purgeRetentionTables(subCtx)
	})
	m.runSubtask(ctx, "outbox_purge_published", func(subCtx context.Context) {
		recorder, _ := m.gauges.(metrics.Recorder)
		outboxDB := application.MaintenanceDB
		if outboxDB == nil {
			outboxDB = application.DB
		}
		purger := outbox.New(outbox.Options{DB: outboxDB, Label: "outbox retention", Metrics: recorder})
		if purged, err := purger.PurgePublished(subCtx, 7*24*time.Hour, 500); err != nil {
			logger.Error("outbox_purge_published_failed", "error", err)
		} else if purged > 0 {
			logger.Info("outbox_purge_published_complete", "rows", purged)
		}
	})
	m.runConnectorAndAnswerSweeps(ctx)

	if application.Embeddings != nil {
		m.runSubtask(ctx, "embedding_migration_reconcile", func(subCtx context.Context) {
			if requeued, err := application.Embeddings.ReconcileStalled(subCtx, 5*time.Minute); err != nil {
				logger.Error("embedding_migration_reconcile_failed", "error", err)
			} else if requeued > 0 {
				logger.Info("embedding_migrations_reconciled", "requeued", requeued)
			}
		})
	}

	m.runSubtask(ctx, "ingestion_reconcile", func(subCtx context.Context) {
		report, err := application.Ingestion.Reconcile(subCtx, m.staleAfter)
		if err != nil {
			logger.Error("maintenance_reconcile_failed", "error", err)
		} else if report.DocumentsRepaired+report.VersionsRepaired+int64(report.StagesRequeued+report.PipelinesCancelled)+report.InboxesExpired+report.DeadLettersResolved > 0 {
			logger.Info("maintenance_reconcile_complete",
				"documents_repaired", report.DocumentsRepaired,
				"versions_repaired", report.VersionsRepaired,
				"stages_requeued", report.StagesRequeued,
				"pipelines_cancelled", report.PipelinesCancelled,
				"inboxes_expired", report.InboxesExpired,
				"dead_letters_resolved", report.DeadLettersResolved,
			)
		}
	})
	m.runProjectionAndIdentityPasses(ctx)
}

func (m *maintenanceRunner) purgeRetentionTables(ctx context.Context) {
	if m.lastRetentionPurge == nil {
		m.lastRetentionPurge = map[string]time.Time{}
	}
	usageRetentionDays := m.cfg.Limits.AuditRetentionDays
	if usageRetentionDays > 0 && usageRetentionDays < 90 {
		// Retain at least 90 days of model usage rows when retention is enabled
		// so monthly budget governance summaries are never truncated early.
		usageRetentionDays = 90
	}
	groups := []retentionPurgeGroup{
		{
			key:  "audit",
			days: m.cfg.Limits.AuditRetentionDays,
			targets: []retentionPurgeTarget{
				{logPrefix: "audit", batchSize: retentionPurgeBatchSize, purge: m.application.Authorization.PurgeAuditLogs},
				{logPrefix: "mcp_invocation", batchSize: retentionPurgeBatchSize, purge: m.application.Ops.PurgeMCPInvocations},
			},
		},
		{
			key:  "model_usage",
			days: usageRetentionDays,
			targets: []retentionPurgeTarget{
				{logPrefix: "model_usage", batchSize: retentionPurgeBatchSize, purge: m.application.Models.PurgeUsageEvents},
			},
		},
		{
			key:  "stream_event",
			days: m.cfg.Limits.StreamEventRetentionDays,
			targets: []retentionPurgeTarget{
				{logPrefix: "stream_event", batchSize: retentionPurgeBatchSize, purge: m.application.Conversation.PurgeStreamEvents},
			},
		},
		{
			key:  "task_history",
			days: m.cfg.Limits.TaskHistoryRetentionDays,
			targets: []retentionPurgeTarget{
				{logPrefix: "task_history", batchSize: taskHistoryPurgeBatchSize, purge: m.application.Ingestion.PurgeTaskHistory},
			},
		},
		{
			key:  "upload_session",
			days: m.cfg.Limits.UploadSessionRetentionDays,
			targets: []retentionPurgeTarget{
				{logPrefix: "upload_session", batchSize: retentionPurgeBatchSize, purge: m.application.Ingestion.PurgeUploadSessions},
			},
		},
	}
	for _, group := range groups {
		if group.days <= 0 || time.Since(m.lastRetentionPurge[group.key]) < retentionPurgeInterval {
			continue
		}
		now := time.Now()
		m.lastRetentionPurge[group.key] = now
		cutoff := now.Add(-time.Duration(group.days) * 24 * time.Hour)
		for _, target := range group.targets {
			purged, err := purgeInBatches(ctx, cutoff, target.batchSize, target.purge)
			if err != nil {
				m.logger.Error(target.logPrefix+"_purge_failed", "error", err)
			}
			if purged > 0 {
				m.logger.Info(target.logPrefix+"_purge_complete", "rows", purged, "retention_days", group.days)
			}
		}
	}
}

func (m *maintenanceRunner) runConnectorAndAnswerSweeps(ctx context.Context) {
	m.runSubtask(ctx, "connector_schedule_due", func(subCtx context.Context) {
		if triggered, err := m.application.DataSources.Maintenance().ScheduleDue(subCtx, 20); err != nil {
			m.logger.Error("connector_schedule_failed", "error", err)
		} else if triggered > 0 {
			m.logger.Info("connector_sync_scheduled", "runs", triggered)
		}
	})
	m.runSubtask(ctx, "connector_expire_stale", func(subCtx context.Context) {
		if expired, err := m.application.DataSources.Maintenance().ExpireStaleRuns(subCtx, time.Now()); err != nil {
			m.logger.Error("connector_run_expiry_failed", "error", err)
		} else if expired > 0 {
			m.logger.Warn("connector_runs_expired", "runs", expired)
		}
	})
	// An answer job whose worker disappeared must end with a terminal event,
	// otherwise the HTTP tail (and every reconnect) waits forever.
	m.runSubtask(ctx, "answer_sweep_stale", func(subCtx context.Context) {
		if staleAnswers, err := m.application.Conversation.SweepStaleAnswers(subCtx, time.Now(), 100); err != nil {
			m.logger.Error("answer_job_sweep_failed", "error", err)
		} else if staleAnswers > 0 {
			m.logger.Warn("answer_jobs_expired", "jobs", staleAnswers)
		}
	})
}

func (m *maintenanceRunner) runProjectionAndIdentityPasses(ctx context.Context) {
	m.runSubtask(ctx, "projection_schedule_pending", func(subCtx context.Context) {
		if scheduled, err := m.application.Projection.SchedulePendingChanges(subCtx, 50); err != nil {
			m.logger.Error("projection_batch_schedule_failed", "error", err)
		} else if scheduled > 0 {
			m.logger.Info("projection_batch_scheduled", "runs", scheduled)
		}
	})
	m.runSubtask(ctx, "projection_schedule_missing", func(subCtx context.Context) {
		if scheduled, nextCursor, err := m.application.Projection.ScheduleMissing(subCtx, 20, m.projectionCursor); err != nil {
			m.logger.Error("projection_schedule_failed", "error", err)
		} else {
			m.projectionCursor = nextCursor
			if scheduled > 0 {
				m.logger.Info("projection_scheduled", "runs", scheduled)
			}
		}
	})
	if m.cfg.Auth.LDAP.Enabled && m.cfg.Auth.LDAP.SyncIntervalSeconds > 0 &&
		time.Since(m.lastLDAPSync) >= time.Duration(m.cfg.Auth.LDAP.SyncIntervalSeconds)*time.Second {
		m.lastLDAPSync = time.Now()
		m.runSubtask(ctx, "ldap_sync", func(subCtx context.Context) {
			if result, err := m.application.Identity.SyncLDAP(subCtx); err != nil {
				m.logger.Error("ldap_sync_failed", "error", err)
			} else {
				m.logger.Info("ldap_sync_complete", "users", result.Users, "created", result.Created, "updated", result.Updated, "removed", result.Removed)
			}
		})
	}
	m.runSubtask(ctx, "projection_reconcile", func(subCtx context.Context) {
		if reconciled, err := m.application.Projection.Reconcile(subCtx); err != nil {
			m.logger.Error("projection_reconcile_failed", "error", err)
		} else if reconciled > 0 {
			m.logger.Info("projection_reconciled", "rows", reconciled)
		}
	})
	m.runSubtask(ctx, "projection_cache_purge", func(subCtx context.Context) {
		if purged, err := m.application.Projection.PurgeGenerationCache(subCtx, 500); err != nil {
			m.logger.Error("projection_cache_purge_failed", "error", err)
		} else if purged > 0 {
			m.logger.Info("projection_cache_purged", "rows", purged)
		}
	})
}
