// Package embeddingmigration owns the managed vector-space move for one
// knowledge base: build the target index, re-embed chunks in batches, verify,
// cut over and roll back. It never changes the knowledge-base binding while
// chunks are still being written, so retrieval keeps using the source space
// until an explicit cutover.
package embeddingmigration

import (
	"context"
	"crypto/rand"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	StatusPending                 = "pending"
	StatusBuilding                = "building_index"
	StatusReembedding             = "reembedding"
	StatusVerifying               = "verifying"
	StatusReady                   = "ready"
	StatusCutover                 = "cutover"
	StatusFinalized               = "finalized"
	StatusRolledBack              = "rolled_back"
	StatusCancelled               = "cancelled"
	StatusFailed                  = "failed"
	defaultBatchSize              = 256
	indexRoleKeyword              = "keyword"
	defaultStaleAfter             = 5 * time.Minute
	defaultBuildHeartbeatInterval = 1 * time.Minute
	ensureIndexLockToken          = "embedding_migration_ensure_index"
)

// chunkEmbeddingDeleteBatchSize bounds each DELETE FROM chunk_embeddings batch
// during Rollback, Cancel, Finalize, and MarkFailed so large knowledge bases
// never hold row locks or emit a single giant DELETE transaction.
var chunkEmbeddingDeleteBatchSize = 5000

var activeStatuses = []string{StatusPending, StatusBuilding, StatusReembedding, StatusVerifying, StatusReady, StatusCutover}

var chunkStatuses = []string{status.Embedded, status.EvidenceReady}

// Authorizer is the slice of authorization the migration needs: knowledge-base
// read for status and write for every state change.
type Authorizer interface {
	AuthorizeResource(ctx context.Context, principal authz.Principal, target authz.ResourceTarget, action string) (bool, error)
}

// ModelCatalog resolves the target model to the vector space it serves.
type ModelCatalog interface {
	ResolveEmbeddingModel(ctx context.Context, tenantID, requested string) (embedding.Binding, error)
}

// EmbedderFactory builds an adapter for a model that is not yet the knowledge
// base binding; the migration embeds into that model.
type EmbedderFactory interface {
	EmbedderForModel(ctx context.Context, tenantID, modelName string) (embedding.Binding, embedding.Embedder, error)
}

// Writer persists target-space vectors without touching the source space.
type Writer interface {
	WriteVariants(ctx context.Context, model string, records []VariantRecord) error
}

// VariantRecord is one target-space vector.
type VariantRecord struct {
	ChunkID         string
	TenantID        string
	KnowledgeBaseID string
	Dimension       int
	Vector          []float32
}

// IndexEnsurer builds the HNSW index for a target dimension.
type IndexEnsurer interface {
	EnsureIndex(ctx context.Context, dimension int) error
}

// Publisher enqueues the next batch step.
type Publisher interface {
	EnqueueEmbeddingMigration(ctx context.Context, tenantID, migrationID string, attempt int) error
}

type Options struct {
	DB                     *gorm.DB
	Authz                  Authorizer
	Models                 ModelCatalog
	EmbedderFactory        EmbedderFactory
	Writer                 Writer
	Indexer                IndexEnsurer
	Publisher              Publisher
	BatchSize              int
	BuildHeartbeatInterval time.Duration
}

type Service struct {
	db                     *gorm.DB
	maintenanceDB          *gorm.DB
	authz                  Authorizer
	models                 ModelCatalog
	embedderFactory        EmbedderFactory
	writer                 Writer
	indexer                IndexEnsurer
	publisher              Publisher
	batchSize              int
	buildHeartbeatInterval time.Duration
	indexMu                sync.Mutex
	dimBuilders            map[int]string
	lastAttempt            atomic.Int64
}

// SetMaintenanceDB configures the BYPASSRLS handle used for cross-tenant
// stalled-migration reconciliation.
func (s *Service) SetMaintenanceDB(db *gorm.DB) {
	if s != nil {
		s.maintenanceDB = db
	}
}

func (s *Service) maintDB() *gorm.DB {
	if s != nil && s.maintenanceDB != nil {
		return s.maintenanceDB
	}
	return s.db
}

func (s *Service) tryAcquireDimBuild(dimension int, migrationID string) (acquired bool, sameMigration bool) {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	if s.dimBuilders == nil {
		s.dimBuilders = make(map[int]string)
	}
	if activeID, busy := s.dimBuilders[dimension]; busy {
		return false, activeID == migrationID
	}
	s.dimBuilders[dimension] = migrationID
	return true, false
}

func (s *Service) releaseDimBuild(dimension int, migrationID string) {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	if s.dimBuilders[dimension] == migrationID {
		delete(s.dimBuilders, dimension)
	}
}

func NewService(options Options) (*Service, error) {
	if options.DB == nil {
		return nil, fmt.Errorf("embedding migration requires a database")
	}
	if options.Authz == nil {
		return nil, fmt.Errorf("embedding migration requires authorization")
	}
	if options.Models == nil || options.EmbedderFactory == nil || options.Writer == nil || options.Indexer == nil {
		return nil, fmt.Errorf("embedding migration dependencies are incomplete")
	}
	batchSize := options.BatchSize
	if batchSize <= 0 {
		batchSize = defaultBatchSize
	}
	heartbeatInterval := options.BuildHeartbeatInterval
	if heartbeatInterval <= 0 {
		heartbeatInterval = defaultBuildHeartbeatInterval
	}
	return &Service{
		db: options.DB, authz: options.Authz, models: options.Models,
		embedderFactory: options.EmbedderFactory, writer: options.Writer,
		indexer: options.Indexer, publisher: options.Publisher, batchSize: batchSize,
		buildHeartbeatInterval: heartbeatInterval,
	}, nil
}

