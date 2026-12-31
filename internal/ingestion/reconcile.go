package ingestion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/hzc19970630/rag-platform/internal/pipeline"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
)

// ReconcileReport is the operator-facing summary of one consistency pass.
type ReconcileReport struct {
	DocumentsRepaired   int64 `json:"documentsRepaired"`
	VersionsRepaired    int64 `json:"versionsRepaired"`
	StagesRequeued      int   `json:"stagesRequeued"`
	PipelinesCancelled  int   `json:"pipelinesCancelled"`
	InboxesExpired      int64 `json:"inboxesExpired"`
	InboxesAbandoned    int64 `json:"inboxesAbandoned"`
	DeadLettersResolved int64 `json:"deadLettersResolved"`
}

const reconcileMaxAttempts = 5

// Reconcile repairs the differences a crash or Redis loss can leave behind:
// a version reached EVIDENCE_READY without the document status following, a
// stage lost its queue message, an inbox lease outlived its worker, or a dead
// letter was retried successfully. It never invents chunks or vectors; it only
// replays stages that already exist or corrects derived status.
func (s *Service) Reconcile(ctx context.Context, staleAfter time.Duration) (ReconcileReport, error) {
	return s.reconcile(ctx, "", staleAfter)
}

// ReconcileTenant is the operator-facing pass: it applies the same repairs but
// only to rows owned by tenantID. StageRun and TaskInbox carry no tenant column,
// so they are scoped through the pipeline run or projection run they belong to.
func (s *Service) ReconcileTenant(ctx context.Context, tenantID string, staleAfter time.Duration) (ReconcileReport, error) {
	if tenantID == "" {
		return ReconcileReport{}, fmt.Errorf("tenant is required")
	}
	return s.reconcile(ctx, tenantID, staleAfter)
}

func (s *Service) reconcile(ctx context.Context, tenantID string, staleAfter time.Duration) (ReconcileReport, error) {
	if staleAfter <= 0 {
		staleAfter = 5 * time.Minute
	}
	if tenantID != "" {
		ctx = tenantdb.WithTenant(ctx, tenantID)
	}
	report := ReconcileReport{}
	now := time.Now()
	cutoff := now.Add(-staleAfter)
	documents, err := s.repairDocumentStatuses(ctx, s.reconcileBase(ctx, tenantID), tenantID, now)
	if err != nil {
		return report, err
	}
	report.DocumentsRepaired = documents
	versions, err := s.repairVersionStatuses(ctx, s.reconcileBase(ctx, tenantID), tenantID, now)
	if err != nil {
		return report, err
	}
	report.VersionsRepaired = versions

	inboxes, err := s.expireInboxLeases(ctx, s.reconcileBase(ctx, tenantID), tenantID, now)
	if err != nil {
		return report, err
	}
	report.InboxesExpired = inboxes
	abandoned, err := s.abandonLeaseLessInbox(ctx, s.reconcileBase(ctx, tenantID), tenantID, now)
	if err != nil {
		return report, err
	}
	report.InboxesAbandoned = abandoned
	deadLetters, err := s.resolveRecoveredDeadLetters(ctx, s.reconcileBase(ctx, tenantID), tenantID, now)
	if err != nil {
		return report, err
	}
	report.DeadLettersResolved = deadLetters

	requeued, cancelled, err := s.requeueStaleStages(ctx, s.reconcileBase(ctx, tenantID), tenantID, now, cutoff)
	if err != nil {
		return report, err
	}
	report.StagesRequeued = requeued
	report.PipelinesCancelled = cancelled
	return report, nil
}

// reconcileBase returns the session for one sweep step. The all-tenant pass is
// the only unscoped sweep; the per-tenant pass scopes every by-tenant query.
func (s *Service) reconcileBase(ctx context.Context, tenantID string) *gorm.DB {
	if tenantID == "" {
		return tenantdb.Unscoped(s.maintDB().WithContext(ctx), "reconcile-all-tenants")
	}
	return s.db.WithContext(tenantdb.WithTenant(ctx, tenantID))
}

