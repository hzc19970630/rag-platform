package ingestion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/formats"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// lifecycle_history.go owns this slice of the service. Behavior and external contracts are
// unchanged; the split only narrows each file's responsibility.

// ListVersions returns the version history of a readable, not-deleted document.
func (s *Service) ListVersions(ctx context.Context, principal authz.Principal, documentID string) (DocumentVersionPage, error) {
	document, err := s.loadActiveDocument(ctx, principal, documentID, "read")
	if err != nil {
		return DocumentVersionPage{}, err
	}
	var versions []models.DocumentVersion
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("document_id = ?", document.ID).Order("version DESC").Find(&versions).Error; err != nil {
		return DocumentVersionPage{}, fmt.Errorf("list document versions: %w", err)
	}
	packages, err := s.readyPackages(ctx, principal.TenantID, versions)
	if err != nil {
		return DocumentVersionPage{}, err
	}
	page := DocumentVersionPage{SchemaVersion: SchemaDocumentVersionPage, DocumentID: document.ID, CurrentID: document.LatestVersionID, Items: make([]DocumentVersionView, 0, len(versions))}
	for _, version := range versions {
		ready := packages[version.ID] || version.Status == StatusEvidenceReady
		page.Items = append(page.Items, DocumentVersionView{
			ID: version.ID, Version: version.Version, ContentHash: version.ContentHash, SizeBytes: version.SizeBytes,
			Status: version.Status, ErrorCode: version.ErrorCode, ErrorMessage: version.ErrorMessage,
			Current: version.ID == document.LatestVersionID, ContentReady: ready,
			Restorable: ready && version.SourceObjectKey != "", CreatedAt: version.CreatedAt,
		})
	}
	return page, nil
}

// Reparse creates a new version from the current version's original bytes. It is
// not an in-place re-run: processing history, chunks and the evidence package
// stay tied to their immutable version.
//
// Retried requests are idempotent. Reparse always reads the same bytes, so the
// target version is derived from the document and the content hash instead of a
// random id. The pipeline key is "document + target version + stage"; a retry
// finds that run and returns it instead of superseding the version again.
func (s *Service) Reparse(ctx context.Context, principal authz.Principal, documentID string) (UploadResult, error) {
	return s.reparseVersion(ctx, principal, documentID, "", "")
}

// reparseForIndexMode makes the target version depend on the requested mode and
// the version it replaces. Without that variant, a content-identical reparse
// reuses the previous run and a standard-to-deep switch silently keeps
// standard coverage; without the source version, switching back would reuse a
// superseded version instead of activating the requested mode.
func (s *Service) reparseForIndexMode(ctx context.Context, principal authz.Principal, documentID, mode, fromVersionID string) (UploadResult, error) {
	variant := "index-mode:" + mode
	if fromVersionID != "" {
		variant += ":" + fromVersionID
	}
	return s.reparseVersion(ctx, principal, documentID, variant, mode)
}

func lockDocumentForUpdate(tx *gorm.DB, tenantID, documentID string) (models.Document, error) {
	query := tenantdb.MustScoped(tx, tenantID)
	if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	var doc models.Document
	if err := query.Where("id = ?", documentID).First(&doc).Error; err != nil {
		return models.Document{}, err
	}
	return doc, nil
}

