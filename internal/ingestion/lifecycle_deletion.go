package ingestion

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/projectionintent"
	"gorm.io/gorm"
)

// lifecycle_deletion.go owns interactive soft-delete, restore, legal-hold checks,
// and single-document purge entrypoints. Background expiry sweeps and physical
// purge mechanics live in lifecycle_purge.go.

// Delete is a soft delete with a retention window. Versions, chunks and the
// evidence package are left untouched so Restore can bring the exact published
// content back; retrieval excludes the document through documents.deleted_at.
// In-flight work is cancelled so a late worker cannot publish a deleted version.
func (s *Service) Delete(ctx context.Context, principal authz.Principal, documentID string) error {
	var document models.Document
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", documentID).First(&document).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperror.ErrNotFound
		}
		return fmt.Errorf("load document: %w", err)
	}
	if _, err := s.authorizedDocument(ctx, principal, document, "delete"); err != nil {
		return err
	}
	if err := s.ensureNotUnderLegalHold(ctx, document, principal.SubjectID, "delete", principal.RequestID, principal.IPAddress, principal.UserAgent, "api"); err != nil {
		return err
	}
	return s.softDelete(ctx, document, principal.SubjectID)
}

// TombstoneExternal is the connector deletion path. Authorization happened when
// the connector was configured; the worker rechecks tenant and knowledge-base
// binding before calling this, and the document lifecycle itself is identical to
// a user delete so a late ingestion task cannot publish deleted content.
func (s *Service) TombstoneExternal(ctx context.Context, tenantID, documentID, actorID string) error {
	var (
		doc         *models.Document
		blockedDoc  models.Document
		blockedHold *LegalHoldMatch
	)
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		doc = nil
		blockedHold = nil
		var err error
		doc, blockedHold, err = s.TombstoneExternalTx(tx, ctx, tenantID, documentID, actorID)
		if blockedHold != nil && doc != nil {
			blockedDoc = *doc
		}
		return err
	}); err != nil {
		if blockedHold != nil {
			s.RecordLegalHoldBlocked(ctx, blockedDoc, blockedHold, actorID, "delete", "", "", "", "connector")
		}
		return err
	}
	return s.FinalizeTombstone(ctx, doc)
}

// TombstoneExternalTx performs ONLY the database-side soft-delete and read-only
// legal-hold check inside the caller's tenant-scoped transaction, deferring
// external search index deletion, projection invalidation, and blocked-deletion
// audit logging until after the transaction finishes so a rolled-back tx never
// split-brains OpenSearch or deadlocks a saturated DB connection pool.
func (s *Service) TombstoneExternalTx(tx *gorm.DB, ctx context.Context, tenantID, documentID, actorID string) (*models.Document, *LegalHoldMatch, error) {
	var document models.Document
	if err := tenantdb.MustScoped(tx, tenantID).Where("id = ?", documentID).First(&document).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("load connector document: %w", err)
	}
	txCtx := tenantdb.WithTx(ctx, tx)
	match, err := s.checkLegalHoldTx(txCtx, document, nil)
	if err != nil {
		return nil, nil, err
	}
	if match != nil {
		return &document, match, fmt.Errorf("%w: hold=%s case=%s", apperror.ErrLegalHoldActive, match.HoldID, match.CaseNumber)
	}
	if document.DeletedAt != nil {
		return &document, nil, nil
	}
	retentionWindow := s.effectiveRetentionWindow(txCtx, document.TenantID, document.KnowledgeBaseID)
	if err := s.softDeleteTx(tx, document, actorID, time.Now(), retentionWindow); err != nil {
		return nil, nil, fmt.Errorf("delete document: %w", err)
	}
	return &document, nil, nil
}

// FinalizeTombstone executes post-commit external search index cleanup and
// projection invalidation for a document tombstoned by TombstoneExternalTx.
func (s *Service) FinalizeTombstone(ctx context.Context, document *models.Document) error {
	if s == nil || document == nil {
		return nil
	}
	s.deleteDocumentFromIndex(ctx, *document)
	return s.invalidateDeletedDocument(ctx, *document)
}

