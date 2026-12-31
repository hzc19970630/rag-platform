package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hibiken/asynq"
	"github.com/hzc19970630/rag-platform/contracts/tasks"
	"github.com/hzc19970630/rag-platform/internal/app"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
	"github.com/hzc19970630/rag-platform/internal/contracts/projectioncache"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/datasource"
	"github.com/hzc19970630/rag-platform/internal/embeddingmigration"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/knowledgeprojection"
	"github.com/hzc19970630/rag-platform/internal/legalhold"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/queue"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
	"github.com/hzc19970630/rag-platform/internal/tenantconfig"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openWorkerTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.KnowledgeBase{}, &models.EmbeddingMigration{}, &models.ChunkEmbedding{}, &models.EDiscoveryExport{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestWrapTerminalErrorAndHandlersSkipRetry(t *testing.T) {
	if got := wrapTerminalError(nil); got != nil {
		t.Fatalf("wrapTerminalError(nil) = %v, want nil", got)
	}
	transient := errors.New("temporary timeout")
	if got := wrapTerminalError(transient); errors.Is(got, asynq.SkipRetry) || got != transient {
		t.Fatalf("transient error must not skip retry: %v", got)
	}
	terminal := apperror.Terminalf("bad_input", "invalid payload")
	wrapped := wrapTerminalError(terminal)
	if !errors.Is(wrapped, asynq.SkipRetry) {
		t.Fatalf("terminal error must wrap asynq.SkipRetry: %v", wrapped)
	}
	if !apperror.IsTerminal(wrapped) {
		t.Fatalf("wrapped terminal error must preserve apperror.IsTerminal: %v", wrapped)
	}
	if term, ok := apperror.AsTerminal(wrapped); !ok || term.Code != "bad_input" {
		t.Fatalf("wrapped terminal error must preserve code, got %+v ok=%v", term, ok)
	}

	handlers := newTaskHandlers(nil, &app.Application{}, discardLogger(), nil)

	exportPayload, _ := json.Marshal(tasks.EDiscoveryExport{TenantID: "t1", ExportID: "ed-1"})
	exportErr := handlers.ediscoveryExport(context.Background(), asynq.NewTask(queue.TaskTypeEDiscoveryExport, exportPayload))
	if !errors.Is(exportErr, asynq.SkipRetry) || !apperror.IsTerminal(exportErr) {
		t.Fatalf("ediscoveryExport terminal error must map to SkipRetry, got %v", exportErr)
	}

	migPayload, _ := json.Marshal(tasks.EmbeddingMigration{TenantID: "t1", MigrationID: "emig-1"})
	migErr := handlers.embeddingMigration(context.Background(), asynq.NewTask(queue.TaskTypeEmbeddingMigration, migPayload))
	if !errors.Is(migErr, asynq.SkipRetry) || !apperror.IsTerminal(migErr) {
		t.Fatalf("embeddingMigration terminal error must map to SkipRetry, got %v", migErr)
	}
}

func TestRecordEmbeddingMigrationFailurePersistsTerminalState(t *testing.T) {
	db := openWorkerTestDB(t)
	now := time.Now().UTC()
	for _, row := range []models.EmbeddingMigration{
		{ID: "emig-active", TenantID: "t1", KnowledgeBaseID: "kb1", Status: embeddingmigration.StatusReembedding, SourceModel: "m1", SourceDimension: 4, TargetModel: "m2", TargetDimension: 4, CreatedAt: now, UpdatedAt: now},
		{ID: "emig-ready", TenantID: "t1", KnowledgeBaseID: "kb2", Status: embeddingmigration.StatusReady, SourceModel: "m1", SourceDimension: 4, TargetModel: "m2", TargetDimension: 4, CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(&row).Error; err != nil {
			t.Fatalf("seed %s: %v", row.ID, err)
		}
	}
	if err := db.Create(&models.ChunkEmbedding{
		ChunkID: "c-partial", TenantID: "t1", KnowledgeBaseID: "kb1",
		Model: "m2", Dimension: 4, Embedding: "vec", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed partial chunk embedding: %v", err)
	}
	migSvc, err := embeddingmigration.NewService(embeddingmigration.Options{
		DB: db, Authz: stubMigAuthz{}, Models: stubMigModels{}, EmbedderFactory: stubMigFactory{},
		Writer: stubMigWriter{}, Indexer: stubMigIndexer{}, Publisher: &stubMigPublisher{},
	})
	if err != nil {
		t.Fatalf("embeddingmigration.NewService: %v", err)
	}
	application := &app.Application{DB: db, Embeddings: migSvc}
	payload, _ := json.Marshal(tasks.EmbeddingMigration{TenantID: "t1", MigrationID: "emig-active"})
	task := asynq.NewTask(queue.TaskTypeEmbeddingMigration, payload)

	// Retryable error with remaining retry budget must NOT mark the migration failed yet.
	recordEmbeddingMigrationFailure(discardLogger(), application, context.Background(), task, errors.New("redis blip"))
	var active models.EmbeddingMigration
	if err := db.Where("id = ?", "emig-active").Take(&active).Error; err != nil {
		t.Fatalf("load active: %v", err)
	}
	if active.Status != embeddingmigration.StatusReembedding {
		t.Fatalf("non-exhausted retryable failure changed status to %q", active.Status)
	}

	// Terminal error (SkipRetry) must persist failed status, code, message and finished_at.
	termErr := wrapTerminalError(apperror.Terminalf("dimension_mismatch", "provider returned 8 dimensions"))
	recordEmbeddingMigrationFailure(discardLogger(), application, context.Background(), task, termErr)
	if err := db.Where("id = ?", "emig-active").Take(&active).Error; err != nil {
		t.Fatalf("reload active: %v", err)
	}
	if active.Status != embeddingmigration.StatusFailed || active.ErrorCode != "dimension_mismatch" || active.FinishedAt == nil {
		t.Fatalf("expected failed migration row, got %+v", active)
	}
	var leftoverVariants int64
	if err := db.Model(&models.ChunkEmbedding{}).Where("knowledge_base_id = ? AND model = ?", "kb1", "m2").Count(&leftoverVariants).Error; err != nil {
		t.Fatalf("count partial variants: %v", err)
	}
	if leftoverVariants != 0 {
		t.Fatalf("expected MarkFailed to clean up partial target variants, found %d", leftoverVariants)
	}

	// Ready migration must never be overwritten to failed by a late/duplicate failure.
	readyPayload, _ := json.Marshal(tasks.EmbeddingMigration{TenantID: "t1", MigrationID: "emig-ready"})
	readyTask := asynq.NewTask(queue.TaskTypeEmbeddingMigration, readyPayload)
	recordEmbeddingMigrationFailure(discardLogger(), application, context.Background(), readyTask, termErr)
	var ready models.EmbeddingMigration
	if err := db.Where("id = ?", "emig-ready").Take(&ready).Error; err != nil {
		t.Fatalf("reload ready: %v", err)
	}
	if ready.Status != embeddingmigration.StatusReady {
		t.Fatalf("ready migration must stay ready, got %q", ready.Status)
	}
}

func TestRecordEDiscoveryExportFailurePersistsTerminalState(t *testing.T) {
	db := openWorkerTestDB(t)
	now := time.Now().UTC()
	for _, row := range []models.EDiscoveryExport{
		{ID: "ed-queued", TenantID: "t1", Status: legalhold.ExportStatusQueued, RequestedBy: "u1", CreatedAt: now, UpdatedAt: now},
		{ID: "ed-completed", TenantID: "t1", Status: legalhold.ExportStatusCompleted, RequestedBy: "u1", CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(&row).Error; err != nil {
			t.Fatalf("seed %s: %v", row.ID, err)
		}
	}
	application := &app.Application{DB: db}
	payload, _ := json.Marshal(tasks.EDiscoveryExport{TenantID: "t1", ExportID: "ed-queued"})
	task := asynq.NewTask(queue.TaskTypeEDiscoveryExport, payload)

	// Non-exhausted transient failure leaves QUEUED untouched.
	recordEDiscoveryExportFailure(discardLogger(), application, context.Background(), task, errors.New("temporary s3 error"))
	var queued models.EDiscoveryExport
	if err := db.Where("id = ?", "ed-queued").Take(&queued).Error; err != nil {
		t.Fatalf("load queued: %v", err)
	}
	if queued.Status != legalhold.ExportStatusQueued {
		t.Fatalf("non-exhausted retryable failure changed status to %q", queued.Status)
	}

	// Terminal failure marks QUEUED row FAILED with code and message.
	termErr := wrapTerminalError(apperror.Terminalf("ediscovery_unavailable", "legal hold disabled"))
	recordEDiscoveryExportFailure(discardLogger(), application, context.Background(), task, termErr)
	if err := db.Where("id = ?", "ed-queued").Take(&queued).Error; err != nil {
		t.Fatalf("reload queued: %v", err)
	}
	if queued.Status != legalhold.ExportStatusFailed || queued.ErrorCode != "ediscovery_unavailable" || queued.ErrorMessage == "" {
		t.Fatalf("expected failed export row, got %+v", queued)
	}

	// Completed export must never be overwritten to FAILED.
	donePayload, _ := json.Marshal(tasks.EDiscoveryExport{TenantID: "t1", ExportID: "ed-completed"})
	doneTask := asynq.NewTask(queue.TaskTypeEDiscoveryExport, donePayload)
	recordEDiscoveryExportFailure(discardLogger(), application, context.Background(), doneTask, termErr)
	var completed models.EDiscoveryExport
	if err := db.Where("id = ?", "ed-completed").Take(&completed).Error; err != nil {
		t.Fatalf("reload completed: %v", err)
	}
	if completed.Status != legalhold.ExportStatusCompleted {
		t.Fatalf("completed export must stay COMPLETED, got %q", completed.Status)
	}
}

func TestShutdownOrderKeepsBackgroundAliveDuringServerDrain(t *testing.T) {
	bgCtx, cancelBackground := context.WithCancel(context.Background())
	var bgWG sync.WaitGroup
	var bgAliveDuringDrain atomic.Bool
	var bgExited atomic.Bool

	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		<-bgCtx.Done()
		bgExited.Store(true)
	}()

	shutdownWorkerServer(func() {
		time.Sleep(40 * time.Millisecond)
		bgAliveDuringDrain.Store(bgCtx.Err() == nil && !bgExited.Load())
	}, nil, time.Second, discardLogger())

	if !bgAliveDuringDrain.Load() {
		t.Fatal("background outbox context must stay alive until server.Shutdown completes")
	}

	drainBackground(cancelBackground, &bgWG, time.Second, discardLogger())
	if !bgExited.Load() {
		t.Fatal("background goroutine must exit cleanly during drainBackground")
	}

	// Verify forceStop fires when server.Shutdown exceeds timeout.
	var forced atomic.Bool
	unblock := make(chan struct{})
	shutdownWorkerServer(func() { <-unblock }, func() { forced.Store(true) }, 40*time.Millisecond, discardLogger())
	close(unblock)
	if !forced.Load() {
		t.Fatal("expected forceStop when shutdown exceeds timeout")
	}
}

func TestMaintenanceTickTimeoutBoundsHungSubtask(t *testing.T) {
	if got := maintenanceTickTimeout(0); got != maxMaintenanceTickTimeout {
		t.Fatalf("maintenanceTickTimeout(0) = %v, want %v", got, maxMaintenanceTickTimeout)
	}
	if got := maintenanceTickTimeout(30 * time.Second); got != 30*time.Second {
		t.Fatalf("maintenanceTickTimeout(30s) = %v, want 30s", got)
	}
	if got := maintenanceTickTimeout(10 * time.Minute); got != maxMaintenanceTickTimeout {
		t.Fatalf("maintenanceTickTimeout(10m) = %v, want %v", got, maxMaintenanceTickTimeout)
	}

	parentCtx := context.Background()
	started := time.Now()
	var tickErr error
	runBoundedMaintenanceTick(parentCtx, 50*time.Millisecond, discardLogger(), func(tickCtx context.Context) {
		<-tickCtx.Done()
		tickErr = tickCtx.Err()
	})
	elapsed := time.Since(started)
	if !errors.Is(tickErr, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded for hung tick, got %v", tickErr)
	}
	if elapsed > time.Second {
		t.Fatalf("hung maintenance tick ran for %v", elapsed)
	}
	if parentCtx.Err() != nil {
		t.Fatalf("parent context must stay healthy after a single tick timeout: %v", parentCtx.Err())
	}
}

type stubMigPublisher struct {
	mu       sync.Mutex
	enqueued []string
}

func (p *stubMigPublisher) EnqueueEmbeddingMigration(_ context.Context, _, migrationID string, _ int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.enqueued = append(p.enqueued, migrationID)
	return nil
}

type stubMigAuthz struct{}

func (stubMigAuthz) AuthorizeResource(context.Context, authz.Principal, authz.ResourceTarget, string) (bool, error) {
	return true, nil
}

type stubMigModels struct{}

func (stubMigModels) ResolveEmbeddingModel(context.Context, string, string) (embedding.Binding, error) {
	return embedding.Binding{Model: "m2", Dimension: 4}, nil
}

type stubMigFactory struct{}

func (stubMigFactory) EmbedderForModel(context.Context, string, string) (embedding.Binding, embedding.Embedder, error) {
	return embedding.Binding{Model: "m2", Dimension: 4}, nil, nil
}

type stubMigWriter struct{}

func (stubMigWriter) WriteVariants(context.Context, string, []embeddingmigration.VariantRecord) error {
	return nil
}

type stubMigIndexer struct{}

func (stubMigIndexer) EnsureIndex(context.Context, int) error { return nil }

type stubProjectionCache struct {
	purgeCalls int
}

func (*stubProjectionCache) Get(context.Context, projectioncache.Key) ([]byte, bool, error) {
	return nil, false, nil
}
func (*stubProjectionCache) Put(context.Context, projectioncache.Key, []byte) error { return nil }
func (*stubProjectionCache) DeleteScope(context.Context, string, string, string) error {
	return nil
}
func (c *stubProjectionCache) PurgeOrphans(context.Context, int) (int64, error) {
	c.purgeCalls++
	return 1, nil
}

func TestMaintenanceTickReconcilesStalledMigrationsAndDoesNotStarveProjectionOnIngestionError(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.EmbeddingMigration{},
		&models.Connector{}, &models.SyncRun{},
		&models.AnswerJob{},
		&models.UploadSession{},
		&models.Document{},
		&models.KnowledgeBase{}, &models.EvidencePackage{},
		&models.ProjectionChange{}, &models.KnowledgeProjectionState{}, &models.ProjectionRun{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	staleTime := time.Now().UTC().Add(-10 * time.Minute)
	if err := db.Create(&models.EmbeddingMigration{
		ID: "emig-stalled", TenantID: "t1", KnowledgeBaseID: "kb1",
		SourceModel: "m1", SourceDimension: 4, TargetModel: "m2", TargetDimension: 4,
		Status:    embeddingmigration.StatusReembedding,
		CreatedAt: staleTime, UpdatedAt: staleTime,
	}).Error; err != nil {
		t.Fatalf("seed stalled migration: %v", err)
	}

	// Intentionally omit pipeline_runs / stage_runs tables so application.Ingestion.Reconcile returns an error!
	migPub := &stubMigPublisher{}
	migSvc, err := embeddingmigration.NewService(embeddingmigration.Options{
		DB: db, Authz: stubMigAuthz{}, Models: stubMigModels{}, EmbedderFactory: stubMigFactory{},
		Writer: stubMigWriter{}, Indexer: stubMigIndexer{}, Publisher: migPub,
	})
	if err != nil {
		t.Fatalf("embeddingmigration.NewService: %v", err)
	}
	cipher, _ := secrets.NewCipher("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	ingSvc := ingestion.NewService(db, nil, nil, nil, 1<<20, 30, ingestion.Quota{})
	dsSvc := datasource.NewService(db, nil, cipher, ingSvc, datasource.FetchOptions{}, 0)
	convSvc := conversation.NewService(conversation.Options{Stores: conversation.NewPostgresStores(db)})
	projCache := &stubProjectionCache{}
	projSvc := knowledgeprojection.NewService(knowledgeprojection.Options{DB: db, Cache: projCache})

	runner := &maintenanceRunner{
		application: &app.Application{
			DB:           db,
			Ingestion:    ingSvc,
			Embeddings:   migSvc,
			DataSources:  dsSvc,
			Conversation: convSvc,
			Projection:   projSvc,
		},
		cfg:        config.Config{},
		logger:     discardLogger(),
		staleAfter: 5 * time.Minute,
	}

	runner.tick(context.Background())

	// 1. Stalled embedding migration was reconciled & requeued.
	if len(migPub.enqueued) != 1 || migPub.enqueued[0] != "emig-stalled" {
		t.Fatalf("expected stalled migration emig-stalled to be requeued, got %v", migPub.enqueued)
	}
	// 2. Projection pass STILL ran despite Ingestion.Reconcile failing.
	if projCache.purgeCalls != 1 {
		t.Fatalf("expected runProjectionAndIdentityPasses to run despite Ingestion.Reconcile error, purgeCalls=%d", projCache.purgeCalls)
	}
}

func TestBuildDefaultChunkerDefaultsToTokenAwareUnlessExplicitRune(t *testing.T) {
	// Default config (CHUNK_STRATEGY unset) must select TokenAwareChunker.
	defaultCfg := config.LoadFrom(func(string) (string, bool) { return "", false })
	ch, strat := buildDefaultChunker(defaultCfg)
	if _, ok := ch.(ingestion.TokenAwareChunker); !ok || strat != ingestion.StrategyTokenAware {
		t.Fatalf("default chunker = %T (%q), want TokenAwareChunker (%q)", ch, strat, ingestion.StrategyTokenAware)
	}

	// Explicit CHUNK_STRATEGY=marker_aware_window selects RuneChunker.
	runeCfg := config.LoadFrom(func(key string) (string, bool) {
		if key == "CHUNK_STRATEGY" {
			return ingestion.StrategyMarkerAwareWindow, true
		}
		return "", false
	})
	rch, rstrat := buildDefaultChunker(runeCfg)
	if _, ok := rch.(ingestion.RuneChunker); !ok || rstrat != ingestion.StrategyMarkerAwareWindow {
		t.Fatalf("explicit rune chunker = %T (%q), want RuneChunker (%q)", rch, rstrat, ingestion.StrategyMarkerAwareWindow)
	}

	// Explicit CHUNK_STRATEGY=hierarchical selects TokenAwareChunker in hierarchical mode.
	hierCfg := config.LoadFrom(func(key string) (string, bool) {
		if key == "CHUNK_STRATEGY" {
			return ingestion.StrategyHierarchical, true
		}
		return "", false
	})
	hch, hstrat := buildDefaultChunker(hierCfg)
	if _, ok := hch.(ingestion.TokenAwareChunker); !ok || hstrat != ingestion.StrategyHierarchical {
		t.Fatalf("hierarchical chunker = %T (%q), want TokenAwareChunker (%q)", hch, hstrat, ingestion.StrategyHierarchical)
	}

	// Parity check: buildDefaultChunker must match app.ChunkerForPolicy for every strategy.
	for _, strategy := range []string{"", ingestion.StrategyTokenAware, ingestion.StrategyHierarchical, ingestion.StrategyMarkerAwareWindow, "rune"} {
		cfg := config.LoadFrom(func(key string) (string, bool) {
			if key == "CHUNK_STRATEGY" && strategy != "" {
				return strategy, true
			}
			return "", false
		})
		workerCh, workerStrat := buildDefaultChunker(cfg)
		appCh, appStrat := app.ChunkerForPolicy(tenantconfig.ChunkPolicy{
			Strategy: cfg.Chunk.Strategy,
			Size:     cfg.Chunk.Size,
			Overlap:  cfg.Chunk.Overlap,
			MinSize:  cfg.Chunk.MinSize,
			Markers:  cfg.Chunk.Markers,
		})
		if workerStrat != appStrat || fmt.Sprintf("%T", workerCh) != fmt.Sprintf("%T", appCh) {
			t.Fatalf("strategy %q diverged: worker=%T(%q) app=%T(%q)", strategy, workerCh, workerStrat, appCh, appStrat)
		}
	}
}

func TestMaintenanceSubtaskTimeoutIsolatesHungTask(t *testing.T) {
	runner := &maintenanceRunner{
		logger:         discardLogger(),
		subtaskTimeout: 40 * time.Millisecond,
	}
	parentCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// First subtask hangs until its 40ms sub-timeout fires.
	var firstErr error
	runner.runSubtask(parentCtx, "slow_retention", func(subCtx context.Context) {
		<-subCtx.Done()
		firstErr = subCtx.Err()
	})
	if !errors.Is(firstErr, context.DeadlineExceeded) {
		t.Fatalf("expected slow subtask to hit DeadlineExceeded, got %v", firstErr)
	}

	// Subsequent subtask must still receive a fresh, non-expired context!
	secondRan := false
	runner.runSubtask(parentCtx, "ingestion_reconcile", func(subCtx context.Context) {
		if subCtx.Err() == nil {
			secondRan = true
		}
	})
	if !secondRan {
		t.Fatal("subsequent maintenance subtask was starved after earlier subtask timed out")
	}
}

func TestCorruptTaskPayloadsSkipRetry(t *testing.T) {
	handlers := newTaskHandlers(nil, &app.Application{}, discardLogger(), nil)
	bad := []byte("{not-json")
	cases := []struct {
		name string
		fn   func(context.Context, *asynq.Task) error
		typ  string
	}{
		{"ediscovery", handlers.ediscoveryExport, queue.TaskTypeEDiscoveryExport},
		{"embedding_migration", handlers.embeddingMigration, queue.TaskTypeEmbeddingMigration},
		{"answer", handlers.answer, queue.TaskTypeAnswer},
		{"ingest", handlers.ingest, queue.TaskTypeIngestion},
		{"sync", handlers.sync, queue.TaskTypeSync},
		{"wiki", handlers.wiki, queue.TaskTypeWiki},
		{"relation", handlers.relation, queue.TaskTypeRelation},
	}
	for _, tc := range cases {
		err := tc.fn(context.Background(), asynq.NewTask(tc.typ, bad))
		if !errors.Is(err, asynq.SkipRetry) {
			t.Fatalf("%s corrupt JSON error = %v, want wrapped asynq.SkipRetry", tc.name, err)
		}
	}
}