// Start validates the target and records one migration. It does not touch the
// binding; a worker builds the target space in batches.
func (s *Service) Start(ctx context.Context, principal authz.Principal, knowledgeBaseID, targetModel string) (models.EmbeddingMigration, error) {
	if err := s.authorizeWrite(ctx, principal, knowledgeBaseID); err != nil {
		return models.EmbeddingMigration{}, err
	}
	var knowledgeBase models.KnowledgeBase
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", knowledgeBaseID).Take(&knowledgeBase).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return models.EmbeddingMigration{}, apperror.ErrNotFound
		}
		return models.EmbeddingMigration{}, fmt.Errorf("load knowledge base: %w", err)
	}
	source := embedding.Binding{Model: knowledgeBase.EmbeddingModel, Dimension: knowledgeBase.EmbeddingDimension}
	if source.Model == "" || source.Dimension <= 0 {
		return models.EmbeddingMigration{}, apperror.Invalidf("knowledge base has no embedding binding; run the binding backfill first")
	}
	target, err := s.models.ResolveEmbeddingModel(ctx, principal.TenantID, targetModel)
	if err != nil {
		return models.EmbeddingMigration{}, err
	}
	if target == source {
		return models.EmbeddingMigration{}, apperror.Invalidf("knowledge base is already bound to %s/%d", target.Model, target.Dimension)
	}
	if target.Model == source.Model {
		return models.EmbeddingMigration{}, apperror.Invalidf("cannot migrate in place between dimensions for the same embedding model %q; register a distinct target model name", target.Model)
	}
	var active int64
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Model(&models.EmbeddingMigration{}).
		Where("knowledge_base_id = ? AND status IN ?", knowledgeBaseID, activeStatuses).Count(&active).Error; err != nil {
		return models.EmbeddingMigration{}, fmt.Errorf("check active migration: %w", err)
	}
	if active > 0 {
		return models.EmbeddingMigration{}, fmt.Errorf("%w: a migration is already active for this knowledge base", apperror.ErrConflict)
	}
	var total int64
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Table("chunks").
		Where("knowledge_base_id = ? AND parent_id IS NOT NULL AND status IN ? AND index_role <> ?", knowledgeBaseID, chunkStatuses, indexRoleKeyword).
		Count(&total).Error; err != nil {
		return models.EmbeddingMigration{}, fmt.Errorf("count chunks: %w", err)
	}
	id, err := newID("emig")
	if err != nil {
		return models.EmbeddingMigration{}, err
	}
	now := time.Now().UTC()
	job := models.EmbeddingMigration{
		ID: id, TenantID: principal.TenantID, KnowledgeBaseID: knowledgeBaseID, Status: StatusPending,
		SourceModel: source.Model, SourceDimension: source.Dimension,
		TargetModel: target.Model, TargetDimension: target.Dimension,
		TotalChunks: total, CreatedBy: principal.SubjectID, CreatedAt: now, UpdatedAt: now,
	}
	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		// Lock the knowledge base row first (consistent lock order across Start,
		// Cutover, Rollback, Cancel, and Finalize) to prevent AB-BA deadlocks
		// and serialize Start against concurrent Start/Cutover calls.
		lockedKB, err := lockKnowledgeBaseForUpdate(tx, principal.TenantID, knowledgeBaseID)
		if err != nil {
			return err
		}
		if lockedKB.EmbeddingModel != source.Model || lockedKB.EmbeddingDimension != source.Dimension {
			return fmt.Errorf("%w: knowledge base embedding binding changed concurrently", apperror.ErrConflict)
		}
		var activeInTx int64
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.EmbeddingMigration{}).
			Where("knowledge_base_id = ? AND status IN ?", knowledgeBaseID, activeStatuses).Count(&activeInTx).Error; err != nil {
			return err
		}
		if activeInTx > 0 {
			return fmt.Errorf("%w: a migration is already active for this knowledge base", apperror.ErrConflict)
		}
		if err := tx.Create(&job).Error; err != nil {
			return err
		}
		return s.recordAuditTx(tx, principal.TenantID, principal.SubjectID, "embedding_migration_started", id,
			fmt.Sprintf("%s/%d -> %s/%d", source.Model, source.Dimension, target.Model, target.Dimension), now)
	})
	if err != nil {
		if errors.Is(err, apperror.ErrNotFound) {
			return models.EmbeddingMigration{}, apperror.ErrNotFound
		}
		return models.EmbeddingMigration{}, fmt.Errorf("create migration: %w", err)
	}
	if s.publisher != nil {
		if err := s.publisher.EnqueueEmbeddingMigration(ctx, job.TenantID, job.ID, 0); err != nil {
			return job, fmt.Errorf("enqueue migration: %w", err)
		}
	}
	return job, nil
}

// Step advances the job by one unit of work. It is idempotent at batch
// boundaries: a repeated task re-reads the cursor and upserts the same rows.
func (s *Service) Step(ctx context.Context, migrationID string) error {
	var job models.EmbeddingMigration
	query := s.db.WithContext(ctx)
	if tenantID, ok := tenantdb.TenantFrom(ctx); ok {
		query = tenantdb.MustScoped(query, tenantID)
	}
	if err := query.Where("id = ?", migrationID).Take(&job).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return apperror.ErrNotFound
		}
		return fmt.Errorf("load migration: %w", err)
	}
	switch job.Status {
	case StatusPending:
		advanced, _, err := s.transitionStatus(ctx, job.ID, job.TenantID, StatusPending, func(now time.Time) map[string]any {
			return map[string]any{"status": StatusBuilding, "started_at": now, "updated_at": now}
		})
		if err != nil {
			return err
		}
		if !advanced {
			return nil
		}
		return s.buildTargetIndexAndAdvance(ctx, job)
	case StatusBuilding:
		return s.buildTargetIndexAndAdvance(ctx, job)
	case StatusReembedding:
		_, advanced, updatedAt, err := s.reembedBatch(ctx, job)
		if err != nil {
			return err
		}
		if !advanced {
			return nil
		}
		return s.enqueueNext(ctx, job, s.nextStepAttempt(updatedAt))
	case StatusVerifying:
		total, missing, err := s.verifyCounts(ctx, job)
		if err != nil {
			return err
		}
		if missing > 0 {
			done := total - missing
			if done < 0 {
				done = 0
			}
			advanced, updatedAt, err := s.transitionStatus(ctx, job.ID, job.TenantID, StatusVerifying, func(now time.Time) map[string]any {
				return map[string]any{
					"status":          StatusReembedding,
					"cursor_chunk_id": "",
					"done_chunks":     done,
					"total_chunks":    total,
					"updated_at":      now,
				}
			})
			if err != nil {
				return err
			}
			if !advanced {
				return nil
			}
			return s.enqueueNext(ctx, job, s.nextStepAttempt(updatedAt))
		}
		_, _, err = s.transitionStatus(ctx, job.ID, job.TenantID, StatusVerifying, func(now time.Time) map[string]any {
			return map[string]any{
				"status":       StatusReady,
				"done_chunks":  total,
				"total_chunks": total,
				"ready_at":     now,
				"updated_at":   now,
			}
		})
		return err
	default:
		// Terminal or operator-controlled state: a duplicate delivery is a no-op.
		return nil
	}
}

