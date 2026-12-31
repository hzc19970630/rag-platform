package ingestion

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/formats"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/projectionintent"
	"gorm.io/gorm"
)

var filenamePattern = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

const (
	objectCleanupTimeout   = 15 * time.Second
	minMultipartStreamSize = 5 << 20 // S3 minimum non-final multipart part size (5 MiB)
)

type streamedUploadFile struct {
	file        io.ReadSeeker
	sizeBytes   int64
	contentHash string
}

func (s *Service) putStreamedObject(ctx context.Context, objectKey string, sf *streamedUploadFile, mimeType string) error {
	if _, err := sf.file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("seek upload spool: %w", err)
	}
	if readerStore, ok := s.objects.(ReaderObjectStore); ok {
		return readerStore.PutReader(ctx, objectKey, sf.file, sf.sizeBytes, mimeType)
	}
	if s.uploads.Multipart != nil && sf.sizeBytes >= minMultipartStreamSize {
		partSize := s.uploads.PartSize
		if partSize < minMultipartStreamSize {
			partSize = defaultUploadPartSize
		}
		uploadID, err := s.uploads.Multipart.NewMultipart(ctx, objectKey, mimeType)
		if err != nil {
			return fmt.Errorf("start streamed multipart upload: %w", err)
		}
		completed := false
		defer func() {
			if !completed {
				abortCtx, cancel := context.WithTimeout(context.Background(), objectCleanupTimeout)
				defer cancel()
				_ = s.uploads.Multipart.AbortMultipart(abortCtx, objectKey, uploadID)
			}
		}()
		var (
			parts     []MultipartPart
			remaining = sf.sizeBytes
			partNum   = 1
		)
		for remaining > 0 {
			chunkLen := partSize
			if remaining < chunkLen {
				chunkLen = remaining
			}
			part, err := s.uploads.Multipart.PutPart(ctx, objectKey, uploadID, partNum, io.LimitReader(sf.file, chunkLen), chunkLen)
			if err != nil {
				return fmt.Errorf("upload streamed part %d: %w", partNum, err)
			}
			parts = append(parts, part)
			remaining -= chunkLen
			partNum++
		}
		if _, err := s.uploads.Multipart.CompleteMultipart(ctx, objectKey, uploadID, parts); err != nil {
			return fmt.Errorf("complete streamed multipart upload: %w", err)
		}
		completed = true
		return nil
	}
	data, err := io.ReadAll(sf.file)
	if err != nil {
		return fmt.Errorf("read upload spool: %w", err)
	}
	return s.objects.Put(ctx, objectKey, data, mimeType)
}