func (s *Service) reparseVersion(ctx context.Context, principal authz.Principal, documentID, variant, indexMode string) (UploadResult, error) {
	document, err := s.loadActiveDocument(ctx, principal, documentID, "write")
	if err != nil {
		return UploadResult{}, err
	}
	if err := s.ensureNotUnderLegalHold(ctx, document, principal.SubjectID, "reparse", principal.RequestID, principal.IPAddress, principal.UserAgent, "api"); err != nil {
		return UploadResult{}, err
	}
	if document.LatestVersionID == "" {
		return UploadResult{}, apperror.ErrNotReady
	}
	var current models.DocumentVersion
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).First(&current, "id = ?", document.LatestVersionID).Error; err != nil {
		return UploadResult{}, fmt.Errorf("load current version: %w", err)
	}
	if current.SourceObjectKey == "" {
		return UploadResult{}, apperror.ErrNotReady
	}
	var maxVersionBeforeLock int
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Model(&models.DocumentVersion{}).
		Where("document_id = ? AND status <> ?", document.ID, StatusCancelled).
		Select("COALESCE(MAX(version), 0)").
		Scan(&maxVersionBeforeLock).Error; err != nil {
		return UploadResult{}, fmt.Errorf("load max document version: %w", err)
	}
	sizeBytes, err := s.objects.Stat(ctx, current.SourceObjectKey)
	if err != nil {
		return UploadResult{}, fmt.Errorf("load source object: %w", err)
	}
	if sizeBytes <= 0 {
		return UploadResult{}, apperror.ErrNotReady
	}
	hash := current.ContentHash
	if hash == "" {
		hash, err = s.hashObject(ctx, current.SourceObjectKey)
		if err != nil {
			return UploadResult{}, fmt.Errorf("hash source object: %w", err)
		}
	}
	versionSeed := []string{document.ID, hash}
	if variant != "" {
		versionSeed = append(versionSeed, variant)
	}
	versionID, idempotencyKey, active, err := resolveReparseTarget(s.db.WithContext(ctx), principal.TenantID, document.ID, versionSeed)
	if err != nil {
		return UploadResult{}, err
	}
	if active != nil {
		return s.loadResult(ctx, principal.TenantID, active.DocumentID, active.DocumentVersionID, active.ID)
	}
	if err := s.checkQuota(ctx, s.db, principal.TenantID, sizeBytes); err != nil {
		return UploadResult{}, err
	}
	knowledgeBase, err := s.authorizedDocument(ctx, principal, document, "write")
	if err != nil {
		return UploadResult{}, err
	}
	pipelineID, err := newID("pipe")
	if err != nil {
		return UploadResult{}, err
	}
	// Reuse the immutable source object rather than buffering and duplicating
	// up to 150MiB into S3; this also guarantees a resolvedVersionID change
	// under lock can never point at a wrong or deleted object key.
	objectKey := current.SourceObjectKey
	stageKey := pipelineID + ":" + StageParse
	pipeline := models.PipelineRun{ID: pipelineID, PipelineType: PipelineTypeEvidence, TenantID: principal.TenantID, KnowledgeBaseID: document.KnowledgeBaseID, DocumentID: document.ID, DocumentVersionID: versionID, RequestID: "reparse:" + versionID, TraceID: "reparse:" + versionID, IdempotencyKey: idempotencyKey, Status: StatusStored}
	stage := models.StageRun{PipelineRunID: pipelineID, Stage: StageParse, Status: StagePending, IdempotencyKey: stageKey}
	versionFilename := current.Filename
	if versionFilename == "" {
		versionFilename = document.Filename
	}
	versionMime := current.MimeType
	if versionMime == "" {
		versionMime = document.MimeType
	}
	version := models.DocumentVersion{ID: versionID, DocumentID: document.ID, TenantID: principal.TenantID, KnowledgeBaseID: document.KnowledgeBaseID, ContentHash: hash, SizeBytes: sizeBytes, SourceObjectKey: objectKey, Filename: versionFilename, MimeType: versionMime, Status: StatusStored, ACLVersion: knowledgeBase.ACLVersion, IndexMode: indexMode}
	var reused *models.PipelineRun
	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if err := lockTenantQuota(tx, principal.TenantID); err != nil {
			return err
		}
		// A concurrent retry may have committed while this request waited for
		// the lock. Reusing its run keeps a single target version and pipeline.
		resolvedVersionID, resolvedKey, activeInTx, resolveErr := resolveReparseTarget(tx, principal.TenantID, document.ID, versionSeed)
		if resolveErr != nil {
			return resolveErr
		}
		if activeInTx != nil {
			reused = activeInTx
			return errReparseReused
		}
		if resolvedVersionID != versionID {
			version.ID = resolvedVersionID
			pipeline.DocumentVersionID = resolvedVersionID
			pipeline.RequestID = "reparse:" + resolvedVersionID
			pipeline.TraceID = "reparse:" + resolvedVersionID
			pipeline.IdempotencyKey = resolvedKey
			stage.IdempotencyKey = pipeline.ID + ":" + StageParse
			versionID = resolvedVersionID
			idempotencyKey = resolvedKey
			stageKey = stage.IdempotencyKey
		}
		if err := s.checkQuota(ctx, tx, principal.TenantID, sizeBytes); err != nil {
			return err
		}
		lockedDoc, lockErr := lockDocumentForUpdate(tx, principal.TenantID, document.ID)
		if lockErr != nil {
			if errors.Is(lockErr, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return lockErr
		}
		if lockedDoc.DeletedAt != nil {
			return apperror.ErrNotFound
		}
		if lockedDoc.LatestVersionID != "" && lockedDoc.LatestVersionID != current.ID {
			return fmt.Errorf("%w: document version changed concurrently", apperror.ErrConflict)
		}
		var newerCount int64
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.DocumentVersion{}).
			Where("document_id = ? AND version > ? AND status <> ?", document.ID, maxVersionBeforeLock, StatusCancelled).
			Count(&newerCount).Error; err != nil {
			return err
		}
		if newerCount > 0 {
			return fmt.Errorf("%w: document version changed concurrently", apperror.ErrConflict)
		}
		supersedeID := lockedDoc.LatestVersionID
		if supersedeID == "" {
			supersedeID = current.ID
		}
		// Reload current inside the lock so a version that reached EVIDENCE_READY
		// while waiting for lockTenantQuota/lockDocumentForUpdate is preserved.
		lockedCurrent := current
		if supersedeID != "" {
			var refreshed models.DocumentVersion
			if err := tenantdb.MustScoped(tx, principal.TenantID).First(&refreshed, "id = ?", supersedeID).Error; err == nil {
				lockedCurrent = refreshed
			}
		}
		// P0-2 (Zero-Downtime Reparse): When the current published version is
		// already EVIDENCE_READY, keep it live and searchable while the new
		// candidate version runs through Parse -> Chunk -> Embed -> Index.
		// StageIndex atomically supersedes the prior version and flips
		// documents.latest_version_id only once the replacement is ready.
		keepLiveVersion := lockedDoc.Status == StatusEvidenceReady && lockedCurrent.Status == StatusEvidenceReady && supersedeID != ""
		if !keepLiveVersion && supersedeID != "" {
			if err := supersedeVersion(tx, principal.TenantID, supersedeID, "superseded by reparse"); err != nil {
				return err
			}
		}
		if err := cancelOtherPipelines(tx, principal.TenantID, document.ID, versionID); err != nil {
			return err
		}
		var count int64
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.DocumentVersion{}).Where("document_id = ?", document.ID).Count(&count).Error; err != nil {
			return err
		}
		version.Version = int(count) + 1
		if err := tx.Create(&version).Error; err != nil {
			return err
		}
		if !keepLiveVersion {
			docUpdates := map[string]any{"status": StatusStored, "latest_version_id": versionID, "updated_at": time.Now()}
			if indexMode != "" {
				docUpdates["index_mode"] = indexMode
			}
			if err := tx.Model(&models.Document{}).Where("tenant_id = ? AND id = ?", principal.TenantID, document.ID).Updates(docUpdates).Error; err != nil {
				return err
			}
		}
		if err := tx.Create(&pipeline).Error; err != nil {
			return err
		}
		if err := tx.Create(&stage).Error; err != nil {
			return err
		}
		task := s.taskFor(principal, document, version, pipeline, stage, StageParse)
		task.TraceParent = observability.InjectTraceParent(ctx)
		payload, marshalErr := json.Marshal(task)
		if marshalErr != nil {
			return marshalErr
		}
		return tx.Create(&models.OutboxEvent{TenantID: principal.TenantID, AggregateType: "document_version", AggregateID: version.ID, EventType: "document.parse", IdempotencyKey: stageKey, Payload: string(payload)}).Error
	})
	if errors.Is(err, errReparseReused) && reused != nil {
		return s.loadResult(ctx, principal.TenantID, reused.DocumentID, reused.DocumentVersionID, reused.ID)
	}
	if err != nil {
		if existing, found, lookupErr := findPipelineByIdempotencyKey(s.db.WithContext(ctx), principal.TenantID, idempotencyKey); lookupErr == nil && found {
			return s.loadResult(ctx, principal.TenantID, existing.DocumentID, existing.DocumentVersionID, existing.ID)
		}
		return UploadResult{}, fmt.Errorf("reparse document: %w", err)
	}
	return s.loadResult(ctx, principal.TenantID, document.ID, versionID, pipelineID)
}

