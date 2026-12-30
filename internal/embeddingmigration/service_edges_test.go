package embeddingmigration

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type failingIndexer struct{ err error }

func (f failingIndexer) EnsureIndex(context.Context, int) error { return f.err }

type failingWriter struct{ err error }

func (f failingWriter) WriteVariants(context.Context, string, []VariantRecord) error { return f.err }

type failingPublisher struct{ err error }

func (f failingPublisher) EnqueueEmbeddingMigration(context.Context, string, string, int) error {
	return f.err
}

type customEmbedder struct {
	dimension   int
	vectorCount int
}

func (e customEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	count := e.vectorCount
	if count == 0 {
		count = len(texts)
	}
	vectors := make([][]float32, count)
	for i := range vectors {
		vectors[i] = make([]float32, e.dimension)
	}
	return vectors, nil
}
func (e customEmbedder) Dimension() int { return e.dimension }
func (e customEmbedder) Name() string   { return "target-embed" }

type customFactory struct {
	binding  embedding.Binding
	embedder embedding.Embedder
	err      error
}

func (f customFactory) EmbedderForModel(context.Context, string, string) (embedding.Binding, embedding.Embedder, error) {
	return f.binding, f.embedder, f.err
}

func newServiceWith(t *testing.T, db *gorm.DB, mutate func(*Options)) *Service {
	t.Helper()
	options := Options{
		DB: db, Authz: allowAuthz{allowed: true},
		Models:          fixedCatalog{binding: embedding.Binding{Model: "target-embed", Dimension: 8}},
		EmbedderFactory: testFactory{embedder: testEmbedder{name: "target-embed", dimension: 8}},
		Writer:          &dbWriter{db: db},
		Indexer:         &testIndexer{},
		Publisher:       &testPublisher{},
		BatchSize:       1,
	}
	if mutate != nil {
		mutate(&options)
	}
	service, err := NewService(options)
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return service
}

func advanceToReady(t *testing.T, service *Service, jobID string) models.EmbeddingMigration {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		if err := service.Step(ctx, jobID); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		job, err := service.load(ctx, jobID)
		if err != nil {
			t.Fatalf("load job: %v", err)
		}
		if job.Status == StatusReady {
			return job
		}
	}
	t.Fatal("migration did not reach ready")
	return models.EmbeddingMigration{}
}

func TestNewServiceValidatesOptions(t *testing.T) {
	if _, err := NewService(Options{}); err == nil || !strings.Contains(err.Error(), "requires a database") {
		t.Fatalf("missing database = %v", err)
	}
	db := openTestDB(t)
	if _, err := NewService(Options{DB: db}); err == nil || !strings.Contains(err.Error(), "requires authorization") {
		t.Fatalf("missing authz = %v", err)
	}
	if _, err := NewService(Options{DB: db, Authz: allowAuthz{}}); err == nil || !strings.Contains(err.Error(), "dependencies are incomplete") {
		t.Fatalf("missing dependencies = %v", err)
	}
	service := newServiceWith(t, db, func(options *Options) { options.BatchSize = 0 })
	if service.batchSize != defaultBatchSize {
		t.Fatalf("default batch size = %d, want %d", service.batchSize, defaultBatchSize)
	}
}

func TestStartValidationAndConflicts(t *testing.T) {
	db := openTestDB(t)
	seedMigrationFixture(t, db, 1)
	service := newServiceWith(t, db, nil)
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}

	if _, err := service.Start(ctx, principal, "missing-kb", "target-embed"); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("missing knowledge base = %v", err)
	}

	empty := models.KnowledgeBase{ID: "kb-empty", TenantID: "tenant-1", OwnerID: "owner", Name: "Empty"}
	if err := db.Create(&empty).Error; err != nil {
		t.Fatalf("seed empty knowledge base: %v", err)
	}
	if _, err := service.Start(ctx, principal, "kb-empty", "target-embed"); err == nil {
		t.Fatal("knowledge base without a binding must be rejected")
	}

	alreadyBound := newServiceWith(t, db, func(options *Options) {
		options.Models = fixedCatalog{binding: embedding.Binding{Model: "source-embed", Dimension: 4}}
	})
	if _, err := alreadyBound.Start(ctx, principal, "kb-1", "source-embed"); err == nil || !strings.Contains(err.Error(), "already bound") {
		t.Fatalf("already bound = %v", err)
	}

	catalogError := newServiceWith(t, db, func(options *Options) {
		options.Models = fixedCatalog{err: errors.New("catalog down")}
	})
	if _, err := catalogError.Start(ctx, principal, "kb-1", "target-embed"); err == nil || !strings.Contains(err.Error(), "catalog down") {
		t.Fatalf("catalog error = %v", err)
	}

	job, err := service.Start(ctx, principal, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if job.ID == "" {
		t.Fatal("start returned an empty id")
	}
	if _, err := service.Start(ctx, principal, "kb-1", "target-embed"); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("second start = %v, want conflict", err)
	}
}