// storeVersion is the single write path for user uploads and connector syncs.
// Keeping one implementation is what guarantees a connector cannot skip
// document versioning, the ingestion pipeline, quota, or the outbox.
// createMissing lets a connector supply a deterministic document ID before the
// row exists; interactive uploads keep the stricter "document must exist"
// behavior when a caller names an ID.
func (s *Service) storeVersion(ctx context.Context, principal authz.Principal, knowledgeBase models.KnowledgeBase, input UploadInput, restoreDeleted, createMissing bool) (UploadResult, error) {
	mimeType, _ := s.supportedMime(input.Filename, input.MimeType)
	if strings.TrimSpace(input.RequestID) == "" {
		input.RequestID = input.IdempotencyKey
	}
	if strings.TrimSpace(input.TraceID) == "" {
		input.TraceID = input.RequestID
	}

	var existing models.PipelineRun
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("idempotency_key = ?", input.IdempotencyKey).First(&existing).Error; err == nil {
		if restoreDeleted {
			if err := s.clearTombstone(ctx, principal.TenantID, existing.DocumentID, input.SourceACLEnforced); err != nil {
				return UploadResult{}, err
			}
			if _, err := s.restartDeletionCancelledPipeline(ctx, principal, existing.ID); err != nil {
				return UploadResult{}, err
			}
		}
		return s.loadResult(ctx, principal.TenantID, existing.DocumentID, existing.DocumentVersionID, existing.ID)
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return UploadResult{}, fmt.Errorf("check upload idempotency: %w", err)
	}
	var sizeBytes int64
	var hash string
	switch {
	case input.StoredObject != nil:
		sizeBytes = input.StoredObject.SizeBytes
		hash = input.StoredObject.ContentHash
	case input.streamedFile != nil:
		sizeBytes = input.streamedFile.sizeBytes
		hash = input.streamedFile.contentHash
		if err := s.checkQuota(ctx, s.db, principal.TenantID, sizeBytes); err != nil {
			return UploadResult{}, err
		}
	default:
		sizeBytes = int64(len(input.Content))
		hash = contentHash(input.Content)
		if err := s.checkQuota(ctx, s.db, principal.TenantID, sizeBytes); err != nil {
			// A resumable upload already holds a quota reservation; its settlement
			// check runs inside the registration transaction instead.
			return UploadResult{}, err
		}
	}

	documentID := input.DocumentID
	var document models.Document
	isNewDocument := documentID == "" || input.CreateDocument
	if input.CreateDocument {
		document = models.Document{
			ID: documentID, TenantID: principal.TenantID, KnowledgeBaseID: input.KnowledgeBaseID,
			OwnerID: principal.SubjectID, Filename: input.Filename, MimeType: mimeType, Status: StatusReceived, FolderID: input.FolderID,
			SourceACLEnforced: input.SourceACLEnforced,
		}
	}
	if !isNewDocument {
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("knowledge_base_id = ? AND id = ?", input.KnowledgeBaseID, documentID).First(&document).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) && createMissing {
				document = models.Document{
					ID: documentID, TenantID: principal.TenantID, KnowledgeBaseID: input.KnowledgeBaseID,
					OwnerID: principal.SubjectID, Filename: input.Filename, MimeType: mimeType, Status: StatusReceived, FolderID: input.FolderID,
					SourceACLEnforced: input.SourceACLEnforced,
				}
				isNewDocument = true
			} else if errors.Is(err, gorm.ErrRecordNotFound) {
				return UploadResult{}, apperror.ErrNotFound
			} else {
				return UploadResult{}, fmt.Errorf("load document: %w", err)
			}
		}
	}
	if !isNewDocument {
		source := "api"
		if createMissing {
			source = "connector"
		}
		if err := s.ensureNotUnderLegalHold(ctx, document, principal.SubjectID, "upload_new_version", input.RequestID, principal.IPAddress, principal.UserAgent, source); err != nil {
			return UploadResult{}, err
		}
		var duplicate models.DocumentVersion
		dupQuery := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
			Where("document_id = ? AND content_hash = ?", documentID, hash)
		if document.LatestVersionID != "" {
			dupQuery = dupQuery.Where("id = ?", document.LatestVersionID)
		}
		if !restoreDeleted {
			dupQuery = dupQuery.Where("status <> ?", StatusCancelled)
		}
		if err := dupQuery.First(&duplicate).Error; err == nil {
			var pipeline models.PipelineRun
			if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("document_version_id = ?", duplicate.ID).Order("created_at DESC").First(&pipeline).Error; err != nil {
				return UploadResult{}, fmt.Errorf("load duplicate pipeline: %w", err)
			}
			if restoreDeleted && document.DeletedAt != nil {
				if err := s.clearTombstone(ctx, principal.TenantID, document.ID, input.SourceACLEnforced); err != nil {
					return UploadResult{}, err
				}
			}
			if restoreDeleted {
				if _, err := s.restartDeletionCancelledPipeline(ctx, principal, pipeline.ID); err != nil {
					return UploadResult{}, err
				}
			}
			if input.StoredObject != nil {
				// The identical content already exists; the composed object is
				// redundant, so drop it instead of leaving an orphan.
				_ = s.objects.Delete(ctx, input.StoredObject.Key)
			}
			if len(input.TagIDs) > 0 || len(input.TagNames) > 0 {
				if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
					return attachDocumentTagsTx(tx, principal.TenantID, input.KnowledgeBaseID, duplicate.DocumentID, input.TagIDs, input.TagNames)
				}); err != nil {
					return UploadResult{}, err
				}
				s.syncDocumentIndex(ctx, principal.TenantID, duplicate.DocumentID)
			}
			return s.loadResult(ctx, principal.TenantID, duplicate.DocumentID, duplicate.ID, pipeline.ID)
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return UploadResult{}, fmt.Errorf("check document duplicate: %w", err)
		}
	} else if documentID == "" {
		var err error
		documentID, err = newID("doc")
		if err != nil {
			return UploadResult{}, err
		}
		document = models.Document{
			ID: documentID, TenantID: principal.TenantID, KnowledgeBaseID: input.KnowledgeBaseID,
			OwnerID: principal.SubjectID, Filename: input.Filename, MimeType: mimeType, Status: StatusReceived,
			FolderID: input.FolderID, SourceACLEnforced: input.SourceACLEnforced,
		}
	}

	versionID := input.VersionID
	if versionID == "" {
		var err error
		if versionID, err = newID("ver"); err != nil {
			return UploadResult{}, err
		}
	}
	pipelineID := input.PipelineID
	if pipelineID == "" {
		var err error
		if pipelineID, err = newID("pipe"); err != nil {
			return UploadResult{}, err
		}
	}
	stageKey := pipelineID + ":" + StageParse
	objectKey := ""
	switch {
	case input.StoredObject != nil:
		objectKey = input.StoredObject.Key
	case input.streamedFile != nil:
		objectKey = objectKeyFor(principal.TenantID, input.KnowledgeBaseID, documentID, versionID, input.Filename)
		if err := s.putStreamedObject(ctx, objectKey, input.streamedFile, mimeType); err != nil {
			return UploadResult{}, err
		}
	default:
		objectKey = objectKeyFor(principal.TenantID, input.KnowledgeBaseID, documentID, versionID, input.Filename)
		if err := s.objects.Put(ctx, objectKey, input.Content, mimeType); err != nil {
			return UploadResult{}, err
		}
	}
	cleanupObject := input.StoredObject == nil
	defer func() {
		if cleanupObject {
			cleanupCtx, cancel := context.WithTimeout(tenantdb.WithTenant(context.Background(), principal.TenantID), objectCleanupTimeout)
			defer cancel()
			_ = s.objects.Delete(cleanupCtx, objectKey)
		}
	}()

	version := models.DocumentVersion{ID: versionID, DocumentID: documentID, TenantID: principal.TenantID, KnowledgeBaseID: input.KnowledgeBaseID, Version: 1, ContentHash: hash, SizeBytes: sizeBytes, SourceObjectKey: objectKey, Filename: input.Filename, MimeType: mimeType, Status: StatusStored, ACLVersion: knowledgeBase.ACLVersion}
	pipeline := models.PipelineRun{ID: pipelineID, PipelineType: PipelineTypeEvidence, TenantID: principal.TenantID, KnowledgeBaseID: input.KnowledgeBaseID, DocumentID: documentID, DocumentVersionID: versionID, RequestID: input.RequestID, TraceID: input.TraceID, IdempotencyKey: input.IdempotencyKey, Status: StatusStored}
	stage := models.StageRun{PipelineRunID: pipelineID, Stage: StageParse, Status: StagePending, IdempotencyKey: stageKey}
	var (
		keepLiveVersion          bool
		sourceACLEnforcedFlipped bool
		folderChanged            bool
		blockedHold              *LegalHoldMatch
		blockedDoc               models.Document
		blockedSource            string
	)
	err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		keepLiveVersion = false
		sourceACLEnforcedFlipped = false
		folderChanged = false
		blockedHold = nil
		// The pre-transaction check can race with another upload. Re-check under
		// a tenant-scoped lock so the count and the insert are one serial unit.
		if err := lockTenantQuota(tx, principal.TenantID); err != nil {
			return err
		}
		if input.RegisterStart != nil {
			if err := input.RegisterStart(tx); err != nil {
				return err
			}
		}
		if err := s.checkQuota(ctx, tx, principal.TenantID, sizeBytes); err != nil {
			return err
		}
		if !isNewDocument || (createMissing && documentID != "") {
			lockedDoc, loadErr := lockDocumentForUpdate(tx, principal.TenantID, documentID)
			switch {
			case loadErr == nil && lockedDoc.KnowledgeBaseID != input.KnowledgeBaseID:
				return apperror.ErrNotFound
			case loadErr == nil:
				if !restoreDeleted && lockedDoc.DeletedAt != nil {
					return apperror.ErrNotFound
				}
				document = lockedDoc
				isNewDocument = false
			case errors.Is(loadErr, gorm.ErrRecordNotFound) && isNewDocument:
				// Document still does not exist under lock; create it below.
			case errors.Is(loadErr, gorm.ErrRecordNotFound):
				return apperror.ErrNotFound
			default:
				return fmt.Errorf("reload document: %w", loadErr)
			}
		}
		if isNewDocument {
			if err := tx.Create(&document).Error; err != nil {
				return err
			}
		} else {
			source := "api"
			if createMissing {
				source = "connector"
			}
			// Check legal hold read-only inside tx (reusing tx connection) and
			// defer blocked-deletion audit logging until after InTx releases tx.
			match, holdErr := s.checkLegalHoldTx(tenantdb.WithTx(ctx, tx), document, nil)
			if holdErr != nil {
				return holdErr
			}
			if match != nil {
				blockedHold = match
				blockedDoc = document
				blockedSource = source
				return fmt.Errorf("%w: hold=%s case=%s", apperror.ErrLegalHoldActive, match.HoldID, match.CaseNumber)
			}
			var currentVersion models.DocumentVersion
			hasCurrentVersion := document.LatestVersionID != "" &&
				tenantdb.MustScoped(tx, principal.TenantID).First(&currentVersion, "id = ?", document.LatestVersionID).Error == nil
			// NEW-P0-5 (Zero-Downtime New-Version Upload): When the existing
			// document is already EVIDENCE_READY (and not being restored from
			// tombstone), keep its published version, chunks, and EvidencePackage
			// live and searchable while the new version parses/chunks/embeds.
			// StageIndex atomically supersedes the prior version and switches
			// documents.latest_version_id only once the replacement is ready.
			keepLiveVersion = !restoreDeleted &&
				document.DeletedAt == nil &&
				document.Status == StatusEvidenceReady &&
				hasCurrentVersion &&
				currentVersion.Status == StatusEvidenceReady
			if hasCurrentVersion && !keepLiveVersion {
				if err := tx.Model(&currentVersion).Updates(map[string]any{"status": StatusCancelled, "error_code": "superseded", "error_message": "superseded by a newer document version"}).Error; err != nil {
					return err
				}
				if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.Chunk{}).Where("document_version_id = ?", currentVersion.ID).Update("status", StatusStale).Error; err != nil {
					return err
				}
				if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.EvidencePackage{}).Where("document_version_id = ?", currentVersion.ID).Update("status", StatusStale).Error; err != nil {
					return err
				}
			}
			if err := cancelOtherPipelines(tx, principal.TenantID, document.ID, versionID); err != nil {
				return err
			}
			now := time.Now()
			updates := map[string]any{}
			if !keepLiveVersion {
				updates["filename"] = input.Filename
				updates["mime_type"] = mimeType
				updates["status"] = StatusStored
				updates["latest_version_id"] = versionID
				updates["updated_at"] = now
			}
			if input.FolderID != "" && input.FolderID != document.FolderID {
				updates["folder_id"] = input.FolderID
				updates["updated_at"] = now
				folderChanged = true
			}
			if input.SourceACLEnforced && !document.SourceACLEnforced {
				updates["source_acl_enforced"] = true
				updates["updated_at"] = now
				document.SourceACLEnforced = true
				sourceACLEnforcedFlipped = true
			}
			if restoreDeleted && document.DeletedAt != nil {
				updates["deleted_at"] = nil
				updates["deleted_by"] = ""
				updates["purge_after"] = nil
				updates["restored_at"] = &now
				updates["updated_at"] = now
			}
			if len(updates) > 0 {
				if err := tx.Model(&document).Where("tenant_id = ?", principal.TenantID).Updates(updates).Error; err != nil {
					return err
				}
			}
		}
		var count int64
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.DocumentVersion{}).Where("document_id = ?", documentID).Count(&count).Error; err != nil {
			return err
		}
		version.Version = int(count) + 1
		if err := tx.Create(&version).Error; err != nil {
			return err
		}
		if isNewDocument || !keepLiveVersion {
			if err := tx.Model(&document).Where("tenant_id = ?", principal.TenantID).Updates(map[string]any{"status": StatusStored, "latest_version_id": versionID, "updated_at": time.Now()}).Error; err != nil {
				return err
			}
		}
		if err := attachDocumentTagsTx(tx, principal.TenantID, input.KnowledgeBaseID, documentID, input.TagIDs, input.TagNames); err != nil {
			return err
		}
		changeKind := projectionintent.KindUpdate
		if isNewDocument {
			changeKind = projectionintent.KindAdd
		}
		if _, err := projectionintent.RecordTx(tx, projectionintent.Input{
			TenantID: principal.TenantID, KnowledgeBaseID: input.KnowledgeBaseID, Kind: changeKind,
			DocumentID: documentID, DocumentVersionID: versionID, ContentHash: hash,
		}); err != nil {
			return err
		}
		if err := tx.Create(&pipeline).Error; err != nil {
			return err
		}
		if err := tx.Create(&stage).Error; err != nil {
			return err
		}
		task := s.taskFor(principal, document, version, pipeline, stage, StageParse)
		task.TraceParent = observability.InjectTraceParent(ctx)
		payload, err := json.Marshal(task)
		if err != nil {
			return fmt.Errorf("marshal parse task: %w", err)
		}
		return tx.Create(&models.OutboxEvent{TenantID: principal.TenantID, AggregateType: "document_version", AggregateID: versionID, EventType: "document.parse", IdempotencyKey: stageKey, Payload: string(payload)}).Error
	})
	if err != nil {
		if blockedHold != nil {
			s.RecordLegalHoldBlocked(ctx, blockedDoc, blockedHold, principal.SubjectID, "upload_new_version", input.RequestID, principal.IPAddress, principal.UserAgent, blockedSource)
		}
		return UploadResult{}, fmt.Errorf("create ingestion transaction: %w", err)
	}
	cleanupObject = false
	tagsAttached := len(input.TagIDs) > 0 || len(input.TagNames) > 0
	if keepLiveVersion && (sourceACLEnforcedFlipped || folderChanged || tagsAttached) {
		// Propagate source_acl_enforced / folder_id / tag changes immediately to
		// external search indexes (OpenSearch) for the still-live version before
		// the shadow candidate finishes indexing.
		s.syncDocumentIndex(ctx, principal.TenantID, documentID)
	}
	return s.loadResult(ctx, principal.TenantID, documentID, versionID, pipelineID)
}