// RebuildTables regenerates a document's columnar copy from the same source
// object. Rows live only in the Parquet copy, so a failed or missing sheet
// cannot be retried without parsing again. Unlike Reparse, a completed prior
// run does not satisfy the request: every rebuild starts a new pipeline. When
// the current published version is already EVIDENCE_READY, RebuildTables builds
// a shadow candidate version so live chunks, TableAssets, and Parquet remain
// queryable with zero downtime until StageIndex cuts over atomically.
func (s *Service) RebuildTables(ctx context.Context, principal authz.Principal, documentID string) (UploadResult, error) {
	document, err := s.loadActiveDocument(ctx, principal, documentID, "write")
	if err != nil {
		return UploadResult{}, err
	}
	if err := s.ensureNotUnderLegalHold(ctx, document, principal.SubjectID, "rebuild_tables", principal.RequestID, principal.IPAddress, principal.UserAgent, "api"); err != nil {
		return UploadResult{}, err
	}
	if document.LatestVersionID == "" {
		return UploadResult{}, apperror.ErrNotReady
	}
	var current models.DocumentVersion
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).First(&current, "id = ?", document.LatestVersionID).Error; err != nil {
		return UploadResult{}, fmt.Errorf("load current version: %w", err)
	}
	if current.ContentHash == "" || current.SourceObjectKey == "" {
		return UploadResult{}, apperror.ErrNotReady
	}
	if active, found, err := findActiveRebuildPipeline(s.db.WithContext(ctx), principal.TenantID, document.ID); err != nil {
		return UploadResult{}, err
	} else if found {
		return s.loadResult(ctx, principal.TenantID, active.DocumentID, active.DocumentVersionID, active.ID)
	}
	var maxVersionBeforeLock int
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Model(&models.DocumentVersion{}).
		Where("document_id = ? AND status <> ?", document.ID, StatusCancelled).
		Select("COALESCE(MAX(version), 0)").
		Scan(&maxVersionBeforeLock).Error; err != nil {
		return UploadResult{}, fmt.Errorf("load max document version: %w", err)
	}
	knowledgeBase, err := s.authorizedDocument(ctx, principal, document, "write")
	if err != nil {
		return UploadResult{}, err
	}
	versionID, err := newID("ver")
	if err != nil {
		return UploadResult{}, err
	}
	pipelineID, err := newID("pipe")
	if err != nil {
		return UploadResult{}, err
	}
	stageKey := pipelineID + ":" + StageParse
	now := time.Now().UTC()
	pipeline := models.PipelineRun{
		ID: pipelineID, PipelineType: PipelineTypeEvidence, TenantID: principal.TenantID,
		KnowledgeBaseID: document.KnowledgeBaseID, DocumentID: document.ID, DocumentVersionID: versionID,
		RequestID: "rebuild:" + versionID, TraceID: "rebuild:" + versionID,
		IdempotencyKey: "rebuild:" + document.ID + ":" + versionID + ":" + pipelineID, Status: StatusStored,
	}
	stage := models.StageRun{PipelineRunID: pipelineID, Stage: StageParse, Status: StagePending, IdempotencyKey: stageKey}
	rebuildFilename := current.Filename
	if rebuildFilename == "" {
		rebuildFilename = document.Filename
	}
	rebuildMime := current.MimeType
	if rebuildMime == "" {
		rebuildMime = document.MimeType
	}
	version := models.DocumentVersion{
		ID: versionID, DocumentID: document.ID, TenantID: principal.TenantID, KnowledgeBaseID: document.KnowledgeBaseID,
		ContentHash: current.ContentHash, SizeBytes: current.SizeBytes, SourceObjectKey: current.SourceObjectKey,
		Filename: rebuildFilename, MimeType: rebuildMime,
		Status: StatusStored, ACLVersion: knowledgeBase.ACLVersion, IndexMode: current.IndexMode,
	}
	var reused *models.PipelineRun
	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if err := lockTenantQuota(tx, principal.TenantID); err != nil {
			return err
		}
		lockedDoc, lockErr := lockDocumentForUpdate(tx, principal.TenantID, document.ID)
		if lockErr != nil {
			if errors.Is(lockErr, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return lockErr
		}
		if lockedDoc.DeletedAt != nil {
			return apperror.ErrNotFound
		}
		// A concurrent rebuild may have committed while this request waited for
		// the tenant lock. Reusing its active run keeps one rebuild per document.
		if active, found, err := findActiveRebuildPipeline(tx, principal.TenantID, document.ID); err != nil {
			return err
		} else if found {
			reused = &active
			return nil
		}
		if lockedDoc.LatestVersionID != "" && lockedDoc.LatestVersionID != current.ID {
			return fmt.Errorf("%w: document version changed concurrently", apperror.ErrConflict)
		}
		var newerCount int64
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.DocumentVersion{}).
			Where("document_id = ? AND version > ? AND status <> ?", document.ID, maxVersionBeforeLock, StatusCancelled).
			Count(&newerCount).Error; err != nil {
			return err
		}
		if newerCount > 0 {
			return fmt.Errorf("%w: document version changed concurrently", apperror.ErrConflict)
		}
		lockedCurrent := current
		if current.ID != "" {
			var refreshed models.DocumentVersion
			if err := tenantdb.MustScoped(tx, principal.TenantID).First(&refreshed, "id = ?", current.ID).Error; err == nil {
				lockedCurrent = refreshed
			}
		}
		keepLiveVersion := lockedDoc.Status == StatusEvidenceReady && lockedCurrent.Status == StatusEvidenceReady && lockedCurrent.ID != ""
		if !keepLiveVersion && current.ID != "" {
			if err := supersedeVersion(tx, principal.TenantID, current.ID, "superseded by table rebuild"); err != nil {
				return err
			}
		}
		if err := cancelOtherPipelines(tx, principal.TenantID, document.ID, versionID); err != nil {
			return err
		}
		var count int64
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.DocumentVersion{}).Where("document_id = ?", document.ID).Count(&count).Error; err != nil {
			return err
		}
		version.Version = int(count) + 1
		if err := tx.Create(&version).Error; err != nil {
			return err
		}
		if !keepLiveVersion {
			if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.Document{}).Where("id = ?", document.ID).Updates(map[string]any{
				"status": StatusStored, "latest_version_id": versionID, "updated_at": now,
			}).Error; err != nil {
				return err
			}
		}
		if err := tx.Create(&pipeline).Error; err != nil {
			return err
		}
		if err := tx.Create(&stage).Error; err != nil {
			return err
		}
		task := s.taskFor(principal, document, version, pipeline, stage, StageParse)
		task.TraceParent = observability.InjectTraceParent(ctx)
		payload, marshalErr := json.Marshal(task)
		if marshalErr != nil {
			return marshalErr
		}
		return tx.Create(&models.OutboxEvent{
			TenantID: principal.TenantID, AggregateType: "document_version", AggregateID: versionID,
			EventType: "document.parse", IdempotencyKey: stageKey, Payload: string(payload),
		}).Error
	})
	if err != nil {
		return UploadResult{}, fmt.Errorf("rebuild tables: %w", err)
	}
	if reused != nil {
		return s.loadResult(ctx, principal.TenantID, reused.DocumentID, reused.DocumentVersionID, reused.ID)
	}
	return s.loadResult(ctx, principal.TenantID, document.ID, versionID, pipelineID)
}

