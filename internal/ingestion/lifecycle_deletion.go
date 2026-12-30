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

// lifecycle_deletion.go owns this slice of the service. Behavior and external contracts are
// unchanged; the split only narrows each file's responsibility.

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

// TombstoneExternal is the connector deletion path. Authorization happened when
// the connector was configured; the worker rechecks tenant and knowledge-base
// binding before calling this, and the document lifecycle itself is identical to
// a user delete so a late ingestion task cannot publish deleted content.
func (s *Service) TombstoneExternal(ctx context.Context, tenantID, documentID, actorID string) error {
	var document models.Document
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Where("id = ?", documentID).First(&document).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return fmt.Errorf("load connector document: %w", err)
	}
	if err := s.ensureNotUnderLegalHold(ctx, document, actorID, "delete", "", "", "", "connector"); err != nil {
		return err
	}
	return s.softDelete(ctx, document, actorID)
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
		return s.invalidateDeletedDocument(ctx, document)
	}
	retentionWindow := s.effectiveRetentionWindow(ctx, document.TenantID, document.KnowledgeBaseID)
	err := tenantdb.InTx(ctx, s.db, document.TenantID, func(tx *gorm.DB) error {
		return s.softDeleteTx(tx, document, actorID, time.Now(), retentionWindow)
	})
	if err != nil {
		return fmt.Errorf("delete document: %w", err)
	}
	return s.invalidateDeletedDocument(ctx, document)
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
	return cancelDocumentPipelines(tx, document.TenantID, document.ID)
}

// Restore undoes a soft delete while the retention window is still open. A
// version that never reached EVIDENCE_READY comes back as STORED and must be
// reparsed; a ready version comes back searchable immediately.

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
	return restored, nil
}

// Purge removes one deleted document and every derived row. Only documents that
// are already soft-deleted can be purged, so a stray id cannot destroy live
// content.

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

// requireSessionPrincipal keeps hard deletes and active-version changes
// attributable to a person. API keys can ingest and read, but those two actions
// change or destroy published content.

// requireSessionPrincipal keeps hard deletes and active-version changes
// attributable to a person. API keys can ingest and read, but those two actions
// change or destroy published content.
func requireSessionPrincipal(principal authz.Principal) error {
	if principal.CredentialType == "api_key" {
		return apperror.ErrForbidden
	}
	return nil
}

func (s *Service) recordDocumentAudit(ctx context.Context, principal authz.Principal, action, documentID string) error {
	if err := s.db.WithContext(ctx).Create(&models.AuditLog{
		TenantID: principal.TenantID, ActorID: principal.SubjectID, Action: action,
		ResourceType: "document", ResourceID: documentID, Allowed: true,
		RequestID: principal.RequestID, IPAddress: principal.IPAddress, UserAgent: principal.UserAgent,
	}).Error; err != nil {
		return fmt.Errorf("record %s audit: %w", action, err)
	}
	return nil
}