// clearTombstone reactivates a document when the same connector item appears
// again. The remote source is authoritative for its own items, so a reappearing
// item restores the existing document instead of creating a duplicate. A
// current version whose evidence survived the delete comes back searchable; one
// without evidence comes back STORED and must be processed again.
func (s *Service) clearTombstone(ctx context.Context, tenantID, documentID string, enforceSourceACL bool) error {
	var document models.Document
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Where("id = ?", documentID).First(&document).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return fmt.Errorf("load document for restore: %w", err)
	}
	if document.DeletedAt == nil {
		return nil
	}
	status := StatusStored
	if document.LatestVersionID != "" {
		var version models.DocumentVersion
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).First(&version, "id = ?", document.LatestVersionID).Error; err == nil {
			ready, readyErr := s.versionReady(ctx, tenantID, version)
			if readyErr != nil {
				return readyErr
			}
			if ready {
				status = StatusEvidenceReady
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("load document version for restore: %w", err)
		}
	}
	now := time.Now()
	updates := map[string]any{"status": status, "deleted_at": nil, "deleted_by": "", "purge_after": nil, "restored_at": &now, "updated_at": now}
	if enforceSourceACL && !document.SourceACLEnforced {
		// Set source_acl_enforced atomically BEFORE syncDocumentIndex so a
		// reappearing tombstoned item under source_item_acl never opens a
		// fail-open window in OpenSearch.
		updates["source_acl_enforced"] = true
	}
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Model(&models.Document{}).
		Where("id = ? AND deleted_at IS NOT NULL", documentID).
		Updates(updates).Error; err != nil {
		return err
	}
	if status == StatusEvidenceReady {
		s.syncDocumentIndex(ctx, tenantID, documentID)
	}
	return nil
}