// findActiveRebuildPipeline returns an unfinished rebuild run for one document
// so concurrent RebuildTables calls coalesce onto the active candidate version.
func findActiveRebuildPipeline(db *gorm.DB, tenantID, documentID string) (models.PipelineRun, bool, error) {
	var pipeline models.PipelineRun
	err := tenantdb.MustScoped(db, tenantID).Where("document_id = ? AND idempotency_key LIKE ? AND status NOT IN ?",
		documentID, "rebuild:"+documentID+":%", terminalPipelineStatuses).
		Order("created_at DESC").First(&pipeline).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return models.PipelineRun{}, false, nil
	}
	if err != nil {
		return models.PipelineRun{}, false, fmt.Errorf("load active rebuild pipeline: %w", err)
	}
	return pipeline, true, nil
}

// findPipelineByIdempotencyKey loads the run a prior request created under the
// same document + target version + stage key, so a retry can reuse it.
func findPipelineByIdempotencyKey(db *gorm.DB, tenantID, key string) (models.PipelineRun, bool, error) {
	var pipeline models.PipelineRun
	err := db.Where("tenant_id = ? AND idempotency_key = ?", tenantID, key).First(&pipeline).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return models.PipelineRun{}, false, nil
	}
	if err != nil {
		return models.PipelineRun{}, false, fmt.Errorf("load reparse pipeline: %w", err)
	}
	return pipeline, true, nil
}