// buildTargetIndexAndAdvance serializes EnsureIndex and the Building ->
// Reembedding status transition under the same lock so a racing duplicate
// delivery or concurrent migration never sees StatusBuilding after EnsureIndex
// finishes and never drops an in-progress CONCURRENTLY index while it is still
// marked INVALID in Postgres.
func (s *Service) buildTargetIndexAndAdvance(ctx context.Context, job models.EmbeddingMigration) error {
	advanced, updatedAt, err := s.ensureIndexGuarded(ctx, job.ID, job.TenantID, job.TargetDimension)
	if err != nil {
		return err
	}
	if !advanced {
		return nil
	}
	return s.enqueueNext(ctx, job, s.nextStepAttempt(updatedAt))
}

func (s *Service) heartbeatInterval() time.Duration {
	if s != nil && s.buildHeartbeatInterval > 0 {
		return s.buildHeartbeatInterval
	}
	return defaultBuildHeartbeatInterval
}

func (s *Service) startBuildHeartbeat(ctx context.Context, migrationID, tenantID string) func() {
	interval := s.heartbeatInterval()
	if interval <= 0 {
		return func() {}
	}
	hbCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				tickCtx, tickCancel := context.WithTimeout(hbCtx, 5*time.Second)
				_ = tenantdb.InTx(tickCtx, s.db, tenantID, func(tx *gorm.DB) error {
					return tenantdb.MustScoped(tx, tenantID).Model(&models.EmbeddingMigration{}).
						Where("id = ? AND status = ?", migrationID, StatusBuilding).
						Update("updated_at", time.Now().UTC()).Error
				})
				tickCancel()
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
}

func (s *Service) ensureIndexGuarded(ctx context.Context, migrationID, tenantID string, dimension int) (bool, time.Time, error) {
	acquired, sameMigration := s.tryAcquireDimBuild(dimension, migrationID)
	if !acquired {
		if sameMigration {
			// Idempotent duplicate delivery for the same migration already
			// building in-process: acknowledge without queuing a duplicate.
			return false, time.Time{}, nil
		}
		// Another KB's migration is building this dimension's index: return a
		// retryable error so the queue retries with normal backoff instead of
		// stranding this migration until stalled-job reconciliation.
		return false, time.Time{}, fmt.Errorf("embedding_index_lock_busy: dimension %d index build already in progress", dimension)
	}
	defer s.releaseDimBuild(dimension, migrationID)

	if maint := s.maintDB(); maint != nil && maint.Dialector != nil && maint.Dialector.Name() == "postgres" {
		sqlDB, err := maint.DB()
		if err != nil {
			return false, time.Time{}, fmt.Errorf("acquire db handle for index lock: %w", err)
		}
		conn, err := sqlDB.Conn(ctx)
		if err != nil {
			return false, time.Time{}, fmt.Errorf("acquire db connection for index lock: %w", err)
		}
		lockKey := fmt.Sprintf("%s:%d", ensureIndexLockToken, dimension)
		var pgAcquired bool
		if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock(hashtextextended($1, 0))", lockKey).Scan(&pgAcquired); err != nil {
			_ = conn.Close()
			return false, time.Time{}, fmt.Errorf("acquire embedding index lock: %w", err)
		}
		if !pgAcquired {
			_ = conn.Close()
			return false, time.Time{}, fmt.Errorf("embedding_index_lock_busy: dimension %d index build already in progress", dimension)
		}
		defer func() {
			unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			var unlocked bool
			if err := conn.QueryRowContext(unlockCtx, "SELECT pg_advisory_unlock(hashtextextended($1, 0))", lockKey).Scan(&unlocked); err != nil || !unlocked {
				// Discard the physical connection so a session that may still
				// hold the advisory lock is never returned to database/sql's pool.
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			}
			_ = conn.Close()
		}()
	}

	var current models.EmbeddingMigration
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Where("id = ?", migrationID).Take(&current).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, time.Time{}, nil
		}
		return false, time.Time{}, fmt.Errorf("recheck migration before index build: %w", err)
	}
	if current.Status != StatusBuilding {
		return false, time.Time{}, nil
	}

	stopHeartbeat := s.startBuildHeartbeat(ctx, migrationID, tenantID)
	defer stopHeartbeat()
	err := s.indexer.EnsureIndex(ctx, dimension)
	stopHeartbeat()
	if err != nil {
		revertCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _, _ = s.transitionStatus(revertCtx, migrationID, tenantID, StatusBuilding, func(now time.Time) map[string]any {
			return map[string]any{"status": StatusPending, "updated_at": now}
		})
		return false, time.Time{}, fmt.Errorf("build target index: %w", err)
	}
	return s.transitionStatus(ctx, migrationID, tenantID, StatusBuilding, func(now time.Time) map[string]any {
		return map[string]any{"status": StatusReembedding, "updated_at": now}
	})
}