func TestStartReportsPublisherFailure(t *testing.T) {
	db := openTestDB(t)
	seedMigrationFixture(t, db, 1)
	service := newServiceWith(t, db, func(options *Options) {
		options.Publisher = failingPublisher{err: errors.New("queue down")}
	})
	job, err := service.Start(context.Background(), authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}, "kb-1", "target-embed")
	if err == nil || !strings.Contains(err.Error(), "enqueue migration") {
		t.Fatalf("publisher failure = %v", err)
	}
	if job.ID == "" {
		t.Fatal("start must return the created job alongside the enqueue error")
	}
}

func TestStepFailureAndTerminalPaths(t *testing.T) {
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}

	t.Run("unknown migration", func(t *testing.T) {
		db := openTestDB(t)
		service := newServiceWith(t, db, nil)
		if err := service.Step(ctx, "missing"); !errors.Is(err, apperror.ErrNotFound) {
			t.Fatalf("Step = %v, want not found", err)
		}
	})

	t.Run("index build failure", func(t *testing.T) {
		db := openTestDB(t)
		seedMigrationFixture(t, db, 1)
		service := newServiceWith(t, db, func(options *Options) {
			options.Indexer = failingIndexer{err: errors.New("index down")}
		})
		job, err := service.Start(ctx, principal, "kb-1", "target-embed")
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		if err := service.Step(ctx, job.ID); err == nil || !strings.Contains(err.Error(), "build target index") {
			t.Fatalf("Step = %v", err)
		}
	})

	t.Run("terminal state is a no-op", func(t *testing.T) {
		db := openTestDB(t)
		seedMigrationFixture(t, db, 1)
		service := newServiceWith(t, db, nil)
		job, err := service.Start(ctx, principal, "kb-1", "target-embed")
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		if err := db.Model(&models.EmbeddingMigration{}).Where("id = ?", job.ID).Update("status", StatusCancelled).Error; err != nil {
			t.Fatalf("mark cancelled: %v", err)
		}
		if err := service.Step(ctx, job.ID); err != nil {
			t.Fatalf("terminal Step = %v", err)
		}
	})

	t.Run("factory binding mismatch", func(t *testing.T) {
		db := openTestDB(t)
		seedMigrationFixture(t, db, 1)
		service := newServiceWith(t, db, func(options *Options) {
			options.EmbedderFactory = customFactory{
				binding:  embedding.Binding{Model: "target-embed", Dimension: 4},
				embedder: testEmbedder{name: "target-embed", dimension: 4},
			}
		})
		job, err := service.Start(ctx, principal, "kb-1", "target-embed")
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		if err := service.Step(ctx, job.ID); err != nil {
			t.Fatalf("build step: %v", err)
		}
		if err := service.Step(ctx, job.ID); err == nil || !strings.Contains(err.Error(), "migration expects 8 dimensions") {
			t.Fatalf("mismatched binding = %v", err)
		}
	})

	t.Run("vector dimension mismatch", func(t *testing.T) {
		db := openTestDB(t)
		seedMigrationFixture(t, db, 1)
		service := newServiceWith(t, db, func(options *Options) {
			options.EmbedderFactory = customFactory{
				binding:  embedding.Binding{Model: "target-embed", Dimension: 8},
				embedder: customEmbedder{dimension: 4},
			}
		})
		job, err := service.Start(ctx, principal, "kb-1", "target-embed")
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		if err := service.Step(ctx, job.ID); err != nil {
			t.Fatalf("build step: %v", err)
		}
		if err := service.Step(ctx, job.ID); err == nil || !strings.Contains(err.Error(), "has dimension 4") {
			t.Fatalf("mismatched vector = %v", err)
		}
	})

	t.Run("vector count mismatch", func(t *testing.T) {
		db := openTestDB(t)
		seedMigrationFixture(t, db, 2)
		service := newServiceWith(t, db, func(options *Options) {
			options.BatchSize = 2
			options.EmbedderFactory = customFactory{
				binding:  embedding.Binding{Model: "target-embed", Dimension: 8},
				embedder: customEmbedder{dimension: 8, vectorCount: 1},
			}
		})
		job, err := service.Start(ctx, principal, "kb-1", "target-embed")
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		if err := service.Step(ctx, job.ID); err != nil {
			t.Fatalf("build step: %v", err)
		}
		if err := service.Step(ctx, job.ID); err == nil || !strings.Contains(err.Error(), "returned 1 vectors") {
			t.Fatalf("mismatched vector count = %v", err)
		}
	})

	t.Run("writer failure leaves the cursor untouched", func(t *testing.T) {
		db := openTestDB(t)
		seedMigrationFixture(t, db, 1)
		service := newServiceWith(t, db, func(options *Options) {
			options.Writer = failingWriter{err: errors.New("write down")}
		})
		job, err := service.Start(ctx, principal, "kb-1", "target-embed")
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		if err := service.Step(ctx, job.ID); err != nil {
			t.Fatalf("build step: %v", err)
		}
		if err := service.Step(ctx, job.ID); err == nil || !strings.Contains(err.Error(), "write down") {
			t.Fatalf("writer failure = %v", err)
		}
		stored, err := service.load(ctx, job.ID)
		if err != nil {
			t.Fatalf("load job: %v", err)
		}
		if stored.CursorChunkID != "" || stored.DoneChunks != 0 {
			t.Fatalf("cursor advanced after a failed write: %+v", stored)
		}
	})

	t.Run("verification returns to reembedding when rows are missing", func(t *testing.T) {
		db := openTestDB(t)
		seedMigrationFixture(t, db, 1)
		service := newServiceWith(t, db, nil)
		job, err := service.Start(ctx, principal, "kb-1", "target-embed")
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		advanceToReady(t, service, job.ID)
		if err := db.Where("model = ?", "target-embed").Delete(&models.ChunkEmbedding{}).Error; err != nil {
			t.Fatalf("remove target rows: %v", err)
		}
		if err := db.Model(&models.EmbeddingMigration{}).Where("id = ?", job.ID).Update("status", StatusVerifying).Error; err != nil {
			t.Fatalf("reset to verifying: %v", err)
		}
		if err := service.Step(ctx, job.ID); err != nil {
			t.Fatalf("verify step: %v", err)
		}
		stored, err := service.load(ctx, job.ID)
		if err != nil {
			t.Fatalf("load job: %v", err)
		}
		if stored.Status != StatusReembedding || stored.CursorChunkID != "" {
			t.Fatalf("job after missing chunks = %+v", stored)
		}
	})
}