// PurgeExpired is the retention job. It returns the number of documents purged
// (or reduced to metadata-only under retention policy), skips any document
// covered by an active legal hold (writing batched denied audit events), and
// uses bounded keyset pagination so a large set of held documents never causes
// O(n^2) NOT IN scans or unbounded maintenance ticks.
func (s *Service) PurgeExpired(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 50
	}
	purged := 0
	if s.legalHold != nil {
		autoPurged, err := s.applyAutoExpirePolicies(ctx, limit)
		if err != nil {
			return autoPurged, err
		}
		purged += autoPurged
		if purged >= limit {
			return purged, nil
		}
	}

	const maxScanRounds = 4
	remaining := limit - purged
	now := time.Now()
	actionCache := map[string]string{}
	seenDocs := map[string]struct{}{}
	var cursorAfter *time.Time
	cursorID := ""

	for round := 0; round < maxScanRounds && remaining > 0; round++ {
		batchLimit := remaining
		query := tenantdb.Unscoped(s.db.WithContext(ctx), "retention: purge expired documents across tenants").
			Where("deleted_at IS NOT NULL AND purge_after IS NOT NULL AND purge_after <= ? AND metadata_only = ?", now, false)
		if cursorAfter != nil {
			query = query.Where("(purge_after > ? OR (purge_after = ? AND id > ?))", *cursorAfter, *cursorAfter, cursorID)
		}
		var documents []models.Document
		if err := query.Order("purge_after ASC, id ASC").Limit(batchLimit).Find(&documents).Error; err != nil {
			return purged, fmt.Errorf("list expired documents: %w", err)
		}
		if len(documents) == 0 {
			break
		}
		last := documents[len(documents)-1]
		if last.PurgeAfter != nil {
			ts := *last.PurgeAfter
			cursorAfter = &ts
		}
		cursorID = last.ID

		heldByDoc, err := s.batchCheckHeldAcrossTenants(ctx, documents)
		if err != nil {
			return purged, err
		}
		blockedByTenant := map[string][]BlockedDeletionRecord{}
		for _, document := range documents {
			if _, dup := seenDocs[document.ID]; dup {
				continue
			}
			seenDocs[document.ID] = struct{}{}
			if match, held := heldByDoc[document.ID]; held {
				blockedByTenant[document.TenantID] = append(blockedByTenant[document.TenantID], BlockedDeletionRecord{
					ActorID:      document.OwnerID,
					Action:       "purge",
					ResourceType: "document",
					ResourceID:   document.ID,
					Match:        match,
					Source:       "retention_worker",
				})
				continue
			}
			action := s.cachedExpiryAction(ctx, document.TenantID, document.KnowledgeBaseID, actionCache)
			if err := s.executeDocumentExpiry(ctx, document, action); err != nil {
				if errors.Is(err, apperror.ErrLegalHoldActive) {
					continue
				}
				s.flushBlockedAudits(ctx, blockedByTenant)
				return purged, err
			}
			purged++
			remaining--
		}
		s.flushBlockedAudits(ctx, blockedByTenant)
		if len(documents) < batchLimit {
			break
		}
	}
	return purged, nil
}

func (s *Service) cachedExpiryAction(ctx context.Context, tenantID, kbID string, cache map[string]string) string {
	if s.legalHold == nil {
		return "delete"
	}
	key := tenantID + "\x00" + kbID
	if cached, ok := cache[key]; ok {
		return cached
	}
	action := "delete"
	if _, resolved, err := s.legalHold.ResolveRetention(ctx, tenantID, kbID); err == nil && resolved != "" {
		action = resolved
	}
	cache[key] = action
	return action
}

func (s *Service) flushBlockedAudits(ctx context.Context, byTenant map[string][]BlockedDeletionRecord) {
	if s.legalHold == nil || len(byTenant) == 0 {
		return
	}
	for tenantID, records := range byTenant {
		if len(records) > 0 {
			s.legalHold.RecordBlockedDeletions(ctx, tenantID, records)
		}
	}
}

func (s *Service) applyAutoExpirePolicies(ctx context.Context, limit int) (int, error) {
	rules, err := s.legalHold.ListAutoExpirePolicies(ctx)
	if err != nil || len(rules) == 0 {
		return 0, err
	}
	const maxScanRounds = 4
	now := time.Now()
	processed := 0
	for _, rule := range rules {
		if processed >= limit || rule.AutoExpireDays <= 0 {
			continue
		}
		cutoff := now.Add(-time.Duration(rule.AutoExpireDays) * 24 * time.Hour)
		seenDocs := map[string]struct{}{}
		var cursorCreated *time.Time
		cursorID := ""

		for round := 0; round < maxScanRounds && processed < limit; round++ {
			batchLimit := limit - processed
			query := tenantdb.MustScoped(s.db.WithContext(ctx), rule.TenantID).
				Where("deleted_at IS NULL AND metadata_only = ? AND created_at <= ?", false, cutoff)
			if rule.KnowledgeBaseID != "" {
				query = query.Where("knowledge_base_id = ?", rule.KnowledgeBaseID)
			} else if len(rule.ExcludedKnowledgeBaseIDs) > 0 {
				query = query.Where("knowledge_base_id NOT IN ?", rule.ExcludedKnowledgeBaseIDs)
			}
			if cursorCreated != nil {
				query = query.Where("(created_at > ? OR (created_at = ? AND id > ?))", *cursorCreated, *cursorCreated, cursorID)
			}
			var candidates []models.Document
			if err := query.Order("created_at ASC, id ASC").Limit(batchLimit).Find(&candidates).Error; err != nil {
				return processed, fmt.Errorf("list auto-expire documents: %w", err)
			}
			if len(candidates) == 0 {
				break
			}
			last := candidates[len(candidates)-1]
			ts := last.CreatedAt
			cursorCreated = &ts
			cursorID = last.ID

			heldMap, err := s.legalHold.BatchHeldDocumentIDs(ctx, rule.TenantID, candidates)
			if err != nil {
				return processed, err
			}
			blocked := make([]BlockedDeletionRecord, 0)
			for _, doc := range candidates {
				if _, dup := seenDocs[doc.ID]; dup {
					continue
				}
				seenDocs[doc.ID] = struct{}{}
				if match, held := heldMap[doc.ID]; held {
					blocked = append(blocked, BlockedDeletionRecord{
						ActorID:      doc.OwnerID,
						Action:       "purge",
						ResourceType: "document",
						ResourceID:   doc.ID,
						Match:        match,
						Source:       "retention_worker",
					})
					continue
				}
				if err := s.executeDocumentExpiry(ctx, doc, rule.ExpiryAction); err != nil {
					if errors.Is(err, apperror.ErrLegalHoldActive) {
						continue
					}
					if len(blocked) > 0 {
						s.legalHold.RecordBlockedDeletions(ctx, rule.TenantID, blocked)
					}
					return processed, err
				}
				processed++
			}
			if len(blocked) > 0 {
				s.legalHold.RecordBlockedDeletions(ctx, rule.TenantID, blocked)
			}
			if len(candidates) < batchLimit {
				break
			}
		}
	}
	return processed, nil
}

