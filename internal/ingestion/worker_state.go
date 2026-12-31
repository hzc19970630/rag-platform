package ingestion

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/formats"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

// triggerProjection starts both Pipeline B projections after the
// EvidencePackage is committed. Each uses a detached context so an API/worker
// shutdown cannot strand the outbox event, and each logs rather than returning:
// a Wiki or relation failure must never turn a successful Evidence indexing
// into a failed ingestion stage.
func (w *PipelineWorker) triggerProjection(ctx context.Context, tenantID, knowledgeBaseID, packageID string, aclVersion int64) {
	if w.projection == nil {
		return
	}
	triggerCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := w.projection.InvalidateProjectionState(triggerCtx, tenantID, knowledgeBaseID); err != nil {
		slog.Warn("projection_state_invalidate_failed", "knowledge_base_id", knowledgeBaseID, "error", err)
	}
	if err := w.projection.NoteEvidenceChange(triggerCtx, tenantID, knowledgeBaseID, packageID); err != nil {
		slog.Warn("projection_change_note_failed", "knowledge_base_id", knowledgeBaseID, "package_id", packageID, "error", err)
	}
}

func (w *PipelineWorker) claimInbox(ctx context.Context, task Task) (bool, error) {
	return w.runtime().Claim(ctx, task.IdempotencyKey, task.TaskType, parseUint(task.StageRunID))
}

func (w *PipelineWorker) markStageProcessing(ctx context.Context, task Task) error {
	return w.runtime().StartFenced(ctx, task.IdempotencyKey, workerStage{task: task})
}

func (w *PipelineWorker) completeStage(ctx context.Context, task Task) error {
	return w.runtime().Complete(ctx, task.IdempotencyKey, workerStage{task: task})
}

func (w *PipelineWorker) failStage(ctx context.Context, task Task, code, message string) error {
	return w.runtime().Fail(ctx, workerStage{task: task}, code, message)
}

func (w *PipelineWorker) failStageAndInbox(ctx context.Context, task Task, code, message string, processErr error, retain bool) error {
	return w.runtime().FailAndFinish(ctx, task.IdempotencyKey, workerStage{task: task}, code, message, processErr, retain)
}

// workerStage adapts one ingestion stage to the shared pipeline runtime. It
// keeps the ingestion state machine and row layout inside this package.
type workerStage struct {
	task Task
}

func (s workerStage) Start(tx *gorm.DB, now time.Time) error {
	var pipelineRun models.PipelineRun
	if err := tx.First(&pipelineRun, "id = ?", s.task.PipelineRunID).Error; err != nil {
		return err
	}
	target := StatusForStage(s.task.Stage)
	if err := ValidateTransition(pipelineRun.Status, target); err != nil {
		return err
	}
	if err := tx.Model(&pipelineRun).Updates(map[string]any{"status": target, "updated_at": now}).Error; err != nil {
		return err
	}
	return tx.Model(&models.StageRun{}).Where("idempotency_key = ?", s.task.IdempotencyKey).Updates(map[string]any{"status": StageProcessing, "attempts": gorm.Expr("attempts + 1"), "started_at": &now, "updated_at": now}).Error
}

func (s workerStage) Succeed(tx *gorm.DB, now time.Time) (*models.OutboxEvent, error) {
	task := s.task
	var pipelineRun models.PipelineRun
	if err := tx.First(&pipelineRun, "id = ?", task.PipelineRunID).Error; err != nil {
		return nil, err
	}
	completedStatus := CompletedStatusForStage(task.Stage)
	if err := ValidateTransition(pipelineRun.Status, completedStatus); err != nil {
		return nil, err
	}
	// Maintain global lock order: task_inbox -> pipeline_runs -> stage_runs.
	if err := tx.Model(&models.PipelineRun{}).Where("id = ? AND status <> ?", task.PipelineRunID, StatusCancelled).Updates(statusFields(completedStatus, map[string]any{"updated_at": now})).Error; err != nil {
		return nil, err
	}
	if err := tx.Model(&models.StageRun{}).Where("idempotency_key = ?", task.IdempotencyKey).Updates(statusFields(StageSucceeded, map[string]any{"completed_at": &now, "updated_at": now})).Error; err != nil {
		return nil, err
	}
	next, hasNext := NextStage(task.Stage)
	if !hasNext {
		return nil, nil
	}
	stageKey := task.PipelineRunID + ":" + next
	var nextStage models.StageRun
	if err := tx.Where("idempotency_key = ?", stageKey).First(&nextStage).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		nextStage = models.StageRun{PipelineRunID: task.PipelineRunID, Stage: next, Status: StagePending, IdempotencyKey: stageKey}
		if err := tx.Create(&nextStage).Error; err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	nextTask := task
	nextTask.Stage = next
	nextTask.StageRunID = fmt.Sprint(nextStage.ID)
	nextTask.IdempotencyKey = stageKey
	payload, err := json.Marshal(nextTask)
	if err != nil {
		return nil, err
	}
	return &models.OutboxEvent{
		TenantID: task.TenantID, AggregateType: "pipeline_run", AggregateID: task.PipelineRunID,
		EventType: StageEventType(task.Stage), IdempotencyKey: stageKey, Payload: string(payload),
	}, nil
}