// ReconcileStalled re-enqueues active in-progress migrations whose updated_at
// has not advanced within staleAfter, recovering jobs stranded by a worker
// crash between DB commit and Asynq enqueue.
func (s *Service) ReconcileStalled(ctx context.Context, staleAfter time.Duration) (int, error) {
	if s.publisher == nil {
		return 0, nil
	}
	if staleAfter <= 0 {
		staleAfter = defaultStaleAfter
	}
	cutoff := time.Now().UTC().Add(-staleAfter)
	var stalled []models.EmbeddingMigration
	if err := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "embedding migration reconcile: re-enqueue stalled jobs across tenants").
		Where("status IN ? AND updated_at <= ?", []string{StatusPending, StatusBuilding, StatusReembedding, StatusVerifying}, cutoff).
		Order("updated_at ASC").
		Find(&stalled).Error; err != nil {
		return 0, fmt.Errorf("list stalled embedding migrations: %w", err)
	}
	requeued := 0
	for _, job := range stalled {
		now := monotonicNow(job.UpdatedAt)
		res := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "embedding migration reconcile: claim stalled job before re-enqueue").
			Model(&models.EmbeddingMigration{}).
			Where("id = ? AND status = ? AND updated_at = ?", job.ID, job.Status, job.UpdatedAt).
			Update("updated_at", now)
		if res.Error != nil {
			return requeued, fmt.Errorf("claim stalled migration %s: %w", job.ID, res.Error)
		}
		if res.RowsAffected == 0 {
			continue
		}
		if err := s.enqueueNext(ctx, job, s.nextStepAttempt(now)); err != nil {
			return requeued, fmt.Errorf("re-enqueue stalled migration %s: %w", job.ID, err)
		}
		requeued++
	}
	return requeued, nil
}

func (s *Service) transitionStatus(ctx context.Context, migrationID, tenantID, expectedStatus string, fields func(time.Time) map[string]any) (bool, time.Time, error) {
	advanced := false
	var nextTime time.Time
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		var current models.EmbeddingMigration
		if err := lockForUpdate(tx).Where("id = ? AND tenant_id = ?", migrationID, tenantID).Take(&current).Error; err != nil {
			return err
		}
		if current.Status != expectedStatus {
			return nil
		}
		nextTime = monotonicNow(current.UpdatedAt)
		result := tx.Model(&models.EmbeddingMigration{}).
			Where("id = ? AND tenant_id = ? AND status = ?", migrationID, tenantID, expectedStatus).
			Updates(fields(nextTime))
		if result.Error != nil {
			return result.Error
		}
		advanced = result.RowsAffected > 0
		return nil
	})
	return advanced, nextTime, err
}

func (s *Service) reembedBatch(ctx context.Context, job models.EmbeddingMigration) (bool, bool, time.Time, error) {
	var chunks []struct {
		ID      string
		Content string
	}
	if err := tenantdb.InTx(ctx, s.db, job.TenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, job.TenantID).Table("chunks AS c").
			Select("c.id, c.content").
			Where("c.knowledge_base_id = ? AND c.parent_id IS NOT NULL AND c.status IN ? AND c.index_role <> ? AND c.id > ?", job.KnowledgeBaseID, chunkStatuses, indexRoleKeyword, job.CursorChunkID).
			Where("NOT EXISTS (SELECT 1 FROM chunk_embeddings e WHERE e.tenant_id = c.tenant_id AND e.chunk_id = c.id AND e.model = ?)", job.TargetModel).
			Order("c.id").Limit(s.batchSize).Scan(&chunks).Error
	}); err != nil {
		return false, false, time.Time{}, fmt.Errorf("load migration batch: %w", err)
	}
	if len(chunks) == 0 {
		advanced := false
		var nextTime time.Time
		err := tenantdb.InTx(ctx, s.db, job.TenantID, func(tx *gorm.DB) error {
			var current models.EmbeddingMigration
			if err := lockForUpdate(tx).Where("id = ? AND tenant_id = ?", job.ID, job.TenantID).Take(&current).Error; err != nil {
				return err
			}
			if current.Status != StatusReembedding || current.CursorChunkID != job.CursorChunkID {
				return nil
			}
			nextTime = monotonicNow(current.UpdatedAt)
			result := tx.Model(&models.EmbeddingMigration{}).
				Where("id = ? AND tenant_id = ? AND status = ? AND cursor_chunk_id = ?", job.ID, job.TenantID, StatusReembedding, job.CursorChunkID).
				Updates(map[string]any{"status": StatusVerifying, "updated_at": nextTime})
			if result.Error != nil {
				return result.Error
			}
			advanced = result.RowsAffected > 0
			return nil
		})
		return false, advanced, nextTime, err
	}
	binding, adapter, err := s.embedderFactory.EmbedderForModel(ctx, job.TenantID, job.TargetModel)
	if err != nil {
		return false, false, time.Time{}, err
	}
	if binding.Model != job.TargetModel || binding.Dimension != job.TargetDimension {
		return false, false, time.Time{}, fmt.Errorf("target model %q resolved to %s/%d, migration expects %d dimensions", job.TargetModel, binding.Model, binding.Dimension, job.TargetDimension)
	}
	texts := make([]string, len(chunks))
	for i := range chunks {
		texts[i] = chunks[i].Content
	}
	vectors, err := adapter.Embed(ctx, texts)
	if err != nil {
		return false, false, time.Time{}, fmt.Errorf("embed migration batch: %w", err)
	}
	if len(vectors) != len(chunks) {
		return false, false, time.Time{}, fmt.Errorf("embed migration batch returned %d vectors for %d chunks", len(vectors), len(chunks))
	}
	records := make([]VariantRecord, len(chunks))
	for i := range chunks {
		if len(vectors[i]) != job.TargetDimension {
			return false, false, time.Time{}, fmt.Errorf("chunk %s has dimension %d, migration expects %d", chunks[i].ID, len(vectors[i]), job.TargetDimension)
		}
		records[i] = VariantRecord{
			ChunkID: chunks[i].ID, TenantID: job.TenantID, KnowledgeBaseID: job.KnowledgeBaseID,
			Dimension: job.TargetDimension, Vector: vectors[i],
		}
	}
	// Re-check status/cursor before writing target variants so a cancelled or
	// already-advanced duplicate delivery avoids redundant/stale writes.
	var latest models.EmbeddingMigration
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), job.TenantID).Where("id = ?", job.ID).Take(&latest).Error; err != nil {
		return false, false, time.Time{}, fmt.Errorf("recheck migration before write: %w", err)
	}
	if latest.Status != StatusReembedding || latest.CursorChunkID != job.CursorChunkID {
		return false, false, time.Time{}, nil
	}
	if err := s.writer.WriteVariants(tenantdb.WithTenant(ctx, job.TenantID), job.TargetModel, records); err != nil {
		return false, false, time.Time{}, err
	}
	last := chunks[len(chunks)-1].ID
	more := len(chunks) == s.batchSize
	advanced := false
	cleanupWritten := false
	var nextTime time.Time
	if err := tenantdb.InTx(ctx, s.db, job.TenantID, func(tx *gorm.DB) error {
		var current models.EmbeddingMigration
		if err := lockForUpdate(tx).Where("id = ? AND tenant_id = ?", job.ID, job.TenantID).Take(&current).Error; err != nil {
			return err
		}
		if current.Status != StatusReembedding || current.CursorChunkID != job.CursorChunkID {
			if current.Status == StatusCancelled || current.Status == StatusFailed || current.Status == StatusRolledBack {
				cleanupWritten = true
			}
			return nil
		}
		nextTime = monotonicNow(current.UpdatedAt)
		updates := map[string]any{
			"cursor_chunk_id": last,
			"done_chunks":     gorm.Expr("done_chunks + ?", len(chunks)),
			"updated_at":      nextTime,
		}
		if !more {
			updates["status"] = StatusVerifying
		}
		result := tx.Model(&models.EmbeddingMigration{}).
			Where("id = ? AND tenant_id = ? AND status = ? AND cursor_chunk_id = ?", job.ID, job.TenantID, StatusReembedding, job.CursorChunkID).
			Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		advanced = result.RowsAffected > 0
		return nil
	}); err != nil {
		return false, false, time.Time{}, err
	}
	if cleanupWritten && job.TargetModel != job.SourceModel {
		// Cancel/MarkFailed/Rollback committed while WriteVariants was in flight.
		// Delete the just-written target variants so no orphaned rows survive.
		writtenIDs := make([]string, len(chunks))
		for i := range chunks {
			writtenIDs[i] = chunks[i].ID
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_ = s.deleteChunkEmbeddingIDs(cleanupCtx, job.TenantID, job.KnowledgeBaseID, job.TargetModel, writtenIDs)
	}
	return more, advanced, nextTime, nil
}

