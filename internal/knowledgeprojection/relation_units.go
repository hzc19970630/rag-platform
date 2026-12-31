package knowledgeprojection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/evidence"
	"github.com/hzc19970630/rag-platform/internal/knowledgeprojection/relation"
	"github.com/hzc19970630/rag-platform/internal/pipeline"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/inboxlease"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/relationstore"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s *Service) processRelationUnit(ctx context.Context, task Task) error {
	if s.relation == nil {
		return apperror.Terminalf("relation_extractor_missing", "relation projection is not configured")
	}
	claimed, err := s.runtime().Claim(ctx, task.UnitID, "projection.relation.unit", 0)
	if errors.Is(err, inboxlease.ErrStaleDelivery) {
		slog.Info("stale_delivery_acked", "idempotency_key", task.UnitID)
		return nil
	}
	if err != nil || !claimed {
		return err
	}
	processCtx, releaseLease, retainLease, leaseLost := s.runtime().Heartbeat(ctx, task.UnitID)
	retainOnReturn := false
	defer func() {
		if retainOnReturn {
			retainLease()
			return
		}
		releaseLease()
	}()
	run, err := s.loadRun(ctx, task.TenantID, task.ProjectionRunID)
	if err != nil {
		return s.finishInbox(ctx, task.UnitID, inboxFailed, err)
	}
	if run.ProjectionType != ProjectionTypeRelation {
		return s.finishInbox(ctx, task.UnitID, inboxFailed, apperror.Terminalf("projection_type_mismatch", "projection type mismatch"))
	}
	if run.Status == RelationReady || run.Status == ProjectionCancelled || run.Status == ProjectionSuperseded {
		return s.finishInbox(ctx, task.UnitID, inboxSucceeded, nil)
	}
	var unit models.ProjectionUnit
	if err := tenantdb.InTx(ctx, s.db, run.TenantID, func(tx *gorm.DB) error {
		if err := tenantdb.SetContext(tx, run.TenantID); err != nil {
			return err
		}
		return tx.First(&unit, "id = ?", task.UnitID).Error
	}); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return s.finishInbox(ctx, task.UnitID, inboxSucceeded, nil)
		}
		return s.finishInbox(ctx, task.UnitID, inboxFailed, err)
	}
	if unit.ProjectionRunID != run.ID {
		return s.finishInbox(ctx, task.UnitID, inboxFailed, apperror.Terminalf("unit_run_mismatch", "projection unit does not belong to run"))
	}
	if unit.Status == StageSucceeded {
		return s.finishInbox(ctx, task.UnitID, inboxSucceeded, nil)
	}
	if err := validateRelationUnitTransition(run.Status); err != nil {
		return s.finishInbox(ctx, task.UnitID, inboxFailed, err)
	}
	stage := projectionUnitStage{task: task, run: run}
	if err := s.runtime().StartFenced(ctx, task.UnitID, stage); err != nil {
		if errors.Is(err, pipeline.ErrLeaseLost) {
			return fmt.Errorf("inbox lease lost for %s: %w", task.UnitID, context.Canceled)
		}
		return err
	}
	unitCtx := processCtx
	if s.unitTimeout > 0 {
		var cancel context.CancelFunc
		unitCtx, cancel = context.WithTimeout(processCtx, s.unitTimeout)
		defer cancel()
	}
	payload, processErr := s.extractUnitPayload(unitCtx, run, unit)
	if leaseLost() || errors.Is(processErr, pipeline.ErrLeaseLost) {
		return fmt.Errorf("inbox lease lost for %s: %w", task.UnitID, context.Canceled)
	}
	if errors.Is(processErr, errRelationEvidenceChanged) {
		if err := s.cancelUnitForSourceChange(ctx, task, run); err != nil {
			if errors.Is(err, pipeline.ErrLeaseLost) {
				return fmt.Errorf("inbox lease lost for %s: %w", task.UnitID, context.Canceled)
			}
			return err
		}
		return nil
	}
	if processErr != nil {
		terminal := apperror.IsTerminal(processErr)
		code, message := splitError(processErr)
		stage.terminal = terminal
		if err := s.runtime().FailAndFinish(ctx, task.UnitID, stage, code, message, processErr, !terminal); err != nil {
			if errors.Is(err, pipeline.ErrLeaseLost) {
				return fmt.Errorf("inbox lease lost for %s: %w", task.UnitID, context.Canceled)
			}
			return err
		}
		if terminal {
			return nil
		}
		retainOnReturn = true
		return processErr
	}
	stage.payload = &payload
	if err := s.runtime().Complete(ctx, task.UnitID, stage); err != nil {
		if errors.Is(err, pipeline.ErrLeaseLost) {
			return fmt.Errorf("inbox lease lost for %s: %w", task.UnitID, context.Canceled)
		}
		return err
	}
	return nil
}