func (s workerStage) Fail(tx *gorm.DB, code, message string, now time.Time) error {
	return failStageRecords(tx, s.task, code, message, now)
}

// failStageRecords is the single failure projection for ingestion: the stage,
// the pipeline and the document version move together. Reconcile uses it too,
// so a retry-budget failure and a worker failure cannot diverge. A record that
// another writer already settled (evidence ready, cancelled) is left alone.
// Updates strictly follow the global lock order:
// task_inbox -> document_versions -> pipeline_runs -> stage_runs.
func failStageRecords(tx *gorm.DB, task Task, code, message string, now time.Time) error {
	if err := tx.Model(&models.DocumentVersion{}).Where("id = ? AND tenant_id = ? AND status NOT IN ?", task.DocumentVersionID, task.TenantID, []string{StatusEvidenceReady, StatusCancelled}).Updates(map[string]any{
		"status": StatusFailed, "error_code": code, "error_message": message, "updated_at": now,
	}).Error; err != nil {
		return err
	}
	if err := tx.Model(&models.PipelineRun{}).Where("id = ? AND tenant_id = ? AND status NOT IN ?", task.PipelineRunID, task.TenantID, []string{StatusEvidenceReady, StatusCancelled}).Updates(map[string]any{
		"status": StatusFailed, "error_code": code, "error_message": message, "updated_at": now,
	}).Error; err != nil {
		return err
	}
	return tx.Model(&models.StageRun{}).Where("idempotency_key = ? AND status <> ?", task.IdempotencyKey, StageCancelled).Updates(map[string]any{
		"status": StageFailed, "error_code": code, "error_message": message, "updated_at": now,
	}).Error
}

// statusFields builds the field set for a status change that is not a failure.
// It clears the error fields, so a stage that failed and then succeeded on retry
// stops reporting the failed attempt as the record's current state. The task
// inbox already does this when it claims a task; the pipeline records did not.
func statusFields(status string, extra map[string]any) map[string]any {
	fields := make(map[string]any, len(extra)+3)
	for key, value := range extra {
		fields[key] = value
	}
	fields["status"] = status
	fields["error_code"] = ""
	fields["error_message"] = ""
	return fields
}

func (w *PipelineWorker) finishInbox(ctx context.Context, key, status string, processErr error) error {
	return w.runtime().FinishInbox(ctx, key, status, processErr)
}