func (s *Service) verifyCounts(ctx context.Context, job models.EmbeddingMigration) (int64, int64, error) {
	var total int64
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), job.TenantID).Table("chunks AS c").
		Where("c.knowledge_base_id = ? AND c.parent_id IS NOT NULL AND c.status IN ? AND c.index_role <> ?", job.KnowledgeBaseID, chunkStatuses, indexRoleKeyword).
		Count(&total).Error; err != nil {
		return 0, 0, fmt.Errorf("count migration chunks: %w", err)
	}
	missing, err := s.missingChunks(ctx, job)
	if err != nil {
		return 0, 0, err
	}
	return total, missing, nil
}

func (s *Service) missingChunks(ctx context.Context, job models.EmbeddingMigration) (int64, error) {
	var missing int64
	err := tenantdb.MustScoped(s.db.WithContext(ctx), job.TenantID).Table("chunks AS c").
		Where("c.knowledge_base_id = ? AND c.parent_id IS NOT NULL AND c.status IN ? AND c.index_role <> ?", job.KnowledgeBaseID, chunkStatuses, indexRoleKeyword).
		Where("NOT EXISTS (SELECT 1 FROM chunk_embeddings e WHERE e.tenant_id = c.tenant_id AND e.chunk_id = c.id AND e.model = ?)", job.TargetModel).
		Count(&missing).Error
	if err != nil {
		return 0, fmt.Errorf("verify migration: %w", err)
	}
	return missing, nil
}

func (s *Service) enqueueNext(ctx context.Context, job models.EmbeddingMigration, attempt int) error {
	if s.publisher == nil {
		return nil
	}
	if attempt <= 0 {
		attempt = s.nextStepAttempt(time.Now().UTC())
	}
	return s.publisher.EnqueueEmbeddingMigration(ctx, job.TenantID, job.ID, attempt)
}

func (s *Service) nextStepAttempt(ts time.Time) int {
	cand := ts.UnixMicro()
	if cand <= 0 {
		cand = 1
	}
	for {
		prev := s.lastAttempt.Load()
		next := cand
		if next <= prev {
			next = prev + 1
		}
		if s.lastAttempt.CompareAndSwap(prev, next) {
			return int(next)
		}
	}
}

func monotonicNow(prev time.Time) time.Time {
	now := time.Now().UTC().Truncate(time.Microsecond)
	prevTrunc := prev.UTC().Truncate(time.Microsecond)
	if !now.After(prevTrunc) {
		return prevTrunc.Add(time.Microsecond)
	}
	return now
}