func TestCutoverRollbackFinalizeAndCancelGuards(t *testing.T) {
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}

	t.Run("not ready cutover is rejected", func(t *testing.T) {
		db := openTestDB(t)
		seedMigrationFixture(t, db, 1)
		service := newServiceWith(t, db, nil)
		pending := models.EmbeddingMigration{ID: "emig-pending", TenantID: "tenant-1", KnowledgeBaseID: "kb-1", Status: StatusPending, TargetModel: "target-embed", SourceModel: "source-embed"}
		if err := db.Create(&pending).Error; err != nil {
			t.Fatalf("seed pending job: %v", err)
		}
		if _, err := service.Cutover(ctx, principal, "kb-1", pending.ID); err == nil || !strings.Contains(err.Error(), "only a ready migration") {
			t.Fatalf("cutover pending = %v", err)
		}
		if _, err := service.Finalize(ctx, principal, "kb-1", pending.ID); err == nil || !strings.Contains(err.Error(), "only a cut-over migration") {
			t.Fatalf("finalize pending = %v", err)
		}
	})

	t.Run("wrong knowledge base is not found", func(t *testing.T) {
		db := openTestDB(t)
		seedMigrationFixture(t, db, 1)
		service := newServiceWith(t, db, nil)
		job, err := service.Start(ctx, principal, "kb-1", "target-embed")
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		if _, err := service.Cutover(ctx, principal, "kb-other", job.ID); !errors.Is(err, apperror.ErrNotFound) {
			t.Fatalf("cutover wrong kb = %v", err)
		}
		if _, err := service.Rollback(ctx, principal, "kb-other", job.ID); !errors.Is(err, apperror.ErrNotFound) {
			t.Fatalf("rollback wrong kb = %v", err)
		}
		if _, err := service.Cancel(ctx, principal, "kb-other", job.ID); !errors.Is(err, apperror.ErrNotFound) {
			t.Fatalf("cancel wrong kb = %v", err)
		}
	})

	t.Run("viewer cannot change the migration", func(t *testing.T) {
		db := openTestDB(t)
		seedMigrationFixture(t, db, 1)
		service := newServiceWith(t, db, nil)
		job, err := service.Start(ctx, principal, "kb-1", "target-embed")
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		viewer := newServiceWith(t, db, func(options *Options) {
			options.Authz = allowAuthz{allowed: false}
		})
		if _, err := viewer.Cutover(ctx, authz.Principal{SubjectID: "viewer", TenantID: "tenant-1"}, "kb-1", job.ID); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("viewer cutover = %v, want forbidden", err)
		}
		if _, err := viewer.Latest(ctx, authz.Principal{SubjectID: "viewer", TenantID: "tenant-1"}, "kb-1"); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("viewer latest = %v, want forbidden", err)
		}
	})

	t.Run("cutover finalize and cancel guards", func(t *testing.T) {
		db := openTestDB(t)
		seedMigrationFixture(t, db, 1)
		service := newServiceWith(t, db, nil)
		job, err := service.Start(ctx, principal, "kb-1", "target-embed")
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		advanceToReady(t, service, job.ID)
		if _, err := service.Cutover(ctx, principal, "kb-1", job.ID); err != nil {
			t.Fatalf("cutover: %v", err)
		}
		if _, err := service.Cutover(ctx, principal, "kb-1", job.ID); err == nil {
			t.Fatal("a second cutover must be rejected")
		}
		if _, err := service.Cancel(ctx, principal, "kb-1", job.ID); err == nil || !strings.Contains(err.Error(), "must be rolled back") {
			t.Fatalf("cancel after cutover = %v", err)
		}
		if _, err := service.Rollback(ctx, principal, "kb-1", job.ID); err != nil {
			t.Fatalf("rollback: %v", err)
		}
		if _, err := service.Finalize(ctx, principal, "kb-1", job.ID); err == nil {
			t.Fatal("finalize after rollback must be rejected")
		}
	})

	t.Run("finalize removes only the source space", func(t *testing.T) {
		db := openTestDB(t)
		seedMigrationFixture(t, db, 1)
		service := newServiceWith(t, db, nil)
		job, err := service.Start(ctx, principal, "kb-1", "target-embed")
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		advanceToReady(t, service, job.ID)
		now := time.Now().UTC()
		if err := db.Create(&models.ChunkEmbedding{ChunkID: "chunk-a", TenantID: "tenant-1", KnowledgeBaseID: "kb-1", Model: "source-embed", Dimension: 4, Embedding: "vec", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
			t.Fatalf("seed source embedding: %v", err)
		}
		if _, err := service.Cutover(ctx, principal, "kb-1", job.ID); err != nil {
			t.Fatalf("cutover: %v", err)
		}
		finalized, err := service.Finalize(ctx, principal, "kb-1", job.ID)
		if err != nil {
			t.Fatalf("finalize: %v", err)
		}
		if finalized.Status != StatusFinalized {
			t.Fatalf("finalized status = %s", finalized.Status)
		}
		var sourceCount, targetCount int64
		if err := db.Model(&models.ChunkEmbedding{}).Where("model = ?", "source-embed").Count(&sourceCount).Error; err != nil {
			t.Fatalf("count source rows: %v", err)
		}
		if err := db.Model(&models.ChunkEmbedding{}).Where("model = ?", "target-embed").Count(&targetCount).Error; err != nil {
			t.Fatalf("count target rows: %v", err)
		}
		if sourceCount != 0 || targetCount != 1 {
			t.Fatalf("after finalize source=%d target=%d", sourceCount, targetCount)
		}
	})

	t.Run("cancel is idempotent and preserves failed jobs", func(t *testing.T) {
		db := openTestDB(t)
		seedMigrationFixture(t, db, 1)
		service := newServiceWith(t, db, nil)
		job, err := service.Start(ctx, principal, "kb-1", "target-embed")
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		if _, err := service.Cancel(ctx, principal, "kb-1", job.ID); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		if _, err := service.Cancel(ctx, principal, "kb-1", job.ID); err != nil {
			t.Fatalf("second cancel = %v", err)
		}
		if err := db.Model(&models.EmbeddingMigration{}).Where("id = ?", job.ID).Update("status", StatusFailed).Error; err != nil {
			t.Fatalf("mark failed: %v", err)
		}
		failed, err := service.Cancel(ctx, principal, "kb-1", job.ID)
		if err != nil {
			t.Fatalf("cancel failed job: %v", err)
		}
		if failed.Status != StatusFailed {
			t.Fatalf("failed job status changed to %s", failed.Status)
		}
	})
}