func (s *Service) extractUnitPayload(ctx context.Context, run *models.ProjectionRun, unit models.ProjectionUnit) (string, error) {
	pkg, found, err := s.evidence.CurrentPackage(ctx, run.TenantID, run.KnowledgeBaseID, unit.PackageID)
	if err != nil {
		return "", err
	}
	if !found {
		return "", errRelationEvidenceChanged
	}
	var chunkIDs []string
	if err := json.Unmarshal([]byte(unit.ChunkIDs), &chunkIDs); err != nil {
		return "", apperror.Terminalf("unit_chunks_invalid", "unit %s chunk list is unreadable", unit.ID)
	}
	byID := make(map[string]evidence.Chunk, len(pkg.Chunks))
	for _, chunk := range pkg.Chunks {
		byID[chunk.ID] = chunk
	}
	chunks := make([]evidence.Chunk, 0, len(chunkIDs))
	for _, id := range chunkIDs {
		chunk, ok := byID[id]
		if !ok {
			return "", apperror.Terminalf("evidence_chunk_missing", "unit %s chunk %s is no longer in the package", unit.ID, id)
		}
		chunks = append(chunks, chunk)
	}
	if len(chunks) == 0 {
		return "", apperror.Terminalf("empty_relation_unit", "unit %s has no chunks", unit.ID)
	}
	unitKey := relationUnitCacheKey(run.KnowledgeBaseID, unit)
	extracted, stats, err := s.relation.ExtractUnit(ctx, pkg, unitKey, chunks)
	if err != nil {
		return "", err
	}
	s.recordGeneration(ProjectionTypeRelation, stats.Generated, stats.Reused)
	encoded, err := json.Marshal(extracted)
	if err != nil {
		return "", fmt.Errorf("encode relation unit: %w", err)
	}
	return string(encoded), nil
}

// relationUnitCacheKey derives a deterministic cross-run cache key from
// (knowledgeBaseID, packageID, batchIndex) rather than unit.ID (which includes
// the per-run ID) so unchanged batches hit the extraction cache across rebuilds.
func relationUnitCacheKey(knowledgeBaseID string, unit models.ProjectionUnit) string {
	return fmt.Sprintf("%s:%s:%d", knowledgeBaseID, unit.PackageID, unit.BatchIndex)
}

// AbandonRelationUnit is the queue's terminal hook: the unit exhausted its retry
// budget, so the run can no longer make progress without an operator retry. The
// unit stays FAILED and the inbox is released so Retry can claim it again.
func (s *Service) AbandonRelationUnit(ctx context.Context, tenantID, runID, unitID string, cause error) error {
	if tenantID == "" || runID == "" || unitID == "" {
		return nil
	}
	var run models.ProjectionRun
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).First(&run, "id = ?", runID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	if run.ProjectionType != ProjectionTypeRelation || run.Status == ProjectionCancelled || run.Status == ProjectionSuperseded || run.Status == RelationReady {
		return nil
	}
	code, message := splitError(cause)
	now := time.Now()
	return tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		if err := tenantdb.SetContext(tx, tenantID); err != nil {
			return err
		}
		// Enforce global projection lock order:
		// task_inbox -> projection_runs -> projection_units -> projection_stage_runs
		// so AbandonRelationUnit cannot AB-BA deadlock with Runtime.Complete or FailAndFinish.
		inboxQuery := tx.Model(&models.TaskInbox{}).
			Select("idempotency_key").
			Where("idempotency_key = ? AND (tenant_id = ? OR tenant_id IS NULL)", unitID, tenantID)
		if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
			inboxQuery = inboxQuery.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		var inboxRows []models.TaskInbox
		if err := inboxQuery.Limit(1).Find(&inboxRows).Error; err != nil {
			return err
		}
		lockedRun, err := lockProjectionRun(tx, tenantID, runID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if lockedRun.ProjectionType != ProjectionTypeRelation || lockedRun.Status == ProjectionCancelled || lockedRun.Status == ProjectionSuperseded || lockedRun.Status == RelationReady {
			return nil
		}
		unitQuery := tx.Where("id = ? AND projection_run_id = ?", unitID, runID)
		if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
			unitQuery = unitQuery.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		var unit models.ProjectionUnit
		if err := unitQuery.First(&unit).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if unit.Status == StageSucceeded {
			return nil
		}
		if err := tx.Model(&models.ProjectionUnit{}).Where("id = ?", unit.ID).Updates(map[string]any{
			"status": StageFailed, "error_code": code, "error_message": message, "updated_at": now,
		}).Error; err != nil {
			return err
		}
		if _, _, _, err := refreshRelationUnitCounts(tx, lockedRun); err != nil {
			return err
		}
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.ProjectionRun{}).
			Where("id = ? AND status NOT IN ?", runID, []string{ProjectionCancelled, ProjectionSuperseded, RelationReady}).
			Updates(map[string]any{
				"status": RelationFailed, "error_code": code, "error_message": message, "updated_at": now,
			}).Error; err != nil {
			return err
		}
		if err := markStageRun(tx, tenantID, runID+":"+StageExtract, StageFailed, code, message, now); err != nil {
			return err
		}
		return pipeline.FailProcessingInbox(ctx, tx, unitID, message)
	})
}