// Cutover flips the binding after verification. The target rows already exist,
// so retrieval switches spaces with one row update.
func (s *Service) Cutover(ctx context.Context, principal authz.Principal, knowledgeBaseID, migrationID string) (models.EmbeddingMigration, error) {
	if err := s.authorizeWrite(ctx, principal, knowledgeBaseID); err != nil {
		return models.EmbeddingMigration{}, err
	}
	var job models.EmbeddingMigration
	err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if _, err := lockKnowledgeBaseForUpdate(tx, principal.TenantID, knowledgeBaseID); err != nil {
			return err
		}
		if err := lockForUpdate(tx).Where("id = ? AND tenant_id = ?", migrationID, principal.TenantID).Take(&job).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return err
		}
		if job.KnowledgeBaseID != knowledgeBaseID {
			return apperror.ErrNotFound
		}
		if job.Status != StatusReady {
			return apperror.Invalidf("migration is %s, only a ready migration can be cut over", job.Status)
		}
		var missing int64
		if err := tenantdb.MustScoped(tx, job.TenantID).Table("chunks AS c").
			Where("c.knowledge_base_id = ? AND c.parent_id IS NOT NULL AND c.status IN ? AND c.index_role <> ?", job.KnowledgeBaseID, chunkStatuses, indexRoleKeyword).
			Where("NOT EXISTS (SELECT 1 FROM chunk_embeddings e WHERE e.tenant_id = c.tenant_id AND e.chunk_id = c.id AND e.model = ?)", job.TargetModel).
			Count(&missing).Error; err != nil {
			return fmt.Errorf("verify migration before cutover: %w", err)
		}
		if missing > 0 {
			return fmt.Errorf("%w: %d chunks are still missing target embeddings for %s", apperror.ErrConflict, missing, job.TargetModel)
		}
		now := time.Now().UTC()
		if err := tx.Model(&models.KnowledgeBase{}).Where("id = ? AND tenant_id = ?", knowledgeBaseID, principal.TenantID).
			Updates(map[string]any{"embedding_model": job.TargetModel, "embedding_dimension": job.TargetDimension, "updated_at": now}).Error; err != nil {
			return err
		}
		if err := tx.Model(&models.EmbeddingMigration{}).Where("id = ? AND tenant_id = ?", job.ID, principal.TenantID).
			Updates(map[string]any{"status": StatusCutover, "cutover_at": now, "updated_at": now}).Error; err != nil {
			return err
		}
		return s.recordAuditTx(tx, job.TenantID, principal.SubjectID, "embedding_migration_cutover", job.ID,
			fmt.Sprintf("%s/%d -> %s/%d", job.SourceModel, job.SourceDimension, job.TargetModel, job.TargetDimension), now)
	})
	if err != nil {
		return models.EmbeddingMigration{}, fmt.Errorf("cut over migration: %w", err)
	}
	return s.loadForTenant(ctx, principal.TenantID, job.ID)
}

// Rollback returns the binding to the source space while the source variants
// still exist and removes orphaned target variants in bounded batches. It is
// only available before finalize.
func (s *Service) Rollback(ctx context.Context, principal authz.Principal, knowledgeBaseID, migrationID string) (models.EmbeddingMigration, error) {
	if err := s.authorizeWrite(ctx, principal, knowledgeBaseID); err != nil {
		return models.EmbeddingMigration{}, err
	}
	var cleanupModel string
	err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if _, err := lockKnowledgeBaseForUpdate(tx, principal.TenantID, knowledgeBaseID); err != nil {
			return err
		}
		var job models.EmbeddingMigration
		if err := lockForUpdate(tx).Where("id = ? AND tenant_id = ?", migrationID, principal.TenantID).Take(&job).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return err
		}
		if job.KnowledgeBaseID != knowledgeBaseID {
			return apperror.ErrNotFound
		}
		if job.Status == StatusRolledBack {
			if job.TargetModel != job.SourceModel {
				cleanupModel = job.TargetModel
			}
			return nil
		}
		if job.Status != StatusCutover {
			return apperror.Invalidf("migration is %s, only a cut-over migration can be rolled back", job.Status)
		}
		now := time.Now().UTC()
		if err := tx.Model(&models.KnowledgeBase{}).Where("id = ? AND tenant_id = ?", knowledgeBaseID, principal.TenantID).
			Updates(map[string]any{"embedding_model": job.SourceModel, "embedding_dimension": job.SourceDimension, "updated_at": now}).Error; err != nil {
			return err
		}
		if job.TargetModel != job.SourceModel {
			cleanupModel = job.TargetModel
		}
		if err := tx.Model(&models.EmbeddingMigration{}).Where("id = ? AND tenant_id = ?", job.ID, principal.TenantID).
			Updates(map[string]any{"status": StatusRolledBack, "finished_at": now, "updated_at": now}).Error; err != nil {
			return err
		}
		return s.recordAuditTx(tx, job.TenantID, principal.SubjectID, "embedding_migration_rolled_back", job.ID, "restored source embedding binding and removed target space", now)
	})
	if err != nil {
		return models.EmbeddingMigration{}, fmt.Errorf("roll back migration: %w", err)
	}
	if cleanupModel != "" {
		if err := s.deleteChunkEmbeddingsBatched(ctx, principal.TenantID, knowledgeBaseID, cleanupModel); err != nil {
			return models.EmbeddingMigration{}, fmt.Errorf("roll back migration cleanup: %w", err)
		}
	}
	return s.loadForTenant(ctx, principal.TenantID, migrationID)
}

// Cancel stops an active migration and removes target rows in bounded batches.
// The source space is untouched, so retrieval is unaffected.
func (s *Service) Cancel(ctx context.Context, principal authz.Principal, knowledgeBaseID, migrationID string) (models.EmbeddingMigration, error) {
	if err := s.authorizeWrite(ctx, principal, knowledgeBaseID); err != nil {
		return models.EmbeddingMigration{}, err
	}
	var cleanupModel string
	err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if _, err := lockKnowledgeBaseForUpdate(tx, principal.TenantID, knowledgeBaseID); err != nil {
			return err
		}
		var job models.EmbeddingMigration
		if err := lockForUpdate(tx).Where("id = ? AND tenant_id = ?", migrationID, principal.TenantID).Take(&job).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return err
		}
		if job.KnowledgeBaseID != knowledgeBaseID {
			return apperror.ErrNotFound
		}
		if job.Status == StatusCutover || job.Status == StatusFinalized {
			return apperror.Invalidf("a cut-over migration must be rolled back, not cancelled")
		}
		if job.Status == StatusCancelled || job.Status == StatusRolledBack || job.Status == StatusFailed {
			if job.TargetModel != job.SourceModel {
				cleanupModel = job.TargetModel
			}
			return nil
		}
		if job.TargetModel != job.SourceModel {
			cleanupModel = job.TargetModel
		}
		now := time.Now().UTC()
		if err := tx.Model(&models.EmbeddingMigration{}).Where("id = ? AND tenant_id = ?", job.ID, principal.TenantID).
			Updates(map[string]any{"status": StatusCancelled, "finished_at": now, "updated_at": now}).Error; err != nil {
			return err
		}
		return s.recordAuditTx(tx, job.TenantID, principal.SubjectID, "embedding_migration_cancelled", job.ID, "target space removed", now)
	})
	if err != nil {
		return models.EmbeddingMigration{}, fmt.Errorf("cancel migration: %w", err)
	}
	if cleanupModel != "" {
		if err := s.deleteChunkEmbeddingsBatched(ctx, principal.TenantID, knowledgeBaseID, cleanupModel); err != nil {
			return models.EmbeddingMigration{}, fmt.Errorf("cancel migration cleanup: %w", err)
		}
	}
	return s.loadForTenant(ctx, principal.TenantID, migrationID)
}