func TestLatestReportsMissingAndMostRecent(t *testing.T) {
	db := openTestDB(t)
	seedMigrationFixture(t, db, 1)
	service := newServiceWith(t, db, nil)
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}
	if _, err := service.Latest(ctx, principal, "kb-1"); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("latest without migration = %v", err)
	}
	job, err := service.Start(ctx, principal, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	latest, err := service.Latest(ctx, principal, "kb-1")
	if err != nil {
		t.Fatalf("latest: %v", err)
	}
	if latest.ID != job.ID {
		t.Fatalf("latest id = %s, want %s", latest.ID, job.ID)
	}
}

type hookEmbedder struct {
	dimension int
	onEmbed   func(texts []string)
}

func (e *hookEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	if e.onEmbed != nil {
		e.onEmbed(texts)
	}
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = make([]float32, e.dimension)
	}
	return vectors, nil
}
func (e *hookEmbedder) Dimension() int { return e.dimension }
func (e *hookEmbedder) Name() string   { return "target-embed" }

type upsertDBWriter struct {
	db      *gorm.DB
	written []string
}

func (w *upsertDBWriter) WriteVariants(_ context.Context, model string, records []VariantRecord) error {
	for _, record := range records {
		row := models.ChunkEmbedding{
			ChunkID: record.ChunkID, TenantID: record.TenantID, KnowledgeBaseID: record.KnowledgeBaseID,
			Model: model, Dimension: record.Dimension, Embedding: "vec",
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		if err := w.db.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
			return err
		}
		w.written = append(w.written, record.ChunkID)
	}
	return nil
}

