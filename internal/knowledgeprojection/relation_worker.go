package knowledgeprojection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/evidence"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/pipeline"
	"github.com/hzc19970630/rag-platform/internal/platform/evidencestore"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/inboxlease"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"gorm.io/gorm"
)

// errRelationEvidenceChanged marks a unit whose package is no longer the
// current evidence. The run is cancelled and replaced instead of reporting a
// unit failure.
var errRelationEvidenceChanged = errors.New("relation evidence changed")

// ValidateRelationStageTransition is the relation state machine: COLLECT then
// EXTRACT then FINALIZE. A retry may restart the failed stage only.
func ValidateRelationStageTransition(runStatus, stage string) error {
	switch stage {
	case StageCollect:
		if runStatus == RelationPending || runStatus == RelationRetrying || runStatus == RelationFailed {
			return nil
		}
	case StageExtract:
		if runStatus == RelationPending || runStatus == RelationExtracting || runStatus == RelationRetrying || runStatus == RelationFailed {
			return nil
		}
	case StageFinalize:
		if runStatus == RelationExtracting || runStatus == RelationRetrying {
			return nil
		}
	}
	return fmt.Errorf("invalid relation projection transition %s -> %s", runStatus, stage)
}

// validateRelationUnitTransition allows a unit to run while the run is pending,
// extracting, or waiting for a retry. A failed run accepts unit retries; a
// cancelled or ready run is acknowledged before this check.
func validateRelationUnitTransition(runStatus string) error {
	switch runStatus {
	case RelationPending, RelationExtracting, RelationRetrying, RelationFailed:
		return nil
	}
	return fmt.Errorf("invalid relation unit transition %s -> %s", runStatus, StageExtract)
}

func (s *Service) processRelation(ctx context.Context, task Task) error {
	if task.SchemaVersion != SchemaRelationTask || task.ProjectionRunID == "" || task.Stage == "" || task.ProjectionType != ProjectionTypeRelation {
		return apperror.Terminalf("invalid_relation_projection_task_envelope", "invalid relation projection task envelope")
	}
	if task.UnitID != "" {
		if task.Stage != StageExtract {
			return apperror.Terminalf("invalid_relation_unit_task", "only EXTRACT tasks may carry a unit id")
		}
		return s.processRelationUnit(ctx, task)
	}
	if s.relation == nil {
		return apperror.Terminalf("relation_extractor_missing", "relation projection is not configured")
	}
	claimed, err := s.claimInbox(ctx, task)
	if errors.Is(err, inboxlease.ErrStaleDelivery) {
		slog.Info("stale_delivery_acked", "idempotency_key", task.IdempotencyKey)
		return nil
	}
	if err != nil || !claimed {
		return err
	}
	processCtx, releaseLease, retainLease, leaseLost := s.runtime().Heartbeat(ctx, task.IdempotencyKey)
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
		return s.finishInbox(ctx, task.IdempotencyKey, inboxFailed, err)
	}
	if run.ProjectionType != ProjectionTypeRelation {
		return s.finishInbox(ctx, task.IdempotencyKey, inboxFailed, apperror.Terminalf("projection_type_mismatch", "projection type mismatch"))
	}
	if run.Status == RelationReady || run.Status == ProjectionCancelled || run.Status == ProjectionSuperseded {
		return s.finishInbox(ctx, task.IdempotencyKey, inboxSucceeded, nil)
	}
	if err := ValidateRelationStageTransition(run.Status, task.Stage); err != nil {
		return s.finishInbox(ctx, task.IdempotencyKey, inboxFailed, err)
	}
	if err := s.runtime().StartFenced(ctx, task.IdempotencyKey, projectionStage{task: task, run: run}); err != nil {
		if errors.Is(err, pipeline.ErrLeaseLost) {
			return fmt.Errorf("inbox lease lost for %s: %w", task.IdempotencyKey, context.Canceled)
		}
		return err
	}
	if s.timeout > 0 {
		var cancel context.CancelFunc
		processCtx, cancel = context.WithTimeout(processCtx, s.timeout)
		defer cancel()
	}
	var processErr error
	var packages []ingestion.EvidencePackage
	switch task.Stage {
	case StageCollect:
		packages, processErr = s.collectRelation(processCtx, run, task.IdempotencyKey)
	case StageExtract:
		// A task enqueued before units existed only fans out the current packages
		// into units; the stage row stays open until the last unit completes.
		packages, processErr = s.loadCurrentPackages(processCtx, run.TenantID, run.KnowledgeBaseID)
		if processErr == nil && len(packages) == 0 {
			processErr = apperror.Terminalf("no_evidence", "no current EvidencePackage is available for projection")
		}
	case StageFinalize:
		processErr = s.finalizeRelationFenced(processCtx, run, task.IdempotencyKey)
	}
	if leaseLost() || errors.Is(processErr, pipeline.ErrLeaseLost) {
		return fmt.Errorf("inbox lease lost for %s: %w", task.IdempotencyKey, context.Canceled)
	}
	if processErr != nil {
		terminal := apperror.IsTerminal(processErr)
		code, message := splitError(processErr)
		if err := s.runtime().FailAndFinish(ctx, task.IdempotencyKey, projectionStage{task: task, run: run}, code, message, processErr, !terminal); err != nil {
			if errors.Is(err, pipeline.ErrLeaseLost) {
				return fmt.Errorf("inbox lease lost for %s: %w", task.IdempotencyKey, context.Canceled)
			}
			return err
		}
		if terminal {
			return nil
		}
		retainOnReturn = true
		return processErr
	}
	if err := s.runtime().Complete(ctx, task.IdempotencyKey, projectionStage{task: task, run: run, packages: packages, unitChunks: s.unitChunks}); err != nil {
		if errors.Is(err, pipeline.ErrLeaseLost) {
			return fmt.Errorf("inbox lease lost for %s: %w", task.IdempotencyKey, context.Canceled)
		}
		return err
	}
	return nil
}

