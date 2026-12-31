package ingestion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/pipeline"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type txEmbeddingWriter interface {
	WriteEmbeddingsTx(tx *gorm.DB, versionID, model string, records []EmbeddingRecord) error
}

func (w *PipelineWorker) embeddingFor(ctx context.Context, tenantID, knowledgeBaseID string) (embedding.Binding, Embedder, error) {
	return resolveEmbeddingBinding(ctx, w.embeddingResolver, w.embedder, tenantID, knowledgeBaseID)
}

func resolveEmbeddingBinding(ctx context.Context, resolver EmbeddingResolver, fallback Embedder, tenantID, knowledgeBaseID string) (embedding.Binding, Embedder, error) {
	if resolver != nil {
		return resolver.ResolveEmbedding(ctx, tenantID, knowledgeBaseID)
	}
	if fallback == nil {
		return embedding.Binding{}, nil, fmt.Errorf("embedding adapter is not configured")
	}
	return embedding.Binding{Model: fallback.Name(), Dimension: fallback.Dimension()}, fallback, nil
}

func (w *PipelineWorker) embed(ctx context.Context, task Task) error {
	var version models.DocumentVersion
	if err := w.db.WithContext(ctx).First(&version, "id = ?", task.DocumentVersionID).Error; err != nil {
		return fmt.Errorf("load version: %w", err)
	}
	if version.Status == StatusCancelled {
		return apperror.ErrVersionSuperseded
	}
	// A managed migration rewrites this knowledge base's space in batches. New
	// writes during that window would be missing from the target verification,
	// so ingestion waits for the operator to finish or cancel the migration.
	var migrating int64
	if err := w.db.WithContext(ctx).Table("embedding_migrations").
		Where("tenant_id = ? AND knowledge_base_id = ? AND status IN ?", version.TenantID, version.KnowledgeBaseID,
			[]string{"pending", "building_index", "reembedding", "verifying", "ready", "cutover"}).
		Count(&migrating).Error; err != nil {
		return fmt.Errorf("check embedding migration: %w", err)
	}
	if migrating > 0 {
		// Return a retryable error so concurrent uploads retry with queue
		// backoff instead of failing permanently during an online migration.
		return fmt.Errorf("embedding_migration_in_progress: knowledge base %s has an active embedding migration", version.KnowledgeBaseID)
	}
	binding, adapter, err := w.embeddingFor(ctx, version.TenantID, version.KnowledgeBaseID)
	if err != nil {
		// Only permanent configuration/binding errors fail terminally; transient
		// DB, network, or context errors stay retryable.
		if isTerminalEmbeddingBindingError(err) {
			return apperror.Terminalf("embedding_binding_unavailable", "%v", err)
		}
		return fmt.Errorf("resolve embedding binding: %w", err)
	}
	if adapter == nil {
		return apperror.Terminalf("embedding_binding_unavailable", "knowledge base %s has no embedding adapter", version.KnowledgeBaseID)
	}
	var chunks []models.Chunk
	// A restarted pipeline can find chunks that its previous attempt already
	// embedded; re-embedding them is idempotent and avoids reporting an empty
	// document for work that actually exists.
	if err := w.db.WithContext(ctx).Where("document_version_id = ? AND parent_id IS NOT NULL AND status = ? AND index_role <> ?", version.ID, StatusChunked, IndexRoleKeyword).Order("ordinal").Find(&chunks).Error; err != nil {
		return fmt.Errorf("load chunks: %w", err)
	}
	markKeywordOnlyTx := func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, version.TenantID).Model(&models.Chunk{}).
			Where("document_version_id = ? AND parent_id IS NOT NULL AND index_role = ? AND status = ?", version.ID, IndexRoleKeyword, StatusChunked).
			Update("status", StatusEmbedded).Error
	}
	markKeywordOnly := func() error {
		return w.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := w.runtime().VerifyLeaseTx(tx, ctx, task.IdempotencyKey); err != nil {
				return err
			}
			return markKeywordOnlyTx(tx)
		})
	}
	if len(chunks) == 0 {
		var alreadyEmbedded int64
		if err := tenantdb.MustScoped(w.db.WithContext(ctx), version.TenantID).Model(&models.Chunk{}).
			Where("document_version_id = ? AND parent_id IS NOT NULL AND status = ? AND index_role <> ?", version.ID, StatusEmbedded, IndexRoleKeyword).
			Count(&alreadyEmbedded).Error; err != nil {
			return fmt.Errorf("count embedded chunks: %w", err)
		}
		if alreadyEmbedded > 0 {
			// Resume after a partial attempt: every vector chunk is already done.
			if err := markKeywordOnly(); err != nil {
				if errors.Is(err, pipeline.ErrLeaseLost) {
					return err
				}
				return fmt.Errorf("mark keyword chunks: %w", err)
			}
			return nil
		}
		// A lexical table produces keyword-only chunks; indexing still runs, but
		// no provider call is made. A document with no child chunks at all is
		// still a terminal failure.
		var keywordOnly int64
		if err := tenantdb.MustScoped(w.db.WithContext(ctx), version.TenantID).Model(&models.Chunk{}).
			Where("document_version_id = ? AND parent_id IS NOT NULL AND index_role = ?", version.ID, IndexRoleKeyword).
			Count(&keywordOnly).Error; err != nil {
			return fmt.Errorf("count keyword chunks: %w", err)
		}
		if keywordOnly == 0 {
			return apperror.Terminalf("empty_document", "no child chunks to embed")
		}
		if err := markKeywordOnly(); err != nil {
			if errors.Is(err, pipeline.ErrLeaseLost) {
				return err
			}
			return fmt.Errorf("mark keyword chunks: %w", err)
		}
		return nil
	}
	texts := make([]string, len(chunks))
	for i := range chunks {
		texts[i] = chunks[i].Content
	}
	vectors, err := adapter.Embed(ctx, texts)
	if err != nil {
		return fmt.Errorf("embedding_error: %w", err)
	}
	if len(vectors) != len(chunks) {
		return fmt.Errorf("embedding_error: vector count mismatch")
	}
	if w.indexWriter == nil {
		return fmt.Errorf("embedding_error: evidence index writer is not configured")
	}
	records := make([]EmbeddingRecord, len(chunks))
	for index, chunk := range chunks {
		if len(vectors[index]) != binding.Dimension {
			return fmt.Errorf("embedding_error: vector dimension mismatch for chunk %s: got %d, want %d", chunk.ID, len(vectors[index]), binding.Dimension)
		}
		records[index] = EmbeddingRecord{ChunkID: chunk.ID, Vector: vectors[index]}
	}
	if txWriter, ok := w.indexWriter.(txEmbeddingWriter); ok {
		err := w.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := w.runtime().VerifyLeaseTx(tx, ctx, task.IdempotencyKey); err != nil {
				return err
			}
			if err := txWriter.WriteEmbeddingsTx(tx, version.ID, binding.Model, records); err != nil {
				return err
			}
			return markKeywordOnlyTx(tx)
		})
		if err != nil {
			if errors.Is(err, pipeline.ErrLeaseLost) {
				return err
			}
			if errors.Is(err, apperror.ErrVersionSuperseded) {
				return apperror.ErrVersionSuperseded
			}
			if strings.HasPrefix(err.Error(), "embedding_binding_changed:") || strings.HasPrefix(err.Error(), "embedding_migration_in_progress:") {
				return err
			}
			return fmt.Errorf("embedding_error: %w", err)
		}
		return nil
	}
	if err := w.runtime().CheckLease(ctx, task.IdempotencyKey); err != nil {
		return err
	}
	if err := w.indexWriter.WriteEmbeddings(tenantdb.WithTenant(ctx, version.TenantID), version.ID, binding.Model, records); err != nil {
		if errors.Is(err, apperror.ErrVersionSuperseded) {
			return apperror.ErrVersionSuperseded
		}
		if strings.HasPrefix(err.Error(), "embedding_binding_changed:") || strings.HasPrefix(err.Error(), "embedding_migration_in_progress:") {
			return err
		}
		return fmt.Errorf("embedding_error: %w", err)
	}
	if err := markKeywordOnly(); err != nil {
		if errors.Is(err, pipeline.ErrLeaseLost) {
			return err
		}
		return fmt.Errorf("mark keyword chunks: %w", err)
	}
	// The adapter fences its own write, but a replacement may have committed
	// just after it; never leave a superseded version looking embedded.
	var status string
	if err := w.db.WithContext(ctx).Table("document_versions").Select("status").Where("id = ?", version.ID).Scan(&status).Error; err != nil {
		return err
	}
	if status == StatusCancelled {
		return apperror.ErrVersionSuperseded
	}
	return nil
}