func (w *PipelineWorker) isCurrent(ctx context.Context, task Task) (bool, error) {
	// A version is current if the parent document is active (not deleted or
	// cancelled) AND either:
	//   1) documents.latest_version_id already points to this version (if the
	//      version itself was cancelled, the stage handler returns
	//      ErrVersionSuperseded so the StageRun transitions cleanly to CANCELLED),
	//   2) OR this version is the newest non-cancelled zero-downtime shadow
	//      reparse candidate whose PipelineRun is not cancelled (allowing
	//      transient Asynq retries and operator RetryDeadLetter after StatusFailed)
	//      while documents.latest_version_id keeps serving the prior EVIDENCE_READY version.
	var count int64
	if err := w.db.WithContext(ctx).Table("documents d").
		Joins("JOIN document_versions v ON v.document_id = d.id").
		Where(
			"d.tenant_id = ? AND d.knowledge_base_id = ? AND d.id = ? AND v.id = ? AND d.deleted_at IS NULL AND d.status <> ?",
			task.TenantID, task.KnowledgeBaseID, task.DocumentID, task.DocumentVersionID, StatusCancelled,
		).
		Where(
			"(d.latest_version_id = v.id OR (v.status <> ? AND d.status = ? AND EXISTS (SELECT 1 FROM pipeline_runs p WHERE p.id = ? AND p.tenant_id = d.tenant_id AND p.document_version_id = v.id AND p.status <> ?) AND NOT EXISTS (SELECT 1 FROM document_versions v2 WHERE v2.tenant_id = d.tenant_id AND v2.document_id = d.id AND v2.version > v.version AND v2.status <> ?)))",
			StatusCancelled, StatusEvidenceReady, task.PipelineRunID, StatusCancelled, StatusCancelled,
		).
		Count(&count).Error; err != nil {
		return false, fmt.Errorf("check document currency: %w", err)
	}
	return count == 1, nil
}

var (
	whitespaceRun       = regexp.MustCompile(`\s+`)
	inlineWhitespaceRun = regexp.MustCompile(`[^\S\n]+`)
)

func cleanText(value string) string {
	return strings.TrimSpace(whitespaceRun.ReplaceAllString(value, " "))
}

// cleanMultilineText normalizes per-line horizontal whitespace while keeping line
// breaks so Markdown headings and Markdown tables produced by vision models keep
// their row structure.
func cleanMultilineText(value string) string {
	rawLines := strings.Split(strings.ReplaceAll(value, "\r\n", "\n"), "\n")
	cleaned := make([]string, 0, len(rawLines))
	blank := false
	for _, line := range rawLines {
		trimmed := strings.TrimSpace(inlineWhitespaceRun.ReplaceAllString(line, " "))
		if trimmed == "" {
			if len(cleaned) > 0 && !blank {
				cleaned = append(cleaned, "")
				blank = true
			}
			continue
		}
		cleaned = append(cleaned, trimmed)
		blank = false
	}
	for len(cleaned) > 0 && cleaned[len(cleaned)-1] == "" {
		cleaned = cleaned[:len(cleaned)-1]
	}
	return strings.Join(cleaned, "\n")
}

func cleanNormalizedBlockText(block DocumentBlock, text string) string {
	if block.Kind == "table" {
		return cleanTableText(text)
	}
	normalized := normalizeNewlines(text)
	if block.Kind == "code" || containsCodeFence(normalized) {
		return trimOuterBlankLines(normalized)
	}
	if strings.HasPrefix(block.SourcePath, "ocr:") {
		return cleanMultilineText(normalized)
	}
	return cleanText(text)
}

func hashBytes(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func stableID(prefix string, values ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(values, "\x00")))
	return prefix + "-" + hex.EncodeToString(digest[:])[:48]
}

func hashString(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func splitPipelineError(err error) (string, string) {
	if terminal, ok := apperror.AsTerminal(err); ok {
		message := ""
		if terminal.Err != nil {
			message = terminal.Err.Error()
		}
		return terminal.Code, message
	}
	value := err.Error()
	parts := strings.SplitN(value, ": ", 2)
	if len(parts) == 1 {
		parts = strings.SplitN(value, ":", 2)
	}
	if len(parts) == 1 {
		return "pipeline_error", parts[0]
	}
	return parts[0], parts[1]
}

func parseUint(value string) uint64 {
	var result uint64
	_, _ = fmt.Sscan(value, &result)
	return result
}

func filenameFromKey(value string) string {
	parts := strings.Split(value, "/")
	return parts[len(parts)-1]
}

func (w *PipelineWorker) mimeForFilename(value string) string {
	registry := w.formats
	if registry == nil {
		registry = formats.Default()
	}
	return registry.MIMEForFilename(value)
}

// terminalParserCode marks parser rejections that cannot succeed on retry:
// the bytes are what they are, so another attempt only burns the attempt budget.
func terminalParserCode(code string) bool {
	switch code {
	case "unsupported_scanned_pdf", "unsupported_legacy_office", "unsupported_corrupt_document", "document_too_complex", "file_too_large", "encrypted_document", "unsupported_wps_binary":
		return true
	default:
		return false
	}
}