// RecordLegalHoldBlocked writes the regulated blocked-deletion audit record
// strictly outside any rolled-back transaction so RecordBlockedDeletion never
// competes with an open transaction for a second DB pool connection.
func (s *Service) RecordLegalHoldBlocked(ctx context.Context, document models.Document, match *LegalHoldMatch, actorID, action, requestID, ipAddress, userAgent, source string) {
	if s == nil || s.legalHold == nil || match == nil {
		return
	}
	actor := actorID
	if actor == "" {
		actor = document.OwnerID
	}
	s.legalHold.RecordBlockedDeletion(ctx, document.TenantID, actor, action, "document", document.ID, requestID, ipAddress, userAgent, *match, source)
}

func (s *Service) checkLegalHoldTx(txCtx context.Context, document models.Document, versionIDs []string) (*LegalHoldMatch, error) {
	if s.legalHold == nil {
		return nil, nil
	}
	return s.legalHold.CheckDocumentHold(txCtx, document.TenantID, document.KnowledgeBaseID, document.ID, versionIDs)
}

func (s *Service) ensureNotUnderLegalHold(ctx context.Context, document models.Document, actorID, action, requestID, ipAddress, userAgent, source string) error {
	return s.ensureNotUnderLegalHoldWithVersions(ctx, document, nil, actorID, action, requestID, ipAddress, userAgent, source)
}

func (s *Service) ensureNotUnderLegalHoldWithVersions(ctx context.Context, document models.Document, versionIDs []string, actorID, action, requestID, ipAddress, userAgent, source string) error {
	if s.legalHold == nil {
		return nil
	}
	match, err := s.legalHold.CheckDocumentHold(ctx, document.TenantID, document.KnowledgeBaseID, document.ID, versionIDs)
	if err != nil {
		return err
	}
	if match == nil {
		return nil
	}
	actor := actorID
	if actor == "" {
		actor = document.OwnerID
	}
	s.legalHold.RecordBlockedDeletion(ctx, document.TenantID, actor, action, "document", document.ID, requestID, ipAddress, userAgent, *match, source)
	return fmt.Errorf("%w: hold=%s case=%s", apperror.ErrLegalHoldActive, match.HoldID, match.CaseNumber)
}

func (s *Service) effectiveRetentionWindow(ctx context.Context, tenantID, knowledgeBaseID string) time.Duration {
	if s.legalHold != nil {
		if days, _, err := s.legalHold.ResolveRetention(ctx, tenantID, knowledgeBaseID); err == nil && days > 0 {
			return time.Duration(days) * 24 * time.Hour
		}
	}
	return s.retention
}

func (s *Service) softDelete(ctx context.Context, document models.Document, actorID string) error {
	if document.DeletedAt != nil {
		s.deleteDocumentFromIndex(ctx, document)
		return s.invalidateDeletedDocument(ctx, document)
	}
	retentionWindow := s.effectiveRetentionWindow(ctx, document.TenantID, document.KnowledgeBaseID)
	err := tenantdb.InTx(ctx, s.db, document.TenantID, func(tx *gorm.DB) error {
		return s.softDeleteTx(tx, document, actorID, time.Now(), retentionWindow)
	})
	if err != nil {
		return fmt.Errorf("delete document: %w", err)
	}
	s.deleteDocumentFromIndex(ctx, document)
	return s.invalidateDeletedDocument(ctx, document)
}

// deleteDocumentFromIndex removes all versions of a soft-deleted document from
// derived external search indexes (best-effort) so deleted documents are never
// served by search engines that do not join documents.deleted_at.
func (s *Service) deleteDocumentFromIndex(ctx context.Context, document models.Document) {
	if s.index == nil {
		return
	}
	var versionIDs []string
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), document.TenantID).
		Model(&models.DocumentVersion{}).
		Where("document_id = ?", document.ID).
		Pluck("id", &versionIDs).Error; err != nil {
		slog.Warn("index_delete_load_versions_failed", "document_id", document.ID, "error", err)
		if document.LatestVersionID != "" {
			versionIDs = []string{document.LatestVersionID}
		}
	}
	indexCtx := tenantdb.WithTenant(ctx, document.TenantID)
	for _, versionID := range versionIDs {
		if versionID == "" {
			continue
		}
		if err := s.index.DeleteVersion(indexCtx, versionID); err != nil {
			slog.Warn("index_delete_failed", "document_id", document.ID, "document_version_id", versionID, "error", err)
		}
	}
}