func (w *PipelineWorker) index(ctx context.Context, task Task) error {
	var version models.DocumentVersion
	if err := w.db.WithContext(ctx).First(&version, "id = ?", task.DocumentVersionID).Error; err != nil {
		return fmt.Errorf("load version: %w", err)
	}
	if version.Status == StatusCancelled {
		return apperror.ErrVersionSuperseded
	}
	if w.indexWriter == nil {
		return fmt.Errorf("evidence index writer is not configured")
	}
	var (
		knowledgeBase struct{ ACLVersion int64 }
		blockedHold   *LegalHoldMatch
		blockedDocID  string
	)
	packageID := task.PackageID
	err := w.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		blockedHold = nil
		blockedDocID = ""
		if err := w.runtime().VerifyLeaseTx(tx, ctx, task.IdempotencyKey); err != nil {
			return err
		}
		// Establish global lock order (task_inbox -> documents -> document_versions) so
		// concurrent StageIndex cutovers, Reparse, ActivateVersion, and Upload
		// never AB-BA deadlock in PostgreSQL.
		var doc models.Document
		docQuery := tenantdb.MustScoped(tx, version.TenantID)
		if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
			docQuery = docQuery.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := docQuery.Where("id = ?", version.DocumentID).First(&doc).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrVersionSuperseded
			}
			return err
		}
		if doc.DeletedAt != nil || doc.Status == StatusCancelled {
			return apperror.ErrVersionSuperseded
		}
		locked, writable, err := lockVersionForWrite(tx, version.TenantID, version.ID)
		if err != nil {
			return err
		}
		if !writable {
			return apperror.ErrVersionSuperseded
		}
		version = locked
		var priorLatest models.DocumentVersion
		hasPriorLatest := false
		if doc.LatestVersionID != "" && doc.LatestVersionID != version.ID {
			if doc.Status != StatusEvidenceReady {
				return apperror.ErrVersionSuperseded
			}
			if err := tenantdb.MustScoped(tx, version.TenantID).Select("id, version, source_object_key").First(&priorLatest, "id = ?", doc.LatestVersionID).Error; err == nil {
				hasPriorLatest = true
				if version.Version <= priorLatest.Version {
					return apperror.ErrVersionSuperseded
				}
			}
			// Refuse shadow cutover if a newer non-cancelled version already exists
			// (for example a concurrent upload or newer reparse).
			var newerCount int64
			if err := tenantdb.MustScoped(tx, version.TenantID).Model(&models.DocumentVersion{}).
				Where("document_id = ? AND version > ? AND status <> ?", version.DocumentID, version.Version, StatusCancelled).
				Count(&newerCount).Error; err != nil {
				return err
			}
			if newerCount > 0 {
				return apperror.ErrVersionSuperseded
			}
			if w.legalHold != nil {
				holdCtx := tenantdb.WithTx(tenantdb.WithTenant(ctx, version.TenantID), tx)
				match, holdErr := w.legalHold.CheckDocumentHold(holdCtx, version.TenantID, version.KnowledgeBaseID, version.DocumentID, []string{doc.LatestVersionID, version.ID})
				if holdErr != nil {
					return holdErr
				}
				if match != nil {
					blockedHold = match
					blockedDocID = version.DocumentID
					return apperror.Terminalf(apperror.CodeLegalHoldActive, "legal hold %s (case %s) blocks replacing live document version", match.HoldID, match.CaseNumber)
				}
			}
		}
		var chunks []models.Chunk
		// Indexing is also replayed after a restart, so chunks that a previous
		// attempt already marked ready still belong in the package.
		if err := tx.Where("document_version_id = ? AND parent_id IS NOT NULL AND status IN ?", version.ID, []string{StatusEmbedded, StatusEvidenceReady}).Order("ordinal").Find(&chunks).Error; err != nil {
			return fmt.Errorf("load embedded chunks: %w", err)
		}
		if len(chunks) == 0 {
			return apperror.Terminalf("empty_document", "no embedded chunks to index")
		}
		if err := tx.Table("knowledge_bases").Select("acl_version").Where("id = ?", version.KnowledgeBaseID).Scan(&knowledgeBase).Error; err != nil {
			return fmt.Errorf("load knowledge base acl: %w", err)
		}
		var allChunks []models.Chunk
		if err := tx.Where("document_version_id = ? AND status IN ?", version.ID, []string{StatusParent, StatusEmbedded, StatusEvidenceReady}).Order("ordinal, id").Find(&allChunks).Error; err != nil {
			return fmt.Errorf("load package chunks: %w", err)
		}
		packageChunks := projectChunks(allChunks)
		if packageID == "" {
			packageID = stableID("pkg", version.ID)
		}
		packageValue := EvidencePackage{ID: packageID, SchemaVersion: SchemaEvidencePackage, Envelope: Envelope{SchemaVersion: SchemaEvidencePackage, TenantID: version.TenantID, KnowledgeBaseID: version.KnowledgeBaseID, DocumentID: version.DocumentID, DocumentVersionID: version.ID, PipelineRunID: task.PipelineRunID, StageRunID: task.StageRunID, TraceID: task.TraceID, RequestID: task.RequestID, ActorID: task.ActorID, IdempotencyKey: task.IdempotencyKey, ContentHash: version.ContentHash, CreatedAt: time.Now().UTC()}, ContentHash: version.ContentHash, ACLVersion: knowledgeBase.ACLVersion, Status: StatusEvidenceReady, Chunks: packageChunks}
		data, err := json.Marshal(packageValue)
		if err != nil {
			return fmt.Errorf("marshal evidence package: %w", err)
		}
		now := time.Now()
		if err := tx.Model(&models.Chunk{}).
			Where("tenant_id = ? AND document_version_id = ? AND parent_id IS NOT NULL AND status = ?", version.TenantID, version.ID, StatusEmbedded).
			Update("status", StatusEvidenceReady).Error; err != nil {
			return err
		}
		if err := tx.Where("document_version_id = ?", version.ID).Delete(&models.EvidencePackage{}).Error; err != nil {
			return err
		}
		if err := tx.Create(&models.EvidencePackage{ID: packageID, TenantID: version.TenantID, KnowledgeBaseID: version.KnowledgeBaseID, DocumentVersionID: version.ID, ContentHash: version.ContentHash, ACLVersion: knowledgeBase.ACLVersion, Status: StatusEvidenceReady, PackageJSON: string(data), PublishedAt: &now}).Error; err != nil {
			return err
		}
		result := tx.Model(&models.DocumentVersion{}).
			Where("id = ? AND status <> ?", version.ID, StatusCancelled).
			Updates(statusFields(StatusEvidenceReady, nil))
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return apperror.ErrVersionSuperseded
		}
		// P0-2 (Atomic Zero-Downtime Cutover): If a prior ready version was kept
		// live during shadow reparse, supersede it NOW atomically as we flip
		// latest_version_id to the newly ready replacement.
		if doc.LatestVersionID != "" && doc.LatestVersionID != version.ID {
			if err := supersedeVersion(tx, version.TenantID, doc.LatestVersionID, "superseded by reparse"); err != nil {
				return err
			}
			if err := cancelOtherPipelines(tx, version.TenantID, version.DocumentID, version.ID); err != nil {
				return err
			}
		}
		docUpdates := map[string]any{"status": StatusEvidenceReady, "latest_version_id": version.ID, "updated_at": now}
		if strings.TrimSpace(version.IndexMode) != "" {
			docUpdates["index_mode"] = version.IndexMode
		}
		if strings.TrimSpace(version.Filename) != "" {
			docUpdates["filename"] = version.Filename
			if strings.TrimSpace(version.MimeType) != "" {
				docUpdates["mime_type"] = version.MimeType
			} else if newMime := w.mimeForFilename(version.Filename); newMime != "" {
				docUpdates["mime_type"] = newMime
			}
		} else if hasPriorLatest && version.SourceObjectKey != "" && version.SourceObjectKey != priorLatest.SourceObjectKey {
			newName := filenameFromKey(version.SourceObjectKey)
			oldName := filenameFromKey(priorLatest.SourceObjectKey)
			if newName != "" && newName != oldName {
				docUpdates["filename"] = newName
				if newMime := w.mimeForFilename(newName); newMime != "" {
					docUpdates["mime_type"] = newMime
				}
			}
		}
		return tenantdb.MustScoped(tx, version.TenantID).Model(&models.Document{}).
			Where("id = ?", version.DocumentID).
			Updates(docUpdates).Error
	})
	if err != nil {
		if blockedHold != nil && w.legalHold != nil {
			w.legalHold.RecordBlockedDeletion(tenantdb.WithTenant(ctx, version.TenantID), version.TenantID, task.ActorID, "reparse_cutover", "document", blockedDocID, task.RequestID, "", "", *blockedHold, "worker")
		}
		return err
	}
	// Run derived/external index publication strictly AFTER the PostgreSQL
	// transaction commits so FOR UPDATE locks are never held across external
	// search HTTP I/O. Retries after a transient external index failure are
	// idempotent because both Postgres and external IndexVersion accept
	// EVIDENCE_READY chunks.
	if err := w.runtime().CheckLease(ctx, task.IdempotencyKey); err != nil {
		return err
	}
	if err := w.indexWriter.IndexVersion(tenantdb.WithTenant(ctx, version.TenantID), version.ID); err != nil {
		slog.Warn("external_index_version_failed",
			"tenant_id", version.TenantID,
			"knowledge_base_id", version.KnowledgeBaseID,
			"document_id", version.DocumentID,
			"document_version_id", version.ID,
			"pipeline_run_id", task.PipelineRunID,
			"error", err,
		)
		if w.metrics != nil {
			w.metrics.Inc("ingestion_external_index_errors_total", metrics.Labels("stage", StageIndex, "op", "index_version"))
		}
		return fmt.Errorf("keyword_index_error: %w", err)
	}
	w.triggerProjection(ctx, version.TenantID, version.KnowledgeBaseID, packageID, knowledgeBase.ACLVersion)
	return nil
}

