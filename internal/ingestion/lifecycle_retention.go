package ingestion

import (
	"context"
	"fmt"
	"time"

	"github.com/hzc19970630/rag-platform/internal/pipeline"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

// lifecycle_retention.go owns history retention: finished ingestion pipeline
// runs and resolved dead letters. Documents, versions, chunks and evidence
// packages are never touched here; their lifecycle belongs to retention of the
// content itself (DOCUMENT_RETENTION_DAYS).

// terminalPipelineStatuses are the statuses a pipeline run never leaves by
// itself. Only these rows are historical; anything in flight is kept.
var terminalPipelineStatuses = []string{StatusEvidenceReady, StatusFailed, StatusCancelled}

const retentionSQLBatchSize = 500

func forEachRetentionBatch[T any](items []T, batchSize int, fn func(batch []T) error) error {
	if batchSize <= 0 {
		batchSize = retentionSQLBatchSize
	}
	for start := 0; start < len(items); start += batchSize {
		end := min(start+batchSize, len(items))
		if err := fn(items[start:end]); err != nil {
			return err
		}
	}
	return nil
}

// PurgeTaskHistory deletes finished pipeline runs and resolved dead letters
// older than before, at most limit rows of each kind per call so a large
// backlog drains in batches instead of one long transaction. Rows linked to
// documents under an active legal hold are preserved and audited, and bounded
// keyset pagination ensures held rows at the head of the index never starve
// unheld history cleanup.
func (s *Service) PurgeTaskHistory(ctx context.Context, before time.Time, limit int) (int64, error) {
	if limit <= 0 {
		limit = 200
	}
	const maxScanRounds = 4

	type expiredPipeline struct {
		ID                string
		TenantID          string
		KnowledgeBaseID   string
		DocumentID        string
		DocumentVersionID string
		UpdatedAt         time.Time
	}
	type expiredDeadLetter struct {
		ID                uint64
		TenantID          string
		KnowledgeBaseID   string
		DocumentVersionID string
		ResolvedAt        *time.Time
	}

	blockedByTenant := map[string][]BlockedDeletionRecord{}
	heldVersionIDs := map[string]struct{}{}

	var pipelines []expiredPipeline
	var pipeCursorTime *time.Time
	pipeCursorID := ""
	for round := 0; round < maxScanRounds && len(pipelines) < limit; round++ {
		batchLimit := limit - len(pipelines)
		// Retention runs for every tenant by design; it is the explicit unscoped
		// sweep rather than a query that merely forgot its tenant. Each query gets
		// its own session so a chained model cannot leak into the next one.
		query := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "retention: purge finished task history across tenants").
			Model(&models.PipelineRun{}).
			Select("id", "tenant_id", "knowledge_base_id", "document_id", "document_version_id", "updated_at").
			Where("pipeline_type = ? AND status IN ? AND updated_at < ?", PipelineTypeEvidence, terminalPipelineStatuses, before)
		if pipeCursorTime != nil {
			query = query.Where("(updated_at > ? OR (updated_at = ? AND id > ?))", *pipeCursorTime, *pipeCursorTime, pipeCursorID)
		}
		var batch []expiredPipeline
		if err := query.Order("updated_at ASC, id ASC").Limit(batchLimit).Find(&batch).Error; err != nil {
			return 0, fmt.Errorf("list expired pipeline runs: %w", err)
		}
		if len(batch) == 0 {
			break
		}
		last := batch[len(batch)-1]
		ts := last.UpdatedAt
		pipeCursorTime = &ts
		pipeCursorID = last.ID

		if s.legalHold == nil {
			pipelines = append(pipelines, batch...)
		} else {
			docsToCheck := make([]models.Document, 0, len(batch))
			pipeDocKeys := make([]string, len(batch))
			seenKey := map[string]struct{}{}
			for i, item := range batch {
				docID := item.DocumentID
				if docID == "" {
					docID = "__pipeline:" + item.ID
				}
				key := item.TenantID + "\x00" + docID
				pipeDocKeys[i] = key
				if _, dup := seenKey[key]; dup {
					continue
				}
				seenKey[key] = struct{}{}
				docsToCheck = append(docsToCheck, models.Document{
					ID:              docID,
					TenantID:        item.TenantID,
					KnowledgeBaseID: item.KnowledgeBaseID,
				})
			}
			heldByKey, err := s.batchCheckHeldKeyedByTenant(ctx, docsToCheck)
			if err != nil {
				return 0, err
			}
			for i, item := range batch {
				if match, held := heldByKey[pipeDocKeys[i]]; held {
					if item.DocumentVersionID != "" {
						heldVersionIDs[item.DocumentVersionID] = struct{}{}
					}
					blockedByTenant[item.TenantID] = append(blockedByTenant[item.TenantID], BlockedDeletionRecord{
						ActorID:      "system",
						Action:       "purge_task_history",
						ResourceType: "pipeline_run",
						ResourceID:   item.ID,
						Match:        match,
						Source:       "retention_worker",
					})
					continue
				}
				pipelines = append(pipelines, item)
			}
		}
		if len(batch) < batchLimit {
			break
		}
	}

	var deadLetterIDs []uint64
	var dlCursorTime *time.Time
	var dlCursorID uint64
	for round := 0; round < maxScanRounds && len(deadLetterIDs) < limit; round++ {
		batchLimit := limit - len(deadLetterIDs)
		query := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "retention: purge finished task history across tenants").
			Model(&models.TaskDeadLetter{}).
			Select("id", "tenant_id", "knowledge_base_id", "document_version_id", "resolved_at").
			Where("status IN ? AND resolved_at IS NOT NULL AND resolved_at < ?", []string{pipeline.DeadLetterResolved, pipeline.DeadLetterDiscarded}, before)
		if dlCursorTime != nil {
			query = query.Where("(resolved_at > ? OR (resolved_at = ? AND id > ?))", *dlCursorTime, *dlCursorTime, dlCursorID)
		}
		var batch []expiredDeadLetter
		if err := query.Order("resolved_at ASC, id ASC").Limit(batchLimit).Find(&batch).Error; err != nil {
			return 0, fmt.Errorf("list expired dead letters: %w", err)
		}
		if len(batch) == 0 {
			break
		}
		last := batch[len(batch)-1]
		if last.ResolvedAt != nil {
			ts := *last.ResolvedAt
			dlCursorTime = &ts
		}
		dlCursorID = last.ID

		if s.legalHold == nil {
			for _, dl := range batch {
				deadLetterIDs = append(deadLetterIDs, dl.ID)
			}
		} else {
			verIDs := make([]string, 0, len(batch))
			seenVer := map[string]struct{}{}
			for _, dl := range batch {
				if dl.DocumentVersionID == "" {
					continue
				}
				if _, dup := seenVer[dl.DocumentVersionID]; dup {
					continue
				}
				seenVer[dl.DocumentVersionID] = struct{}{}
				verIDs = append(verIDs, dl.DocumentVersionID)
			}
			verToDoc := map[string]string{}
			if len(verIDs) > 0 {
				if err := forEachRetentionBatch(verIDs, retentionSQLBatchSize, func(idBatch []string) error {
					var versions []struct {
						ID         string
						TenantID   string
						DocumentID string
					}
					if err := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "retention: resolve dead letter document versions across tenants").
						Model(&models.DocumentVersion{}).
						Select("id", "tenant_id", "document_id").
						Where("id IN ?", idBatch).
						Find(&versions).Error; err != nil {
						return fmt.Errorf("resolve dead letter versions: %w", err)
					}
					for _, v := range versions {
						verToDoc[v.TenantID+"\x00"+v.ID] = v.DocumentID
					}
					return nil
				}); err != nil {
					return 0, err
				}
			}
			docsToCheck := make([]models.Document, 0, len(batch))
			dlDocKeys := make([]string, len(batch))
			seenKey := map[string]struct{}{}
			for i, dl := range batch {
				docID := verToDoc[dl.TenantID+"\x00"+dl.DocumentVersionID]
				if docID == "" {
					docID = fmt.Sprintf("__dead_letter:%d", dl.ID)
				}
				key := dl.TenantID + "\x00" + docID
				dlDocKeys[i] = key
				if _, dup := seenKey[key]; dup {
					continue
				}
				seenKey[key] = struct{}{}
				docsToCheck = append(docsToCheck, models.Document{
					ID:              docID,
					TenantID:        dl.TenantID,
					KnowledgeBaseID: dl.KnowledgeBaseID,
				})
			}
			heldByKey, err := s.batchCheckHeldKeyedByTenant(ctx, docsToCheck)
			if err != nil {
				return 0, err
			}
			for i, dl := range batch {
				if match, held := heldByKey[dlDocKeys[i]]; held {
					blockedByTenant[dl.TenantID] = append(blockedByTenant[dl.TenantID], BlockedDeletionRecord{
						ActorID:      "system",
						Action:       "purge_task_history",
						ResourceType: "task_dead_letter",
						ResourceID:   fmt.Sprint(dl.ID),
						Match:        match,
						Source:       "retention_worker",
					})
					continue
				}
				deadLetterIDs = append(deadLetterIDs, dl.ID)
			}
		}
		if len(batch) < batchLimit {
			break
		}
	}

	s.flushBlockedAudits(ctx, blockedByTenant)

	if len(pipelines) == 0 && len(deadLetterIDs) == 0 {
		return 0, nil
	}
	pipelineIDs := make([]string, 0, len(pipelines))
	versionIDs := make([]string, 0, len(pipelines))
	seenVersions := make(map[string]bool, len(pipelines))
	for _, expired := range pipelines {
		pipelineIDs = append(pipelineIDs, expired.ID)
		if expired.DocumentVersionID == "" || seenVersions[expired.DocumentVersionID] {
			continue
		}
		if _, held := heldVersionIDs[expired.DocumentVersionID]; held {
			continue
		}
		seenVersions[expired.DocumentVersionID] = true
		versionIDs = append(versionIDs, expired.DocumentVersionID)
	}
	err := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "retention: purge finished task history across tenants").Transaction(func(tx *gorm.DB) error {
		if len(pipelineIDs) > 0 {
			if err := forEachRetentionBatch(pipelineIDs, retentionSQLBatchSize, func(idBatch []string) error {
				return tx.Where("pipeline_run_id IN ?", idBatch).Delete(&models.StageRun{}).Error
			}); err != nil {
				return err
			}
			if len(versionIDs) > 0 {
				// Preserve version-level outbox events if any held or active
				// pipeline run still references the same document version.
				deletingPipelineSet := make(map[string]struct{}, len(pipelineIDs))
				for _, pid := range pipelineIDs {
					deletingPipelineSet[pid] = struct{}{}
				}
				keep := make(map[string]struct{})
				if err := forEachRetentionBatch(versionIDs, retentionSQLBatchSize, func(verBatch []string) error {
					var refs []struct {
						ID                string
						DocumentVersionID string
					}
					if err := tenantdb.Unscoped(tx, "retention: check remaining pipeline runs referencing version outbox across tenants").
						Model(&models.PipelineRun{}).
						Select("id", "document_version_id").
						Where("document_version_id IN ?", verBatch).
						Find(&refs).Error; err != nil {
						return err
					}
					for _, ref := range refs {
						if _, deleting := deletingPipelineSet[ref.ID]; !deleting {
							keep[ref.DocumentVersionID] = struct{}{}
						}
					}
					return nil
				}); err != nil {
					return err
				}
				if len(keep) > 0 {
					filtered := versionIDs[:0]
					for _, vid := range versionIDs {
						if _, ok := keep[vid]; !ok {
							filtered = append(filtered, vid)
						}
					}
					versionIDs = filtered
				}
			}
			// Outbox events are published with either the pipeline run or the
			// document version as their aggregate.
			aggregateIDs := append(append([]string{}, pipelineIDs...), versionIDs...)
			if err := forEachRetentionBatch(aggregateIDs, retentionSQLBatchSize, func(aggBatch []string) error {
				return tx.Where("aggregate_id IN ?", aggBatch).Delete(&models.OutboxEvent{}).Error
			}); err != nil {
				return err
			}
			for _, pipelineID := range pipelineIDs {
				if err := tx.Where("idempotency_key LIKE ? ESCAPE '!'", escapeLikeValue(pipelineID)+":%").Delete(&models.TaskInbox{}).Error; err != nil {
					return err
				}
			}
			if err := forEachRetentionBatch(pipelineIDs, retentionSQLBatchSize, func(idBatch []string) error {
				return tx.Where("id IN ?", idBatch).Delete(&models.PipelineRun{}).Error
			}); err != nil {
				return err
			}
		}
		if len(deadLetterIDs) > 0 {
			if err := forEachRetentionBatch(deadLetterIDs, retentionSQLBatchSize, func(idBatch []uint64) error {
				return tx.Where("id IN ?", idBatch).Delete(&models.TaskDeadLetter{}).Error
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("purge task history: %w", err)
	}
	return int64(len(pipelines) + len(deadLetterIDs)), nil
}

func (s *Service) batchCheckHeldKeyedByTenant(ctx context.Context, docs []models.Document) (map[string]LegalHoldMatch, error) {
	result := map[string]LegalHoldMatch{}
	if s.legalHold == nil || len(docs) == 0 {
		return result, nil
	}
	byTenant := map[string][]models.Document{}
	for _, doc := range docs {
		if doc.TenantID == "" {
			continue
		}
		byTenant[doc.TenantID] = append(byTenant[doc.TenantID], doc)
	}
	for tenantID, tenantDocs := range byTenant {
		held, err := s.legalHold.BatchHeldDocumentIDs(ctx, tenantID, tenantDocs)
		if err != nil {
			return nil, fmt.Errorf("check legal holds for tenant %s: %w", tenantID, err)
		}
		for docID, match := range held {
			result[tenantID+"\x00"+docID] = match
		}
	}
	return result, nil
}