// syncVersionIndex refreshes one published document version in external search
// indexes (best-effort) after restore, rollback, or metadata/ACL updates.
func (s *Service) syncVersionIndex(ctx context.Context, tenantID, documentID, versionID string) {
	if s.index == nil || versionID == "" {
		return
	}
	if err := s.index.IndexVersion(tenantdb.WithTenant(ctx, tenantID), versionID); err != nil {
		slog.Warn("index_sync_failed", "document_id", documentID, "document_version_id", versionID, "error", err)
	}
}

// SyncDocumentIndex refreshes a live EVIDENCE_READY document's latest version
// in external search indexes (best-effort) after metadata or D4 source-ACL
// changes committed by another domain (such as datasource connectors).
func (s *Service) SyncDocumentIndex(ctx context.Context, tenantID, documentID string) {
	if s == nil {
		return
	}
	s.syncDocumentIndex(ctx, tenantID, documentID)
}

// syncDocumentIndex refreshes a live EVIDENCE_READY document's latest version
// in external search indexes (best-effort) after folder/tag metadata changes.
func (s *Service) syncDocumentIndex(ctx context.Context, tenantID, documentID string) {
	if s.index == nil || documentID == "" {
		return
	}
	var doc models.Document
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Select("id, status, latest_version_id, deleted_at").
		Where("id = ?", documentID).
		First(&doc).Error; err != nil {
		slog.Warn("index_sync_load_document_failed", "document_id", documentID, "error", err)
		return
	}
	if doc.DeletedAt != nil || doc.Status != StatusEvidenceReady || doc.LatestVersionID == "" {
		return
	}
	s.syncVersionIndex(ctx, tenantID, doc.ID, doc.LatestVersionID)
}

// invalidateDeletedDocument hides wiki pages and graph snapshots sourced from
// the document immediately. A failure is returned after the soft delete has
// committed; retrying the delete re-runs this step.
func (s *Service) invalidateDeletedDocument(ctx context.Context, document models.Document) error {
	if s.projection == nil {
		return nil
	}
	if err := s.projection.InvalidateDocument(ctx, document.TenantID, document.KnowledgeBaseID, document.ID, document.LatestVersionID, "document_deleted"); err != nil {
		return fmt.Errorf("invalidate deleted document projection: %w", err)
	}
	return nil
}

// softDeleteTx is the transaction body shared by single-document deletes and
// the recursive folder delete, which must keep the whole subtree removal in one
// critical section.
func (s *Service) softDeleteTx(tx *gorm.DB, document models.Document, actorID string, now time.Time, retention ...time.Duration) error {
	if document.DeletedAt != nil {
		return nil
	}
	window := s.retention
	if len(retention) > 0 && retention[0] > 0 {
		window = retention[0]
	}
	purgeAfter := now.Add(window)
	if err := tenantdb.MustScoped(tx, document.TenantID).Model(&models.Document{}).Where("id = ?", document.ID).Updates(map[string]any{
		"status": StatusCancelled, "deleted_at": &now, "deleted_by": actorID,
		"purge_after": &purgeAfter, "restored_at": nil, "updated_at": now,
	}).Error; err != nil {
		return err
	}
	var versions []models.DocumentVersion
	if err := tenantdb.MustScoped(tx, document.TenantID).Where("document_id = ?", document.ID).Find(&versions).Error; err != nil {
		return err
	}
	versionIDs := make([]string, 0, len(versions))
	for _, version := range versions {
		versionIDs = append(versionIDs, version.ID)
	}
	if len(versionIDs) > 0 {
		if err := cancelPendingOutbox(tx, document.TenantID, versionIDs); err != nil {
			return err
		}
	}
	if _, err := projectionintent.RecordTx(tx, projectionintent.Input{
		TenantID: document.TenantID, KnowledgeBaseID: document.KnowledgeBaseID, Kind: projectionintent.KindDelete,
		DocumentID: document.ID, DocumentVersionID: document.LatestVersionID,
	}); err != nil {
		return err
	}
	if err := tenantdb.MustScoped(tx, document.TenantID).Model(&models.DocumentVersion{}).
		Where("document_id = ? AND id <> ? AND status NOT IN ?", document.ID, document.LatestVersionID, []string{StatusEvidenceReady, StatusCancelled, StatusFailed}).
		Updates(map[string]any{"status": StatusCancelled, "error_code": "document_deleted", "error_message": "document deleted", "updated_at": now}).Error; err != nil {
		return err
	}
	return cancelDocumentPipelines(tx, document.TenantID, document.ID)
}