func (s *Service) batchCheckHeldAcrossTenants(ctx context.Context, docs []models.Document) (map[string]LegalHoldMatch, error) {
	result := map[string]LegalHoldMatch{}
	if s.legalHold == nil || len(docs) == 0 {
		return result, nil
	}
	byTenant := map[string][]models.Document{}
	for _, doc := range docs {
		byTenant[doc.TenantID] = append(byTenant[doc.TenantID], doc)
	}
	for tenantID, tenantDocs := range byTenant {
		held, err := s.legalHold.BatchHeldDocumentIDs(ctx, tenantID, tenantDocs)
		if err != nil {
			return nil, fmt.Errorf("check legal holds for tenant %s: %w", tenantID, err)
		}
		for docID, match := range held {
			result[docID] = match
		}
	}
	return result, nil
}

func (s *Service) executeDocumentExpiry(ctx context.Context, document models.Document, action string) error {
	if action == "keep_metadata_only" {
		return s.purgeDocumentContentKeepMetadata(ctx, document)
	}
	return s.purgeDocument(ctx, document.TenantID, document.ID)
}

func (s *Service) purgeDocumentContentKeepMetadata(ctx context.Context, document models.Document) error {
	var versions []models.DocumentVersion
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), document.TenantID).Where("document_id = ?", document.ID).Find(&versions).Error; err != nil {
		return fmt.Errorf("load versions for metadata-only purge: %w", err)
	}
	versionIDs := make([]string, 0, len(versions))
	for _, version := range versions {
		versionIDs = append(versionIDs, version.ID)
	}
	if err := s.ensureNotUnderLegalHoldWithVersions(ctx, document, versionIDs, document.OwnerID, "purge", "", "", "", "retention_worker"); err != nil {
		return err
	}
	now := time.Now()
	err := tenantdb.InTx(ctx, s.db, document.TenantID, func(tx *gorm.DB) error {
		if len(versionIDs) > 0 {
			if tx.Migrator().HasTable(&models.ChunkRevision{}) {
				if err := tenantdb.MustScoped(tx, document.TenantID).Where("chunk_id IN (?)",
					tenantdb.MustScoped(tx, document.TenantID).Table("chunks").Select("id").Where("document_version_id IN ?", versionIDs),
				).Delete(&models.ChunkRevision{}).Error; err != nil {
					return err
				}
			}
			if err := tenantdb.MustScoped(tx, document.TenantID).Where("document_version_id IN ?", versionIDs).Delete(&models.Chunk{}).Error; err != nil {
				return err
			}
			if err := tenantdb.MustScoped(tx, document.TenantID).Where("document_version_id IN ?", versionIDs).Delete(&models.EvidencePackage{}).Error; err != nil {
				return err
			}
			if tx.Migrator().HasTable(&models.TableRow{}) {
				if err := tenantdb.MustScoped(tx, document.TenantID).Where("document_version_id IN ?", versionIDs).Delete(&models.TableRow{}).Error; err != nil {
					return err
				}
			}
			if tx.Migrator().HasTable(&models.TableAsset{}) {
				if err := tenantdb.MustScoped(tx, document.TenantID).Where("document_version_id IN ?", versionIDs).Delete(&models.TableAsset{}).Error; err != nil {
					return err
				}
			}
		}
		deletedAt := document.DeletedAt
		if deletedAt == nil {
			deletedAt = &now
		}
		if err := tenantdb.MustScoped(tx, document.TenantID).Model(&models.Document{}).Where("id = ?", document.ID).Updates(map[string]any{
			"status":            StatusCancelled,
			"deleted_at":        deletedAt,
			"purge_after":       nil,
			"metadata_only":     true,
			"purged_content_at": &now,
			"updated_at":        now,
		}).Error; err != nil {
			return err
		}
		if _, err := projectionintent.RecordTx(tx, projectionintent.Input{
			TenantID: document.TenantID, KnowledgeBaseID: document.KnowledgeBaseID, Kind: projectionintent.KindDelete,
			DocumentID: document.ID, DocumentVersionID: document.LatestVersionID,
		}); err != nil {
			return err
		}
		return cancelDocumentPipelines(tx, document.TenantID, document.ID)
	})
	if err != nil {
		return fmt.Errorf("purge document content keep metadata: %w", err)
	}
	// Delete storage objects strictly AFTER the DB transaction commits so a DB
	// rollback never causes irreversible object loss.
	s.deletePurgedObjects(ctx, document.TenantID, document.ID, versions)
	if s.index != nil {
		for _, versionID := range versionIDs {
			if err := s.index.DeleteVersion(ctx, versionID); err != nil {
				slog.Warn("index_delete_failed", "document_id", document.ID, "document_version_id", versionID, "error", err)
			}
		}
	}
	_ = s.invalidateDeletedDocument(ctx, document)
	return nil
}

