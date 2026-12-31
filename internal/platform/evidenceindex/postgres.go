// Package evidenceindex is the PostgreSQL implementation of the Evidence Index
// write port. Vectors live on the chunk row and BM25 is maintained by
// PostgreSQL, so the adapter persists embeddings and verifies the projection;
// a search-engine adapter can replace it without touching the pipeline.
package evidenceindex

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/platform/vecutil"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Writer struct {
	db                        *gorm.DB
	hasKnowledgeBasesTable    atomic.Bool
	hasEmbeddingMigrationsTab atomic.Bool
}

func New(db *gorm.DB) *Writer { return &Writer{db: db} }

func (w *Writer) hasTable(tx *gorm.DB, cached *atomic.Bool, model any) bool {
	if tx == nil {
		return false
	}
	if cached != nil && cached.Load() {
		return true
	}
	if tx.Migrator().HasTable(model) {
		if cached != nil {
			cached.Store(true)
		}
		return true
	}
	return false
}

var _ ports.EvidenceIndexWriter = (*Writer)(nil)

func (w *Writer) WriteEmbeddings(ctx context.Context, versionID, model string, records []ports.EmbeddingRecord) error {
	if err := validateEmbeddingRecords(records); err != nil {
		return err
	}
	if tenantID, ok := tenantdb.TenantFrom(ctx); ok && strings.TrimSpace(tenantID) != "" {
		return tenantdb.InTx(ctx, w.db, tenantID, func(tx *gorm.DB) error {
			return w.writeChunkVectorsTx(tx, versionID, model, records, time.Now())
		})
	}
	return w.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return w.writeChunkVectorsTx(tx, versionID, model, records, time.Now())
	})
}

// WriteEmbeddingsTx persists embeddings for versionID inside an existing
// database transaction so callers can combine inbox lease fencing,
// knowledge-base binding/migration fencing, and keyword-chunk status updates in
// a single atomic transaction.
func (w *Writer) WriteEmbeddingsTx(tx *gorm.DB, versionID, model string, records []ports.EmbeddingRecord) error {
	if err := validateEmbeddingRecords(records); err != nil {
		return err
	}
	return w.writeChunkVectorsTx(tx, versionID, model, records, time.Now())
}

// WriteChunkEmbeddingsTx updates vectors for a single-chunk or partial rewrite
// inside an existing database transaction so callers holding row locks never
// contend across separate connections.
func (w *Writer) WriteChunkEmbeddingsTx(tx *gorm.DB, model string, records []ports.EmbeddingRecord) error {
	if err := validateEmbeddingRecords(records); err != nil {
		return err
	}
	return w.writeChunkVectorsTx(tx, "", model, records, time.Now())
}

func validateEmbeddingRecords(records []ports.EmbeddingRecord) error {
	if len(records) == 0 {
		return fmt.Errorf("embedding writer received no records")
	}
	for _, record := range records {
		if len(record.Vector) == 0 {
			return fmt.Errorf("chunk %s has an empty embedding", record.ChunkID)
		}
	}
	return nil
}

const embeddingInsertBatchSize = 250