// Restore undoes a soft delete while the retention window is still open. A
// version that never reached EVIDENCE_READY comes back as STORED and must be
// reparsed; a ready version comes back searchable immediately.
func (s *Service) Restore(ctx context.Context, principal authz.Principal, documentID string) (models.Document, error) {
	var document models.Document
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", documentID).First(&document).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.Document{}, apperror.ErrNotFound
		}
		return models.Document{}, fmt.Errorf("load document: %w", err)
	}
	if _, err := s.authorizedDocument(ctx, principal, document, "write"); err != nil {
		return models.Document{}, err
	}
	if document.MetadataOnly {
		return models.Document{}, fmt.Errorf("%w: document content was purged under metadata-only retention policy", apperror.ErrConflict)
	}
	if document.DeletedAt == nil {
		return document, nil
	}
	if document.PurgeAfter != nil && document.PurgeAfter.Before(time.Now()) {
		return models.Document{}, fmt.Errorf("the retention window for this document has expired")
	}
	status := StatusStored
	contentHash := ""
	if document.LatestVersionID != "" {
		var version models.DocumentVersion
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).First(&version, "id = ?", document.LatestVersionID).Error; err == nil {
			contentHash = version.ContentHash
			if ready, readyErr := s.versionReady(ctx, principal.TenantID, version); readyErr != nil {
				return models.Document{}, readyErr
			} else if ready {
				status = StatusEvidenceReady
			}
		}
	}
	now := time.Now()
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.Document{}).Where("id = ?", document.ID).Updates(map[string]any{
			"status": status, "deleted_at": nil, "deleted_by": "", "purge_after": nil, "restored_at": &now, "updated_at": now,
		}).Error; err != nil {
			return err
		}
		_, err := projectionintent.RecordTx(tx, projectionintent.Input{
			TenantID: principal.TenantID, KnowledgeBaseID: document.KnowledgeBaseID, Kind: projectionintent.KindAdd,
			DocumentID: document.ID, DocumentVersionID: document.LatestVersionID, ContentHash: contentHash,
			IdempotencyKey: "restore:" + document.ID + ":" + fmt.Sprint(now.UnixNano()),
		})
		return err
	}); err != nil {
		return models.Document{}, fmt.Errorf("restore document: %w", err)
	}
	// Read into a fresh value: reusing the loaded struct keeps the pre-restore
	// deleted_at/purge_after in the response.
	var restored models.Document
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).First(&restored, "id = ?", document.ID).Error; err != nil {
		return models.Document{}, err
	}
	if restored.Status == StatusEvidenceReady && restored.LatestVersionID != "" {
		s.syncVersionIndex(ctx, principal.TenantID, restored.ID, restored.LatestVersionID)
	}
	return restored, nil
}