func (s *Service) taskFor(principal authz.Principal, document models.Document, version models.DocumentVersion, pipeline models.PipelineRun, stage models.StageRun, stageName string) Task {
	return Task{Envelope: Envelope{SchemaVersion: SchemaTask, TenantID: principal.TenantID, KnowledgeBaseID: version.KnowledgeBaseID, DocumentID: version.DocumentID, DocumentVersionID: version.ID, PipelineRunID: pipeline.ID, StageRunID: fmt.Sprint(stage.ID), TraceID: pipeline.TraceID, RequestID: pipeline.RequestID, ActorID: principal.SubjectID, IdempotencyKey: stage.IdempotencyKey, ContentHash: version.ContentHash, CreatedAt: time.Now().UTC()}, TaskType: TypeTask, Stage: stageName, ObjectKey: version.SourceObjectKey, PackageID: stableID("pkg", version.ID)}
}

func (s *Service) loadResult(ctx context.Context, tenantID, documentID, versionID, pipelineID string) (UploadResult, error) {
	var document models.Document
	var version models.DocumentVersion
	var pipeline models.PipelineRun
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).First(&document, "id = ?", documentID).Error; err != nil {
		return UploadResult{}, err
	}
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).First(&version, "id = ?", versionID).Error; err != nil {
		return UploadResult{}, err
	}
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).First(&pipeline, "id = ?", pipelineID).Error; err != nil {
		return UploadResult{}, err
	}
	var stages []models.StageRun
	if err := s.db.WithContext(ctx).Where("pipeline_run_id = ?", pipeline.ID).Order("id").Find(&stages).Error; err != nil {
		return UploadResult{}, err
	}
	return UploadResult{Document: document, Version: version, Pipeline: pipeline, Stages: stages}, nil
}

func (s *Service) supportedMime(filename, mimeType string) (string, bool) {
	registry := s.formats
	if registry == nil {
		registry = formats.Default()
	}
	return registry.Canonicalize(filename, mimeType)
}

func objectKeyFor(tenantID, knowledgeBaseID, documentID, versionID, filename string) string {
	clean := filenamePattern.ReplaceAllString(path.Base(filename), "_")
	return fmt.Sprintf("tenants/%s/knowledge-bases/%s/documents/%s/versions/%s/source/%s", tenantID, knowledgeBaseID, documentID, versionID, clean)
}

func contentHash(content []byte) string {
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:])
}

func newID(prefix string) (string, error) {
	buffer := make([]byte, 12)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("generate %s id: %w", prefix, err)
	}
	return prefix + "-" + hex.EncodeToString(buffer), nil
}