func (s *Service) collectRelation(ctx context.Context, run *models.ProjectionRun, leaseKey string) ([]ingestion.EvidencePackage, error) {
	knowledgeBase, err := s.loadKnowledgeBase(ctx, run.TenantID, run.KnowledgeBaseID)
	if err != nil {
		return nil, apperror.Terminal("knowledge_base_missing", err)
	}
	strategy, err := retrieval.ParseIndexingStrategy(knowledgeBase.IndexingStrategy)
	if err != nil {
		return nil, apperror.Terminal("invalid_indexing_strategy", err)
	}
	if !strategy.GraphEnabled {
		return nil, apperror.Terminalf("graph_disabled", "relation projection is not enabled for this knowledge base")
	}
	packages, err := s.loadCurrentPackages(ctx, run.TenantID, run.KnowledgeBaseID)
	if err != nil {
		return nil, err
	}
	if len(packages) == 0 {
		return nil, apperror.Terminalf("no_evidence", "no current EvidencePackage is available for projection")
	}
	sourceHash := s.relationSourceHash(packages, knowledgeBase.ACLVersion)
	err = tenantdb.InTx(ctx, s.db, run.TenantID, func(tx *gorm.DB) error {
		if err := s.runtime().VerifyLeaseTx(tx, ctx, leaseKey); err != nil {
			return err
		}
		return tenantdb.MustScoped(tx, run.TenantID).Model(&models.ProjectionRun{}).Where("id = ?", run.ID).Updates(map[string]any{
			"source_hash": sourceHash, "acl_version": knowledgeBase.ACLVersion,
			"model": s.relation.Model(), "prompt_version": s.relation.PromptVersion(),
			"error_code": "", "error_message": "", "updated_at": time.Now(),
		}).Error
	})
	if err != nil {
		return nil, err
	}
	run.SourceHash = sourceHash
	return packages, nil
}

func (s *Service) relationSourceHash(packages []ingestion.EvidencePackage, aclVersion int64) string {
	hash, _ := packagesSourceHash(packages, aclVersion, s.relation.PromptVersion(), s.relation.Model())
	return hash
}

func (s *Service) relationMetaSourceHash(metas []evidencestore.PackageMeta, aclVersion int64) string {
	hash, _ := packageMetaSourceHash(metas, aclVersion, s.relation.PromptVersion(), s.relation.Model())
	return hash
}

// unitEvent is the durable queue event for one extraction unit. The unit id is
// both the inbox key and the outbox idempotency key, so a retry rewrites one
// event instead of creating duplicates.
func unitEvent(run *models.ProjectionRun, unit models.ProjectionUnit, attempt int) (models.OutboxEvent, error) {
	task := Task{
		SchemaVersion: SchemaRelationTask, TenantID: run.TenantID, KnowledgeBaseID: run.KnowledgeBaseID,
		EvidencePackageID: unit.PackageID, ProjectionRunID: run.ID,
		ProjectionType: ProjectionTypeRelation, Stage: StageExtract,
		UnitID: unit.ID, IdempotencyKey: unit.ID, Attempt: attempt,
	}
	payload, err := json.Marshal(task)
	if err != nil {
		return models.OutboxEvent{}, err
	}
	return models.OutboxEvent{
		TenantID: run.TenantID, AggregateType: "projection_run", AggregateID: run.ID,
		EventType: "projection.relation", IdempotencyKey: unit.ID, Payload: string(payload),
	}, nil
}

// relationUnitChunks mirrors the extractor's evidence filter: child chunks with
// text, ordered deterministically so unit boundaries are stable. Identical text
// inside one package is collapsed: a PDF that repeats the same pages 43 times
// must not pay for 43 identical extraction units. The first occurrence keeps
// the source chunk id; later copies are dropped.
func relationUnitChunks(pkg ingestion.EvidencePackage) ([]evidence.Chunk, int) {
	chunks := make([]evidence.Chunk, 0, len(pkg.Chunks))
	for _, chunk := range pkg.Chunks {
		if chunk.ParentID == "" || strings.TrimSpace(chunk.Content) == "" {
			continue
		}
		chunks = append(chunks, chunk)
	}
	sort.SliceStable(chunks, func(i, j int) bool {
		if chunks[i].Ordinal != chunks[j].Ordinal {
			return chunks[i].Ordinal < chunks[j].Ordinal
		}
		return chunks[i].ID < chunks[j].ID
	})
	seen := make(map[string]bool, len(chunks))
	kept := chunks[:0]
	dropped := 0
	for _, chunk := range chunks {
		if chunk.ContentHash != "" {
			if seen[chunk.ContentHash] {
				dropped++
				continue
			}
			seen[chunk.ContentHash] = true
		}
		kept = append(kept, chunk)
	}
	return kept, dropped
}