func (s *Service) repairDocumentStatuses(ctx context.Context, base *gorm.DB, tenantID string, now time.Time) (int64, error) {
	tenantFilter := ""
	args := []any{status.EvidenceReady, now}
	if tenantID != "" {
		tenantFilter = "AND documents.tenant_id = ?"
		args = append(args, tenantID)
	}
	args = append(args, status.EvidenceReady, status.EvidenceReady, StatusEvidenceReady, StatusFailed, StatusCancelled)
	result := base.WithContext(ctx).Exec(`
UPDATE documents
SET status = ?, updated_at = ?
WHERE documents.deleted_at IS NULL
  `+tenantFilter+`
  AND documents.status <> ?
  AND documents.latest_version_id IS NOT NULL
  AND EXISTS (
      SELECT 1 FROM evidence_packages p
      WHERE p.document_version_id = documents.latest_version_id AND p.status = ?
        AND p.tenant_id = documents.tenant_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM pipeline_runs pr
      WHERE pr.document_version_id = documents.latest_version_id
        AND pr.tenant_id = documents.tenant_id
        AND pr.status NOT IN (?, ?, ?)
  )`, args...)
	if result.Error != nil {
		return 0, fmt.Errorf("repair document status: %w", result.Error)
	}
	return result.RowsAffected, nil
}

func (s *Service) repairVersionStatuses(ctx context.Context, base *gorm.DB, tenantID string, now time.Time) (int64, error) {
	tenantFilter := ""
	args := []any{status.EvidenceReady, now, status.EvidenceReady, StatusCancelled}
	if tenantID != "" {
		tenantFilter = "AND document_versions.tenant_id = ?"
		args = append(args, tenantID)
	}
	args = append(args, status.EvidenceReady, StatusEvidenceReady, StatusFailed, StatusCancelled)
	result := base.WithContext(ctx).Exec(`
UPDATE document_versions
SET status = ?, error_code = '', error_message = '', updated_at = ?
WHERE document_versions.status NOT IN (?, ?) `+tenantFilter+`
  AND EXISTS (
      SELECT 1 FROM evidence_packages p
      WHERE p.document_version_id = document_versions.id AND p.status = ?
        AND p.tenant_id = document_versions.tenant_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM pipeline_runs pr
      WHERE pr.document_version_id = document_versions.id
        AND pr.tenant_id = document_versions.tenant_id
        AND pr.status NOT IN (?, ?, ?)
  )`, args...)
	if result.Error != nil {
		return 0, fmt.Errorf("repair version status: %w", result.Error)
	}
	return result.RowsAffected, nil
}

// expireInboxLeases reclaims only rows whose lease actually expired. Row age
// (updated_at) is not evidence of a dead worker: a live worker keeps renewing
// lease_until, and a task with an old updated_at may still be heartbeating.
func (s *Service) expireInboxLeases(ctx context.Context, base *gorm.DB, tenantID string, now time.Time) (int64, error) {
	query := base.WithContext(ctx).Model(&models.TaskInbox{}).
		Where("status = ? AND lease_until IS NOT NULL AND lease_until <= ?", inboxProcessing, now)
	if tenantID != "" {
		query = query.Where(`(EXISTS (
    SELECT 1 FROM stage_runs sr
    JOIN pipeline_runs pr ON pr.id = sr.pipeline_run_id
    WHERE sr.idempotency_key = task_inbox.idempotency_key AND pr.tenant_id = ?
) OR EXISTS (
    SELECT 1 FROM projection_stage_runs psr
    JOIN projection_runs prj ON prj.id = psr.projection_run_id
    WHERE psr.idempotency_key = task_inbox.idempotency_key AND prj.tenant_id = ?
))`, tenantID, tenantID)
	}
	result := query.Updates(map[string]any{
		"status": inboxFailed, "lease_owner": "", "lease_until": nil,
		"last_error": "reconcile: processing lease expired", "updated_at": now,
	})
	if result.Error != nil {
		return 0, fmt.Errorf("expire inbox leases: %w", result.Error)
	}
	return result.RowsAffected, nil
}

// inboxLeaseLessGrace keeps the sweep away from an attempt that has just
// released its lease on the way out of a successful finish.
const inboxLeaseLessGrace = 15 * time.Minute