// lockVersionForWrite locks the version row (PostgreSQL) and reports whether
// the stage may still write. A missing row means purge or replacement already
// removed it; a CANCELLED row means a newer version superseded this one.
func lockVersionForWrite(tx *gorm.DB, tenantID, versionID string) (models.DocumentVersion, bool, error) {
	var version models.DocumentVersion
	query := tx
	if tx.Dialector.Name() == "postgres" {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	err := query.Where("id = ? AND tenant_id = ?", versionID, tenantID).First(&version).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return version, false, nil
	}
	if err != nil {
		return version, false, err
	}
	return version, version.Status != StatusCancelled, nil
}

func isTerminalEmbeddingBindingError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, apperror.ErrNotFound) || apperror.IsTerminal(err) {
		return true
	}
	if _, ok := apperror.AsValidation(err); ok {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"embedding adapter is not configured",
		"no deployment embedding model is registered",
		"not served by the deployment adapter",
		"has no provider route",
		"has no dimension",
		"does not support embedding",
		"returned dimension",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// cancelSupersededStage closes the pipeline of a version another writer already
// cancelled, so reconcile does not requeue its stages forever.
func (w *PipelineWorker) cancelSupersededStage(ctx context.Context, task Task) error {
	now := time.Now()
	return w.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := w.runtime().VerifyLeaseTx(tx, ctx, task.IdempotencyKey); err != nil {
			return err
		}
		// Maintain global lock order: task_inbox -> pipeline_runs -> stage_runs.
		if err := tx.Model(&models.PipelineRun{}).
			Where("id = ? AND tenant_id = ? AND status NOT IN ?", task.PipelineRunID, task.TenantID, []string{StatusEvidenceReady, StatusCancelled, StatusFailed}).
			Updates(map[string]any{
				"status": StatusCancelled, "error_code": "superseded",
				"error_message": "superseded by a newer document version", "updated_at": now,
			}).Error; err != nil {
			return err
		}
		return tx.Model(&models.StageRun{}).
			Where("idempotency_key = ? AND status = ?", task.IdempotencyKey, StageProcessing).
			Updates(map[string]any{
				"status": StageCancelled, "error_code": "superseded",
				"error_message": "superseded by a newer document version", "updated_at": now,
			}).Error
	})
}