// cancelUnitForSourceChange closes a run whose evidence moved after COLLECT.
// The unit row is marked failed with the stable source_changed code so a
// cancelled run does not keep a PROCESSING unit.
func (s *Service) cancelUnitForSourceChange(ctx context.Context, task Task, run *models.ProjectionRun) error {
	if err := s.runtime().CheckLease(ctx, task.UnitID); err != nil {
		return err
	}
	packages, err := s.loadCurrentPackageMeta(ctx, run.TenantID, run.KnowledgeBaseID)
	if err != nil {
		return s.finishInbox(ctx, task.UnitID, inboxFailed, err)
	}
	knowledgeBase, err := s.loadKnowledgeBase(ctx, run.TenantID, run.KnowledgeBaseID)
	if err != nil {
		return s.finishInbox(ctx, task.UnitID, inboxFailed, err)
	}
	sourceHash := s.relationMetaSourceHash(packages, knowledgeBase.ACLVersion)
	if err := s.runtime().CheckLease(ctx, task.UnitID); err != nil {
		return err
	}
	if err := s.cancelForSourceChange(ctx, run, knowledgeBase, len(packages) > 0, sourceHash, task.UnitID); err != nil {
		return err
	}
	now := time.Now()
	if err := tenantdb.InTx(ctx, s.db, run.TenantID, func(tx *gorm.DB) error {
		if err := s.runtime().VerifyLeaseTx(tx, ctx, task.UnitID); err != nil {
			return err
		}
		if err := tenantdb.SetContext(tx, run.TenantID); err != nil {
			return err
		}
		return tx.Model(&models.ProjectionUnit{}).Where("id = ?", task.UnitID).Updates(map[string]any{
			"status": StageFailed, "error_code": "source_changed", "error_message": "evidence changed during relation projection", "updated_at": now,
		}).Error
	}); err != nil {
		return err
	}
	return s.finishInbox(ctx, task.UnitID, inboxSucceeded, nil)
}

func (s *Service) finalizeRelation(ctx context.Context, run *models.ProjectionRun) error {
	return s.finalizeRelationFenced(ctx, run, run.ID+":"+StageFinalize)
}

func (s *Service) finalizeRelationFenced(ctx context.Context, run *models.ProjectionRun, leaseKey string) error {
	if err := s.runtime().CheckLease(ctx, leaseKey); err != nil {
		return err
	}
	if superseded, err := s.supersedeStaleRunFenced(ctx, run, leaseKey); err != nil {
		return err
	} else if superseded {
		return nil
	}
	packages, err := s.loadCurrentPackages(ctx, run.TenantID, run.KnowledgeBaseID)
	if err != nil {
		return err
	}
	knowledgeBase, err := s.loadKnowledgeBase(ctx, run.TenantID, run.KnowledgeBaseID)
	if err != nil {
		return apperror.Terminal("knowledge_base_missing", err)
	}
	sourceHash := s.relationSourceHash(packages, knowledgeBase.ACLVersion)
	if run.SourceHash != "" && run.SourceHash != sourceHash {
		if err := s.runtime().CheckLease(ctx, leaseKey); err != nil {
			return err
		}
		return s.cancelForSourceChange(ctx, run, knowledgeBase, len(packages) > 0, sourceHash, leaseKey)
	}
	projection, err := s.mergeUnits(ctx, run)
	if err != nil {
		return err
	}
	if len(projection.Relations) == 0 {
		return apperror.Terminalf("empty_relation_projection", "extraction produced no sourced relation")
	}
	if err := s.runtime().CheckLease(ctx, leaseKey); err != nil {
		return err
	}
	tenantCtx := tenantdb.WithTenant(ctx, run.TenantID)
	if err := s.persistSnapshot(tenantCtx, run, knowledgeBase, packages, projection, time.Now()); err != nil {
		return err
	}
	snapshot, err := s.loadRunSnapshot(tenantCtx, run.ID)
	if err != nil {
		return apperror.Terminal("snapshot_missing", err)
	}
	if err := s.validateSnapshotSources(tenantCtx, snapshot.ID); err != nil {
		return err
	}
	if err := s.runtime().CheckLease(ctx, leaseKey); err != nil {
		return err
	}
	now := time.Now()
	if s.store != nil {
		if err := s.store.Update(tenantCtx, snapshot.ID, relationstore.SnapshotUpdate{
			Status: models.GraphSnapshotPending, SourceHash: &sourceHash, ACLVersion: &knowledgeBase.ACLVersion, At: now,
		}); err != nil {
			return err
		}
	}
	return tenantdb.InTx(ctx, s.db, run.TenantID, func(tx *gorm.DB) error {
		if err := s.runtime().VerifyLeaseTx(tx, ctx, leaseKey); err != nil {
			return err
		}
		return tenantdb.MustScoped(tx, run.TenantID).Model(&models.ProjectionRun{}).Where("id = ?", run.ID).Updates(map[string]any{
			"status": RelationReady, "source_hash": sourceHash, "acl_version": knowledgeBase.ACLVersion,
			"completed_at": &now, "error_code": "", "error_message": "", "updated_at": now,
		}).Error
	})
}