// resolveReparseTarget picks the deterministic version/key pair for Reparse:
// active runs are coalesced for double-click/network retries, while completed,
// failed, or cancelled runs advance to a fresh immutable round so users can
// reprocess documents after model, timeout, or parser changes.
func resolveReparseTarget(db *gorm.DB, tenantID, documentID string, baseSeed []string) (string, string, *models.PipelineRun, error) {
	for round := 0; ; round++ {
		seed := make([]string, len(baseSeed), len(baseSeed)+1)
		copy(seed, baseSeed)
		if round > 0 {
			seed = append(seed, fmt.Sprintf("reparse:%d", round))
		}
		versionID := stableID("ver", seed...)
		idempotencyKey := "reparse:" + documentID + ":" + versionID + ":" + StageParse
		existing, found, err := findPipelineByIdempotencyKey(db, tenantID, idempotencyKey)
		if err != nil {
			return "", "", nil, err
		}
		if found {
			if !slices.Contains(terminalPipelineStatuses, existing.Status) {
				return "", "", &existing, nil
			}
			continue
		}
		var verCount int64
		if err := db.Model(&models.DocumentVersion{}).
			Where("tenant_id = ? AND id = ?", tenantID, versionID).
			Count(&verCount).Error; err != nil {
			return "", "", nil, fmt.Errorf("check reparse target version: %w", err)
		}
		if verCount > 0 {
			// A concurrent Reparse may have committed both DocumentVersion and
			// an active PipelineRun between our pipeline lookup and this count.
			existing, found, lookupErr := findPipelineByIdempotencyKey(db, tenantID, idempotencyKey)
			if lookupErr != nil {
				return "", "", nil, lookupErr
			}
			if found && !slices.Contains(terminalPipelineStatuses, existing.Status) {
				return "", "", &existing, nil
			}
			continue
		}
		return versionID, idempotencyKey, nil, nil
	}
}