func (s *Service) purgeDocument(ctx context.Context, tenantID, documentID string) error {
	var versions []models.DocumentVersion
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Where("document_id = ?", documentID).Find(&versions).Error; err != nil {
		return fmt.Errorf("load versions for purge: %w", err)
	}
	versionIDs := make([]string, 0, len(versions))
	for _, version := range versions {
		versionIDs = append(versionIDs, version.ID)
	}
	var doc models.Document
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Where("id = ?", documentID).First(&doc).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperror.ErrNotFound
		}
		return fmt.Errorf("load document for purge: %w", err)
	}
	if holdErr := s.ensureNotUnderLegalHoldWithVersions(ctx, doc, versionIDs, doc.OwnerID, "purge", "", "", "", "retention_worker"); holdErr != nil {
		return holdErr
	}
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		if len(versionIDs) > 0 {
			if tx.Migrator().HasTable(&models.ChunkRevision{}) {
				if err := tenantdb.MustScoped(tx, tenantID).Where("chunk_id IN (?)",
					tenantdb.MustScoped(tx, tenantID).Table("chunks").Select("id").Where("document_version_id IN ?", versionIDs),
				).Delete(&models.ChunkRevision{}).Error; err != nil {
					return err
				}
			}
			if err := tenantdb.MustScoped(tx, tenantID).Where("document_version_id IN ?", versionIDs).Delete(&models.Chunk{}).Error; err != nil {
				return err
			}
			if err := tenantdb.MustScoped(tx, tenantID).Where("document_version_id IN ?", versionIDs).Delete(&models.EvidencePackage{}).Error; err != nil {
				return err
			}
			if tx.Migrator().HasTable(&models.TableRow{}) {
				if err := tenantdb.MustScoped(tx, tenantID).Where("document_version_id IN ?", versionIDs).Delete(&models.TableRow{}).Error; err != nil {
					return err
				}
			}
			if tx.Migrator().HasTable(&models.TableAsset{}) {
				if err := tenantdb.MustScoped(tx, tenantID).Where("document_version_id IN ?", versionIDs).Delete(&models.TableAsset{}).Error; err != nil {
					return err
				}
			}
			if err := tenantdb.MustScoped(tx, tenantID).Where("document_version_id IN ?", versionIDs).Delete(&models.TaskDeadLetter{}).Error; err != nil {
				return err
			}
		}
		var pipelines []models.PipelineRun
		if err := tenantdb.MustScoped(tx, tenantID).Where("document_id = ?", documentID).Find(&pipelines).Error; err != nil {
			return err
		}
		pipelineIDs := make([]string, 0, len(pipelines))
		for _, pipeline := range pipelines {
			pipelineIDs = append(pipelineIDs, pipeline.ID)
		}
		if len(pipelineIDs) > 0 {
			if err := tx.Where("pipeline_run_id IN ?", pipelineIDs).Delete(&models.StageRun{}).Error; err != nil {
				return err
			}
			// Later stages are published with the pipeline run as their
			// aggregate, so both aggregate kinds must be purged.
			if err := tenantdb.MustScoped(tx, tenantID).Where("aggregate_id IN ?", append(append([]string{}, versionIDs...), pipelineIDs...)).Delete(&models.OutboxEvent{}).Error; err != nil {
				return err
			}
			for _, pipelineID := range pipelineIDs {
				if err := tx.Where("idempotency_key LIKE ?", pipelineID+":%").Delete(&models.TaskInbox{}).Error; err != nil {
					return err
				}
			}
		} else if len(versionIDs) > 0 {
			if err := tenantdb.MustScoped(tx, tenantID).Where("aggregate_id IN ?", versionIDs).Delete(&models.OutboxEvent{}).Error; err != nil {
				return err
			}
		}
		if err := tenantdb.MustScoped(tx, tenantID).Where("document_id = ?", documentID).Delete(&models.PipelineRun{}).Error; err != nil {
			return err
		}
		if err := tenantdb.MustScoped(tx, tenantID).Where("document_id = ?", documentID).Delete(&models.DocumentVersion{}).Error; err != nil {
			return err
		}
		if doc.DeletedAt == nil && tx.Migrator().HasTable(&models.KnowledgeProjectionState{}) && tx.Migrator().HasTable(&models.ProjectionChange{}) {
			if _, err := projectionintent.RecordTx(tx, projectionintent.Input{
				TenantID: doc.TenantID, KnowledgeBaseID: doc.KnowledgeBaseID, Kind: projectionintent.KindDelete,
				DocumentID: doc.ID, DocumentVersionID: doc.LatestVersionID,
			}); err != nil {
				return err
			}
		}
		return tenantdb.MustScoped(tx, tenantID).Where("id = ?", documentID).Delete(&models.Document{}).Error
	})
	if err != nil {
		return fmt.Errorf("purge document: %w", err)
	}
	// Delete storage objects strictly AFTER the DB transaction commits so a DB
	// rollback never causes irreversible object loss.
	s.deletePurgedObjects(ctx, tenantID, documentID, versions)
	// PostgreSQL needs no external cleanup, but an external index adapter must
	// remove the version. A failure here is logged rather than resurrecting a
	// document whose database rows are already gone.
	if s.index != nil {
		for _, versionID := range versionIDs {
			if err := s.index.DeleteVersion(ctx, versionID); err != nil {
				slog.Warn("index_delete_failed", "document_id", documentID, "document_version_id", versionID, "error", err)
			}
		}
	}
	if doc.DeletedAt == nil {
		if err := s.invalidateDeletedDocument(ctx, doc); err != nil {
			slog.Warn("purge_projection_invalidate_failed", "document_id", documentID, "error", err)
		}
	}
	return nil
}