// abandonLeaseLessInbox fails PROCESSING rows that no worker owns. Release
// clears the lease without changing the status, so an attempt that exited
// before writing a terminal outcome leaves such a row behind; lease expiry
// never sees it because lease_until is NULL. The tenant-scoped pass only
// touches rows whose owning run it can attribute; the all-tenant pass also
// reaches legacy rows whose run was purged.
func (s *Service) abandonLeaseLessInbox(ctx context.Context, base *gorm.DB, tenantID string, now time.Time) (int64, error) {
	query := base.WithContext(ctx).Model(&models.TaskInbox{}).
		Where("status = ? AND lease_until IS NULL AND updated_at < ?", inboxProcessing, now.Add(-inboxLeaseLessGrace))
	if tenantID != "" {
		query = query.Where(`(EXISTS (
    SELECT 1 FROM stage_runs sr
    JOIN pipeline_runs pr ON pr.id = sr.pipeline_run_id
    WHERE sr.idempotency_key = task_inbox.idempotency_key AND pr.tenant_id = ?
) OR EXISTS (
    SELECT 1 FROM projection_stage_runs psr
    JOIN projection_runs prj ON prj.id = psr.projection_run_id
    WHERE psr.idempotency_key = task_inbox.idempotency_key AND prj.tenant_id = ?
))`, tenantID, tenantID)
	}
	result := query.Updates(map[string]any{
		"status": inboxFailed, "lease_owner": "", "lease_until": nil,
		"last_error": "reconcile: processing row has no lease owner", "updated_at": now,
	})
	if result.Error != nil {
		return 0, fmt.Errorf("abandon inbox rows without a lease: %w", result.Error)
	}
	return result.RowsAffected, nil
}

func (s *Service) resolveRecoveredDeadLetters(ctx context.Context, base *gorm.DB, tenantID string, now time.Time) (int64, error) {
	tenantFilter := ""
	args := []any{now, now}
	if tenantID != "" {
		tenantFilter = "AND task_dead_letters.tenant_id = ?"
		args = append(args, tenantID)
	}
	statement := fmt.Sprintf(`
UPDATE task_dead_letters
SET status = '%s', resolved_at = ?, updated_at = ?
WHERE task_dead_letters.status IN ('%s', '%s') %s
  AND EXISTS (
      SELECT 1 FROM task_inbox i
      WHERE i.idempotency_key = task_dead_letters.idempotency_key AND i.status = '%s'
  )`, deadLetterResolved, deadLetterPending, deadLetterRetrying, tenantFilter, status.Succeeded)
	result := base.WithContext(ctx).Exec(statement, args...)
	if result.Error != nil {
		return 0, fmt.Errorf("resolve recovered dead letters: %w", result.Error)
	}
	return result.RowsAffected, nil
}

func (s *Service) requeueStaleStages(ctx context.Context, base *gorm.DB, tenantID string, now, cutoff time.Time) (int, int, error) {
	query := base.WithContext(ctx).
		Joins("JOIN pipeline_runs p ON p.id = stage_runs.pipeline_run_id").
		Where("stage_runs.status IN ? AND stage_runs.updated_at < ? AND p.status NOT IN ?", []string{StagePending, StageProcessing}, cutoff, []string{StatusEvidenceReady, StatusFailed, StatusCancelled}).
		Where("NOT EXISTS (SELECT 1 FROM task_inbox ti WHERE ti.idempotency_key = stage_runs.idempotency_key AND ti.status = ? AND ti.lease_until IS NOT NULL AND ti.lease_until > ?)", inboxProcessing, now)
	if tenantID != "" {
		query = query.Where("p.tenant_id = ?", tenantID)
	}
	var stages []models.StageRun
	if err := query.Order("stage_runs.id").Limit(100).Find(&stages).Error; err != nil {
		return 0, 0, fmt.Errorf("list stale stages: %w", err)
	}
	requeued, cancelled := 0, 0
	for _, stage := range stages {
		var pipeline models.PipelineRun
		pipelineQuery := base.WithContext(ctx)
		if tenantID != "" {
			pipelineQuery = tenantdb.MustScoped(pipelineQuery, tenantID)
		}
		if err := pipelineQuery.First(&pipeline, "id = ?", stage.PipelineRunID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			return requeued, cancelled, err
		}
		var version models.DocumentVersion
		if err := tenantdb.MustScoped(base.WithContext(ctx), pipeline.TenantID).First(&version, "id = ?", pipeline.DocumentVersionID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			return requeued, cancelled, fmt.Errorf("load stage version: %w", err)
		}
		var document models.Document
		if err := tenantdb.MustScoped(base.WithContext(ctx), pipeline.TenantID).First(&document, "id = ?", version.DocumentID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			return requeued, cancelled, fmt.Errorf("load stage document: %w", err)
		}
		isShadowReparseCandidate := false
		if document.Status == StatusEvidenceReady && document.LatestVersionID != "" && document.LatestVersionID != version.ID &&
			version.Status != StatusCancelled && version.Status != StatusFailed && version.Status != StatusEvidenceReady {
			var currentLatest models.DocumentVersion
			if err := tenantdb.MustScoped(base.WithContext(ctx), pipeline.TenantID).Select("id, version").First(&currentLatest, "id = ?", document.LatestVersionID).Error; err == nil {
				isShadowReparseCandidate = version.Version > currentLatest.Version
			}
		}
		if document.DeletedAt != nil || version.Status == StatusCancelled || (document.LatestVersionID != version.ID && !isShadowReparseCandidate) {
			if err := tenantdb.InTx(ctx, s.db, pipeline.TenantID, func(tx *gorm.DB) error {
				if err := cancelStages(tx, pipeline.ID, "superseded"); err != nil {
					return err
				}
				return tenantdb.MustScoped(tx, pipeline.TenantID).Model(&models.PipelineRun{}).Where("id = ? AND status NOT IN ?", pipeline.ID, []string{StatusEvidenceReady, StatusFailed, StatusCancelled}).
					Updates(map[string]any{"status": StatusCancelled, "error_code": "superseded", "error_message": "document deleted or version superseded", "updated_at": time.Now()}).Error
			}); err != nil {
				return requeued, cancelled, err
			}
			cancelled++
			continue
		}
		task := taskFromRecords(pipeline, version, stage)
		if stage.Attempts >= reconcileMaxAttempts {
			if err := s.failReconciledStage(ctx, task, "retry_budget_exhausted", "stage retry budget exhausted during reconciliation"); err != nil {
				return requeued, cancelled, err
			}
			continue
		}
		queued, err := s.enqueueReconciledTask(ctx, task)
		if err != nil {
			return requeued, cancelled, err
		}
		if !queued {
			continue
		}
		requeued++
	}
	return requeued, cancelled, nil
}