func (w *Writer) writeChunkVectorsTx(tx *gorm.DB, versionID, model string, records []ports.EmbeddingRecord, now time.Time) error {
	if versionID != "" {
		// Read version scope before taking row locks so we preserve the strict
		// lock order: task_inbox -> knowledge_bases -> document_versions.
		var versionMeta struct {
			TenantID        string
			KnowledgeBaseID string
			Status          string
		}
		if err := tx.Model(&models.DocumentVersion{}).
			Select("tenant_id, knowledge_base_id, status").
			Where("id = ?", versionID).
			Take(&versionMeta).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrVersionSuperseded
			}
			return err
		}
		if versionMeta.Status == "" || versionMeta.Status == ports.StatusCancelled {
			return apperror.ErrVersionSuperseded
		}
		hasKBTable := versionMeta.KnowledgeBaseID != "" && w.hasTable(tx, &w.hasKnowledgeBasesTable, &models.KnowledgeBase{})
		hasMigTable := hasKBTable && w.hasTable(tx, &w.hasEmbeddingMigrationsTab, &models.EmbeddingMigration{})
		if hasKBTable {
			kbQuery := tx.Model(&models.KnowledgeBase{}).
				Select("embedding_model, embedding_dimension").
				Where("id = ? AND tenant_id = ?", versionMeta.KnowledgeBaseID, versionMeta.TenantID)
			if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
				kbQuery = kbQuery.Clauses(clause.Locking{Strength: "SHARE"})
			}
			var kb struct {
				EmbeddingModel     string
				EmbeddingDimension int
			}
			if err := kbQuery.Take(&kb).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return apperror.ErrVersionSuperseded
				}
				return fmt.Errorf("lock knowledge base embedding binding: %w", err)
			}
			wantDim := len(records[0].Vector)
			for _, rec := range records[1:] {
				if len(rec.Vector) != wantDim {
					return fmt.Errorf("embedding_binding_changed: mixed vector dimensions in batch (%d vs %d)", wantDim, len(rec.Vector))
				}
			}
			if (kb.EmbeddingModel != "" && kb.EmbeddingModel != model) || (kb.EmbeddingDimension > 0 && kb.EmbeddingDimension != wantDim) {
				return fmt.Errorf("embedding_binding_changed: knowledge base %s expects %s/%d, got %s/%d",
					versionMeta.KnowledgeBaseID, kb.EmbeddingModel, kb.EmbeddingDimension, model, wantDim)
			}
			if hasMigTable {
				var migrating int64
				if err := tx.Table("embedding_migrations").
					Where("tenant_id = ? AND knowledge_base_id = ? AND status IN ?",
						versionMeta.TenantID, versionMeta.KnowledgeBaseID,
						[]string{"pending", "building_index", "reembedding", "verifying", "ready", "cutover"}).
					Count(&migrating).Error; err != nil {
					return fmt.Errorf("check embedding migration: %w", err)
				}
				if migrating > 0 {
					return fmt.Errorf("embedding_migration_in_progress: knowledge base %s has an active embedding migration", versionMeta.KnowledgeBaseID)
				}
			}
		}
		// Fence the write: a replacement may have cancelled the version
		// after the worker read it. Locking the row keeps a concurrent
		// supersede from committing until this transaction does.
		query := tx
		if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
			query = query.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		var verStatus string
		if err := query.Model(&models.DocumentVersion{}).Select("status").Where("id = ?", versionID).Scan(&verStatus).Error; err != nil {
			return err
		}
		if verStatus == "" || verStatus == ports.StatusCancelled {
			return apperror.ErrVersionSuperseded
		}
	}
	chunkIDs := make([]string, 0, len(records))
	seenChunkIDs := make(map[string]struct{}, len(records))
	for _, record := range records {
		if _, exists := seenChunkIDs[record.ChunkID]; !exists {
			seenChunkIDs[record.ChunkID] = struct{}{}
			chunkIDs = append(chunkIDs, record.ChunkID)
		}
	}
	type chunkScope struct {
		ID              string
		TenantID        string
		KnowledgeBaseID string
	}
	scopes := make(map[string]chunkScope, len(chunkIDs))
	for start := 0; start < len(chunkIDs); start += embeddingInsertBatchSize {
		end := min(start+embeddingInsertBatchSize, len(chunkIDs))
		var rows []chunkScope
		scopeQuery := tx.Table("chunks").Select("id, tenant_id, knowledge_base_id").Where("id IN ?", chunkIDs[start:end])
		if versionID != "" {
			scopeQuery = scopeQuery.Where("document_version_id = ?", versionID)
		}
		if err := scopeQuery.Find(&rows).Error; err != nil {
			return fmt.Errorf("load chunk scopes: %w", err)
		}
		for _, row := range rows {
			scopes[row.ID] = row
		}
	}
	for _, record := range records {
		query := "UPDATE chunks SET embedding = ?::halfvec, embedding_dimension = ?, embedding_model = ?, updated_at = ?"
		args := []any{vecutil.Literal(record.Vector), len(record.Vector), model, now}
		if versionID != "" {
			query += ", status = ?"
			args = append(args, ports.StatusEmbedded)
		}
		query += " WHERE id = ?"
		args = append(args, record.ChunkID)
		if versionID != "" {
			query += " AND document_version_id = ?"
			args = append(args, versionID)
		}
		result := tx.Exec(query, args...)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return fmt.Errorf("chunk %s is not part of version %s", record.ChunkID, versionID)
		}
	}
	// Dual-write the variant rows in multi-row batches during the transition.
	// Search reads the variant table; the legacy column keeps a rolling
	// deployment and the migration rollback path readable.
	variants := make([]VariantRecord, 0, len(records))
	for _, record := range records {
		scope, ok := scopes[record.ChunkID]
		if !ok {
			return fmt.Errorf("chunk %s is not part of version %s", record.ChunkID, versionID)
		}
		variants = append(variants, VariantRecord{
			ChunkID:         record.ChunkID,
			TenantID:        scope.TenantID,
			KnowledgeBaseID: scope.KnowledgeBaseID,
			Dimension:       len(record.Vector),
			Vector:          record.Vector,
		})
	}
	if err := upsertChunkEmbeddingsTx(tx, model, variants, now); err != nil {
		return err
	}
	if versionID == "" {
		return nil
	}
	result := tx.Model(&models.DocumentVersion{}).Where("id = ? AND status <> ?", versionID, ports.StatusCancelled).Updates(map[string]any{
		"status": ports.StatusEmbedded, "error_code": "", "error_message": "", "updated_at": now,
	})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return apperror.ErrVersionSuperseded
	}
	return nil
}

