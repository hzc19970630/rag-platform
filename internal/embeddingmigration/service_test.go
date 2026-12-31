package embeddingmigration

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hibiken/asynq"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type allowAuthz struct{ allowed bool }

func (a allowAuthz) AuthorizeResource(context.Context, authz.Principal, authz.ResourceTarget, string) (bool, error) {
	return a.allowed, nil
}

type fixedCatalog struct {
	binding embedding.Binding
	err     error
}

func (c fixedCatalog) ResolveEmbeddingModel(context.Context, string, string) (embedding.Binding, error) {
	return c.binding, c.err
}

type testEmbedder struct {
	name      string
	dimension int
}

func (e testEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = make([]float32, e.dimension)
	}
	return vectors, nil
}
func (e testEmbedder) Dimension() int { return e.dimension }
func (e testEmbedder) Name() string   { return e.name }

type testFactory struct{ embedder testEmbedder }

func (f testFactory) EmbedderForModel(context.Context, string, string) (embedding.Binding, embedding.Embedder, error) {
	return embedding.Binding{Model: f.embedder.name, Dimension: f.embedder.dimension}, f.embedder, nil
}

type dbWriter struct {
	db     *gorm.DB
	models []string
	rows   int
}

func (w *dbWriter) WriteVariants(_ context.Context, model string, records []VariantRecord) error {
	w.models = append(w.models, model)
	for _, record := range records {
		row := models.ChunkEmbedding{
			ChunkID: record.ChunkID, TenantID: record.TenantID, KnowledgeBaseID: record.KnowledgeBaseID,
			Model: model, Dimension: record.Dimension, Embedding: "vec",
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		if err := w.db.Create(&row).Error; err != nil {
			return err
		}
	}
	w.rows += len(records)
	return nil
}

type testIndexer struct{ dimensions []int }

func (i *testIndexer) EnsureIndex(_ context.Context, dimension int) error {
	i.dimensions = append(i.dimensions, dimension)
	return nil
}

type testPublisher struct{ attempts []int }

func (p *testPublisher) EnqueueEmbeddingMigration(_ context.Context, _, _ string, attempt int) error {
	p.attempts = append(p.attempts, attempt)
	return nil
}

func openTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := "file:" + filepath.Join(t.TempDir(), "migration.db")
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(&models.KnowledgeBase{}, &models.Chunk{}, &models.ChunkEmbedding{},
		&models.EmbeddingMigration{}, &models.AuditLog{}); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}
	return db
}

func seedMigrationFixture(t *testing.T, db *gorm.DB, chunkCount int) {
	t.Helper()
	now := time.Now().UTC()
	kb := models.KnowledgeBase{
		ID: "kb-1", TenantID: "tenant-1", OwnerID: "owner", Name: "KB", ACLVersion: 1,
		RetrievalConfig: "{}", IndexingStrategy: "{}",
		EmbeddingModel: "source-embed", EmbeddingDimension: 4, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&kb).Error; err != nil {
		t.Fatalf("create knowledge base: %v", err)
	}
	for i := 0; i < chunkCount; i++ {
		chunk := models.Chunk{
			ID: "chunk-" + string(rune('a'+i)), TenantID: "tenant-1", KnowledgeBaseID: "kb-1",
			DocumentVersionID: "version-1", ParentID: "parent-1", Ordinal: i, Content: "text",
			ContentHash: "hash", Embedding: "vec", EmbeddingDimension: 4,
			Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now,
		}
		if err := db.Create(&chunk).Error; err != nil {
			t.Fatalf("create chunk: %v", err)
		}
	}
}