// ActivateVersion rolls the document back to an already processed version. A
// superseded version keeps its chunks and package; only their status changed, so
// activation flips them back instead of re-embedding content. A new version
// would be a reparse, not a rollback.
func (s *Service) ActivateVersion(ctx context.Context, principal authz.Principal, documentID, versionID string) (DocumentView, error) {
	if err := requireSessionPrincipal(principal); err != nil {
		return DocumentView{}, err
	}
	document, err := s.loadActiveDocument(ctx, principal, documentID, "write")
	if err != nil {
		return DocumentView{}, err
	}
	if err := s.ensureNotUnderLegalHold(ctx, document, principal.SubjectID, "activate_version", principal.RequestID, principal.IPAddress, principal.UserAgent, "api"); err != nil {
		return DocumentView{}, err
	}
	var target models.DocumentVersion
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("document_id = ? AND id = ?", document.ID, versionID).First(&target).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return DocumentView{}, apperror.ErrNotFound
		}
		return DocumentView{}, fmt.Errorf("load target version: %w", err)
	}
	ready, err := s.versionReady(ctx, principal.TenantID, target)
	if err != nil {
		return DocumentView{}, err
	}
	if !ready || target.SourceObjectKey == "" {
		return DocumentView{}, apperror.ErrNotReady
	}
	if document.LatestVersionID == target.ID {
		return s.Get(ctx, principal, document.ID)
	}
	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		lockedDoc, lockErr := lockDocumentForUpdate(tx, principal.TenantID, document.ID)
		if lockErr != nil {
			if errors.Is(lockErr, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return lockErr
		}
		if lockedDoc.DeletedAt != nil {
			return apperror.ErrNotFound
		}
		if lockedDoc.LatestVersionID == target.ID {
			return nil
		}
		if lockedDoc.LatestVersionID != "" {
			if err := supersedeVersion(tx, principal.TenantID, lockedDoc.LatestVersionID, "superseded by rollback"); err != nil {
				return err
			}
		}
		if err := tx.Model(&models.DocumentVersion{}).Where("tenant_id = ? AND id = ?", principal.TenantID, target.ID).Updates(map[string]any{"status": StatusEvidenceReady, "error_code": "", "error_message": "", "updated_at": time.Now()}).Error; err != nil {
			return err
		}
		if err := tx.Model(&models.Chunk{}).Where("tenant_id = ? AND document_version_id = ? AND parent_id IS NULL", principal.TenantID, target.ID).Update("status", StatusParent).Error; err != nil {
			return err
		}
		if err := tx.Model(&models.Chunk{}).Where("tenant_id = ? AND document_version_id = ? AND parent_id IS NOT NULL", principal.TenantID, target.ID).Update("status", StatusEvidenceReady).Error; err != nil {
			return err
		}
		if err := tx.Model(&models.EvidencePackage{}).Where("tenant_id = ? AND document_version_id = ?", principal.TenantID, target.ID).Updates(map[string]any{"status": StatusEvidenceReady, "updated_at": time.Now()}).Error; err != nil {
			return err
		}
		if err := cancelOtherPipelines(tx, principal.TenantID, document.ID, target.ID); err != nil {
			return err
		}
		docUpdates := map[string]any{
			"status":            StatusEvidenceReady,
			"latest_version_id": target.ID,
			"updated_at":        time.Now(),
		}
		if strings.TrimSpace(target.IndexMode) != "" {
			docUpdates["index_mode"] = target.IndexMode
		}
		if strings.TrimSpace(target.Filename) != "" {
			docUpdates["filename"] = target.Filename
		}
		if strings.TrimSpace(target.MimeType) != "" {
			docUpdates["mime_type"] = target.MimeType
		} else if strings.TrimSpace(target.Filename) != "" {
			if inferredMime := s.mimeForFilename(target.Filename); inferredMime != "" {
				docUpdates["mime_type"] = inferredMime
			}
		}
		return tx.Model(&models.Document{}).Where("tenant_id = ? AND id = ?", principal.TenantID, document.ID).Updates(docUpdates).Error
	})
	if err != nil {
		return DocumentView{}, fmt.Errorf("activate document version: %w", err)
	}
	s.syncVersionIndex(ctx, principal.TenantID, document.ID, target.ID)
	if err := s.recordDocumentAudit(ctx, principal, "rollback", document.ID); err != nil {
		return DocumentView{}, err
	}
	return s.Get(ctx, principal, document.ID)
}

func (s *Service) mimeForFilename(value string) string {
	registry := s.formats
	if registry == nil {
		registry = formats.Default()
	}
	return registry.MIMEForFilename(value)
}

// Delete is a soft delete with a retention window. Versions, chunks and the
// evidence package are left untouched so Restore can bring the exact published
// content back; retrieval excludes the document through documents.deleted_at.
// In-flight work is cancelled so a late worker cannot publish a deleted version.