// upsertChunkEmbeddingsTx executes batched multi-row INSERT ... ON CONFLICT
// upserts into chunk_embeddings so writing N chunk vectors issues ceil(N/250)
// SQL statements instead of N statements. Duplicate ChunkIDs within a batch are
// deduplicated (last-write-wins) so PostgreSQL never rejects the statement.
func upsertChunkEmbeddingsTx(tx *gorm.DB, model string, records []VariantRecord, now time.Time) error {
	if len(records) == 0 {
		return nil
	}
	deduped := make([]VariantRecord, 0, len(records))
	indexByChunk := make(map[string]int, len(records))
	for _, record := range records {
		if pos, exists := indexByChunk[record.ChunkID]; exists {
			deduped[pos] = record
			continue
		}
		indexByChunk[record.ChunkID] = len(deduped)
		deduped = append(deduped, record)
	}
	for start := 0; start < len(deduped); start += embeddingInsertBatchSize {
		end := min(start+embeddingInsertBatchSize, len(deduped))
		batch := deduped[start:end]
		var sqlBuilder strings.Builder
		sqlBuilder.Grow(256 + len(batch)*40)
		sqlBuilder.WriteString(`INSERT INTO chunk_embeddings (chunk_id, tenant_id, knowledge_base_id, model, dimension, embedding, created_at, updated_at) VALUES `)
		args := make([]any, 0, len(batch)*8)
		for i, record := range batch {
			if i > 0 {
				sqlBuilder.WriteString(", ")
			}
			sqlBuilder.WriteString("(?, ?, ?, ?, ?, ?::halfvec, ?, ?)")
			args = append(args,
				record.ChunkID,
				record.TenantID,
				record.KnowledgeBaseID,
				model,
				record.Dimension,
				vecutil.Literal(record.Vector),
				now,
				now,
			)
		}
		sqlBuilder.WriteString(` ON CONFLICT (chunk_id, model) DO UPDATE SET
			tenant_id = EXCLUDED.tenant_id,
			knowledge_base_id = EXCLUDED.knowledge_base_id,
			dimension = EXCLUDED.dimension,
			embedding = EXCLUDED.embedding,
			updated_at = EXCLUDED.updated_at`)
		if err := tx.Exec(sqlBuilder.String(), args...).Error; err != nil {
			return fmt.Errorf("write embedding variants batch (%d rows): %w", len(batch), err)
		}
	}
	return nil
}

func (w *Writer) IndexVersion(ctx context.Context, versionID string) error {
	var count int64
	run := func(db *gorm.DB) error {
		return db.Table("chunks").
			Where("document_version_id = ? AND parent_id IS NOT NULL AND status IN ?", versionID, []string{ports.StatusEmbedded, status.EvidenceReady}).
			Count(&count).Error
	}
	var err error
	if tenantID, ok := tenantdb.TenantFrom(ctx); ok && strings.TrimSpace(tenantID) != "" {
		err = tenantdb.InTx(ctx, w.db, tenantID, func(tx *gorm.DB) error {
			return run(tenantdb.MustScoped(tx, tenantID))
		})
	} else {
		err = run(w.db.WithContext(ctx))
	}
	if err != nil {
		return err
	}
	if count == 0 {
		return fmt.Errorf("no embedded chunks for document version %s", versionID)
	}
	return nil
}

// IndexChunks is a no-op for PostgreSQL: BM25 is maintained by the chunk row
// itself. An external keyword/hybrid adapter receives the same documents here.
func (w *Writer) IndexChunks(context.Context, string, []ports.ChunkDocument) error {
	return nil
}

// DeleteVersion is a no-op for PostgreSQL: chunks and their BM25 rows are
// deleted by the pipeline itself. External index adapters must implement it.
func (w *Writer) DeleteVersion(context.Context, string) error { return nil }

// UpdateFolderPathPrefix is a no-op for PostgreSQL because retrieval joins
// folders directly rather than storing denormalized folder_path on chunks.
func (w *Writer) UpdateFolderPathPrefix(context.Context, string, string, string, string) error {
	return nil
}

// VariantRecord is one target-space vector written by a managed migration. The
// chunk row already exists; only the variant row is new.
type VariantRecord struct {
	ChunkID         string
	TenantID        string
	KnowledgeBaseID string
	Dimension       int
	Vector          []float32
}

// WriteVariants upserts target-space vectors in multi-row batches without
// touching the legacy chunk columns, so the source space stays searchable
// until cutover.
func (w *Writer) WriteVariants(ctx context.Context, model string, records []VariantRecord) error {
	if len(records) == 0 {
		return nil
	}
	for _, record := range records {
		if len(record.Vector) == 0 || len(record.Vector) != record.Dimension {
			return fmt.Errorf("chunk %s has an invalid variant vector", record.ChunkID)
		}
	}
	tenantID, _ := tenantdb.TenantFrom(ctx)
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		tenantID = strings.TrimSpace(records[0].TenantID)
	}
	if tenantID != "" {
		return tenantdb.InTx(ctx, w.db, tenantID, func(tx *gorm.DB) error {
			return upsertChunkEmbeddingsTx(tx, model, records, time.Now())
		})
	}
	return w.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return upsertChunkEmbeddingsTx(tx, model, records, time.Now())
	})
}