func (s *Service) enqueueReconciledTask(ctx context.Context, task Task) (bool, error) {
	payload, err := json.Marshal(task)
	if err != nil {
		return false, err
	}
	now := time.Now()
	queued := false
	err = tenantdb.InTx(ctx, s.db, task.TenantID, func(tx *gorm.DB) error {
		requeued, err := pipeline.RequeueEvent(tx, models.OutboxEvent{
			TenantID: task.TenantID, AggregateType: "pipeline_run", AggregateID: task.PipelineRunID,
			EventType: "document." + task.Stage, IdempotencyKey: task.IdempotencyKey, Payload: string(payload),
		})
		if err != nil {
			return err
		}
		queued = requeued
		if !queued {
			return nil
		}
		return tx.Model(&models.StageRun{}).Where("idempotency_key = ? AND status = ?", task.IdempotencyKey, StageProcessing).
			Updates(map[string]any{"status": StagePending, "updated_at": now}).Error
	})
	if err != nil {
		return false, fmt.Errorf("enqueue reconciled task: %w", err)
	}
	return queued, nil
}

func (s *Service) failReconciledStage(ctx context.Context, task Task, code, message string) error {
	return tenantdb.InTx(ctx, s.db, task.TenantID, func(tx *gorm.DB) error {
		now := time.Now()
		if err := failStageRecords(tx, task, code, message, now); err != nil {
			return err
		}
		payload, _ := json.Marshal(task)
		return pipeline.UpsertDeadLetter(tx, models.TaskDeadLetter{
			IdempotencyKey: task.IdempotencyKey, TenantID: task.TenantID, KnowledgeBaseID: task.KnowledgeBaseID,
			DocumentVersionID: task.DocumentVersionID, TaskType: task.TaskType, Stage: task.Stage,
			Attempts: reconcileMaxAttempts, LastError: message, Payload: string(payload), Status: pipeline.DeadLetterPending,
		})
	})
}

func taskFromRecords(pipeline models.PipelineRun, version models.DocumentVersion, stage models.StageRun) Task {
	return Task{
		Envelope: Envelope{
			SchemaVersion: SchemaTask, TenantID: version.TenantID, KnowledgeBaseID: version.KnowledgeBaseID,
			DocumentID: version.DocumentID, DocumentVersionID: version.ID, PipelineRunID: pipeline.ID,
			StageRunID: fmt.Sprint(stage.ID), TraceID: pipeline.TraceID, RequestID: pipeline.RequestID,
			IdempotencyKey: stage.IdempotencyKey, ContentHash: version.ContentHash, CreatedAt: time.Now().UTC(),
		},
		TaskType: TypeTask, Stage: stage.Stage, ObjectKey: version.SourceObjectKey,
		PackageID: stableID("pkg", version.ID),
	}
}