func TestStartBlockedDuringCutoverRollbackWindow(t *testing.T) {
	db := openTestDB(t)
	seedMigrationFixture(t, db, 1)
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}

	service := newServiceWith(t, db, nil)
	job, err := service.Start(ctx, principal, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	advanceToReady(t, service, job.ID)
	if _, err := service.Cutover(ctx, principal, "kb-1", job.ID); err != nil {
		t.Fatalf("cutover: %v", err)
	}

	// While in cutover (rollback window open), a second migration MUST conflict.
	nextCatalog := newServiceWith(t, db, func(options *Options) {
		options.Models = fixedCatalog{binding: embedding.Binding{Model: "third-embed", Dimension: 16}}
	})
	if _, err := nextCatalog.Start(ctx, principal, "kb-1", "third-embed"); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("start during cutover = %v, want ErrConflict", err)
	}

	// Once finalized, starting a new migration succeeds.
	if _, err := service.Finalize(ctx, principal, "kb-1", job.ID); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if _, err := nextCatalog.Start(ctx, principal, "kb-1", "third-embed"); err != nil {
		t.Fatalf("start after finalize = %v", err)
	}
}

func TestStepDuplicateDeliveryGuardsDoneChunksAndFanout(t *testing.T) {
	db := openTestDB(t)
	seedMigrationFixture(t, db, 2)
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}

	publisher := &testPublisher{}
	writer := &upsertDBWriter{db: db}
	var simulatedRace bool
	var jobID string
	embedder := &hookEmbedder{
		dimension: 8,
		onEmbed: func(_ []string) {
			if !simulatedRace {
				simulatedRace = true
				// Simulate a racing duplicate Asynq delivery that already advanced
				// the cursor and incremented done_chunks while this worker was embedding.
				_ = db.Model(&models.EmbeddingMigration{}).
					Where("id = ?", jobID).
					Updates(map[string]any{"cursor_chunk_id": "chunk-a", "done_chunks": 1}).Error
			}
		},
	}
	service := newServiceWith(t, db, func(options *Options) {
		options.BatchSize = 1
		options.Publisher = publisher
		options.Writer = writer
		options.EmbedderFactory = customFactory{
			binding:  embedding.Binding{Model: "target-embed", Dimension: 8},
			embedder: embedder,
		}
	})

	job, err := service.Start(ctx, principal, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	jobID = job.ID
	if err := service.Step(ctx, jobID); err != nil { // pending -> reembedding
		t.Fatalf("pending step: %v", err)
	}
	enqueuedBefore := len(publisher.attempts)

	// Stale/duplicate delivery hits the simulated concurrent cursor advancement.
	if err := service.Step(ctx, jobID); err != nil {
		t.Fatalf("racing reembed step: %v", err)
	}
	stored, err := service.load(ctx, jobID)
	if err != nil {
		t.Fatalf("load job: %v", err)
	}
	if stored.DoneChunks != 1 {
		t.Fatalf("duplicate delivery double-incremented done_chunks: got %d, want 1", stored.DoneChunks)
	}
	if len(publisher.attempts) != enqueuedBefore {
		t.Fatalf("duplicate delivery fanned out extra task: before=%d after=%d", enqueuedBefore, len(publisher.attempts))
	}

	// Simulate cancellation during Embed: must NOT overwrite cancelled status or enqueue.
	embedder.onEmbed = func(_ []string) {
		_ = db.Model(&models.EmbeddingMigration{}).Where("id = ?", jobID).Update("status", StatusCancelled).Error
	}
	if err := service.Step(ctx, jobID); err != nil {
		t.Fatalf("step racing with cancel: %v", err)
	}
	stored, err = service.load(ctx, jobID)
	if err != nil {
		t.Fatalf("reload cancelled job: %v", err)
	}
	if stored.Status != StatusCancelled {
		t.Fatalf("cancelled job was overwritten to %s", stored.Status)
	}
	if len(publisher.attempts) != enqueuedBefore {
		t.Fatalf("cancelled job fanned out next task: before=%d after=%d", enqueuedBefore, len(publisher.attempts))
	}
}