func newTestService(t *testing.T, db *gorm.DB, allowed bool) (*Service, *testIndexer, *testPublisher, *dbWriter) {
	t.Helper()
	indexer := &testIndexer{}
	publisher := &testPublisher{}
	writer := &dbWriter{db: db}
	service, err := NewService(Options{
		DB: db, Authz: allowAuthz{allowed: allowed},
		Models:          fixedCatalog{binding: embedding.Binding{Model: "target-embed", Dimension: 8}},
		EmbedderFactory: testFactory{embedder: testEmbedder{name: "target-embed", dimension: 8}},
		Writer:          writer, Indexer: indexer, Publisher: publisher, BatchSize: 1,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return service, indexer, publisher, writer
}

func TestMigrationBuildsVerifiesAndCutsOver(t *testing.T) {
	db := openTestDB(t)
	seedMigrationFixture(t, db, 2)
	service, indexer, publisher, writer := newTestService(t, db, true)
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}
	ctx := context.Background()

	job, err := service.Start(ctx, principal, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if job.Status != StatusPending || job.TotalChunks != 2 {
		t.Fatalf("unexpected job: %+v", job)
	}
	if len(publisher.attempts) != 1 {
		t.Fatalf("start must enqueue the first step: %v", publisher.attempts)
	}

	for i := 0; i < 6; i++ {
		if err := service.Step(ctx, job.ID); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		job, err = service.load(ctx, job.ID)
		if err != nil {
			t.Fatalf("load job: %v", err)
		}
		if job.Status == StatusReady {
			break
		}
	}
	if job.Status != StatusReady {
		t.Fatalf("expected ready, got %s", job.Status)
	}
	if len(indexer.dimensions) != 1 || indexer.dimensions[0] != 8 {
		t.Fatalf("target index was not ensured: %v", indexer.dimensions)
	}
	if writer.rows != 2 {
		t.Fatalf("expected two variant rows, got %d", writer.rows)
	}

	cut, err := service.Cutover(ctx, principal, "kb-1", job.ID)
	if err != nil {
		t.Fatalf("cutover: %v", err)
	}
	if cut.Status != StatusCutover {
		t.Fatalf("unexpected cutover status: %s", cut.Status)
	}
	var kb models.KnowledgeBase
	if err := db.Where("id = ?", "kb-1").First(&kb).Error; err != nil {
		t.Fatalf("load knowledge base: %v", err)
	}
	if kb.EmbeddingModel != "target-embed" || kb.EmbeddingDimension != 8 {
		t.Fatalf("binding did not switch: %s/%d", kb.EmbeddingModel, kb.EmbeddingDimension)
	}

	rolled, err := service.Rollback(ctx, principal, "kb-1", job.ID)
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if rolled.Status != StatusRolledBack {
		t.Fatalf("unexpected rollback status: %s", rolled.Status)
	}
	if err := db.Where("id = ?", "kb-1").First(&kb).Error; err != nil {
		t.Fatalf("reload knowledge base: %v", err)
	}
	if kb.EmbeddingModel != "source-embed" || kb.EmbeddingDimension != 4 {
		t.Fatalf("rollback did not restore the binding: %s/%d", kb.EmbeddingModel, kb.EmbeddingDimension)
	}
}

func TestCancelRemovesTargetAndKeepsSource(t *testing.T) {
	db := openTestDB(t)
	seedMigrationFixture(t, db, 1)
	service, _, _, writer := newTestService(t, db, true)
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}
	ctx := context.Background()
	job, err := service.Start(ctx, principal, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := service.Step(ctx, job.ID); err != nil { // build index -> reembedding
		t.Fatalf("step pending: %v", err)
	}
	if err := service.Step(ctx, job.ID); err != nil { // write target variant
		t.Fatalf("step reembedding: %v", err)
	}
	if writer.rows != 1 {
		t.Fatalf("expected one target row, got %d", writer.rows)
	}
	cancelled, err := service.Cancel(ctx, principal, "kb-1", job.ID)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if cancelled.Status != StatusCancelled {
		t.Fatalf("unexpected status: %s", cancelled.Status)
	}
	var count int64
	if err := db.Model(&models.ChunkEmbedding{}).Where("model = ?", "target-embed").Count(&count).Error; err != nil {
		t.Fatalf("count target rows: %v", err)
	}
	if count != 0 {
		t.Fatalf("cancel must remove target rows, found %d", count)
	}
	var kb models.KnowledgeBase
	if err := db.Where("id = ?", "kb-1").First(&kb).Error; err != nil {
		t.Fatalf("load knowledge base: %v", err)
	}
	if kb.EmbeddingModel != "source-embed" {
		t.Fatalf("cancel must not change the binding, got %s", kb.EmbeddingModel)
	}
}

func TestWritePermissionIsRequired(t *testing.T) {
	db := openTestDB(t)
	seedMigrationFixture(t, db, 0)
	service, _, _, _ := newTestService(t, db, false)
	if _, err := service.Start(context.Background(), authz.Principal{SubjectID: "viewer", TenantID: "tenant-1"}, "kb-1", "target-embed"); err == nil {
		t.Fatal("expected forbidden")
	}
}

// asynqStrictQueuePublisher mirrors Asynq's TaskID uniqueness guarantee:
// while a task with ID "migrationID:attempt" is active or queued, enqueuing the
// same TaskID returns asynq.ErrTaskIDConflict (which queue.Publisher swallows
// and previously caused a permanent stall after batch 1).
type asynqStrictQueuePublisher struct {
	mu       sync.Mutex
	activeID string
	queued   []string
	seenIDs  map[string]bool
	swallow  bool
}

func (p *asynqStrictQueuePublisher) EnqueueEmbeddingMigration(_ context.Context, _, migrationID string, attempt int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	taskID := migrationID + ":" + strconv.Itoa(attempt)
	if p.activeID == taskID || p.seenIDs[taskID] {
		if p.swallow {
			return nil
		}
		return fmt.Errorf("enqueue %s: %w", taskID, asynq.ErrTaskIDConflict)
	}
	if p.seenIDs == nil {
		p.seenIDs = map[string]bool{}
	}
	p.seenIDs[taskID] = true
	p.queued = append(p.queued, taskID)
	return nil
}

func (p *asynqStrictQueuePublisher) popNext() (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.queued) == 0 {
		return "", false
	}
	id := p.queued[0]
	p.queued = p.queued[1:]
	p.activeID = id
	return id, true
}

func (p *asynqStrictQueuePublisher) finishActive() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.activeID = ""
}