// Finalize ends the rollback window by deleting the source variants in bounded
// batches. The knowledge base stays on the target space.
func (s *Service) Finalize(ctx context.Context, principal authz.Principal, knowledgeBaseID, migrationID string) (models.EmbeddingMigration, error) {
	if err := s.authorizeWrite(ctx, principal, knowledgeBaseID); err != nil {
		return models.EmbeddingMigration{}, err
	}
	var cleanupModel string
	err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if _, err := lockKnowledgeBaseForUpdate(tx, principal.TenantID, knowledgeBaseID); err != nil {
			return err
		}
		var job models.EmbeddingMigration
		if err := lockForUpdate(tx).Where("id = ? AND tenant_id = ?", migrationID, principal.TenantID).Take(&job).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return err
		}
		if job.KnowledgeBaseID != knowledgeBaseID {
			return apperror.ErrNotFound
		}
		if job.Status == StatusFinalized {
			if job.TargetModel != job.SourceModel {
				cleanupModel = job.SourceModel
			}
			return nil
		}
		if job.Status != StatusCutover {
			return apperror.Invalidf("migration is %s, only a cut-over migration can be finalized", job.Status)
		}
		if job.TargetModel != job.SourceModel {
			cleanupModel = job.SourceModel
		}
		now := time.Now().UTC()
		if err := tx.Model(&models.EmbeddingMigration{}).Where("id = ? AND tenant_id = ?", job.ID, principal.TenantID).
			Updates(map[string]any{"status": StatusFinalized, "finished_at": now, "updated_at": now}).Error; err != nil {
			return err
		}
		return s.recordAuditTx(tx, job.TenantID, principal.SubjectID, "embedding_migration_finalized", job.ID, "source space removed", now)
	})
	if err != nil {
		return models.EmbeddingMigration{}, fmt.Errorf("finalize migration: %w", err)
	}
	if cleanupModel != "" {
		if err := s.deleteChunkEmbeddingsBatched(ctx, principal.TenantID, knowledgeBaseID, cleanupModel); err != nil {
			return models.EmbeddingMigration{}, fmt.Errorf("finalize migration cleanup: %w", err)
		}
	}
	return s.loadForTenant(ctx, principal.TenantID, migrationID)
}

// MarkFailed transitions an active in-progress migration to failed once retries
// are exhausted or a terminal error occurs, and cleans up any partially written
// target-space variants in bounded batches. Ready/cutover/terminal jobs are
// never overwritten.
func (s *Service) MarkFailed(ctx context.Context, tenantID, migrationID, errMsg string) error {
	tenantID = strings.TrimSpace(tenantID)
	migrationID = strings.TrimSpace(migrationID)
	if tenantID == "" || migrationID == "" {
		return nil
	}
	code := extractFailureCode(errMsg)
	var (
		kbID         string
		cleanupModel string
	)
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		var job models.EmbeddingMigration
		if err := lockForUpdate(tx).Where("id = ? AND tenant_id = ?", migrationID, tenantID).Take(&job).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		switch job.Status {
		case StatusPending, StatusBuilding, StatusReembedding, StatusVerifying:
		default:
			return nil
		}
		now := time.Now().UTC()
		result := tx.Model(&models.EmbeddingMigration{}).
			Where("id = ? AND tenant_id = ? AND status IN ?", migrationID, tenantID, []string{
				StatusPending, StatusBuilding, StatusReembedding, StatusVerifying,
			}).
			Updates(map[string]any{
				"status":        StatusFailed,
				"error_code":    code,
				"error_message": errMsg,
				"finished_at":   now,
				"updated_at":    now,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected > 0 && job.TargetModel != "" && job.TargetModel != job.SourceModel {
			kbID = job.KnowledgeBaseID
			cleanupModel = job.TargetModel
		}
		return nil
	}); err != nil {
		return fmt.Errorf("mark migration failed: %w", err)
	}
	if cleanupModel != "" && kbID != "" {
		if err := s.deleteChunkEmbeddingsBatched(ctx, tenantID, kbID, cleanupModel); err != nil {
			return fmt.Errorf("mark migration failed cleanup: %w", err)
		}
	}
	return nil
}

func extractFailureCode(errMsg string) string {
	const fallback = "embedding_migration_failed"
	trimmed := strings.TrimSpace(errMsg)
	if before, _, ok := strings.Cut(trimmed, ":"); ok {
		candidate := strings.TrimSpace(before)
		if len(candidate) >= 2 && len(candidate) <= 64 {
			valid := true
			for i := 0; i < len(candidate); i++ {
				ch := candidate[i]
				if !((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_') {
					valid = false
					break
				}
			}
			if valid && candidate[0] >= 'a' && candidate[0] <= 'z' {
				return candidate
			}
		}
	}
	return fallback
}

func (s *Service) deleteChunkEmbeddingsBatched(ctx context.Context, tenantID, knowledgeBaseID, model string) error {
	batchSize := chunkEmbeddingDeleteBatchSize
	if batchSize <= 0 {
		batchSize = 5000
	}
	for {
		var deleted int64
		if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
			res := tx.Exec(
				`DELETE FROM chunk_embeddings
				 WHERE tenant_id = ? AND knowledge_base_id = ? AND model = ?
				   AND NOT EXISTS (
				     SELECT 1 FROM knowledge_bases kb
				     WHERE kb.tenant_id = chunk_embeddings.tenant_id
				       AND kb.id = chunk_embeddings.knowledge_base_id
				       AND kb.embedding_model = chunk_embeddings.model
				   )
				   AND NOT EXISTS (
				     SELECT 1 FROM embedding_migrations em
				     WHERE em.tenant_id = chunk_embeddings.tenant_id
				       AND em.knowledge_base_id = chunk_embeddings.knowledge_base_id
				       AND em.status IN ?
				       AND (em.source_model = chunk_embeddings.model OR em.target_model = chunk_embeddings.model)
				   )
				   AND chunk_id IN (
				     SELECT chunk_id FROM chunk_embeddings
				     WHERE tenant_id = ? AND knowledge_base_id = ? AND model = ?
				     LIMIT ?
				   )`,
				tenantID, knowledgeBaseID, model,
				activeStatuses,
				tenantID, knowledgeBaseID, model,
				batchSize,
			)
			if res.Error != nil {
				return res.Error
			}
			deleted = res.RowsAffected
			return nil
		}); err != nil {
			return err
		}
		if deleted < int64(batchSize) {
			return nil
		}
	}
}