func TestVerifyingReembedsOnlyMissingChunksWithoutProgressOverflow(t *testing.T) {
	db := openTestDB(t)
	seedMigrationFixture(t, db, 3)
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}

	writer := &upsertDBWriter{db: db}
	service := newServiceWith(t, db, func(options *Options) {
		options.BatchSize = 2
		options.Writer = writer
	})
	job, err := service.Start(ctx, principal, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	advanceToReady(t, service, job.ID)
	if len(writer.written) != 3 {
		t.Fatalf("initial written = %v, want 3 chunks", writer.written)
	}

	// Drop ONLY chunk-b's target embedding and re-enter verification.
	if err := db.Where("chunk_id = ? AND model = ?", "chunk-b", "target-embed").Delete(&models.ChunkEmbedding{}).Error; err != nil {
		t.Fatalf("delete chunk-b target embedding: %v", err)
	}
	if err := db.Model(&models.EmbeddingMigration{}).Where("id = ?", job.ID).Update("status", StatusVerifying).Error; err != nil {
		t.Fatalf("set verifying: %v", err)
	}
	writer.written = nil

	if err := service.Step(ctx, job.ID); err != nil { // verifying -> reembedding (done=2, total=3)
		t.Fatalf("verify step: %v", err)
	}
	mid, err := service.load(ctx, job.ID)
	if err != nil {
		t.Fatalf("load mid job: %v", err)
	}
	if mid.Status != StatusReembedding || mid.CursorChunkID != "" || mid.DoneChunks != 2 || mid.TotalChunks != 3 {
		t.Fatalf("mid job after partial missing = %+v, want reembedding cursor='' done=2 total=3", mid)
	}

	final := advanceToReady(t, service, job.ID)
	if len(writer.written) != 1 || writer.written[0] != "chunk-b" {
		t.Fatalf("expected only missing chunk-b to be re-embedded, got %v", writer.written)
	}
	if final.DoneChunks != 3 || final.TotalChunks != 3 {
		t.Fatalf("progress overflowed or drifted: done=%d total=%d", final.DoneChunks, final.TotalChunks)
	}
}