func TestMigrationCompletesMultiBatchWithoutAsynqTaskIDCollision(t *testing.T) {
	db := openTestDB(t)
	seedMigrationFixture(t, db, 4) // 4 chunks with BatchSize=1 -> 4+ batches!
	pub := &asynqStrictQueuePublisher{swallow: false}
	indexer := &testIndexer{}
	writer := &dbWriter{db: db}
	service, err := NewService(Options{
		DB: db, Authz: allowAuthz{allowed: true},
		Models:          fixedCatalog{binding: embedding.Binding{Model: "target-embed", Dimension: 8}},
		EmbedderFactory: testFactory{embedder: testEmbedder{name: "target-embed", dimension: 8}},
		Writer:          writer, Indexer: indexer, Publisher: pub, BatchSize: 1,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}
	job, err := service.Start(ctx, principal, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	steps := 0
	for {
		taskID, ok := pub.popNext()
		if !ok {
			break
		}
		steps++
		if steps > 20 {
			t.Fatalf("too many steps (%d), possible infinite loop", steps)
		}
		// Step executes WHILE taskID is still active in Asynq!
		if err := service.Step(ctx, job.ID); err != nil {
			t.Fatalf("step %d (active task %s) failed: %v", steps, taskID, err)
		}
		pub.finishActive()
	}

	final, err := service.load(ctx, job.ID)
	if err != nil {
		t.Fatalf("load final job: %v", err)
	}
	if final.Status != StatusReady {
		t.Fatalf("migration stalled before Ready: status=%s done=%d/%d steps=%d", final.Status, final.DoneChunks, final.TotalChunks, steps)
	}
	if final.DoneChunks != 4 || writer.rows != 4 {
		t.Fatalf("expected 4 migrated chunks, got done=%d writer.rows=%d", final.DoneChunks, writer.rows)
	}
	if len(pub.seenIDs) < 6 {
		t.Fatalf("expected distinct TaskIDs for start + build + 4 batches + verify, got %d (%v)", len(pub.seenIDs), pub.seenIDs)
	}
}

func TestCutoverRejectsMissingTargetEmbeddingsInsideLockedTx(t *testing.T) {
	db := openTestDB(t)
	seedMigrationFixture(t, db, 2)
	service, _, _, _ := newTestService(t, db, true)
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}

	job, err := service.Start(ctx, principal, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	for i := 0; i < 8; i++ {
		if err := service.Step(ctx, job.ID); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		loaded, _ := service.load(ctx, job.ID)
		if loaded.Status == StatusReady {
			break
		}
	}
	// Remove one target variant after StatusReady to simulate drift/missing vector.
	if err := db.Where("chunk_id = ? AND model = ?", "chunk-a", "target-embed").Delete(&models.ChunkEmbedding{}).Error; err != nil {
		t.Fatalf("delete variant: %v", err)
	}
	if _, err := service.Cutover(ctx, principal, "kb-1", job.ID); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("cutover with missing target embedding = %v, want ErrConflict", err)
	}
	var kb models.KnowledgeBase
	if err := db.First(&kb, "id = ?", "kb-1").Error; err != nil {
		t.Fatalf("reload kb: %v", err)
	}
	if kb.EmbeddingModel != "source-embed" || kb.EmbeddingDimension != 4 {
		t.Fatalf("kb binding must not flip when target vectors are missing: %s/%d", kb.EmbeddingModel, kb.EmbeddingDimension)
	}
}

type blockingIndexer struct {
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (b *blockingIndexer) EnsureIndex(context.Context, int) error {
	if b.calls.Add(1) == 1 {
		close(b.started)
	}
	<-b.release
	return nil
}

func TestEnsureIndexGuardsConcurrentDuplicateDelivery(t *testing.T) {
	db := openTestDB(t)
	seedMigrationFixture(t, db, 1)
	indexer := &blockingIndexer{started: make(chan struct{}), release: make(chan struct{})}
	service, err := NewService(Options{
		DB: db, Authz: allowAuthz{allowed: true},
		Models:          fixedCatalog{binding: embedding.Binding{Model: "target-embed", Dimension: 8}},
		EmbedderFactory: testFactory{embedder: testEmbedder{name: "target-embed", dimension: 8}},
		Writer:          &dbWriter{db: db}, Indexer: indexer, Publisher: &testPublisher{}, BatchSize: 1,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	ctx := context.Background()
	job, err := service.Start(ctx, authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	errCh := make(chan error, 2)
	go func() {
		defer wg.Done()
		errCh <- service.Step(ctx, job.ID)
	}()
	<-indexer.started
	// Duplicate delivery arrives while first Step is in StatusBuilding inside EnsureIndex.
	go func() {
		defer wg.Done()
		errCh <- service.Step(ctx, job.ID)
	}()
	time.Sleep(30 * time.Millisecond)
	close(indexer.release)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent Step error: %v", err)
		}
	}
	if calls := indexer.calls.Load(); calls != 1 {
		t.Fatalf("EnsureIndex called %d times, want 1 (must serialize and prevent double index build)", calls)
	}
}

func TestReconcileStalledReenqueuesOldActiveJobs(t *testing.T) {
	db := openTestDB(t)
	seedMigrationFixture(t, db, 2)
	service, _, publisher, _ := newTestService(t, db, true)
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}

	job, err := service.Start(ctx, principal, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	before := len(publisher.attempts)
	// Fresh job is NOT stalled yet.
	if n, err := service.ReconcileStalled(ctx, time.Minute); err != nil || n != 0 {
		t.Fatalf("fresh reconcile = (%d, %v), want (0, nil)", n, err)
	}
	// Age updated_at past stale threshold.
	old := time.Now().UTC().Add(-10 * time.Minute)
	if err := db.Model(&models.EmbeddingMigration{}).Where("id = ?", job.ID).
		Updates(map[string]any{"status": StatusReembedding, "updated_at": old}).Error; err != nil {
		t.Fatalf("age migration: %v", err)
	}
	n, err := service.ReconcileStalled(ctx, 5*time.Minute)
	if err != nil || n != 1 {
		t.Fatalf("stale reconcile = (%d, %v), want (1, nil)", n, err)
	}
	if len(publisher.attempts) != before+1 || publisher.attempts[len(publisher.attempts)-1] <= 0 {
		t.Fatalf("expected stalled job to be re-enqueued with positive attempt, got %v", publisher.attempts)
	}
}

type hookWriter struct {
	*dbWriter
	onWrite func()
}

func (h *hookWriter) WriteVariants(ctx context.Context, model string, records []VariantRecord) error {
	if err := h.dbWriter.WriteVariants(ctx, model, records); err != nil {
		return err
	}
	if h.onWrite != nil {
		h.onWrite()
	}
	return nil
}

// Regression test: when Cancel commits while reembedBatch's WriteVariants is in
// flight, reembedBatch must detect the cancelled status under lock and delete
// the just-written target variants so zero orphaned rows remain.
func TestReembedBatchCancelTOCTOUCleansUpOrphanedVariants(t *testing.T) {
	db := openTestDB(t)
	seedMigrationFixture(t, db, 2)
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}

	var svc *Service
	var jobID string
	writer := &hookWriter{
		dbWriter: &dbWriter{db: db},
		onWrite: func() {
			// Simulate Cancel committing right after WriteVariants succeeded.
			if _, err := svc.Cancel(ctx, principal, "kb-1", jobID); err != nil {
				t.Errorf("concurrent Cancel: %v", err)
			}
		},
	}
	var err error
	svc, err = NewService(Options{
		DB: db, Authz: allowAuthz{allowed: true},
		Models:          fixedCatalog{binding: embedding.Binding{Model: "target-embed", Dimension: 8}},
		EmbedderFactory: testFactory{embedder: testEmbedder{name: "target-embed", dimension: 8}},
		Writer:          writer, Indexer: &testIndexer{}, Publisher: &testPublisher{}, BatchSize: 1,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	job, err := svc.Start(ctx, principal, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	jobID = job.ID
	if err := svc.Step(ctx, job.ID); err != nil { // pending -> building -> reembedding
		t.Fatalf("step build: %v", err)
	}
	if err := svc.Step(ctx, job.ID); err != nil { // reembedBatch races with Cancel
		t.Fatalf("step reembed: %v", err)
	}

	var leftover int64
	if err := db.Model(&models.ChunkEmbedding{}).Where("model = ?", "target-embed").Count(&leftover).Error; err != nil {
		t.Fatalf("count target variants: %v", err)
	}
	if leftover != 0 {
		t.Fatalf("expected 0 orphaned target variants after TOCTOU Cancel race, found %d", leftover)
	}
}

func TestBatchedDeleteInCancelRollbackFinalizeAndMarkFailed(t *testing.T) {
	prevBatch := chunkEmbeddingDeleteBatchSize
	chunkEmbeddingDeleteBatchSize = 2
	t.Cleanup(func() { chunkEmbeddingDeleteBatchSize = prevBatch })

	db := openTestDB(t)
	seedMigrationFixture(t, db, 5)
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}
	svc, _, _, _ := newTestService(t, db, true)

	// Seed 5 source variants so Finalize exercises multi-batch deletion (2+2+1).
	now := time.Now().UTC()
	for i := 0; i < 5; i++ {
		if err := db.Create(&models.ChunkEmbedding{
			ChunkID: "chunk-" + string(rune('a'+i)), TenantID: "tenant-1", KnowledgeBaseID: "kb-1",
			Model: "source-embed", Dimension: 4, Embedding: "vec", CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed source variant %d: %v", i, err)
		}
	}

	// 1. MarkFailed transitions active migration to failed and batch-deletes partial target variants.
	job1, err := svc.Start(ctx, principal, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start job1: %v", err)
	}
	for i := 0; i < 4; i++ { // build + 3 chunks
		if err := svc.Step(tenantdb.WithTenant(ctx, "tenant-1"), job1.ID); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	// Cross-tenant Step must not find the migration.
	if err := svc.Step(tenantdb.WithTenant(ctx, "other-tenant"), job1.ID); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("cross-tenant Step = %v, want ErrNotFound", err)
	}
	if err := svc.MarkFailed(ctx, "tenant-1", job1.ID, "dimension_mismatch: bad dim"); err != nil {
		t.Fatalf("MarkFailed: %v", err)
	}
	failedJob, err := svc.load(ctx, job1.ID)
	if err != nil {
		t.Fatalf("load failed job: %v", err)
	}
	if failedJob.Status != StatusFailed || failedJob.ErrorCode != "dimension_mismatch" || failedJob.FinishedAt == nil {
		t.Fatalf("unexpected failed job: %+v", failedJob)
	}
	var targetCount int64
	if err := db.Model(&models.ChunkEmbedding{}).Where("model = ?", "target-embed").Count(&targetCount).Error; err != nil {
		t.Fatalf("count target after MarkFailed: %v", err)
	}
	if targetCount != 0 {
		t.Fatalf("MarkFailed must batch-delete partial target variants, found %d", targetCount)
	}

	// 2. Full run -> Cutover -> Finalize batch-deletes all 5 source variants across 3 batches (2+2+1).
	job2, err := svc.Start(ctx, principal, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start job2: %v", err)
	}
	for i := 0; i < 12; i++ {
		if err := svc.Step(tenantdb.WithTenant(ctx, "tenant-1"), job2.ID); err != nil {
			t.Fatalf("job2 step %d: %v", i, err)
		}
		cur, _ := svc.load(ctx, job2.ID)
		if cur.Status == StatusReady {
			break
		}
	}
	if _, err := svc.Cutover(ctx, principal, "kb-1", job2.ID); err != nil {
		t.Fatalf("Cutover: %v", err)
	}
	finalized, err := svc.Finalize(ctx, principal, "kb-1", job2.ID)
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if finalized.Status != StatusFinalized {
		t.Fatalf("finalized status = %s", finalized.Status)
	}
	var sourceCount int64
	if err := db.Model(&models.ChunkEmbedding{}).Where("model = ?", "source-embed").Count(&sourceCount).Error; err != nil {
		t.Fatalf("count source after Finalize: %v", err)
	}
	if sourceCount != 0 {
		t.Fatalf("Finalize must batch-delete all source variants, found %d", sourceCount)
	}
}

func TestBatchedDeleteGuardsActiveModelsAndRetryableRollbackFinalize(t *testing.T) {
	prevBatch := chunkEmbeddingDeleteBatchSize
	chunkEmbeddingDeleteBatchSize = 2
	t.Cleanup(func() { chunkEmbeddingDeleteBatchSize = prevBatch })

	db := openTestDB(t)
	seedMigrationFixture(t, db, 4)
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}
	svc, _, _, _ := newTestService(t, db, true)
	now := time.Now().UTC()

	seedModelRows := func(modelName string, dim int) {
		for i := 0; i < 4; i++ {
			row := models.ChunkEmbedding{
				ChunkID: "chunk-" + string(rune('a'+i)), TenantID: "tenant-1", KnowledgeBaseID: "kb-1",
				Model: modelName, Dimension: dim, Embedding: "vec", CreatedAt: now, UpdatedAt: now,
			}
			if err := db.Where("chunk_id = ? AND model = ?", row.ChunkID, row.Model).FirstOrCreate(&row).Error; err != nil {
				t.Fatalf("seed %s chunk %d: %v", modelName, i, err)
			}
		}
	}
	countModel := func(modelName string) int64 {
		var n int64
		if err := db.Model(&models.ChunkEmbedding{}).Where("tenant_id = ? AND knowledge_base_id = ? AND model = ?", "tenant-1", "kb-1", modelName).Count(&n).Error; err != nil {
			t.Fatalf("count %s: %v", modelName, err)
		}
		return n
	}

	// 1. Both deleteChunkEmbeddingsBatched and deleteChunkEmbeddingIDs MUST NOT
	//    delete rows for the KB's current embedding_model ("source-embed").
	seedModelRows("source-embed", 4)
	if err := svc.deleteChunkEmbeddingsBatched(ctx, "tenant-1", "kb-1", "source-embed"); err != nil {
		t.Fatalf("deleteChunkEmbeddingsBatched current model: %v", err)
	}
	if err := svc.deleteChunkEmbeddingIDs(ctx, "tenant-1", "kb-1", "source-embed", []string{"chunk-a", "chunk-b"}); err != nil {
		t.Fatalf("deleteChunkEmbeddingIDs current model: %v", err)
	}
	if got := countModel("source-embed"); got != 4 {
		t.Fatalf("current KB model embeddings were deleted: got %d, want 4", got)
	}

	// 2. Both helpers MUST NOT delete rows referenced as target_model or source_model
	//    by ANY active migration (e.g., pending / reembedding / cutover).
	seedModelRows("target-embed", 8)
	activeJob, err := svc.Start(ctx, principal, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start activeJob: %v", err)
	}
	if err := svc.deleteChunkEmbeddingsBatched(ctx, "tenant-1", "kb-1", "target-embed"); err != nil {
		t.Fatalf("deleteChunkEmbeddingsBatched active target: %v", err)
	}
	if err := svc.deleteChunkEmbeddingIDs(ctx, "tenant-1", "kb-1", "target-embed", []string{"chunk-a", "chunk-b"}); err != nil {
		t.Fatalf("deleteChunkEmbeddingIDs active target: %v", err)
	}
	if got := countModel("target-embed"); got != 4 {
		t.Fatalf("active migration target embeddings were deleted: got %d, want 4", got)
	}

	// 3. Rollback on already StatusRolledBack is idempotent and cleans up any
	//    leftover target rows (simulating a retry after interrupted batch cleanup).
	for i := 0; i < 12; i++ {
		if err := svc.Step(ctx, activeJob.ID); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		cur, _ := svc.load(ctx, activeJob.ID)
		if cur.Status == StatusReady {
			break
		}
	}
	if _, err := svc.Cutover(ctx, principal, "kb-1", activeJob.ID); err != nil {
		t.Fatalf("Cutover: %v", err)
	}
	if _, err := svc.Rollback(ctx, principal, "kb-1", activeJob.ID); err != nil {
		t.Fatalf("first Rollback: %v", err)
	}
	// Re-seed orphaned target rows as if batch cleanup failed midway on first Rollback.
	seedModelRows("target-embed", 8)
	rolledRetry, err := svc.Rollback(ctx, principal, "kb-1", activeJob.ID)
	if err != nil {
		t.Fatalf("retry Rollback on StatusRolledBack: %v", err)
	}
	if rolledRetry.Status != StatusRolledBack {
		t.Fatalf("retry Rollback status = %s, want %s", rolledRetry.Status, StatusRolledBack)
	}
	if got := countModel("target-embed"); got != 0 {
		t.Fatalf("retry Rollback did not finish deleting leftover target rows: got %d, want 0", got)
	}

	// 4. Finalize on already StatusFinalized is idempotent and cleans up any
	//    leftover source rows (simulating a retry after interrupted batch cleanup).
	job2, err := svc.Start(ctx, principal, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start job2: %v", err)
	}
	for i := 0; i < 12; i++ {
		if err := svc.Step(ctx, job2.ID); err != nil {
			t.Fatalf("job2 step %d: %v", i, err)
		}
		cur, _ := svc.load(ctx, job2.ID)
		if cur.Status == StatusReady {
			break
		}
	}
	if _, err := svc.Cutover(ctx, principal, "kb-1", job2.ID); err != nil {
		t.Fatalf("job2 Cutover: %v", err)
	}
	if _, err := svc.Finalize(ctx, principal, "kb-1", job2.ID); err != nil {
		t.Fatalf("first Finalize: %v", err)
	}
	// Re-seed orphaned source rows as if batch cleanup failed midway on first Finalize.
	seedModelRows("source-embed", 4)
	finRetry, err := svc.Finalize(ctx, principal, "kb-1", job2.ID)
	if err != nil {
		t.Fatalf("retry Finalize on StatusFinalized: %v", err)
	}
	if finRetry.Status != StatusFinalized {
		t.Fatalf("retry Finalize status = %s, want %s", finRetry.Status, StatusFinalized)
	}
	if got := countModel("source-embed"); got != 0 {
		t.Fatalf("retry Finalize did not finish deleting leftover source rows: got %d, want 0", got)
	}
	if got := countModel("target-embed"); got != 4 {
		t.Fatalf("retry Finalize must preserve active target embeddings: got %d, want 4", got)
	}
}

func TestEnsureIndexGuardedNonBlockingTryLockHeartbeatAndReconcileCAS(t *testing.T) {
	db := openTestDB(t)
	seedMigrationFixture(t, db, 1)
	indexer := &blockingIndexer{started: make(chan struct{}), release: make(chan struct{})}
	publisher := &testPublisher{}
	service, err := NewService(Options{
		DB: db, Authz: allowAuthz{allowed: true},
		Models:                 fixedCatalog{binding: embedding.Binding{Model: "target-embed", Dimension: 8}},
		EmbedderFactory:        testFactory{embedder: testEmbedder{name: "target-embed", dimension: 8}},
		Writer:                 &dbWriter{db: db},
		Indexer:                indexer,
		Publisher:              publisher,
		BatchSize:              1,
		BuildHeartbeatInterval: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	ctx := context.Background()
	job, err := service.Start(ctx, authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	// Start Step 1 which enters EnsureIndex and blocks.
	step1Done := make(chan error, 1)
	go func() {
		step1Done <- service.Step(ctx, job.ID)
	}()
	<-indexer.started

	// Backdate updated_at so we can observe the heartbeat bumping it while EnsureIndex runs.
	past := time.Now().UTC().Add(-10 * time.Minute)
	if err := db.Model(&models.EmbeddingMigration{}).Where("id = ?", job.ID).Update("updated_at", past).Error; err != nil {
		t.Fatalf("backdate building job: %v", err)
	}

	// Duplicate Step 2 must return immediately via TryLock without blocking on EnsureIndex!
	dupStart := time.Now()
	if err := service.Step(ctx, job.ID); err != nil {
		t.Fatalf("concurrent duplicate Step returned error: %v", err)
	}
	if elapsed := time.Since(dupStart); elapsed > 200*time.Millisecond {
		t.Fatalf("duplicate Step blocked instead of returning immediately on TryLock (%v)", elapsed)
	}

	// Wait for build heartbeat to bump updated_at while EnsureIndex is still running.
	deadline := time.After(2 * time.Second)
	for {
		var cur models.EmbeddingMigration
		if err := db.First(&cur, "id = ?", job.ID).Error; err != nil {
			t.Fatalf("load building job: %v", err)
		}
		if cur.UpdatedAt.After(past.Add(time.Minute)) {
			break
		}
		select {
		case <-deadline:
			close(indexer.release)
			t.Fatalf("build heartbeat did not bump updated_at while EnsureIndex ran: updated_at=%v", cur.UpdatedAt)
		case <-time.After(15 * time.Millisecond):
		}
	}

	close(indexer.release)
	if err := <-step1Done; err != nil {
		t.Fatalf("step 1 error: %v", err)
	}
	if calls := indexer.calls.Load(); calls != 1 {
		t.Fatalf("EnsureIndex called %d times, want 1", calls)
	}

	// Optimistic CAS in ReconcileStalled: aging updated_at lets the first sweep
	// claim and enqueue once, while an immediate second sweep observes the bumped
	// updated_at and enqueues 0.
	staleAt := time.Now().UTC().Add(-10 * time.Minute)
	if err := db.Model(&models.EmbeddingMigration{}).Where("id = ?", job.ID).
		Updates(map[string]any{"status": StatusReembedding, "updated_at": staleAt}).Error; err != nil {
		t.Fatalf("age migration: %v", err)
	}
	beforeAttempts := len(publisher.attempts)
	n1, err := service.ReconcileStalled(ctx, 5*time.Minute)
	if err != nil || n1 != 1 {
		t.Fatalf("first ReconcileStalled = (%d, %v), want (1, nil)", n1, err)
	}
	if len(publisher.attempts) != beforeAttempts+1 {
		t.Fatalf("expected 1 new enqueue, got %d -> %d", beforeAttempts, len(publisher.attempts))
	}
	n2, err := service.ReconcileStalled(ctx, 5*time.Minute)
	if err != nil || n2 != 0 {
		t.Fatalf("immediate repeat ReconcileStalled = (%d, %v), want (0, nil)", n2, err)
	}
}

type tenantSpyVariantWriter struct {
	*dbWriter
	mu         sync.Mutex
	seenTenant []string
}

func (w *tenantSpyVariantWriter) WriteVariants(ctx context.Context, model string, records []VariantRecord) error {
	tid, _ := tenantdb.TenantFrom(ctx)
	w.mu.Lock()
	w.seenTenant = append(w.seenTenant, tid)
	w.mu.Unlock()
	return w.dbWriter.WriteVariants(ctx, model, records)
}

func TestEnsureIndexBusyDifferentKBReturnsRetryableErrorAndWriteVariantsSetsTenantContext(t *testing.T) {
	db := openTestDB(t)
	seedMigrationFixture(t, db, 1)
	now := time.Now().UTC()
	// Seed a second knowledge base in tenant-1 migrating to the SAME target dimension (8).
	if err := db.Create(&models.KnowledgeBase{
		ID: "kb-2", TenantID: "tenant-1", OwnerID: "owner", Name: "KB 2",
		EmbeddingModel: "source-embed", EmbeddingDimension: 4, ACLVersion: 1,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed kb-2: %v", err)
	}

	indexer := &blockingIndexer{started: make(chan struct{}), release: make(chan struct{})}
	writer := &tenantSpyVariantWriter{dbWriter: &dbWriter{db: db}}
	service, err := NewService(Options{
		DB: db, Authz: allowAuthz{allowed: true},
		Models:          fixedCatalog{binding: embedding.Binding{Model: "target-embed", Dimension: 8}},
		EmbedderFactory: testFactory{embedder: testEmbedder{name: "target-embed", dimension: 8}},
		Writer:          writer,
		Indexer:         indexer,
		Publisher:       &testPublisher{},
		BatchSize:       1,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}
	job1, err := service.Start(ctx, principal, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start kb-1: %v", err)
	}
	job2, err := service.Start(ctx, principal, "kb-2", "target-embed")
	if err != nil {
		t.Fatalf("start kb-2: %v", err)
	}

	// Start Step for kb-1, blocking inside EnsureIndex for dimension 8.
	step1Done := make(chan error, 1)
	go func() {
		step1Done <- service.Step(ctx, job1.ID)
	}()
	<-indexer.started

	// 1. Duplicate Step for the SAME migration (kb-1) returns nil (idempotent ack).
	if err := service.Step(ctx, job1.ID); err != nil {
		close(indexer.release)
		t.Fatalf("duplicate Step for same migration = %v, want nil", err)
	}

	// 2. Concurrent Step for a DIFFERENT KB (kb-2) targeting the same dimension
	//    must return retryable embedding_index_lock_busy (NOT nil!) so the queue retries.
	if err := service.Step(ctx, job2.ID); err == nil || !strings.Contains(err.Error(), "embedding_index_lock_busy") {
		close(indexer.release)
		t.Fatalf("concurrent Step for different KB = %v, want embedding_index_lock_busy", err)
	}

	close(indexer.release)
	if err := <-step1Done; err != nil {
		t.Fatalf("job1 build Step: %v", err)
	}

	// 3. Reembedding Step passes tenantdb.WithTenant(ctx, job.TenantID) to WriteVariants.
	if err := service.Step(ctx, job1.ID); err != nil {
		t.Fatalf("job1 reembed Step: %v", err)
	}
	writer.mu.Lock()
	tenants := append([]string(nil), writer.seenTenant...)
	writer.mu.Unlock()
	if len(tenants) == 0 || tenants[0] != "tenant-1" {
		t.Fatalf("WriteVariants tenant context = %v, want [tenant-1]", tenants)
	}
}