func buildRelationUnits(run *models.ProjectionRun, packages []ingestion.EvidencePackage, batchSize int, now time.Time) ([]models.ProjectionUnit, error) {
	if batchSize <= 0 {
		batchSize = 32
	}
	sorted := append([]ingestion.EvidencePackage(nil), packages...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].DocumentID < sorted[j].DocumentID })
	units := make([]models.ProjectionUnit, 0)
	for _, pkg := range sorted {
		chunks, dropped := relationUnitChunks(pkg)
		if dropped > 0 {
			slog.Info("relation_unit_deduped", "package_id", pkg.ID, "dropped", dropped, "kept", len(chunks))
		}
		for start := 0; start < len(chunks); start += batchSize {
			end := start + batchSize
			if end > len(chunks) {
				end = len(chunks)
			}
			ids := make([]string, 0, end-start)
			for _, chunk := range chunks[start:end] {
				ids = append(ids, chunk.ID)
			}
			encoded, err := json.Marshal(ids)
			if err != nil {
				return nil, fmt.Errorf("encode relation unit chunks: %w", err)
			}
			units = append(units, models.ProjectionUnit{
				ID:              fmt.Sprintf("%s:%s:%s:%d", run.ID, StageExtract, pkg.ID, start/batchSize),
				ProjectionRunID: run.ID, PackageID: pkg.ID, BatchIndex: start / batchSize,
				ChunkIDs: string(encoded), Status: StagePending, CreatedAt: now, UpdatedAt: now,
			})
		}
	}
	return units, nil
}

// resetRelationUnitsForRetry restarts only what failed: a successful unit keeps
// its payload, a finished EXTRACT stage is not reopened, and a FINALIZE failure
// reopens the join instead of re-extracting the knowledge base.
func (s *Service) resetRelationUnitsForRetry(ctx context.Context, tx *gorm.DB, run *models.ProjectionRun, now time.Time) (bool, error) {
	if err := tenantdb.SetContext(tx, run.TenantID); err != nil {
		return false, err
	}
	scoped := tx
	var total, succeeded int64
	if err := scoped.Model(&models.ProjectionUnit{}).Where("projection_run_id = ?", run.ID).Count(&total).Error; err != nil {
		return false, err
	}
	if total == 0 {
		return false, nil
	}
	if err := scoped.Model(&models.ProjectionUnit{}).Where("projection_run_id = ? AND status = ?", run.ID, StageSucceeded).Count(&succeeded).Error; err != nil {
		return false, err
	}
	if succeeded == total {
		row, err := ensureStageRun(tx, run, StageFinalize)
		if err != nil {
			return false, err
		}
		if err := pipeline.RequeueInbox(tx, run.ID+":"+StageFinalize, now); err != nil {
			return false, err
		}
		if err := reopenStage(ctx, tx, run, StageFinalize, row.Attempts+1); err != nil {
			return false, err
		}
	} else {
		if _, err := ensureStageRun(tx, run, StageExtract); err != nil {
			return false, err
		}
		if err := tx.Model(&models.ProjectionStageRun{}).Where("idempotency_key = ?", run.ID+":"+StageExtract).Updates(map[string]any{
			"status": StagePending, "error_code": "", "error_message": "", "completed_at": nil, "updated_at": now,
		}).Error; err != nil {
			return false, err
		}
		var pending []models.ProjectionUnit
		if err := scoped.Where("projection_run_id = ? AND status <> ?", run.ID, StageSucceeded).
			Order("package_id, batch_index").Find(&pending).Error; err != nil {
			return false, err
		}
		if err := scoped.Model(&models.ProjectionUnit{}).Where("projection_run_id = ? AND status <> ?", run.ID, StageSucceeded).Updates(map[string]any{
			"status": StagePending, "error_code": "", "error_message": "", "completed_at": nil, "updated_at": now,
		}).Error; err != nil {
			return false, err
		}
		for _, unit := range pending {
			event, err := unitEvent(run, unit, unit.Attempts+1)
			if err != nil {
				return false, err
			}
			if err := pipeline.RequeueInbox(tx, unit.ID, now); err != nil {
				return false, err
			}
			if err := pipeline.ReopenEvent(tx, event); err != nil {
				return false, err
			}
		}
	}
	if _, _, _, err := refreshRelationUnitCounts(tx, run); err != nil {
		return false, err
	}
	// The caller already claimed the run with a conditional FAILED -> RETRY
	// update; writing the status again here could overwrite a concurrent cancel.
	return true, nil
}