// Regression test for S7: keyword-only lexical-table chunks (index_role='keyword')
// MUST be excluded consistently across Start, reembedBatch, verifyCounts, and
// missingChunks so they are never embedded and never drift TotalChunks.
func TestEmbeddingMigrationExcludesKeywordOnlyChunksConsistently(t *testing.T) {
	db := openTestDB(t)
	seedMigrationFixture(t, db, 2)
	now := time.Now().UTC()
	for _, id := range []string{"kw-1", "kw-2"} {
		if err := db.Create(&models.Chunk{
			ID: id, TenantID: "tenant-1", KnowledgeBaseID: "kb-1",
			DocumentVersionID: "version-1", ParentID: "parent-1", Ordinal: 10, Content: "table row",
			ContentHash: "hash-" + id, IndexRole: indexRoleKeyword,
			Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed keyword chunk %s: %v", id, err)
		}
	}

	ctx := context.Background()
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}
	writer := &upsertDBWriter{db: db}
	service := newServiceWith(t, db, func(options *Options) {
		options.BatchSize = 2
		options.Writer = writer
	})

	job, err := service.Start(ctx, principal, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if job.TotalChunks != 2 {
		t.Fatalf("Start TotalChunks = %d, want 2 (must exclude keyword-only chunks)", job.TotalChunks)
	}
	final := advanceToReady(t, service, job.ID)
	if len(writer.written) != 2 {
		t.Fatalf("embedded chunks = %v, want only the 2 vector chunks", writer.written)
	}
	for _, id := range writer.written {
		if id == "kw-1" || id == "kw-2" {
			t.Fatalf("keyword-only chunk %s must not be embedded during migration", id)
		}
	}
	if final.DoneChunks != 2 || final.TotalChunks != 2 {
		t.Fatalf("final counts = done:%d total:%d, want 2/2", final.DoneChunks, final.TotalChunks)
	}
}

func TestRollbackDeletesTargetEmbeddingsNotFoundMappingAndConsistentLockOrder(t *testing.T) {
	db := openTestDB(t)
	seedMigrationFixture(t, db, 1)
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}
	service := newServiceWith(t, db, nil)

	// Missing migration ID maps gorm.ErrRecordNotFound -> apperror.ErrNotFound across all mutations.
	for name, call := range map[string]func() (models.EmbeddingMigration, error){
		"cutover": func() (models.EmbeddingMigration, error) {
			return service.Cutover(ctx, principal, "kb-1", "emig-missing")
		},
		"rollback": func() (models.EmbeddingMigration, error) {
			return service.Rollback(ctx, principal, "kb-1", "emig-missing")
		},
		"cancel": func() (models.EmbeddingMigration, error) {
			return service.Cancel(ctx, principal, "kb-1", "emig-missing")
		},
		"finalize": func() (models.EmbeddingMigration, error) {
			return service.Finalize(ctx, principal, "kb-1", "emig-missing")
		},
	} {
		if _, err := call(); !errors.Is(err, apperror.ErrNotFound) {
			t.Fatalf("%s(missing migration) = %v, want apperror.ErrNotFound", name, err)
		}
	}

	// Seed source embedding + a second tenant's target-embed row to prove tenant_id scoping on DELETE.
	now := time.Now().UTC()
	for _, row := range []models.ChunkEmbedding{
		{ChunkID: "chunk-a", TenantID: "tenant-1", KnowledgeBaseID: "kb-1", Model: "source-embed", Dimension: 4, Embedding: "src", CreatedAt: now, UpdatedAt: now},
		{ChunkID: "chunk-other", TenantID: "tenant-2", KnowledgeBaseID: "kb-1", Model: "target-embed", Dimension: 8, Embedding: "other", CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(&row).Error; err != nil {
			t.Fatalf("seed chunk_embedding %s: %v", row.ChunkID, err)
		}
	}

	job, err := service.Start(ctx, principal, "kb-1", "target-embed")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	advanceToReady(t, service, job.ID)

	// Record table query order in Cutover and Rollback to verify knowledge_bases is locked BEFORE embedding_migrations.
	var lockTables []string
	const cbName = "test:capture_lock_order"
	if err := db.Callback().Query().Before("gorm:query").Register(cbName, func(tx *gorm.DB) {
		if tx.Statement != nil && (tx.Statement.Table == "knowledge_bases" || tx.Statement.Table == "embedding_migrations") {
			lockTables = append(lockTables, tx.Statement.Table)
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	defer func() { _ = db.Callback().Query().Remove(cbName) }()

	lockTables = nil
	if _, err := service.Cutover(ctx, principal, "kb-1", job.ID); err != nil {
		t.Fatalf("cutover: %v", err)
	}
	if len(lockTables) < 2 || lockTables[0] != "knowledge_bases" || lockTables[1] != "embedding_migrations" {
		t.Fatalf("Cutover lock order = %v, want [knowledge_bases, embedding_migrations, ...]", lockTables)
	}

	lockTables = nil
	if _, err := service.Rollback(ctx, principal, "kb-1", job.ID); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if len(lockTables) < 2 || lockTables[0] != "knowledge_bases" || lockTables[1] != "embedding_migrations" {
		t.Fatalf("Rollback lock order = %v, want [knowledge_bases, embedding_migrations, ...]", lockTables)
	}

	// Target rows for tenant-1 must be deleted on Rollback; source rows and tenant-2 rows must survive.
	var t1Target, t1Source, t2Target int64
	db.Model(&models.ChunkEmbedding{}).Where("tenant_id = ? AND model = ?", "tenant-1", "target-embed").Count(&t1Target)
	db.Model(&models.ChunkEmbedding{}).Where("tenant_id = ? AND model = ?", "tenant-1", "source-embed").Count(&t1Source)
	db.Model(&models.ChunkEmbedding{}).Where("tenant_id = ? AND model = ?", "tenant-2", "target-embed").Count(&t2Target)
	if t1Target != 0 || t1Source != 1 || t2Target != 1 {
		t.Fatalf("post-rollback chunk_embeddings: t1Target=%d t1Source=%d t2Target=%d (want 0, 1, 1)", t1Target, t1Source, t2Target)
	}
}

func TestStartRejectsSameModelDifferentDimension(t *testing.T) {
	db := openTestDB(t)
	if sqlDB, err := db.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	seedMigrationFixture(t, db, 1)
	sameModelDiffDim := newServiceWith(t, db, func(options *Options) {
		options.Models = fixedCatalog{binding: embedding.Binding{Model: "source-embed", Dimension: 8}}
	})
	_, err := sameModelDiffDim.Start(context.Background(), authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}, "kb-1", "source-embed")
	if err == nil || !strings.Contains(err.Error(), "distinct target model name") {
		t.Fatalf("same model different dimension must be rejected to protect chunk_embeddings PK, got err=%v", err)
	}
}