// mergeUnits rebuilds the extraction package from the durable unit payloads.
// No model call happens here; MergeExtraction normalizes exactly as the old
// whole-knowledge-base path did.
func (s *Service) mergeUnits(ctx context.Context, run *models.ProjectionRun) (RelationProjectionPackage, error) {
	var units []models.ProjectionUnit
	if err := tenantdb.InTx(ctx, s.db, run.TenantID, func(tx *gorm.DB) error {
		if err := tenantdb.SetContext(tx, run.TenantID); err != nil {
			return err
		}
		return tx.Where("projection_run_id = ?", run.ID).
			Order("package_id, batch_index").Find(&units).Error
	}); err != nil {
		return RelationProjectionPackage{}, err
	}
	if len(units) == 0 {
		return RelationProjectionPackage{}, apperror.Terminalf("no_units", "relation projection run has no extraction units")
	}
	result := RelationProjectionPackage{
		SchemaVersion: SchemaRelationProjection, TenantID: run.TenantID,
		KnowledgeBaseID: run.KnowledgeBaseID, ACLVersion: run.ACLVersion,
	}
	merged := 0
	for _, unit := range units {
		if unit.Status != StageSucceeded {
			continue
		}
		if unit.Payload == nil || strings.TrimSpace(*unit.Payload) == "" {
			return RelationProjectionPackage{}, apperror.Terminalf("unit_payload_missing", "unit %s has no extraction payload", unit.ID)
		}
		var extracted RelationProjectionPackage
		if err := json.Unmarshal([]byte(*unit.Payload), &extracted); err != nil {
			return RelationProjectionPackage{}, apperror.Terminalf("unit_payload_invalid", "unit %s payload is unreadable", unit.ID)
		}
		result.Entities = append(result.Entities, extracted.Entities...)
		result.Relations = append(result.Relations, extracted.Relations...)
		merged++
	}
	if merged != len(units) {
		return RelationProjectionPackage{}, apperror.Terminalf("units_incomplete", "%d of %d extraction units succeeded", merged, len(units))
	}
	return relation.MergeExtraction(result), nil
}

// cancelForSourceChange supersedes the run when the evidence it collected no
// longer matches. Current packages, when present, get a replacement run.
func (s *Service) cancelForSourceChange(ctx context.Context, run *models.ProjectionRun, knowledgeBase models.KnowledgeBase, hasPackages bool, sourceHash, leaseKey string) error {
	_ = sourceHash
	now := time.Now()
	tenantCtx := tenantdb.WithTenant(ctx, knowledgeBase.TenantID)
	if s.store != nil {
		if snapshot, err := s.store.SnapshotByRun(tenantCtx, run.ID); err == nil {
			if err := s.store.Update(tenantCtx, snapshot.ID, relationstore.SnapshotUpdate{Status: models.GraphSnapshotSuperseded, At: now}); err != nil {
				return err
			}
		} else if !errors.Is(err, relationstore.ErrNotFound) {
			return err
		}
	}
	return tenantdb.InTx(ctx, s.db, knowledgeBase.TenantID, func(tx *gorm.DB) error {
		if err := s.runtime().VerifyLeaseTx(tx, ctx, leaseKey); err != nil {
			return err
		}
		status, code := ProjectionSuperseded, "epoch_superseded"
		message := "evidence changed during relation projection; catch-up will rebuild"
		if !hasPackages {
			// The evidence disappeared mid-run and no replacement can be
			// scheduled. Cancel instead of indexing an empty slice.
			status, code = ProjectionCancelled, "source_removed"
			message = "evidence was removed during relation projection; rebuild is required"
		}
		return tx.Model(&models.ProjectionRun{}).Where("id = ?", run.ID).Updates(map[string]any{
			"status": status, "error_code": code,
			"error_message": message,
			"completed_at":  &now, "updated_at": now,
		}).Error
	})
}