func (s *Service) deletePurgedObjects(ctx context.Context, tenantID, documentID string, versions []models.DocumentVersion) {
	if s.objects == nil {
		return
	}
	seen := make(map[string]struct{}, len(versions)*2)
	deleteKey := func(key string) {
		if key == "" {
			return
		}
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		if err := s.objects.Delete(ctx, key); err != nil {
			slog.Warn("purge_object_delete_failed", "document_id", documentID, "key", key, "error", err)
			if s.metrics != nil {
				s.metrics.Inc("ingestion_purge_object_delete_failed_total", nil)
			}
		}
	}
	for _, version := range versions {
		deleteKey(version.SourceObjectKey)
		deleteKey(version.NormalizedKey)
	}
	if s.tablePrefix != "" && len(versions) > 0 {
		prefix := fmt.Sprintf("%s/tenant=%s/kb=%s/doc=%s/", s.tablePrefix, tenantID, versions[0].KnowledgeBaseID, documentID)
		if err := s.objects.DeletePrefix(ctx, prefix); err != nil {
			slog.Warn("purge_table_prefix_delete_failed", "document_id", documentID, "prefix", prefix, "error", err)
			if s.metrics != nil {
				s.metrics.Inc("ingestion_purge_object_delete_failed_total", nil)
			}
		}
	}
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
