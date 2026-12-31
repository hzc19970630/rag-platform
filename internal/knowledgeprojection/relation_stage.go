package knowledgeprojection

import (
	"errors"
	"fmt"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type projectionStage struct {
	task       Task
	run        *models.ProjectionRun
	packages   []ingestion.EvidencePackage
	unitChunks int
}

func (p projectionStage) Start(tx *gorm.DB, now time.Time) error {
	if err := tenantdb.SetContext(tx, p.run.TenantID); err != nil {
		return err
	}
	// Enforce global projection lock order:
	// task_inbox -> projection_runs -> projection_units -> projection_stage_runs.
	if _, err := lockProjectionRun(tx, p.run.TenantID, p.run.ID); err != nil {
		return err
	}
	var stage models.ProjectionStageRun
	stageQuery := tx
	if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
		stageQuery = stageQuery.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if err := stageQuery.First(&stage, "idempotency_key = ?", p.task.IdempotencyKey).Error; err != nil {
		return err
	}
	if stage.ProjectionRunID != p.run.ID || stage.Stage != p.task.Stage || stage.ProjectionType != p.run.ProjectionType {
		return fmt.Errorf("projection stage does not belong to run")
	}
	if err := tenantdb.MustScoped(tx, p.run.TenantID).Model(&models.ProjectionRun{}).
		Where("id = ? AND status NOT IN ?", p.run.ID, []string{ProjectionCancelled, ProjectionSuperseded}).
		Updates(map[string]any{
			"status": stageStatusFor(p.run.ProjectionType, p.task.Stage), "error_code": "", "error_message": "", "updated_at": now,
		}).Error; err != nil {
		return err
	}
	return tx.Model(&models.ProjectionStageRun{}).Where("id = ?", stage.ID).Updates(map[string]any{
		"status": StageProcessing, "attempts": gorm.Expr("attempts + 1"), "started_at": &now,
		"error_code": "", "error_message": "", "updated_at": now,
	}).Error
}

// SucceedMany is the fan-out path: relation COLLECT writes the unit ledger and
// returns one durable event per unit. Every other stage keeps a single event.
func (p projectionStage) SucceedMany(tx *gorm.DB, now time.Time) ([]models.OutboxEvent, error) {
	if p.run.ProjectionType != ProjectionTypeRelation || (p.task.Stage != StageCollect && p.task.Stage != StageExtract) {
		event, err := p.Succeed(tx, now)
		if err != nil || event == nil {
			return nil, err
		}
		return []models.OutboxEvent{*event}, nil
	}
	if err := tenantdb.SetContext(tx, p.run.TenantID); err != nil {
		return nil, err
	}
	// Enforce global projection lock order:
	// task_inbox -> projection_runs -> projection_units -> projection_stage_runs.
	if _, err := lockProjectionRun(tx, p.run.TenantID, p.run.ID); err != nil {
		return nil, err
	}
	events, err := p.fanOutUnits(tx, now)
	if err != nil {
		return nil, err
	}
	if p.task.Stage == StageCollect {
		if err := markStageRun(tx, p.run.TenantID, p.task.IdempotencyKey, StageSucceeded, "", "", now); err != nil {
			return nil, err
		}
		if _, err := ensureStageRun(tx, p.run, StageExtract); err != nil {
			return nil, err
		}
	}
	return events, nil
}

func (p projectionStage) fanOutUnits(tx *gorm.DB, now time.Time) ([]models.OutboxEvent, error) {
	if len(p.packages) == 0 {
		return nil, apperror.Terminalf("no_evidence", "no current EvidencePackage is available for projection")
	}
	units, err := buildRelationUnits(p.run, p.packages, p.unitChunks, now)
	if err != nil {
		return nil, err
	}
	if len(units) == 0 {
		return nil, apperror.Terminalf("no_evidence", "no child chunk is available for relation extraction")
	}
	scoped := tx
	if err := tenantdb.SetContext(tx, p.run.TenantID); err != nil {
		return nil, err
	}
	if err := scoped.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&units, 100).Error; err != nil {
		return nil, err
	}
	var stored []models.ProjectionUnit
	if err := scoped.Where("projection_run_id = ?", p.run.ID).Order("package_id, batch_index").Find(&stored).Error; err != nil {
		return nil, err
	}
	if _, _, _, err := refreshRelationUnitCounts(tx, p.run); err != nil {
		return nil, err
	}
	events := make([]models.OutboxEvent, 0, len(stored))
	for _, unit := range stored {
		if unit.Status == StageSucceeded {
			continue
		}
		event, err := unitEvent(p.run, unit, unit.Attempts)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}

func (p projectionStage) Succeed(tx *gorm.DB, now time.Time) (*models.OutboxEvent, error) {
	if err := tenantdb.SetContext(tx, p.run.TenantID); err != nil {
		return nil, err
	}
	if err := tx.Model(&models.ProjectionStageRun{}).Where("idempotency_key = ?", p.task.IdempotencyKey).Updates(map[string]any{
		"status": StageSucceeded, "completed_at": &now, "error_code": "", "error_message": "", "updated_at": now,
	}).Error; err != nil {
		return nil, err
	}
	next, hasNext := nextStageFor(p.run.ProjectionType, p.task.Stage)
	if !hasNext {
		return nil, nil
	}
	nextStageRow, err := ensureStageRun(tx, p.run, next)
	if err != nil {
		return nil, err
	}
	event, err := stageEvent(p.run, next, nextStageRow.Attempts, p.task.TraceParent)
	if err != nil {
		return nil, err
	}
	return &event, nil
}

func (p projectionStage) Fail(tx *gorm.DB, code, message string, now time.Time) error {
	if err := tenantdb.SetContext(tx, p.run.TenantID); err != nil {
		return err
	}
	// Maintain global lock order: task_inbox -> projection_runs -> projection_stage_runs.
	if err := tenantdb.MustScoped(tx, p.run.TenantID).Model(&models.ProjectionRun{}).
		Where("id = ? AND status NOT IN ?", p.run.ID, []string{ProjectionCancelled, ProjectionSuperseded}).
		Updates(map[string]any{
			"status": failedStatusFor(p.run.ProjectionType), "error_code": code, "error_message": message, "updated_at": now,
		}).Error; err != nil {
		return err
	}
	return tx.Model(&models.ProjectionStageRun{}).Where("idempotency_key = ?", p.task.IdempotencyKey).Updates(map[string]any{
		"status": StageFailed, "error_code": code, "error_message": message, "updated_at": now,
	}).Error
}

// projectionUnitStage adapts one extraction unit to the shared runtime. The
// unit row carries attempts and the payload; the run row carries progress.
type projectionUnitStage struct {
	task    Task
	run     *models.ProjectionRun
	payload *string
	// terminal marks a failure the queue will not retry. Retryable failures
	// leave the run in RETRY_RELATION; only an exhausted budget turns it into
	// FAILED_RELATION.
	terminal bool
}

// Start records the unit attempt. A failed run stays failed until the retried
// unit succeeds; otherwise one terminal unit failure would be hidden by a later
// unit starting and the run could hang without FINALIZE.
func (p projectionUnitStage) Start(tx *gorm.DB, now time.Time) error {
	if err := tenantdb.SetContext(tx, p.run.TenantID); err != nil {
		return err
	}
	// Enforce global projection lock order:
	// task_inbox -> projection_runs -> projection_units.
	if _, err := lockProjectionRun(tx, p.run.TenantID, p.run.ID); err != nil {
		return err
	}
	var unit models.ProjectionUnit
	unitQuery := tx
	if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
		unitQuery = unitQuery.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if err := unitQuery.First(&unit, "id = ?", p.task.UnitID).Error; err != nil {
		return err
	}
	if unit.ProjectionRunID != p.run.ID {
		return fmt.Errorf("projection unit does not belong to run")
	}
	if err := tx.Model(&models.ProjectionUnit{}).Where("id = ?", unit.ID).Updates(map[string]any{
		"status": StageProcessing, "attempts": gorm.Expr("attempts + 1"), "started_at": &now,
		"error_code": "", "error_message": "", "updated_at": now,
	}).Error; err != nil {
		return err
	}
	return tenantdb.MustScoped(tx, p.run.TenantID).Model(&models.ProjectionRun{}).
		Where("id = ? AND status IN ?", p.run.ID, []string{RelationPending, RelationRetrying}).
		Updates(map[string]any{"status": RelationExtracting, "updated_at": now}).Error
}

func (p projectionUnitStage) Succeed(tx *gorm.DB, now time.Time) (*models.OutboxEvent, error) {
	run, err := lockProjectionRun(tx, p.run.TenantID, p.run.ID)
	if err != nil {
		return nil, err
	}
	updates := map[string]any{
		"status": StageSucceeded, "completed_at": &now, "error_code": "", "error_message": "", "updated_at": now,
	}
	if p.payload != nil {
		updates["payload"] = *p.payload
	}
	if err := tx.Model(&models.ProjectionUnit{}).Where("id = ?", p.task.UnitID).Updates(updates).Error; err != nil {
		return nil, err
	}
	total, succeeded, _, err := refreshRelationUnitCounts(tx, run)
	if err != nil {
		return nil, err
	}
	if run.Status == ProjectionCancelled || run.Status == ProjectionSuperseded || run.Status == RelationFailed || run.Status == RelationReady || succeeded < total || total == 0 {
		return nil, nil
	}
	var extractStage models.ProjectionStageRun
	if err := tx.First(&extractStage, "idempotency_key = ?", run.ID+":"+StageExtract).Error; err != nil {
		return nil, err
	}
	if extractStage.Status == StageSucceeded {
		return nil, nil
	}
	if err := markStageRun(tx, run.TenantID, run.ID+":"+StageExtract, StageSucceeded, "", "", now); err != nil {
		return nil, err
	}
	finalizeStage, err := ensureStageRun(tx, run, StageFinalize)
	if err != nil {
		return nil, err
	}
	event, err := stageEvent(run, StageFinalize, finalizeStage.Attempts, p.task.TraceParent)
	if err != nil {
		return nil, err
	}
	return &event, nil
}

func (p projectionUnitStage) Fail(tx *gorm.DB, code, message string, now time.Time) error {
	run, err := lockProjectionRun(tx, p.run.TenantID, p.run.ID)
	if err != nil {
		return err
	}
	if err := tx.Model(&models.ProjectionUnit{}).Where("id = ?", p.task.UnitID).Updates(map[string]any{
		"status": StageFailed, "error_code": code, "error_message": message, "updated_at": now,
	}).Error; err != nil {
		return err
	}
	if _, _, _, err := refreshRelationUnitCounts(tx, run); err != nil {
		return err
	}
	// A cancelled, superseded, or already-terminal run must not be revived by a
	// late in-flight failure; the run status is the operator-visible truth.
	if run.Status == ProjectionCancelled || run.Status == ProjectionSuperseded || run.Status == RelationFailed || run.Status == RelationReady {
		return nil
	}
	if err := markStageRun(tx, run.TenantID, run.ID+":"+StageExtract, StageFailed, code, message, now); err != nil {
		return err
	}
	status := RelationRetrying
	if p.terminal {
		status = RelationFailed
	}
	return tenantdb.MustScoped(tx, run.TenantID).Model(&models.ProjectionRun{}).
		Where("id = ? AND status NOT IN ?", run.ID, []string{ProjectionCancelled, ProjectionSuperseded, RelationFailed, RelationReady}).
		Updates(map[string]any{
			"status": status, "error_code": code, "error_message": message, "updated_at": now,
		}).Error
}

func lockProjectionRun(tx *gorm.DB, tenantID, runID string) (*models.ProjectionRun, error) {
	var run models.ProjectionRun
	query := tenantdb.MustScoped(tx, tenantID)
	if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if err := query.First(&run, "id = ?", runID).Error; err != nil {
		return nil, err
	}
	return &run, nil
}

// refreshRelationUnitCounts recomputes the run counters from the unit ledger
// under the run row lock. Recomputing instead of incrementing keeps retries and
// duplicate completions from drifting the progress numbers.
func refreshRelationUnitCounts(tx *gorm.DB, run *models.ProjectionRun) (int, int, int, error) {
	if err := tenantdb.SetContext(tx, run.TenantID); err != nil {
		return 0, 0, 0, err
	}
	var counts struct {
		Total     int
		Succeeded int
		Failed    int
	}
	err := tx.Model(&models.ProjectionUnit{}).
		Select("COUNT(*) AS total, COALESCE(SUM(CASE WHEN status = ? THEN 1 ELSE 0 END), 0) AS succeeded, COALESCE(SUM(CASE WHEN status = ? THEN 1 ELSE 0 END), 0) AS failed", StageSucceeded, StageFailed).
		Where("projection_run_id = ?", run.ID).Scan(&counts).Error
	if err != nil {
		return 0, 0, 0, err
	}
	err = tenantdb.MustScoped(tx, run.TenantID).Model(&models.ProjectionRun{}).Where("id = ?", run.ID).Updates(map[string]any{
		"unit_total": counts.Total, "unit_succeeded": counts.Succeeded, "unit_failed": counts.Failed,
	}).Error
	if err != nil {
		return 0, 0, 0, err
	}
	run.UnitTotal, run.UnitSucceeded, run.UnitFailed = counts.Total, counts.Succeeded, counts.Failed
	return counts.Total, counts.Succeeded, counts.Failed, nil
}

func ensureStageRun(tx *gorm.DB, run *models.ProjectionRun, stage string) (models.ProjectionStageRun, error) {
	key := run.ID + ":" + stage
	if err := tenantdb.SetContext(tx, run.TenantID); err != nil {
		return models.ProjectionStageRun{}, err
	}
	var row models.ProjectionStageRun
	err := tx.Where("idempotency_key = ?", key).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		row = models.ProjectionStageRun{
			ProjectionRunID: run.ID, ProjectionType: run.ProjectionType, Stage: stage,
			Status: StagePending, IdempotencyKey: key,
		}
		if err := tx.Create(&row).Error; err != nil {
			return row, err
		}
		return row, nil
	}
	return row, err
}

func markStageRun(tx *gorm.DB, tenantID, key, status, code, message string, now time.Time) error {
	if err := tenantdb.SetContext(tx, tenantID); err != nil {
		return err
	}
	updates := map[string]any{
		"status": status, "error_code": code, "error_message": message, "updated_at": now,
	}
	if status == StageSucceeded {
		updates["completed_at"] = &now
	}
	return tx.Model(&models.ProjectionStageRun{}).Where("idempotency_key = ?", key).Updates(updates).Error
}