// Purge removes one deleted document and every derived row. Only documents that
// are already soft-deleted can be purged, so a stray id cannot destroy live
// content.
func (s *Service) Purge(ctx context.Context, principal authz.Principal, documentID string) error {
	if err := requireSessionPrincipal(principal); err != nil {
		return err
	}
	var document models.Document
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", documentID).First(&document).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperror.ErrNotFound
		}
		return fmt.Errorf("load document: %w", err)
	}
	if _, err := s.authorizedDocument(ctx, principal, document, "delete"); err != nil {
		return err
	}
	if document.DeletedAt == nil {
		return apperror.Invalidf("document must be deleted before it can be purged")
	}
	if err := s.ensureNotUnderLegalHold(ctx, document, principal.SubjectID, "purge", principal.RequestID, principal.IPAddress, principal.UserAgent, "api"); err != nil {
		return err
	}
	if err := s.purgeDocument(ctx, document.TenantID, document.ID); err != nil {
		return err
	}
	return s.recordDocumentAudit(ctx, principal, "purge", document.ID)
}

func (s *Service) loadActiveDocument(ctx context.Context, principal authz.Principal, documentID, action string) (models.Document, error) {
	if documentID == "" {
		return models.Document{}, apperror.ErrNotFound
	}
	var document models.Document
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", documentID).First(&document).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.Document{}, apperror.ErrNotFound
		}
		return models.Document{}, fmt.Errorf("load document: %w", err)
	}
	if _, err := s.authorizedDocument(ctx, principal, document, action); err != nil {
		return models.Document{}, err
	}
	if document.DeletedAt != nil {
		return models.Document{}, apperror.ErrNotFound
	}
	return document, nil
}

func supersedeVersion(tx *gorm.DB, tenantID, versionID, reason string) error {
	var version models.DocumentVersion
	if err := tenantdb.MustScoped(tx, tenantID).First(&version, "id = ?", versionID).Error; err == nil {
		if _, err := projectionintent.RecordTx(tx, projectionintent.Input{
			TenantID: version.TenantID, KnowledgeBaseID: version.KnowledgeBaseID, Kind: projectionintent.KindUpdate,
			DocumentID: version.DocumentID, DocumentVersionID: version.ID, ContentHash: version.ContentHash,
			IdempotencyKey: "supersede:" + version.ID + ":" + reason,
		}); err != nil {
			return err
		}
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if err := tenantdb.MustScoped(tx, tenantID).Model(&models.DocumentVersion{}).Where("id = ?", versionID).Updates(map[string]any{
		"status": StatusCancelled, "error_code": "superseded", "error_message": reason, "updated_at": time.Now(),
	}).Error; err != nil {
		return err
	}
	if err := tenantdb.MustScoped(tx, tenantID).Model(&models.Chunk{}).Where("document_version_id = ?", versionID).Update("status", StatusStale).Error; err != nil {
		return err
	}
	if err := tenantdb.MustScoped(tx, tenantID).Model(&models.EvidencePackage{}).Where("document_version_id = ?", versionID).Update("status", StatusStale).Error; err != nil {
		return err
	}
	return cancelPendingOutbox(tx, tenantID, []string{versionID})
}

func cancelDocumentPipelines(tx *gorm.DB, tenantID, documentID string) error {
	now := time.Now()
	var pipelines []models.PipelineRun
	if err := tenantdb.MustScoped(tx, tenantID).Where("document_id = ? AND status NOT IN ?", documentID, []string{StatusEvidenceReady, StatusCancelled, StatusFailed}).Find(&pipelines).Error; err != nil {
		return err
	}
	if len(pipelines) == 0 {
		return nil
	}
	pipelineIDs := make([]string, 0, len(pipelines))
	for _, pipeline := range pipelines {
		pipelineIDs = append(pipelineIDs, pipeline.ID)
	}
	if err := tx.Model(&models.StageRun{}).Where("pipeline_run_id IN ? AND status IN ?", pipelineIDs, []string{StagePending, StageProcessing}).Updates(map[string]any{"status": StageCancelled, "error_code": "deleted", "error_message": "document deleted", "updated_at": now}).Error; err != nil {
		return err
	}
	return tenantdb.MustScoped(tx, tenantID).Model(&models.PipelineRun{}).Where("id IN ?", pipelineIDs).Updates(map[string]any{"status": StatusCancelled, "error_code": "deleted", "error_message": "document deleted", "updated_at": now}).Error
}