func (s *Service) deleteChunkEmbeddingIDs(ctx context.Context, tenantID, knowledgeBaseID, model string, chunkIDs []string) error {
	if len(chunkIDs) == 0 {
		return nil
	}
	batchSize := chunkEmbeddingDeleteBatchSize
	if batchSize <= 0 {
		batchSize = 5000
	}
	for start := 0; start < len(chunkIDs); start += batchSize {
		end := min(start+batchSize, len(chunkIDs))
		if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
			return tx.Exec(
				`DELETE FROM chunk_embeddings
				 WHERE tenant_id = ? AND knowledge_base_id = ? AND model = ?
				   AND chunk_id IN ?
				   AND NOT EXISTS (
				     SELECT 1 FROM knowledge_bases kb
				     WHERE kb.tenant_id = chunk_embeddings.tenant_id
				       AND kb.id = chunk_embeddings.knowledge_base_id
				       AND kb.embedding_model = chunk_embeddings.model
				   )
				   AND NOT EXISTS (
				     SELECT 1 FROM embedding_migrations em
				     WHERE em.tenant_id = chunk_embeddings.tenant_id
				       AND em.knowledge_base_id = chunk_embeddings.knowledge_base_id
				       AND em.status IN ?
				       AND (em.source_model = chunk_embeddings.model OR em.target_model = chunk_embeddings.model)
				   )`,
				tenantID, knowledgeBaseID, model,
				chunkIDs[start:end],
				activeStatuses,
			).Error
		}); err != nil {
			return err
		}
	}
	return nil
}

// Latest returns the most recent migration for a knowledge base. A missing row
// is reported as not found so the UI can offer the start action.
func (s *Service) Latest(ctx context.Context, principal authz.Principal, knowledgeBaseID string) (models.EmbeddingMigration, error) {
	if err := s.authorizeRead(ctx, principal, knowledgeBaseID); err != nil {
		return models.EmbeddingMigration{}, err
	}
	var job models.EmbeddingMigration
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("knowledge_base_id = ?", knowledgeBaseID).
		Order("created_at DESC").Take(&job).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return models.EmbeddingMigration{}, apperror.ErrNotFound
		}
		return models.EmbeddingMigration{}, fmt.Errorf("load migration: %w", err)
	}
	return job, nil
}

// lockForUpdate serializes cutover/rollback/cancel on PostgreSQL. SQLite has no
// row locking and is only used by unit tests, where the tests are sequential.
func lockForUpdate(tx *gorm.DB) *gorm.DB {
	if tx.Dialector.Name() == "postgres" {
		return tx.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	return tx
}

func lockKnowledgeBaseForUpdate(tx *gorm.DB, tenantID, knowledgeBaseID string) (models.KnowledgeBase, error) {
	var kb models.KnowledgeBase
	if err := lockForUpdate(tx).Where("id = ? AND tenant_id = ?", knowledgeBaseID, tenantID).Take(&kb).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.KnowledgeBase{}, apperror.ErrNotFound
		}
		return models.KnowledgeBase{}, err
	}
	return kb, nil
}

func (s *Service) load(ctx context.Context, id string) (models.EmbeddingMigration, error) {
	var job models.EmbeddingMigration
	if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&job).Error; err != nil {
		return models.EmbeddingMigration{}, err
	}
	return job, nil
}

func (s *Service) loadForTenant(ctx context.Context, tenantID, id string) (models.EmbeddingMigration, error) {
	var job models.EmbeddingMigration
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Where("id = ?", id).Take(&job).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.EmbeddingMigration{}, apperror.ErrNotFound
		}
		return models.EmbeddingMigration{}, err
	}
	return job, nil
}

func (s *Service) authorizeWrite(ctx context.Context, principal authz.Principal, knowledgeBaseID string) error {
	allowed, err := s.authz.AuthorizeResource(ctx, principal, authz.ResourceTarget{KnowledgeBaseID: knowledgeBaseID}, "write")
	if err != nil {
		return err
	}
	if !allowed {
		return apperror.ErrForbidden
	}
	return nil
}

func (s *Service) authorizeRead(ctx context.Context, principal authz.Principal, knowledgeBaseID string) error {
	allowed, err := s.authz.AuthorizeResource(ctx, principal, authz.ResourceTarget{KnowledgeBaseID: knowledgeBaseID}, "read")
	if err != nil {
		return err
	}
	if !allowed {
		return apperror.ErrForbidden
	}
	return nil
}

func (s *Service) recordAuditTx(tx *gorm.DB, tenantID, actorID, action, resourceID, reason string, now time.Time) error {
	return tx.Create(&models.AuditLog{
		TenantID: tenantID, ActorID: actorID, Action: action,
		ResourceType: "embedding_migration", ResourceID: resourceID, Allowed: true, Reason: reason,
	}).Error
}

func newID(prefix string) (string, error) {
	buffer := make([]byte, 12)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("generate id: %w", err)
	}
	return prefix + "-" + hex.EncodeToString(buffer), nil
}
